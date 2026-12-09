package iceberg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/caredai/gstor/apps/server/internal/api"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/storage"
)

// MaxBodySize bounds a request body.
const MaxBodySize = 20 << 20

// Endpoints are the catalog endpoints GET /iceberg/v1/config advertises.
var Endpoints = []string{
	"GET /v1/{prefix}/namespaces",
	"POST /v1/{prefix}/namespaces",
	"GET /v1/{prefix}/namespaces/{namespace}",
	"HEAD /v1/{prefix}/namespaces/{namespace}",
	"DELETE /v1/{prefix}/namespaces/{namespace}",
	"GET /v1/{prefix}/namespaces/{namespace}/tables",
	"POST /v1/{prefix}/namespaces/{namespace}/tables",
	"GET /v1/{prefix}/namespaces/{namespace}/tables/{table}",
	"HEAD /v1/{prefix}/namespaces/{namespace}/tables/{table}",
	"POST /v1/{prefix}/namespaces/{namespace}/tables/{table}",
	"DELETE /v1/{prefix}/namespaces/{namespace}/tables/{table}",
}

// Config configures the handler.
type Config struct {
	// MultiTenant gates the API on each tenant's IcebergCatalog feature.
	MultiTenant bool
	// Catalog is the upstream REST catalog.
	Catalog core.IcebergCatalog
	// Sharder places tables on warehouses.
	Sharder core.Sharder
	// MaxCatalogs, MaxNamespaces and MaxTables are the quotas of a tenant
	// without its own.
	MaxCatalogs, MaxNamespaces, MaxTables int
	Logger                                *slog.Logger
}

// Handler serves /iceberg/.
type Handler struct {
	env *api.Env
	cfg Config
}

// New returns the handler.
func New(env *api.Env, cfg Config) *Handler {
	if cfg.Logger == nil {
		cfg.Logger = env.Logger
	}
	return &Handler{env: env, cfg: cfg}
}

// call is one request.
type call struct {
	w   http.ResponseWriter
	r   *http.Request
	svc *storage.Iceberg
}

type route func(c *call) error

// Register mounts the routes on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	routes := map[string]route{
		"POST /iceberg/bucket":                                              createBucket,
		"GET /iceberg/bucket":                                               listBuckets,
		"DELETE /iceberg/bucket/{name}":                                     deleteBucket,
		"GET /iceberg/v1/config":                                            getConfig,
		"POST /iceberg/v1/{prefix}/namespaces":                              createNamespace,
		"GET /iceberg/v1/{prefix}/namespaces":                               listNamespaces,
		"GET /iceberg/v1/{prefix}/namespaces/{namespace}":                   loadNamespace,
		"HEAD /iceberg/v1/{prefix}/namespaces/{namespace}":                  namespaceExists,
		"DELETE /iceberg/v1/{prefix}/namespaces/{namespace}":                dropNamespace,
		"POST /iceberg/v1/{prefix}/namespaces/{namespace}/tables":           createTable,
		"GET /iceberg/v1/{prefix}/namespaces/{namespace}/tables":            listTables,
		"GET /iceberg/v1/{prefix}/namespaces/{namespace}/tables/{table}":    loadTable,
		"HEAD /iceberg/v1/{prefix}/namespaces/{namespace}/tables/{table}":   tableExists,
		"POST /iceberg/v1/{prefix}/namespaces/{namespace}/tables/{table}":   updateTable,
		"DELETE /iceberg/v1/{prefix}/namespaces/{namespace}/tables/{table}": dropTable,
	}
	for pattern, fn := range routes {
		mux.Handle(pattern, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.serve(w, r, fn) }))
	}
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, fn route) {
	req := api.FromContext(r.Context())
	p, err := req.Principal()
	if err == nil && p.Role != core.RoleService {
		err = core.AccessDenied("Access denied: Invalid role")
	}
	if err != nil {
		h.writeError(w, r, err)
		return
	}
	if h.cfg.MultiTenant && !req.Tenant.Features.IcebergCatalog {
		h.env.WriteError(w, r, &core.Error{Code: core.CodeFeatureNotEnabled, Status: http.StatusForbidden, Message: "feature not enabled for this tenant"})
		return
	}
	t := req.Tenant
	c := &call{w: w, r: r, svc: storage.NewIceberg(storage.IcebergConfig{
		Tenant: t.ID, DB: t.DB, Catalog: h.cfg.Catalog, Sharder: h.cfg.Sharder,
		MaxCatalogs:   cmpOr(t.IcebergMaxCatalogs, h.cfg.MaxCatalogs),
		MaxNamespaces: cmpOr(t.IcebergMaxNamespaces, h.cfg.MaxNamespaces),
		MaxTables:     cmpOr(t.IcebergMaxTables, h.cfg.MaxTables),
		Logger:        h.cfg.Logger,
	})}
	if err := fn(c); err != nil {
		h.writeError(w, r, err)
	}
}

