package vectors

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/sigv4"
	"github.com/caredai/gstor/libs/storage"
	"github.com/caredai/gstor/libs/store"
)

// MaxBodySize bounds a request body: PutVectors takes up to 500 vectors.
const MaxBodySize = 20 << 20

// Config configures the handler.
type Config struct {
	// MultiTenant gates the API on each tenant's VectorBuckets feature.
	MultiTenant bool
	// Engine keeps the vectors; nil keeps them in each tenant database
	// with pgvector.
	Engine core.VectorEngine
	// Sharder places indexes on the engine's buckets; ignored with
	// pgvector.
	Sharder core.Sharder
	// Region is the region S3 credentials sign for.
	Region string
	// EnforceRegion refuses signatures for another region.
	EnforceRegion bool
	// MaxBuckets and MaxIndexes are the quotas of a tenant without its own.
	MaxBuckets int
	MaxIndexes int
	Logger     *slog.Logger
}

// Handler serves /vector/.
type Handler struct {
	env *api.Env
	cfg Config

	mu       sync.Mutex
	migrated map[*pgxpool.Pool]bool
}

// New returns the handler.
func New(env *api.Env, cfg Config) *Handler {
	if cfg.Logger == nil {
		cfg.Logger = env.Logger
	}
	if cfg.Engine == nil {
		cfg.Sharder = storage.BucketShard{Prefix: storage.PGVectorShardPrefix}
	}
	return &Handler{env: env, cfg: cfg, migrated: map[*pgxpool.Pool]bool{}}
}

// Register mounts the operations on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.Handle("POST /vector/{operation}", h)
}

type operation func(c *call) (any, error)

var operations = map[string]operation{
	"CreateVectorBucket": createBucket,
	"GetVectorBucket":    getBucket,
	"ListVectorBuckets":  listBuckets,
	"DeleteVectorBucket": deleteBucket,
	"CreateIndex":        createIndex,
	"GetIndex":           getIndex,
	"ListIndexes":        listIndexes,
	"DeleteIndex":        deleteIndex,
	"PutVectors":         putVectors,
	"GetVectors":         getVectors,
	"ListVectors":        listVectors,
	"QueryVectors":       queryVectors,
	"DeleteVectors":      deleteVectors,
}

// call is one request.
type call struct {
	r    *http.Request
	req  *api.Request
	body []byte
	svc  *storage.Vectors
}

// decode decodes the body into v. Types are not coerced; strict refuses
// unknown fields.
func (c *call) decode(v any, strict bool) error {
	d := json.NewDecoder(bytes.NewReader(c.body))
	d.UseNumber()
	if strict {
		d.DisallowUnknownFields()
	}
	if err := d.Decode(v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return core.InvalidRequest(fmt.Sprintf("body/%s must be %s", te.Field, te.Type))
		}
		return core.InvalidRequest("body " + err.Error())
	}
	if d.More() {
		return core.InvalidRequest("body must be a single JSON object")
	}
	return nil
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	out, err := h.serve(r)
	if err != nil {
		h.env.WriteError(w, r, err)
		return
	}
	if out == nil {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(out); err != nil {
		h.env.WriteError(w, r, fmt.Errorf("vectors: encode response: %w", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b.Bytes())
}

func (h *Handler) serve(r *http.Request) (any, error) {
	req := api.FromContext(r.Context())
	if h.cfg.MultiTenant && !req.Tenant.Features.VectorBuckets {
		return nil, &core.Error{Code: core.CodeFeatureNotEnabled, Status: http.StatusForbidden, Message: "feature not enabled for this tenant"}
	}
	op, ok := operations[r.PathValue("operation")]
	if !ok {
		return nil, &core.Error{Code: core.CodeInvalidRequest, Status: http.StatusNotFound, Message: "Route POST:" + r.URL.Path + " not found"}
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, MaxBodySize))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, core.EntityTooLarge("request body", "the maximum allowed size")
		}
		return nil, fmt.Errorf("vectors: read body: %w", err)
	}
	p, err := h.authenticate(r, req, body)
	if err != nil {
		return nil, err
	}
	if p.Role != core.RoleService {
		return nil, core.AccessDenied("Access denied: Invalid role")
	}
	if err := h.migrate(r, req); err != nil {
		return nil, err
	}
	maxBuckets, maxIndexes := h.cfg.MaxBuckets, h.cfg.MaxIndexes
	if req.Tenant.VectorMaxBuckets > 0 {
		maxBuckets = req.Tenant.VectorMaxBuckets
	}
	if req.Tenant.VectorMaxIndexes > 0 {
		maxIndexes = req.Tenant.VectorMaxIndexes
	}
	c := &call{r: r, req: req, body: body, svc: storage.NewVectors(storage.VectorConfig{
		Tenant: req.Tenant.ID, DB: req.Tenant.DB, Engine: h.cfg.Engine, Sharder: h.cfg.Sharder,
		MaxBuckets: maxBuckets, MaxIndexes: maxIndexes, Logger: h.cfg.Logger,
	})}
	return op(c)
}

