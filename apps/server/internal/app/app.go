package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertype"
	"github.com/riverqueue/rivercontrib/otelriver"

	"github.com/caredai/gstor/apps/server/internal/telemetry"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/apps/server/internal/admin"
	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/apps/server/internal/cdn"
	"github.com/caredai/gstor/apps/server/internal/config"
	"github.com/caredai/gstor/apps/server/internal/tenancy"
	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/jobs"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/store"
	"github.com/caredai/gstor/libs/store/control"
	"github.com/caredai/gstor/libs/token"
	"github.com/caredai/gstor/libs/webhooks"
)

// App is a wired server.
type App struct {
	cfg     config.Config
	logger  *slog.Logger
	backend core.Backend
	tenants tenancy.Resolver
	env     *api.Env
	queue   *jobs.Queue
	// queuePool holds River: the tenant database of a single tenant, the
	// control database otherwise.
	queuePool *pgxpool.Pool

	// Single tenant.
	db *store.DB

	// Multi-tenant.
	controlPool *pgxpool.Pool
	registry    *control.Registry
	cache       *control.Cache
	pools       *control.Pools
	outdated    chan string

	// vectorEngine keeps vectors outside the tenant databases; nil with
	// pgvector. vectorSharder places indexes on its buckets.
	vectorEngine  core.VectorEngine
	vectorSharder core.Sharder

	// icebergCatalog is the upstream Iceberg REST catalog, nil when no
	// catalog is served; icebergSharder places tables on its warehouses,
	// and icebergShards is that catalog of a multi-tenant server.
	icebergCatalog *backend.IcebergREST
	icebergSharder core.Sharder
	icebergShards  *control.Shards

	// purger purges the CDN; nil without a purge endpoint.
	purger *cdn.Purger

	workers bool

	tel      *telemetry.Telemetry
	pgTracer pgx.QueryTracer

	closers []func()
}

