package jobs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/caredai/gstor/libs/core"
)

// Queue names.
const (
	QueueWebhooks     = "webhooks"
	QueueObjectDelete = "object-delete"
	QueueCDNPurge     = "cdn-purge"
	QueueLifecycle    = "lifecycle"
	// QueueIceberg deletes Iceberg catalogs and reclaims their shard
	// slots.
	QueueIceberg = "iceberg"
	// QueueTenantMigrations migrates tenant databases.
	QueueTenantMigrations = "tenant-migrations"
)

// Queues lists every queue, in name order.
var Queues = []string{QueueCDNPurge, QueueIceberg, QueueLifecycle, QueueObjectDelete, QueueTenantMigrations, QueueWebhooks}

// Migrator migrates tenant databases.
type Migrator interface {
	// Migrate migrates a tenant database and records the outcome.
	Migrate(ctx context.Context, tenantID string) error
}

// Tenants opens tenants for the workers.
type Tenants interface {
	// Open returns the tenant and its store. The workers use only the
	// store's service transactions.
	Open(ctx context.Context, tenantID string) (core.Tenant, core.Store, error)
}

// Sender delivers a webhook event.
type Sender interface {
	Send(ctx context.Context, job core.WebhookJob) error
}

// Purger purges a CDN cache.
type Purger interface {
	// Purge purges an object, a bucket when name is empty, or the tenant
	// when bucketID is empty too.
	Purge(ctx context.Context, tenantID, bucketID, name string) error
}

// Lifecycle runs bucket lifecycles.
type Lifecycle interface {
	// Tenants lists the tenants whose buckets may have lifecycle rules.
	Tenants(ctx context.Context) ([]string, error)
	// DueBuckets returns up to limit of the tenant's buckets whose run is
	// due, and when its next later run falls due: zero when none is
	// scheduled.
	DueBuckets(ctx context.Context, tenantID string, limit int) (due []string, next time.Time, err error)
	// RunBucket runs a bucket's lifecycle for a while. It reports again
	// when the run yielded with work left, and when the bucket is due
	// next: zero when it has no schedule.
	RunBucket(ctx context.Context, tenantID, bucketID string) (again bool, next time.Time, err error)
}

// Iceberg deletes Iceberg catalogs and reclaims their shard slots.
type Iceberg interface {
	// DeleteCatalog drops a deleted analytics bucket's tables and removes
	// it.
	DeleteCatalog(ctx context.Context, tenantID, catalogID string) error
	// Reclaim works one batch of a reclaim run and returns where the next
	// starts: empty after the last.
	Reclaim(ctx context.Context, job core.IcebergReclaimJob) (next string, err error)
}

// Deps are what the workers act on. Sender, Purger and Lifecycle may be
// nil, and so may Iceberg: their jobs are then dropped, as when no
// webhook URL is configured.
// Without a Migrator, as on a single-tenant server, the tenant-migrations
// queue is not worked.
type Deps struct {
	Tenants   Tenants
	Backend   core.Backend
	Sender    Sender
	Purger    Purger
	Lifecycle Lifecycle
	Migrator  Migrator
	Iceberg   Iceberg
}

// Config holds the queue settings.
type Config struct {
	// Workers is how many jobs of each queue run at once in this process;
	// zero means 10.
	Workers int
	// PollInterval is how often idle queues look for jobs; zero means
	// River's default.
	PollInterval time.Duration
	// DeleteAllBeforeBatch is how many rows one batch of
	// object_delete_all_before deletes; zero means 1000.
	DeleteAllBeforeBatch int
	// DeleteAllBeforeBudget bounds one run of object_delete_all_before;
	// zero means 10s.
	DeleteAllBeforeBudget time.Duration
	// LifecycleScanInterval is how often every tenant's lifecycle
	// schedule is looked at, on top of the wakes that follow changes and
	// runs; zero means an hour. It applies when Deps.Lifecycle is set.
	LifecycleScanInterval time.Duration
	// Middleware wraps job insertion and work, for telemetry.
	Middleware []rivertype.Middleware
	// Insert, when true, makes a client that only inserts jobs and runs
	// none, for processes that relay outboxes without working.
	Insert bool
	Logger *slog.Logger
}

// Queue is the River client of the control database.
type Queue struct {
	client *river.Client[pgx.Tx]
	pool   *pgxpool.Pool
	logger *slog.Logger
}