// migrate brings a tenant database to the pgvector schema once.
func (h *Handler) migrate(r *http.Request, req *api.Request) error {
	if h.cfg.Engine != nil {
		return nil
	}
	pool := req.Tenant.DB.Pool()
	h.mu.Lock()
	done := h.migrated[pool]
	h.mu.Unlock()
	if done {
		return nil
	}
	if err := store.MigrateVectors(r.Context(), pool); err != nil {
		return fmt.Errorf("vectors: migrate tenant %s: %w", req.Tenant.ID, err)
	}
	h.mu.Lock()
	h.migrated[pool] = true
	h.mu.Unlock()
	return nil
}

// authenticate resolves the caller by a bearer JWT or an S3 credential
// signature for the s3vectors service.
func (h *Handler) authenticate(r *http.Request, req *api.Request, body []byte) (core.Principal, error) {
	if _, ok := api.BearerToken(r.Header); ok {
		return req.Principal()
	}
	now := req.Now()
	q := r.URL.Query()
	var (
		sig *sigv4.Signature
		err error
	)
	switch {
	case sigv4.IsAuthorizationHeader(r.Header.Get("Authorization")):
		sig, err = sigv4.ParseAuthorization(r.Header, now)
	case sigv4.IsPresignedQuery(q):
		sig, err = sigv4.ParseQuery(q, now)
	default:
		return core.Principal{}, core.AccessDenied("Missing signature")
	}
	if se, ok := errors.AsType[*sigv4.Error](err); ok {
		return core.Principal{}, api.FromSigV4(se)
	}
	if err != nil {
		return core.Principal{}, err
	}
	tenant := req.Tenant
	var (
		secret    string
		principal func() (core.Principal, error)
	)
	if sig.SessionToken != "" {
		// A session: the access key and secret are the tenant ID, and the
		// token is a user JWT of the tenant.
		if sig.Scope.AccessKey != tenant.ID {
			return core.Principal{}, core.AccessDenied("Invalid Access Key")
		}
		secret = tenant.ID
		principal = func() (core.Principal, error) { return req.Authenticate(sig.SessionToken) }
	} else {
		cred, err := tenant.S3Credentials(r.Context(), sig.Scope.AccessKey)
		if err != nil {
			return core.Principal{}, err
		}
		secret = cred.SecretKey
		principal = func() (core.Principal, error) {
			raw, err := json.Marshal(cred.Claims)
			if err != nil {
				return core.Principal{}, fmt.Errorf("vectors: encode credential claims: %w", err)
			}
			p, err := core.PrincipalFromClaims(raw)
			if err == nil && p.Role == "" {
				p.Role = core.RoleService
			}
			return p, err
		}
	}
	sum := sha256.Sum256(body)
	v := sigv4.Verifier{
		AccessKey: sig.Scope.AccessKey, Secrets: []string{secret}, Region: h.cfg.Region, Service: "s3vectors",
		EnforceRegion: h.cfg.EnforceRegion,
	}
	if _, err := v.Verify(sig, sigv4.Request{
		Method: r.Method, Target: r.RequestURI, Query: q, Header: r.Header, Host: r.Host,
		PayloadHash: hex.EncodeToString(sum[:]),
	}, now); err != nil {
		if se, ok := errors.AsType[*sigv4.Error](err); ok {
			return core.Principal{}, api.FromSigV4(se)
		}
		return core.Principal{}, err
	}
	return principal()
}