// Options tune New.
type Options struct {
	// Workers runs the job workers in this process; otherwise the queue
	// only receives the jobs the relay moves.
	Workers bool
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// New wires the server of cfg. Databases are migrated as the tenancy
// migration strategy says.
func New(ctx context.Context, cfg config.Config, logger *slog.Logger, opts Options) (_ *App, err error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	a := &App{cfg: cfg, logger: logger, workers: opts.Workers}
	defer func() {
		if err != nil {
			a.Close()
		}
	}()
	if err := a.setupTelemetry(ctx); err != nil {
		return nil, err
	}
	if a.backend, err = newBackend(cfg, now); err != nil {
		return nil, err
	}
	if cfg.TenancyMultiTenant {
		err = a.wireMulti(ctx)
	} else {
		err = a.wireSingle(ctx)
	}
	if err != nil {
		return nil, err
	}
	if err := a.wireVectors(ctx, now); err != nil {
		return nil, err
	}
	if err := a.wireIceberg(ctx, now); err != nil {
		return nil, err
	}
	a.env = &api.Env{
		Tenants: a.tenants,
		Backend: a.backend,
		Storage: storage.Config{
			UploadFileSizeLimit: cfg.UploadFileSizeLimit,
			HardLimits:          cfg.RequestHardLimitsEnabled,
			LockTimeout:         cfg.UploadLockTimeout,
			ResumablePartSize:   cfg.TUSPartSize,
			Logger:              logger,
		},
		RequestIDHeader: cfg.ServerRequestIDHeader,
		Logger:          logger,
		Now:             now,
	}
	if err := jobs.Migrate(ctx, a.queuePool); err != nil {
		return nil, err
	}
	deps := jobs.Deps{Tenants: jobTenants{a.tenants}, Backend: a.backend}
	if a.pools != nil {
		deps.Migrator = poolMigrator{a.pools}
	}
	if a.icebergCatalog != nil {
		deps.Iceberg = icebergJobs{a}
	}
	if cfg.WebhookURL != "" {
		s, err := webhooks.New(webhooks.Config{URL: cfg.WebhookURL, APIKey: cfg.WebhookAPIKey, Region: cfg.ServerRegion, Now: now})
		if err != nil {
			return nil, fmt.Errorf("app: webhooks: %w", err)
		}
		deps.Sender = s
	}
	if cfg.CDNPurgeURL != "" {
		p, err := cdn.New(cfg.CDNPurgeURL, cfg.CDNPurgeKey, nil)
		if err != nil {
			return nil, fmt.Errorf("app: %w", err)
		}
		deps.Purger = p
		a.purger = p
	}
	if cfg.LifecycleEnabled {
		runner, err := newLifecycleRunner(a.tel.Meter)
		if err != nil {
			return nil, err
		}
		runner.tenants, runner.list, runner.backend, runner.storage, runner.now = a.tenants, a.listTenants, a.backend, a.env.Storage, now
		runner.cfg = storage.LifecycleConfig{Interval: cfg.LifecycleRunInterval}
		deps.Lifecycle = runner
	}
	a.queue, err = jobs.New(a.queuePool, deps, jobs.Config{
		Workers: cfg.JobsWorkers, PollInterval: cfg.JobsPollInterval, Insert: !opts.Workers, Logger: logger,
		LifecycleScanInterval: cfg.LifecycleScanInterval,
		Middleware: []rivertype.Middleware{otelriver.NewMiddleware(&otelriver.MiddlewareConfig{
			MeterProvider: a.tel.Meter, TracerProvider: a.tel.Tracer, EnableSemanticMetrics: true,
		})},
	})
	if err != nil {
		return nil, fmt.Errorf("app: %w", err)
	}
	return a, nil
}

func newBackend(cfg config.Config, now func() time.Time) (core.Backend, error) {
	switch cfg.BackendType {
	case "file":
		b, err := backend.NewFile(cfg.BackendFilePath, now)
		if err != nil {
			return nil, fmt.Errorf("app: file backend: %w", err)
		}
		return b, nil
	case "s3":
		b, err := backend.NewS3(backend.S3Config{
			Bucket: cfg.BackendS3Bucket, Region: cfg.BackendS3Region, Endpoint: cfg.BackendS3Endpoint,
			ForcePathStyle: cfg.BackendS3ForcePathStyle, AccessKeyID: cfg.BackendS3AccessKeyID,
			SecretAccessKey: cfg.BackendS3SecretAccessKey, PartSize: cfg.BackendS3PartSize,
			Concurrency: cfg.BackendS3Concurrency, Now: now,
		})
		if err != nil {
			return nil, fmt.Errorf("app: s3 backend: %w", err)
		}
		return b, nil
	}
	return nil, fmt.Errorf("app: unknown backend type %q", cfg.BackendType)
}

func (a *App) storeConfig() store.Config {
	return store.Config{StatementTimeout: a.cfg.DatabaseStatementTimeout, Logger: a.logger}
}

func openPool(ctx context.Context, url string, maxConns int, tracer pgx.QueryTracer) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("app: database URL: %w", err)
	}
	if maxConns > 0 {
		pc.MaxConns = int32(min(maxConns, 1<<16)) //nolint:gosec // bounded above
	}
	if tracer != nil {
		pc.ConnConfig.Tracer = tracer
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("app: open database: %w", err)
	}
	return pool, nil
}

