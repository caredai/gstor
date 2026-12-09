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
// Listen, invalidates them. Not-found answers are not cached.
type Cache struct {
	reg *Registry

	mu       sync.Mutex
	tenants  map[string]Tenant
	creds    map[[2]string]Credential
	keys     map[string][]SigningKey
	onChange []func(tenantID string)
}

// NewCache returns a cache over reg.
func NewCache(reg *Registry) *Cache {
	return &Cache{
		reg:     reg,
		tenants: map[string]Tenant{},
		creds:   map[[2]string]Credential{},
		keys:    map[string][]SigningKey{},
	}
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
	return cached(c, c.tenants, id, func() (Tenant, error) { return c.reg.Tenant(ctx, id) })
}

// Credential returns the S3 credential of an access key.
func (c *Cache) Credential(ctx context.Context, tenantID, accessKey string) (Credential, error) {
	return cached(c, c.creds, [2]string{tenantID, accessKey}, func() (Credential, error) {
		return c.reg.FindCredential(ctx, tenantID, accessKey)
	})
}

// SigningKeys returns a tenant's URL-signing keys.
func (c *Cache) SigningKeys(ctx context.Context, tenantID string) ([]SigningKey, error) {
	return cached(c, c.keys, tenantID, func() ([]SigningKey, error) { return c.reg.SigningKeys(ctx, tenantID) })
}

func cached[K comparable, V any](c *Cache, m map[K]V, k K, load func() (V, error)) (V, error) {
	c.mu.Lock()
	v, ok := m[k]
	c.mu.Unlock()
	if ok {
		return v, nil
	}
	v, err := load()
	if err != nil {
		return v, err
	}
	c.mu.Lock()
	m[k] = v
	c.mu.Unlock()
	return v, nil
}

// Invalidate drops a tenant's cached entries, or every entry when
// tenantID is "", and runs the OnChange functions.
func (c *Cache) Invalidate(tenantID string) {
	c.mu.Lock()
	if tenantID == "" {
		clear(c.tenants)
		clear(c.creds)
		clear(c.keys)
	} else {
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