// Migrate creates or upgrades River's tables in the control database.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	m, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		return fmt.Errorf("jobs: migrate: %w", err)
	}
	if _, err := m.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("jobs: migrate: %w", err)
	}
	return nil
}

// New returns the queue on pool, a control database migrated with Migrate.
func New(pool *pgxpool.Pool, deps Deps, cfg Config) (*Queue, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	workers := cmp.Or(cfg.Workers, 10)
	rc := &river.Config{
		Logger:            cfg.Logger,
		FetchPollInterval: cfg.PollInterval,
		Workers:           river.NewWorkers(),
		Middleware:        cfg.Middleware,
	}
	if cfg.PollInterval > 0 {
		// River refuses a cooldown longer than the poll interval.
		rc.FetchCooldown = min(cfg.PollInterval, river.FetchCooldownDefault)
	}
	if deps.Tenants == nil || deps.Backend == nil {
		return nil, errors.New("jobs: Deps.Tenants and Deps.Backend are required")
	}
	river.AddWorker(rc.Workers, &webhookWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &objectDeleteWorker{deps: deps})
	river.AddWorker(rc.Workers, &objectBackupWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &deleteAllBeforeWorker{
		deps:   deps,
		batch:  cmp.Or(cfg.DeleteAllBeforeBatch, 1000),
		budget: cmp.Or(cfg.DeleteAllBeforeBudget, 10*time.Second),
	})
	river.AddWorker(rc.Workers, &purgeWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &wakeWorker{deps: deps})
	river.AddWorker(rc.Workers, &bucketRunWorker{deps: deps, logger: cfg.Logger})
	river.AddWorker(rc.Workers, &scanWorker{deps: deps})
	river.AddWorker(rc.Workers, &migrateWorker{deps: deps})
	river.AddWorker(rc.Workers, &catalogDeleteWorker{deps: deps})
	river.AddWorker(rc.Workers, &reclaimWorker{deps: deps})
	if deps.Lifecycle != nil && !cfg.Insert {
		rc.PeriodicJobs = []*river.PeriodicJob{river.NewPeriodicJob(
			river.PeriodicInterval(cmp.Or(cfg.LifecycleScanInterval, time.Hour)),
			func() (river.JobArgs, *river.InsertOpts) { return lifecycleScan{}, nil },
			&river.PeriodicJobOpts{RunOnStart: true},
		)}
	}
	if !cfg.Insert {
		rc.Queues = map[string]river.QueueConfig{
			QueueWebhooks:     {MaxWorkers: workers},
			QueueObjectDelete: {MaxWorkers: workers},
			QueueCDNPurge:     {MaxWorkers: workers},
			QueueLifecycle:    {MaxWorkers: workers},
			QueueIceberg:      {MaxWorkers: workers},
		}
		if deps.Migrator != nil {
			rc.Queues[QueueTenantMigrations] = river.QueueConfig{MaxWorkers: workers}
		}
	}
	client, err := river.NewClient(riverpgxv5.New(pool), rc)
	if err != nil {
		return nil, fmt.Errorf("jobs: %w", err)
	}
	return &Queue{client: client, pool: pool, logger: cfg.Logger}, nil
}

// Start starts working the queues. A queue made with Config.Insert does
// not start.
func (q *Queue) Start(ctx context.Context) error {
	if err := q.client.Start(ctx); err != nil {
		return fmt.Errorf("jobs: start: %w", err)
	}
	return nil
}

// Stop stops fetching jobs and waits for running ones to finish, or for
// ctx to end.
func (q *Queue) Stop(ctx context.Context) error {
	if err := q.client.Stop(ctx); err != nil {
		return fmt.Errorf("jobs: stop: %w", err)
	}
	return nil
}

// Client returns the River client, for inspecting and retrying jobs.
func (q *Queue) Client() *river.Client[pgx.Tx] { return q.client }

// Insert inserts jobs directly, for work that does not follow a tenant
// metadata change.
func (q *Queue) Insert(ctx context.Context, jobs ...core.Job) error {
	params := make([]river.InsertManyParams, len(jobs))
	for i, j := range jobs {
		a, err := argsOf(j)
		if err != nil {
			return err
		}
		params[i] = river.InsertManyParams{Args: a}
	}
	if _, err := q.client.InsertMany(ctx, params); err != nil {
		return fmt.Errorf("jobs: insert: %w", err)
	}
	return nil
}