// migrateSingle migrates the single tenant's database over its direct URL.
func migrateSingle(ctx context.Context, url string, vectors bool) error {
	pool, err := openPool(ctx, url, 2, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := store.Migrate(ctx, pool); err != nil {
		return fmt.Errorf("app: migrate: %w", err)
	}
	if vectors {
		if err := store.MigrateVectors(ctx, pool); err != nil {
			return fmt.Errorf("app: migrate vectors: %w", err)
		}
	}
	return nil
}

func (a *App) wireSingle(ctx context.Context) error {
	cfg := a.cfg
	if err := migrateSingle(ctx, cfg.DatabaseURL, cfg.VectorEnabled && cfg.VectorProvider == config.VectorPGVector); err != nil {
		return err
	}
	pool, err := a.openPool(ctx, "tenant", cmp.Or(cfg.DatabasePoolURL, cfg.DatabaseURL), cfg.DatabaseMaxConnections)
	if err != nil {
		return err
	}
	a.queuePool = pool
	if cfg.DatabasePoolURL != "" {
		// River needs session features a transaction pooler drops.
		if a.queuePool, err = a.openPool(ctx, "queue", cfg.DatabaseURL, 5); err != nil {
			return err
		}
	}
	a.db = store.New(pool, cfg.TenancyTenantID, a.storeConfig())
	auth := tenancy.Auth{
		JWTSecret: cfg.AuthJWTSecret, JWTAlgorithm: cfg.AuthJWTAlgorithm, JWKS: []byte(cfg.AuthJWKS),
		ServiceKey: cfg.AuthServiceKey, TenantBoundIssuers: cfg.AuthTenantBoundIssuers,
		S3: tenancy.StaticS3(cfg.S3AccessKeyID, cfg.S3SecretAccessKey),
	}
	if cfg.AuthURLSigningJWK != "" {
		var k token.JWK
		if err := k.UnmarshalJSON([]byte(cfg.AuthURLSigningJWK)); err != nil {
			return fmt.Errorf("app: auth_url_signing_jwk: %w", err)
		}
		auth.ActiveKey, auth.SigningKeys = &k, []token.JWK{k}
	}
	single, err := tenancy.NewSingle(singleTenant(cfg), a.db, auth)
	if err != nil {
		return fmt.Errorf("app: %w", err)
	}
	a.tenants = single
	return nil
}

// singleTenant returns the single tenant and its features.
func singleTenant(cfg config.Config) core.Tenant {
	f := core.Features{
		ImageTransformation: cfg.FeatureImageTransformation, S3Protocol: cfg.FeatureS3Protocol,
		PurgeCache: cfg.FeaturePurgeCache, ObjectVersioning: cfg.FeatureObjectVersioning,
		LifecycleAPIAvailable: cfg.FeatureObjectVersioning, DeleteObjectsLimit: cfg.FeatureDeleteObjectsLimit,
		FileSizeLimit: cfg.UploadFileSizeLimit, DisabledEvents: cfg.FeatureDisabledEvents,
		VectorBuckets: cfg.VectorEnabled, IcebergCatalog: cfg.IcebergEnabled,
	}
	if cfg.FeatureMaxResolution > 0 {
		r := cfg.FeatureMaxResolution
		f.MaxResolution = &r
	}
	return core.Tenant{ID: cfg.TenancyTenantID, Features: f}
}

func (a *App) wireMulti(ctx context.Context) error {
	cfg := a.cfg
	key, err := cfg.EncryptionKey()
	if err != nil {
		return fmt.Errorf("app: %w", err)
	}
	cipher, err := control.NewCipher(key)
	if err != nil {
		return fmt.Errorf("app: %w", err)
	}
	a.controlPool, err = a.openPool(ctx, "control", cfg.ControlDatabaseURL, cfg.ControlDatabaseMaxConnections)
	if err != nil {
		return err
	}
	if err := control.Migrate(ctx, a.controlPool); err != nil {
		return fmt.Errorf("app: migrate control database: %w", err)
	}
	a.queuePool = a.controlPool
	a.registry = control.NewRegistry(a.controlPool, cipher)
	a.cache = control.NewCache(a.registry)
	if err := a.measureTenantCache(); err != nil {
		return err
	}
	pc := control.PoolsConfig{
		MaxConnections: cfg.DatabaseMaxConnections, IdleTimeout: cfg.TenancyPoolIdleTimeout, Logger: a.logger,
		Tracer: a.pgTracer,
	}
	switch cfg.TenancyMigrations {
	case config.MigrateProgressive:
		a.outdated = make(chan string, 1024)
		pc.OnOutdated = func(id string) {
			select {
			case a.outdated <- id:
			default: // Full: the tenant is queued again when its pool reopens.
			}
		}
	default:
		pc.Migrate = true
	}
	a.pools = control.NewPools(a.cache, pc)
	pattern, err := regexp.Compile(cfg.ServerForwardedHostRegexp)
	if err != nil {
		return fmt.Errorf("app: server_forwarded_host_regexp: %w", err)
	}
	a.tenants = tenancy.NewMulti(a.cache, a.pools, tenancy.MultiConfig{
		HostPattern: pattern, Store: a.storeConfig(), TenantBoundIssuers: cfg.AuthTenantBoundIssuers,
	})
	return nil
}

// wireVectors builds the vector engine of the s3 provider and its shards:
// the first bucket for a single tenant, all of them, seeded into the
// control database's catalog, for many.
func (a *App) wireVectors(ctx context.Context, now func() time.Time) error {
	cfg := a.cfg
	if cfg.VectorProvider != config.VectorS3 || !cfg.VectorEnabled && !cfg.TenancyMultiTenant {
		return nil
	}
	keyID, secret := cfg.VectorS3AccessKeyID, cfg.VectorS3SecretAccessKey
	if keyID == "" {
		keyID, secret = cfg.BackendS3AccessKeyID, cfg.BackendS3SecretAccessKey
	}
	e, err := backend.NewS3Vectors(backend.S3VectorsConfig{
		Region: cmp.Or(cfg.VectorS3Region, cfg.BackendS3Region), Endpoint: cfg.VectorS3Endpoint,
		AccessKeyID: keyID, SecretAccessKey: secret, Now: now,
	})
	if err != nil {
		return fmt.Errorf("app: vectors: %w", err)
	}
	a.vectorEngine = e
	if !cfg.TenancyMultiTenant {
		a.vectorSharder = storage.FixedShard{Key: cfg.VectorS3Buckets[0]}
		return nil
	}
	shards := control.NewShards(a.controlPool)
	if err := shards.Seed(ctx, core.ShardVector, cfg.VectorS3Buckets); err != nil {
		return fmt.Errorf("app: %w", err)
	}
	a.vectorSharder = shards
	return nil
}

// jobTenants opens tenants for the workers.
type jobTenants struct{ r tenancy.Resolver }

func (j jobTenants) Open(ctx context.Context, id string) (core.Tenant, core.Store, error) {
	t, err := j.r.Tenant(ctx, id)
	if err != nil {
		return core.Tenant{}, nil, err
	}
	return t.Tenant, t.Service(), nil
}

// listTenants lists every tenant: the one tenant, or the registry's.
func (a *App) listTenants(ctx context.Context) ([]string, error) {
	if a.registry == nil {
		return []string{a.cfg.TenancyTenantID}, nil
	}
	var ids []string
	after := ""
	for {
		page, err := a.registry.ListTenants(ctx, after, 500)
		if err != nil {
			return nil, fmt.Errorf("list tenants: %w", err)
		}
		for _, t := range page {
			ids = append(ids, t.ID)
		}
		if len(page) < 500 {
			return ids, nil
		}
		after = page[len(page)-1].ID
	}
}

// Env returns the request environment of the HTTP surfaces.
func (a *App) Env() *api.Env { return a.env }

// Run runs the background work until ctx ends: the job workers, the
// outbox relay and, with a control database, its change listener, the
// pool sweeper and the migrations of the strategy. It stops the workers
// within the shutdown timeout.
func (a *App) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	if a.cache != nil {
		wg.Go(func() { a.cache.Listen(ctx, a.controlPool, time.Second, a.logger) })
		wg.Go(func() { a.pools.Run(ctx) })
		switch a.cfg.TenancyMigrations {
		case config.MigrateFullFleet:
			wg.Go(func() { a.migrateFleet(ctx) })
		case config.MigrateProgressive:
			wg.Go(func() { a.migrateProgressively(ctx) })
		}
	}
	wg.Go(func() { a.relay(ctx) })
	if !a.workers {
		<-ctx.Done()
		wg.Wait()
		return nil
	}
	if err := a.queue.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cfg.ServerShutdownTimeout)
	defer cancel()
	err := a.queue.Stop(stop)
	wg.Wait()
	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return err
}

