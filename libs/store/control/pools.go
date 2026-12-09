package control

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store"
)

// PoolsConfig holds the settings of the tenant pools.
type PoolsConfig struct {
	// MaxConnections bounds a tenant's pool when the tenant sets no limit;
	// zero means 10.
	MaxConnections int
	// IdleTimeout closes a pool unused for that long; zero means 5 minutes.
	IdleTimeout time.Duration
	// Migrate migrates a tenant database when its pool opens, unless the
	// registry records it at store.SchemaVersion: the on_request strategy.
	Migrate bool
	Logger  *slog.Logger
}

// Pools opens and caches the connection pools of tenant databases. A pool
// closes when its tenant's connection settings change, when the tenant is
// deleted, or when it has been idle too long.
type Pools struct {
	cache *Cache
	cfg   PoolsConfig

	mu    sync.Mutex
	pools map[string]*poolEntry
}

type poolEntry struct {
	ready chan struct{}
	pool  *pgxpool.Pool
	err   error
	// conn identifies the connection settings the pool was opened with.
	conn string
	used time.Time
	// stale marks a pool whose tenant changed: its settings are checked
	// again at the next use.
	stale bool
}

// connIdentity identifies the settings a tenant's pool depends on.
func (p *Pools) connIdentity(t Tenant) string {
	return fmt.Sprintf("%s\x00%s\x00%d", t.DatabaseURL, t.DatabasePoolURL, cmp.Or(t.MaxConnections, p.cfg.MaxConnections))
}

// NewPools returns the pools of the tenants of cache.
func NewPools(cache *Cache, cfg PoolsConfig) *Pools {
	cfg.MaxConnections = cmp.Or(cfg.MaxConnections, 10)
	cfg.IdleTimeout = cmp.Or(cfg.IdleTimeout, 5*time.Minute)
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	p := &Pools{cache: cache, cfg: cfg, pools: map[string]*poolEntry{}}
	cache.OnChange(p.changed)
	return p
}

// Pool returns the pool of a tenant database, opening and, if configured,
// migrating it on first use.
func (p *Pools) Pool(ctx context.Context, tenantID string) (*pgxpool.Pool, error) {
	for {
		pool, retry, err := p.pool(ctx, tenantID)
		if !retry {
			return pool, err
		}
	}
}

// pool returns the pool of a tenant, or asks for a retry after closing a
// stale one.
func (p *Pools) pool(ctx context.Context, tenantID string) (*pgxpool.Pool, bool, error) {
	p.mu.Lock()
	e, ok := p.pools[tenantID]
	if !ok {
		e = &poolEntry{ready: make(chan struct{})}
		p.pools[tenantID] = e
		go p.open(context.WithoutCancel(ctx), tenantID, e)
	}
	e.used = time.Now()
	p.mu.Unlock()
	select {
	case <-e.ready:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	if e.err != nil {
		p.drop(tenantID, e)
		return nil, false, e.err
	}
	p.mu.Lock()
	stale := e.stale
	p.mu.Unlock()
	if !stale {
		return e.pool, false, nil
	}
	t, err := p.cache.Tenant(ctx, tenantID)
	if err != nil {
		if core.CodeOf(err) == core.CodeTenantNotFound {
			p.drop(tenantID, e)
		}
		return nil, false, err
	}
	if p.connIdentity(t) == e.conn {
		p.mu.Lock()
		e.stale = false
		p.mu.Unlock()
		return e.pool, false, nil
	}
	p.drop(tenantID, e)
	return nil, true, nil
}

// drop removes a tenant's entry, if it is still e, and closes its pool.
func (p *Pools) drop(tenantID string, e *poolEntry) {
	p.mu.Lock()
	if p.pools[tenantID] == e {
		delete(p.pools, tenantID)
	}
	p.mu.Unlock()
	closeEntries([]*poolEntry{e})
}

func (p *Pools) open(ctx context.Context, tenantID string, e *poolEntry) {
	defer close(e.ready)
	t, err := p.cache.Tenant(ctx, tenantID)
	if err != nil {
		e.err = err
		return
	}
	if p.cfg.Migrate && (t.MigrationsVersion != store.SchemaVersion || t.MigrationsStatus != MigrationsCompleted) {
		if e.err = p.migrate(ctx, t); e.err != nil {
			return
		}
	}
	e.conn = p.connIdentity(t)
	cfg, err := pgxpool.ParseConfig(cmp.Or(t.DatabasePoolURL, t.DatabaseURL))
	if err != nil {
		e.err = core.TenantNotFound(fmt.Sprintf("tenant %s has an invalid database URL", tenantID))
		return
	}
	cfg.MaxConns = int32(min(cmp.Or(t.MaxConnections, p.cfg.MaxConnections), 1<<16)) //nolint:gosec // bounded above
	e.pool, e.err = pgxpool.NewWithConfig(ctx, cfg)
	if e.err != nil {
		e.err = fmt.Errorf("control: open pool of tenant %s: %w", tenantID, e.err)
	}
}

// migrate migrates a tenant database over its direct URL, since a pooler
// may not keep the session advisory lock, and records the outcome.
func (p *Pools) migrate(ctx context.Context, t Tenant) error {
	cfg, err := pgxpool.ParseConfig(t.DatabaseURL)
	if err != nil {
		return core.TenantNotFound(fmt.Sprintf("tenant %s has an invalid database URL", t.ID))
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return fmt.Errorf("control: connect to tenant %s: %w", t.ID, err)
	}
	defer pool.Close()
	merr := store.Migrate(ctx, pool)
	status := MigrationsCompleted
	if merr != nil {
		status = MigrationsFailed
		p.cfg.Logger.ErrorContext(ctx, "migrate tenant database", "tenant", t.ID, "error", merr)
	}
	if err := p.cache.Registry().SetMigrations(ctx, t.ID, store.SchemaVersion, status); err != nil {
		return errors.Join(merr, err)
	}
	return merr
}

// changed marks the pool of a changed tenant, or every pool for "", to be
// checked at its next use.
func (p *Pools) changed(tenantID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, e := range p.pools {
		if tenantID == "" || id == tenantID {
			e.stale = true
		}
	}
}

// closeAll closes every pool.
func (p *Pools) closeAll() {
	p.mu.Lock()
	closing := make([]*poolEntry, 0, len(p.pools))
	for id, e := range p.pools {
		closing = append(closing, e)
		delete(p.pools, id)
	}
	p.mu.Unlock()
	closeEntries(closing)
}

// Sweep closes the pools idle for longer than the idle timeout.
func (p *Pools) Sweep(now time.Time) {
	p.mu.Lock()
	var closing []*poolEntry
	for id, e := range p.pools {
		if now.Sub(e.used) > p.cfg.IdleTimeout {
			closing = append(closing, e)
			delete(p.pools, id)
		}
	}
	p.mu.Unlock()
	closeEntries(closing)
}

// Run sweeps idle pools every minute until ctx ends, then closes every
// pool.
func (p *Pools) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			p.closeAll()
			return
		case now := <-t.C:
			p.Sweep(now)
		}
	}
}

// closeEntries closes pools in the background: Close waits for the
// connections in use to come back.
func closeEntries(entries []*poolEntry) {
	for _, e := range entries {
		go func() {
			<-e.ready
			if e.pool != nil {
				e.pool.Close()
			}
		}()
	}
}
