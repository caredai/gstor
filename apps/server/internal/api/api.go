package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/caredai/gstor/apps/server/internal/tenancy"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/token"
)

// Env holds the dependencies every request shares.
type Env struct {
	Tenants tenancy.Resolver
	Backend core.Backend
	Storage storage.Config
	// RequestIDHeader names a header whose value becomes the request ID;
	// empty generates IDs.
	RequestIDHeader string
	Logger          *slog.Logger
	// Now replaces time.Now.
	Now func() time.Time
}

// Clock returns the current time.
func (e *Env) Clock() time.Time { return e.now() }

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// Request is the per-request state.
type Request struct {
	env    *Env
	ID     string
	Tenant *tenancy.Tenant
	http   *http.Request

	once      sync.Once
	principal core.Principal
	authErr   error
}

type requestKey struct{}

// FromContext returns the request of ctx, set by Middleware.
func FromContext(ctx context.Context) *Request {
	r, _ := ctx.Value(requestKey{}).(*Request)
	return r
}

// Middleware resolves the tenant and attaches the request state. A request
// whose tenant cannot be resolved fails here.
func (e *Env) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := ""
		if e.RequestIDHeader != "" {
			id = r.Header.Get(e.RequestIDHeader)
		}
		if id == "" {
			id = newRequestID()
		}
		w.Header().Set("X-Request-Id", id)
		req := &Request{env: e, ID: id, http: r}
		ctx := context.WithValue(r.Context(), requestKey{}, req)
		span := trace.SpanFromContext(ctx)
		span.SetAttributes(attribute.String("gstor.request_id", id))
		tenantID, err := e.Tenants.TenantID(r)
		if err == nil {
			span.SetAttributes(attribute.String("gstor.tenant", tenantID))
		}
		if err == nil {
			req.Tenant, err = e.Tenants.Tenant(ctx, tenantID)
		}
		if err != nil {
			e.WriteError(w, r.WithContext(ctx), err)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func newRequestID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Now returns the current time.
func (r *Request) Now() time.Time { return r.env.now() }

// Env returns the shared dependencies.
func (r *Request) Env() *Env { return r.env }

// HTTP returns the HTTP request.
func (r *Request) HTTP() *http.Request { return r.http }

// BearerToken returns the token of the Authorization header.
func BearerToken(h http.Header) (string, bool) {
	v := h.Get("Authorization")
	scheme, tok, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || tok == "" {
		return "", false
	}
	return strings.TrimSpace(tok), true
}

// Principal authenticates the caller by the JWT of the Authorization
// header; it fails with InvalidJWT.
func (r *Request) Principal() (core.Principal, error) {
	r.once.Do(func() {
		tok, ok := BearerToken(r.http.Header)
		if !ok {
			r.authErr = core.InvalidJWT("headers must have required property 'authorization'")
			return
		}
		r.principal, r.authErr = r.Authenticate(tok)
	})
	return r.principal, r.authErr
}

// Authenticate verifies a user JWT of the tenant.
func (r *Request) Authenticate(tok string) (core.Principal, error) {
	t, err := r.Tenant.Verifier.Verify(tok, r.Now())
	if err != nil {
		return core.Principal{}, invalidJWT(err)
	}
	return core.PrincipalFromClaims(t.Payload)
}

func invalidJWT(err error) error {
	msg := err.Error()
	if errors.Is(err, token.ErrInvalidToken) {
		msg = strings.TrimPrefix(msg, token.ErrInvalidToken.Error()+": ")
	}
	return core.InvalidJWT(msg).Wrap(err)
}

// Scope returns the RLS scope of the request acting as p.
func (r *Request) Scope(p core.Principal, op core.Operation) core.Scope {
	headers := make(map[string]string, len(r.http.Header))
	for k, v := range r.http.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	return core.Scope{
		Principal: p,
		Operation: op,
		Request:   core.RequestInfo{Method: r.http.Method, Path: r.http.URL.Path, Headers: headers},
	}
}

// ServiceAs returns the storage services of the request acting as p.
func (r *Request) ServiceAs(p core.Principal, op core.Operation) *storage.Service {
	return storage.New(r.Tenant.DB.Scoped(r.Scope(p, op)), r.env.Backend, r.Tenant.Tenant, r.env.Storage,
		storage.WithRequestID(r.ID),
		storage.WithClock(r.env.now),
		storage.WithURLSigning(r.Tenant.SigningKey, r.Tenant.URLVerifier),
	)
}

// Service authenticates the caller and returns the storage services
// acting as them.
func (r *Request) Service(op core.Operation) (*storage.Service, error) {
	p, err := r.Principal()
	if err != nil {
		return nil, err
	}
	return r.ServiceAs(p, op), nil
}

// Super returns the storage services acting as the service role, for
// routes authorized by a signed URL.
func (r *Request) Super(op core.Operation) *storage.Service {
	return r.ServiceAs(core.Principal{Role: core.RoleService, Claims: []byte(`{"role":"service_role"}`)}, op)
}

// Anon returns the storage services of an anonymous caller, for public
// and signed routes, whose access the route checks itself.
func (r *Request) Anon(op core.Operation) *storage.Service {
	return r.ServiceAs(core.Principal{Role: core.RoleAnon, Claims: []byte(`{"role":"anon"}`)}, op)
}

// Data plane path prefixes.
const (
	// ObjectsPath serves authenticated uploads and downloads.
	ObjectsPath = "/v1/objects/"
	// PublicPath serves downloads from public buckets.
	PublicPath = "/v1/public/"
	// SignedPath serves downloads authorized by a signed URL token.
	SignedPath = "/v1/signed/"
	// SignedUploadPath serves uploads authorized by a signed upload token.
	SignedUploadPath = "/v1/upload/signed/"
	// RenderPath serves image renders: authenticated/, public/ and signed/.
	RenderPath = "/v1/render/"
	// RenderSignedPath serves image renders authorized by a signed URL
	// token, whose transformations it applies.
	RenderSignedPath = RenderPath + "signed/"
)

// ObjectPath returns prefix followed by the escaped bucket and key.
func ObjectPath(prefix, bucket, key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return prefix + url.PathEscape(bucket) + "/" + strings.Join(segs, "/")
}

// SignedURL returns the path of a signed URL with its token.
func SignedURL(prefix, bucket, key, tok string) string {
	return ObjectPath(prefix, bucket, key) + "?token=" + url.QueryEscape(tok)
}