// relay moves the outboxes of the single tenant, or of every tenant with
// an open pool, into River every second. A tenant whose pool is closed
// has no fresh writes; its leftover entries move when the pool reopens.
func (a *App) relay(ctx context.Context) {
	r := jobs.NewRelay(a.queue)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		if a.db != nil {
			a.drain(ctx, r, a.cfg.TenancyTenantID, a.db)
		} else {
			for _, id := range a.pools.Open() {
				tn, err := a.tenants.Tenant(ctx, id)
				if err != nil {
					continue
				}
				a.drain(ctx, r, id, tn.DB)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (a *App) drain(ctx context.Context, r *jobs.Relay, tenantID string, o jobs.Outbox) {
	if _, err := r.Drain(ctx, o); err != nil && ctx.Err() == nil {
		a.logger.ErrorContext(ctx, "relay outbox", "tenant", tenantID, "error", err)
	}
}

// FleetWorkers is how many tenant databases migrate at once.
const FleetWorkers = 4

func (a *App) migrateFleet(ctx context.Context) {
	failed, err := a.pools.MigrateAll(ctx, FleetWorkers)
	switch {
	case err != nil && ctx.Err() == nil:
		a.logger.ErrorContext(ctx, "migrate tenants", "error", err)
	case len(failed) > 0:
		a.logger.WarnContext(ctx, "tenant migrations failed", "tenants", failed)
	default:
		a.logger.InfoContext(ctx, "tenant migrations finished")
	}
}

func (a *App) migrateProgressively(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-a.outdated:
			if _, err := a.pools.Migrate(ctx, id); err != nil && ctx.Err() == nil {
				a.logger.ErrorContext(ctx, "migrate tenant", "tenant", id, "error", err)
			}
		}
	}
}

// Close releases the databases.
func (a *App) Close() {
	for i := len(a.closers) - 1; i >= 0; i-- {
		a.closers[i]()
	}
	a.closers = nil
}

// Healthz answers liveness probes.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"healthy":true}` + "\n"))
}

