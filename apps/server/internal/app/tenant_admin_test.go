package app_test

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// newAdmin starts a multi-tenant app and returns a client of its admin
// API, the URL of a tenant database and the control database.
func newAdmin(t *testing.T) (*client, string, *pgxpool.Pool) {
	t.Helper()
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	cfg := config.Defaults()
	cfg.TenancyMultiTenant = true
	cfg.TenancyEncryptionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	ctl := srv.Database(t)
	cfg.ControlDatabaseURL = ctl.Config().ConnString()
	cfg.AuthAdminAPIKeys = []string{"admin-key"}
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(t.Context(), cfg, nil, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	ah, err := a.AdminHandler()
	if err != nil {
		t.Fatal(err)
	}
	as := httptest.NewServer(ah)
	t.Cleanup(as.Close)
	return &client{t: t, base: as.URL, token: "admin-key"}, srv.Database(t).Config().ConnString(), ctl
}

type tenantJSON struct {
	ID              string         `json:"id"`
	DatabaseURL     string         `json:"database_url"`
	DatabasePoolURL string         `json:"database_pool_url"`
	JWTSecret       string         `json:"jwt_secret"`
	JWKS            map[string]any `json:"jwks"`
	AnonKey         string         `json:"anon_key"`
	ServiceKey      string         `json:"service_key"`
	MaxConnections  int            `json:"max_connections"`
	Features        struct {
		FileSizeLimit       string   `json:"file_size_limit"` // int64 is a JSON string
		ImageTransformation bool     `json:"image_transformation"`
		MaxResolution       float64  `json:"max_resolution"`
		IcebergCatalog      bool     `json:"iceberg_catalog"`
		VectorBuckets       bool     `json:"vector_buckets"`
		DisabledEvents      []string `json:"disabled_events"`
	} `json:"features"`
	Limits struct {
		IcebergMaxTables int `json:"iceberg_max_tables"`
		VectorMaxBuckets int `json:"vector_max_buckets"`
	} `json:"limits"`
}

// source: src/test/tenant.test.ts:279, :290, :345, :410, :444, :698, :749, :863, :894, :955, :1060, :1087
func TestTenantAdmin(t *testing.T) {
	adm, dbURL, ctl := newAdmin(t)
	full := map[string]any{
		"database_url": dbURL, "database_pool_url": dbURL, "jwt_secret": "s3cret", "anon_key": "anon", "service_key": "service",
		"jwks":            map[string]any{"keys": []any{}},
		"max_connections": 7,
		"features": map[string]any{
			"file_size_limit": 1024, "image_transformation": true, "max_resolution": 1024,
			"iceberg_catalog": true, "vector_buckets": true,
			"disabled_events": []string{"ObjectCreated:*", "ObjectRemoved:*"},
		},
		"limits": map[string]any{"iceberg_max_tables": 5, "vector_max_buckets": 3},
	}
	get := func(id string) (int, tenantJSON) {
		t.Helper()
		var out struct {
			Tenant tenantJSON `json:"tenant"`
		}
		code := adm.json(http.MethodGet, "/v1/tenants/"+id, nil, &out)
		return code, out.Tenant
	}

	if code, _ := get("abc"); code != http.StatusNotFound {
		t.Errorf("get unknown = %d, want = 404", code)
	}
	// No tenant has an ID PutTenant refuses, so a lookup of one is unknown.
	if code, _ := get("Not_Valid"); code != http.StatusNotFound {
		t.Errorf("get invalid ID = %d, want = 404", code)
	}
	for name, body := range map[string]map[string]any{
		"no database URL": {"jwt_secret": "s", "anon_key": "a", "service_key": "s"},
		"no JWT secret":   {"database_url": dbURL, "anon_key": "a", "service_key": "s"},
		"unknown field":   {"database_url": dbURL, "jwt_secret": "s", "anon_key": "a", "service_key": "s", "nope": 1},
	} {
		if code := adm.json(http.MethodPut, "/v1/tenants/abc", body, nil); code != http.StatusBadRequest {
			t.Errorf("put with %s = %d, want = 400", name, code)
		}
	}
	if code := adm.json(http.MethodPut, "/v1/tenants/Not_Valid", full, nil); code != http.StatusBadRequest {
		t.Errorf("put invalid ID = %d, want = 400", code)
	}

	// The configuration round-trips, without its secrets.
	if code := adm.json(http.MethodPut, "/v1/tenants/abc", full, nil); code != http.StatusOK {
		t.Fatalf("put = %d", code)
	}
	code, got := get("abc")
	if code != http.StatusOK || got.ID != "abc" || got.MaxConnections != 7 || got.Features.FileSizeLimit != "1024" ||
		!got.Features.ImageTransformation || got.Features.MaxResolution != 1024 || !got.Features.IcebergCatalog || !got.Features.VectorBuckets ||
		!slices.Equal(got.Features.DisabledEvents, []string{"ObjectCreated:*", "ObjectRemoved:*"}) ||
		got.Limits.IcebergMaxTables != 5 || got.Limits.VectorMaxBuckets != 3 {
		t.Errorf("get = %d %+v", code, got)
	}
	if got.DatabaseURL != "" || got.DatabasePoolURL != "" || got.JWTSecret != "" || got.JWKS != nil || got.AnonKey != "" || got.ServiceKey != "" {
		t.Errorf("get returned secrets: %+v", got)
	}
	var list struct {
		Tenants []tenantJSON `json:"tenants"`
	}
	if code := adm.json(http.MethodGet, "/v1/tenants", nil, &list); code != http.StatusOK || len(list.Tenants) != 1 ||
		list.Tenants[0].ID != "abc" || list.Tenants[0].JWTSecret != "" || list.Tenants[0].DatabaseURL != "" {
		t.Errorf("list = %d %+v", code, list)
	}

	// A put replaces the configuration: what it omits is cleared or off.
	if code := adm.json(http.MethodPut, "/v1/tenants/abc", map[string]any{
		"database_url": dbURL, "jwt_secret": "s3cret", "anon_key": "anon", "service_key": "service",
		"features": map[string]any{"image_transformation": true, "max_resolution": 2048},
		"limits":   map[string]any{"iceberg_max_tables": 9},
	}, nil); code != http.StatusOK {
		t.Fatalf("replace = %d", code)
	}
	code, got = get("abc")
	if code != http.StatusOK || got.Features.IcebergCatalog || got.Features.VectorBuckets || got.Features.MaxResolution != 2048 ||
		len(got.Features.DisabledEvents) != 0 || got.Limits.IcebergMaxTables != 9 || got.Limits.VectorMaxBuckets != 0 {
		t.Errorf("get after replace = %d %+v", code, got)
	}
	var pooled bool
	if err := ctl.QueryRow(t.Context(), `SELECT database_pool_url IS NOT NULL FROM control.tenants WHERE id = 'abc'`).Scan(&pooled); err != nil || pooled {
		t.Errorf("database_pool_url kept = %v, %v", pooled, err)
	}

	if code := adm.json(http.MethodDelete, "/v1/tenants/abc", nil, nil); code != http.StatusOK {
		t.Errorf("delete = %d", code)
	}
	if code, _ := get("abc"); code != http.StatusNotFound {
		t.Errorf("get after delete = %d, want = 404", code)
	}
	if code := adm.json(http.MethodDelete, "/v1/tenants/abc", nil, nil); code != http.StatusNotFound {
		t.Errorf("second delete = %d, want = 404", code)
	}
}

// source: src/test/tenant-s3-credentials.test.ts:83, :95, :132, :155, :215, :226, :238, :250
func TestTenantS3CredentialsAdmin(t *testing.T) {
	adm, dbURL, _ := newAdmin(t)
	if code := adm.json(http.MethodPut, "/v1/tenants/abc", map[string]any{
		"database_url": dbURL, "jwt_secret": "s", "anon_key": "a", "service_key": "s",
	}, nil); code != http.StatusOK {
		t.Fatalf("put tenant = %d", code)
	}
	type credJSON struct {
		ID          string         `json:"id"`
		AccessKey   string         `json:"access_key"`
		SecretKey   string         `json:"secret_key"`
		Description string         `json:"description"`
		Claims      map[string]any `json:"claims"`
		CreateTime  string         `json:"create_time"`
	}
	const path = "/v1/tenants/abc/s3_credentials"

	if code := adm.json(http.MethodPost, path, map[string]any{}, nil); code != http.StatusBadRequest {
		t.Errorf("create without a description = %d, want = 400", code)
	}
	var created struct {
		Credential credJSON `json:"credential"`
	}
	if code := adm.json(http.MethodPost, path, map[string]any{"description": "blah", "claims": map[string]any{"sub": "u1", "role": "authenticated"}}, &created); code != http.StatusOK ||
		created.Credential.ID == "" || created.Credential.AccessKey == "" || created.Credential.SecretKey == "" ||
		created.Credential.Claims["sub"] != "u1" || created.Credential.Claims["role"] != "authenticated" {
		t.Fatalf("create = %d %+v", code, created)
	}
	var list struct {
		Credentials []credJSON `json:"credentials"`
	}
	if code := adm.json(http.MethodGet, path, nil, &list); code != http.StatusOK || len(list.Credentials) != 1 ||
		list.Credentials[0].SecretKey != "" || list.Credentials[0].AccessKey != created.Credential.AccessKey ||
		list.Credentials[0].Description != "blah" || list.Credentials[0].CreateTime == "" {
		t.Errorf("list = %d %+v", code, list)
	}

	for i := range 49 {
		if code := adm.json(http.MethodPost, path, map[string]any{"description": "more " + strings.Repeat("x", i%3+1)}, nil); code != http.StatusOK {
			t.Fatalf("create %d = %d", i, code)
		}
	}
	if resp, body := adm.do(http.MethodPost, path, strings.NewReader(`{"description":"one too many"}`), map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusBadRequest ||
		reason(body) != "MaximumCredentialsLimit" {
		t.Errorf("create past the limit = %d %s, want = 400 MaximumCredentialsLimit", resp.StatusCode, body)
	}

	if code := adm.json(http.MethodDelete, path+"/not-a-uuid", nil, nil); code != http.StatusBadRequest {
		t.Errorf("delete an invalid ID = %d, want = 400", code)
	}
	if code := adm.json(http.MethodDelete, path+"/00000000-0000-4000-8000-000000000000", nil, nil); code != http.StatusNotFound {
		t.Errorf("delete an unknown ID = %d, want = 404", code)
	}
	if code := adm.json(http.MethodDelete, path+"/"+created.Credential.ID, nil, nil); code != http.StatusOK {
		t.Errorf("delete = %d", code)
	}
	list.Credentials = nil
	if code := adm.json(http.MethodGet, path, nil, &list); code != http.StatusOK || len(list.Credentials) != 49 ||
		slices.ContainsFunc(list.Credentials, func(c credJSON) bool { return c.ID == created.Credential.ID }) {
		t.Errorf("list after delete = %d, %d credentials", code, len(list.Credentials))
	}
}
