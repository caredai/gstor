package control

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Channel is the notification channel of tenant changes; the payload is
// the tenant ID.
const Channel = "gstor_tenant_changes"

// Cache caches registry entries until a change notification, received by
// Listen, invalidates them. Not-found answers are not cached. Concurrent
// lookups of one entry share a load, and a load that an invalidation
// overtook is neither cached nor returned: the lookup loads again.
type Cache struct {
	reg *Registry

	mu       sync.Mutex
	gen      uint64 // counts invalidations
	tenants  map[string]Tenant
	creds    map[[2]string]Credential
	keys     map[string][]SigningKey
	loads    map[any]*load
	onChange []func(tenantID string)
	stats    CacheStats
}

// CacheStats counts a cache's work since it was made.
type CacheStats struct {
	Tenants     EntryStats
	Credentials EntryStats
	SigningKeys EntryStats
	// Invalidations counts the invalidations of one tenant, Clears those of
	// every tenant, as when the notification connection breaks.
	Invalidations, Clears uint64
}

// EntryStats counts the lookups of one kind of entry.
type EntryStats struct {
	// Hits were answered from the cache, Misses started a registry load
	// and Shared waited for another lookup's load.
	Hits, Misses, Shared uint64
	// Errors counts the loads that failed.
	Errors uint64
	// Entries is the number of entries cached now.
	Entries int
}

// load is a registry read in flight, shared by the lookups that wait for it.
type load struct {
	done chan struct{}
	gen  uint64
	v    any
	err  error
}

// maxReloads bounds how often a lookup loads again because invalidations
// keep overtaking its loads; the last load is then returned uncached.
const maxReloads = 3

// NewCache returns a cache over reg.
func NewCache(reg *Registry) *Cache {
	return &Cache{
		reg:     reg,
		tenants: map[string]Tenant{},
		creds:   map[[2]string]Credential{},
		keys:    map[string][]SigningKey{},
		loads:   map[any]*load{},
	}
}

// Stats returns the cache's counters.
func (c *Cache) Stats() CacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Tenants.Entries, s.Credentials.Entries, s.SigningKeys.Entries = len(c.tenants), len(c.creds), len(c.keys)
	return s
}

// Registry returns the registry the cache reads.
func (c *Cache) Registry() *Registry { return c.reg }

// OnChange registers fn to run, after the cache dropped its copies, for
// every tenant that changed; "" means every tenant.
func (c *Cache) OnChange(fn func(tenantID string)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onChange = append(c.onChange, fn)
}

// Tenant returns a tenant's entry.
func (c *Cache) Tenant(ctx context.Context, id string) (Tenant, error) {
	return cached(ctx, c, c.tenants, &c.stats.Tenants, id, func(ctx context.Context) (Tenant, error) { return c.reg.Tenant(ctx, id) })
}

// Credential returns the S3 credential of an access key.
func (c *Cache) Credential(ctx context.Context, tenantID, accessKey string) (Credential, error) {
	return cached(ctx, c, c.creds, &c.stats.Credentials, [2]string{tenantID, accessKey}, func(ctx context.Context) (Credential, error) {
		return c.reg.FindCredential(ctx, tenantID, accessKey)
	})
}

// SigningKeys returns a tenant's URL-signing keys.
func (c *Cache) SigningKeys(ctx context.Context, tenantID string) ([]SigningKey, error) {
	return cached(ctx, c, c.keys, &c.stats.SigningKeys, tenantID, func(ctx context.Context) ([]SigningKey, error) {
		return c.reg.SigningKeys(ctx, tenantID)
	})
}

// loadKey names an entry of one of the cache's maps.
type loadKey[K comparable] struct{ k K }

// cached returns the entry k of m, loading it with fetch on a miss. st
// counts the lookups; it is guarded by c.mu.
func cached[K comparable, V any](ctx context.Context, c *Cache, m map[K]V, st *EntryStats, k K, fetch func(context.Context) (V, error)) (V, error) {
	key := loadKey[K]{k}
	for attempt := 0; ; attempt++ {
		c.mu.Lock()
		if v, ok := m[k]; ok {
			st.Hits++
			c.mu.Unlock()
			return v, nil
		}
		l, shared := c.loads[key]
		if !shared || l.gen != c.gen {
			l = &load{done: make(chan struct{}), gen: c.gen}
			c.loads[key] = l
			shared = false
			st.Misses++
		} else {
			st.Shared++
		}
		c.mu.Unlock()
		if !shared {
			// The load outlives a caller that gives up: others may share it.
			v, err := fetch(context.WithoutCancel(ctx))
			l.v, l.err = v, err
			c.mu.Lock()
			if c.loads[key] == l {
				delete(c.loads, key)
			}
			if err == nil && l.gen == c.gen {
				m[k] = v
			}
			if err != nil {
				st.Errors++
			}
			c.mu.Unlock()
			close(l.done)
		}
		select {
		case <-l.done:
		case <-ctx.Done():
			var zero V
			return zero, fmt.Errorf("tenant cache: %w", ctx.Err())
		}
		c.mu.Lock()
		stale := l.gen != c.gen
		c.mu.Unlock()
		if !stale || attempt == maxReloads {
			v, _ := l.v.(V)
			return v, l.err
		}
	}
}

// Invalidate drops a tenant's cached entries, or every entry when
// tenantID is "", and runs the OnChange functions.
func (c *Cache) Invalidate(tenantID string) {
	c.mu.Lock()
	c.gen++
	if tenantID == "" {
		c.stats.Clears++
		clear(c.tenants)
		clear(c.creds)
		clear(c.keys)
	} else {
		c.stats.Invalidations++
		delete(c.tenants, tenantID)
		delete(c.keys, tenantID)
		for k := range c.creds {
			if k[0] == tenantID {
				delete(c.creds, k)
			}
		}
	}
	fns := c.onChange
	c.mu.Unlock()
	for _, fn := range fns {
		fn(tenantID)
	}
}

// Listen invalidates the cache on change notifications until ctx ends. It
// holds one connection of pool. When the connection breaks it drops the
// whole cache, since notifications sent meanwhile are lost, and connects
// again after retry.
func (c *Cache) Listen(ctx context.Context, pool *pgxpool.Pool, retry time.Duration, logger *slog.Logger) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	for ctx.Err() == nil {
		err := c.listen(ctx, pool)
		c.Invalidate("")
		if ctx.Err() != nil {
			return
		}
		logger.WarnContext(ctx, "tenant change notifications interrupted", "error", err)
		select {
		case <-ctx.Done():
		case <-time.After(retry):
		}
	}
}

func (c *Cache) listen(ctx context.Context, pool *pgxpool.Pool) error {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	// The connection carries a LISTEN; it must not go back to the pool.
	defer func() { _ = conn.Hijack().Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, `LISTEN `+Channel); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	// Entries cached before the LISTEN took effect may be stale.
	c.Invalidate("")
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		c.Invalidate(n.Payload)
	}
}
