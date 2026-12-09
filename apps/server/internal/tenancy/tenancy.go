package tenancy

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store"
	"github.com/caredai/gstor/libs/store/control"
	"github.com/caredai/gstor/libs/token"
)

// Tenant is everything a request needs to know about its tenant.
type Tenant struct {
	core.Tenant
	// DB is the tenant database.
	DB *store.DB
	// Verifier verifies the JWTs of API callers.
	Verifier *token.Verifier
	// URLVerifier verifies signed URL tokens.
	URLVerifier *token.URLVerifier
	// SigningKey signs URLs.
	SigningKey token.SigningKey
	// ServiceKey is the service-role API key.
	ServiceKey string
}

// Service returns the tenant store scoped to the service role.
func (t *Tenant) Service() core.Store {
	return t.DB.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleService, Claims: json.RawMessage(`{"role":"service_role"}`)}})
}

// Resolver finds tenants.
type Resolver interface {
	// TenantID returns the tenant a request is for.
	TenantID(r *http.Request) (string, error)
	// Tenant returns a tenant; it fails with TenantNotFound.
	Tenant(ctx context.Context, id string) (*Tenant, error)
}

// Auth holds a tenant's secrets.
type Auth struct {
	JWTSecret          string
	JWTAlgorithm       string
	JWKS               []byte
	ServiceKey         string
	TenantBoundIssuers []string
	// SigningKeys verify signed URLs: the active key and the retired ones.
	SigningKeys []token.JWK
	// ActiveKey signs URLs; nil signs with the JWT secret.
	ActiveKey *token.JWK
}

// build assembles a tenant.
func build(t core.Tenant, db *store.DB, a Auth) (*Tenant, error) {
	alg := cmp.Or(a.JWTAlgorithm, "HS256")
	var jwks token.JWKS
	if len(a.JWKS) > 0 {
		if err := json.Unmarshal(a.JWKS, &jwks); err != nil {
			return nil, fmt.Errorf("tenancy: tenant %s: decode JWKS: %w", t.ID, err)
		}
	}
	out := &Tenant{
		Tenant: t,
		DB:     db,
		Verifier: &token.Verifier{
			Secret: []byte(a.JWTSecret), Algorithm: alg, JWKS: jwks.Keys,
			TenantBoundIssuers: a.TenantBoundIssuers, TenantID: t.ID,
		},
		URLVerifier: &token.URLVerifier{Secret: []byte(a.JWTSecret), Algorithm: alg, JWKS: a.SigningKeys},
		ServiceKey:  a.ServiceKey,
	}
	var err error
	if a.ActiveKey != nil {
		out.SigningKey, err = token.JWKSigningKey(*a.ActiveKey, "")
	} else if a.JWTSecret != "" {
		out.SigningKey, err = token.SecretSigningKey([]byte(a.JWTSecret), alg)
	}
	if err != nil {
		return nil, fmt.Errorf("tenancy: tenant %s: URL-signing key: %w", t.ID, err)
	}
	return out, nil
}

// Single is the resolver of a single-tenant deployment.
type Single struct{ t *Tenant }

// NewSingle returns the resolver of one tenant.
func NewSingle(t core.Tenant, db *store.DB, a Auth) (*Single, error) {
	tenant, err := build(t, db, a)
	if err != nil {
		return nil, err
	}
	return &Single{t: tenant}, nil
}

// TenantID returns the single tenant's ID.
func (s *Single) TenantID(*http.Request) (string, error) { return s.t.ID, nil }

// Tenant returns the single tenant.
func (s *Single) Tenant(_ context.Context, id string) (*Tenant, error) {
	if id != s.t.ID {
		return nil, core.TenantNotFound(fmt.Sprintf("tenant %s not found", id))
	}
	return s.t, nil
}

// MultiConfig holds the settings of a multi-tenant resolver.
type MultiConfig struct {
	// HostPattern extracts the tenant ID, its first group, from the
	// forwarded host.
	HostPattern        *regexp.Regexp
	Store              store.Config
	TenantBoundIssuers []string
}

// Multi resolves tenants from the control database.
type Multi struct {
	cache *control.Cache
	pools *control.Pools
	cfg   MultiConfig

	mu      sync.Mutex
	tenants map[string]*Tenant
}

// NewMulti returns the resolver of the tenants of cache, connecting
// through pools.
func NewMulti(cache *control.Cache, pools *control.Pools, cfg MultiConfig) *Multi {
	m := &Multi{cache: cache, pools: pools, cfg: cfg, tenants: map[string]*Tenant{}}
	cache.OnChange(m.forget)
	return m
}

func (m *Multi) forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == "" {
		clear(m.tenants)
		return
	}
	delete(m.tenants, id)
}

// TenantID extracts the tenant ID from X-Forwarded-Host.
func (m *Multi) TenantID(r *http.Request) (string, error) {
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		return "", core.InvalidRequest("X-Forwarded-Host header is missing")
	}
	match := m.cfg.HostPattern.FindStringSubmatch(strings.ToLower(host))
	if len(match) < 2 || match[1] == "" {
		return "", core.InvalidRequest("X-Forwarded-Host header does not match the tenant pattern")
	}
	return match[1], nil
}

// Tenant returns a tenant, building it from the control database on first
// use and after it changes.
func (m *Multi) Tenant(ctx context.Context, id string) (*Tenant, error) {
	m.mu.Lock()
	t, ok := m.tenants[id]
	m.mu.Unlock()
	pool, err := m.pools.Pool(ctx, id)
	if err != nil {
		return nil, err
	}
	if ok && t.DB.Pool() == pool {
		return t, nil
	}
	t, err = m.load(ctx, id, pool)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	m.tenants[id] = t
	m.mu.Unlock()
	return t, nil
}

func (m *Multi) load(ctx context.Context, id string, pool *pgxpool.Pool) (*Tenant, error) {
	rec, err := m.cache.Tenant(ctx, id)
	if err != nil {
		return nil, err
	}
	keys, err := m.cache.SigningKeys(ctx, id)
	if err != nil {
		return nil, err
	}
	a := Auth{
		JWTSecret: rec.JWTSecret, JWKS: rec.JWKS, ServiceKey: rec.ServiceKey,
		TenantBoundIssuers: m.cfg.TenantBoundIssuers,
	}
	for _, k := range keys {
		a.SigningKeys = append(a.SigningKeys, k.JWK)
		if k.Active {
			a.ActiveKey = &k.JWK
		}
	}
	return build(core.Tenant{ID: id, Features: rec.Features}, store.New(pool, id, m.cfg.Store), a)
}

// Pools returns the tenant pools.
func (m *Multi) Pools() *control.Pools { return m.pools }