// MigrateAll migrates every tenant database of a multi-tenant server; New
// has already migrated the single tenant's and the control database. It
// fails when a tenant's migration failed.
func (a *App) MigrateAll(ctx context.Context) error {
	if a.pools == nil {
		return nil
	}
	failed, err := a.pools.MigrateAll(ctx, FleetWorkers)
	if err != nil {
		return fmt.Errorf("app: migrate tenants: %w", err)
	}
	if len(failed) > 0 {
		return fmt.Errorf("app: migrations failed for tenants %v", failed)
	}
	return nil
}

// serviceStorage returns the storage service of a tenant as the service
// role, for admin work.
func (a *App) serviceStorage(ctx context.Context, tenantID string) (*storage.Service, error) {
	t, err := a.tenants.Tenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	return storage.New(t.Service(), a.backend, t.Tenant, a.env.Storage, storage.WithClock(a.env.Now)), nil
}

// poolMigrator migrates tenant databases for the workers.
type poolMigrator struct{ p *control.Pools }

// Migrate migrates a tenant database; a deleted tenant needs none.
func (m poolMigrator) Migrate(ctx context.Context, tenantID string) error {
	_, err := m.p.Migrate(ctx, tenantID)
	if core.HasCode(err, core.CodeTenantNotFound) {
		return nil
	}
	return err
}

// maintenance returns the maintenance service of the admin port.
func (a *App) maintenance() *admin.Maintenance {
	m := &admin.Maintenance{
		Queue:     a.queue,
		Lifecycle: a.cfg.LifecycleEnabled,
		Tenant: func(ctx context.Context, id string) (core.Tenant, error) {
			t, err := a.tenants.Tenant(ctx, id)
			if err != nil {
				return core.Tenant{}, err
			}
			return t.Tenant, nil
		},
	}
	if a.pools != nil {
		m.Outdated = a.pools.Outdated
	}
	m.IcebergReclaim = a.icebergShards != nil
	return m
}