func cmpOr(tenant, server int) int {
	if tenant > 0 {
		return tenant
	}
	return server
}

// errorBody is the Iceberg REST error envelope.
type errorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// writeError writes err in the Iceberg envelope and logs server errors.
func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, err error) {
	ce := api.AsCoreError(err)
	if ce.Status >= 500 {
		id := ""
		if req := api.FromContext(r.Context()); req != nil {
			id = req.ID
		}
		h.env.Logger.ErrorContext(r.Context(), "request failed", "request_id", id, "method", r.Method, "path", r.URL.Path, "error", err)
	}
	var b errorBody
	b.Error.Message, b.Error.Type, b.Error.Code = ce.Message, string(ce.Code), ce.Status
	w.Header().Del("Content-Length")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(ce.Status)
		return
	}
	writeJSON(w, ce.Status, b)
}

// writeJSON writes v without HTML escaping; a json.RawMessage goes as is.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var b []byte
	if raw, ok := v.(json.RawMessage); ok {
		b = raw
	} else {
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		_ = e.Encode(v)
		b = bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func noContent(c *call) error {
	c.w.WriteHeader(http.StatusNoContent)
	return nil
}

// body reads the request body.
func (c *call) body() ([]byte, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, c.r.Body, MaxBodySize))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return nil, core.EntityTooLarge("request body", "the maximum allowed size")
		}
		return nil, fmt.Errorf("iceberg: read body: %w", err)
	}
	return b, nil
}

// decode decodes a JSON object body into v.
func (c *call) decode(v any) error {
	b, err := c.body()
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return core.InvalidRequest("body must be object")
	}
	if err := json.Unmarshal(b, v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return core.InvalidRequest(fmt.Sprintf("body/%s must be %s", strings.ReplaceAll(te.Field, ".", "/"), jsonType(te.Type.Kind().String())))
		}
		if errors.As(err, &te) {
			return core.InvalidRequest("body must be object")
		}
		return core.InvalidRequest("body " + err.Error())
	}
	return nil
}

func jsonType(kind string) string {
	switch kind {
	case "map", "struct":
		return "object"
	case "slice":
		return "array"
	case "bool":
		return "boolean"
	case "int", "int64":
		return "integer"
	}
	return kind
}

// intQuery parses an integer query parameter of at least min; absent is
// zero.
func (c *call) intQuery(name string, minimum int) (int, error) {
	s := c.r.URL.Query().Get(name)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, core.InvalidRequest(fmt.Sprintf("querystring/%s must be integer", name))
	}
	if n < minimum {
		return 0, core.InvalidRequest(fmt.Sprintf("querystring/%s must be >= %d", name, minimum))
	}
	return n, nil
}

// enumQuery checks a query parameter against its allowed values.
func (c *call) enumQuery(name string, allowed ...string) (string, error) {
	s := c.r.URL.Query().Get(name)
	if s == "" {
		return "", nil
	}
	for _, a := range allowed {
		if s == a {
			return s, nil
		}
	}
	return "", core.InvalidRequest(fmt.Sprintf("querystring/%s must be equal to one of the allowed values", name))
}

// isoTime formats t as JavaScript's toISOString does.
func isoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
