package app_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
	"github.com/caredai/gstor/libs/backend/s3test"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store/pgtest"
	"github.com/caredai/gstor/libs/token"
)

var (
	srv *pgtest.Server
	// rustfs is the S3 backend of the conformance tests; nil without
	// Docker or with -short.
	rustfs *s3test.Server
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	code := pgtest.Main(m, func(s *pgtest.Server) {
		srv = s
		if s == nil {
			return
		}
		var err error
		if rustfs, err = s3test.Start(ctx); err != nil {
			fmt.Println(err)
			rustfs = nil
		}
	})
	if rustfs != nil {
		if err := rustfs.Close(ctx); err != nil {
			fmt.Println(err)
		}
	}
	os.Exit(code)
}

const secret = "super-secret-jwt-token-with-at-least-32-characters"

type client struct {
	t     *testing.T
	base  string
	token string
}

func (c *client) do(method, path string, body io.Reader, header map[string]string) (*http.Response, string) {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), method, c.base+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (c *client) json(method, path string, in any, out any) int {
	c.t.Helper()
	var r io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		r = bytes.NewReader(b)
	}
	resp, body := c.do(method, path, r, map[string]string{"Content-Type": "application/json"})
	if out != nil && resp.StatusCode < 300 {
		if err := json.Unmarshal([]byte(body), out); err != nil {
			c.t.Fatalf("%s %s: decode %q: %v", method, path, body, err)
		}
	}
	if resp.StatusCode >= 300 {
		c.t.Logf("%s %s = %d %s", method, path, resp.StatusCode, body)
	}
	return resp.StatusCode
}

func jwt(t testing.TB, claims map[string]any) string {
	t.Helper()
	return jwtAt(t, claims, time.Now(), 3600)
}

// jwtAt signs claims with the JWT secret, issued at iat and expiring ttl
// seconds later.
func jwtAt(t testing.TB, claims map[string]any, iat time.Time, ttl int64) string {
	t.Helper()
	k, err := token.SecretSigningKey([]byte(secret), "HS256")
	if err != nil {
		t.Fatal(err)
	}
	s, err := token.Sign(k, claims, iat, ttl)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSingleTenant(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.FeatureObjectVersioning = true
	cfg.AuthAdminAPIKeys = []string{"admin-key"}
	a, err := app.New(ctx, cfg, nil, app.Options{Workers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	h, err := a.PublicHandler()
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(h)
	defer hs.Close()
	svc := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	anon := &client{t: t, base: hs.URL}

	if resp, body := anon.do("GET", "/healthz", nil, nil); resp.StatusCode != http.StatusOK || !strings.Contains(body, "healthy") {
		t.Fatalf("healthz = %d %s", resp.StatusCode, body)
	}
	// Management API over REST and Connect.
	if code := svc.json("POST", "/v1/buckets", map[string]any{"id": "docs"}, nil); code != http.StatusOK {
		t.Fatalf("create bucket = %d", code)
	}
	if code := svc.json("POST", "/v1/buckets", map[string]any{"id": "pub", "public": true}, nil); code != http.StatusOK {
		t.Fatalf("create public bucket = %d", code)
	}
	var got struct {
		Bucket struct {
			ID     string `json:"id"`
			Public bool   `json:"public"`
		} `json:"bucket"`
	}
	if code := svc.json("POST", "/gstor.storage.v1.BucketService/GetBucket", map[string]any{"bucket_id": "pub"}, &got); code != http.StatusOK || !got.Bucket.Public {
		t.Fatalf("GetBucket = %d %+v", code, got)
	}
	if code := svc.json("POST", "/gstor.storage.v1.BucketService/GetBucket", map[string]any{"bucket_id": "none"}, nil); code != http.StatusNotFound {
		t.Errorf("GetBucket(none) = %d, want 404", code)
	}
	if code := svc.json("POST", "/gstor.storage.v1.BucketService/GetBucket", map[string]any{}, nil); code != http.StatusBadRequest {
		t.Errorf("GetBucket({}) = %d, want 400", code)
	}
	if code := anon.json("GET", "/v1/buckets", nil, nil); code != http.StatusBadRequest && code != http.StatusUnauthorized {
		t.Errorf("list buckets without a token = %d, want an auth error", code)
	}

	// Raw upload, then download with Range and conditions.
	md := base64.StdEncoding.EncodeToString([]byte(`{"k":"v"}`))
	resp, body := svc.do("POST", "/v1/objects/docs/a/hello.txt", strings.NewReader("hello world"),
		map[string]string{"Content-Type": "text/plain", "X-Metadata": md, "Cache-Control": "max-age=60"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"name":"a/hello.txt"`) || !strings.Contains(body, `"k":"v"`) {
		t.Fatalf("upload = %d %s", resp.StatusCode, body)
	}
	if resp, _ := svc.do("POST", "/v1/objects/docs/a/hello.txt", strings.NewReader("x"), nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("second POST = %d, want 409", resp.StatusCode)
	}
	resp, body = svc.do("GET", "/v1/objects/docs/a/hello.txt", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "hello world" || resp.Header.Get("Content-Type") != "text/plain" ||
		resp.Header.Get("Cache-Control") != "max-age=60" {
		t.Fatalf("download = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	etag := resp.Header.Get("ETag")
	if resp, body := svc.do("GET", "/v1/objects/docs/a/hello.txt", nil, map[string]string{"Range": "bytes=6-"}); resp.StatusCode != http.StatusPartialContent || body != "world" ||
		resp.Header.Get("Content-Range") != "bytes 6-10/11" {
		t.Errorf("range = %d %q %q", resp.StatusCode, body, resp.Header.Get("Content-Range"))
	}
	if resp, _ := svc.do("GET", "/v1/objects/docs/a/hello.txt", nil, map[string]string{"If-None-Match": etag}); resp.StatusCode != http.StatusNotModified {
		t.Errorf("If-None-Match = %d, want 304", resp.StatusCode)
	}
	if resp, _ := svc.do("HEAD", "/v1/objects/docs/a/hello.txt", nil, nil); resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Length") != "11" || resp.Header.Get("ETag") != etag {
		t.Errorf("HEAD = %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := svc.do("GET", "/v1/objects/docs/a/hello.txt?download=h%C3%A9.txt", nil, nil); !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment; filename=") {
		t.Errorf("download disposition = %q", resp.Header.Get("Content-Disposition"))
	}
	if resp, _ := anon.do("GET", "/v1/objects/docs/a/hello.txt", nil, nil); resp.StatusCode < 400 {
		t.Errorf("anonymous download = %d, want an error", resp.StatusCode)
	}
	if resp, _ := anon.do("GET", "/v1/public/docs/a/hello.txt", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("public download from a private bucket = %d, want 404", resp.StatusCode)
	}

	// PUT upserts.
	if resp, body := svc.do("PUT", "/v1/objects/docs/a/hello.txt", strings.NewReader("bye"), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT = %d %s", resp.StatusCode, body)
	}
	if _, body := svc.do("GET", "/v1/objects/docs/a/hello.txt", nil, nil); body != "bye" {
		t.Errorf("after PUT = %q", body)
	}

	// Multipart form upload into the public bucket, then a public download.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	_ = mw.WriteField("cacheControl", "3600")
	_ = mw.WriteField("metadata", `{"from":"form"}`)
	fw, _ := mw.CreateFormFile("file", "logo.svg")
	_, _ = fw.Write([]byte("<svg/>"))
	_ = mw.Close()
	if resp, body := svc.do("POST", "/v1/objects/pub/logo.svg", &form, map[string]string{"Content-Type": mw.FormDataContentType()}); resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, `"from":"form"`) {
		t.Fatalf("form upload = %d %s", resp.StatusCode, body)
	}
	if resp, body := anon.do("GET", "/v1/public/pub/logo.svg", nil, nil); resp.StatusCode != http.StatusOK || body != "<svg/>" || resp.Header.Get("Cache-Control") != "max-age=3600" {
		t.Errorf("public download = %d %q %v", resp.StatusCode, body, resp.Header)
	}

	// Signed download and signed upload URLs.
	var signed struct {
		URLs []struct {
			Name      string `json:"name"`
			SignedURL string `json:"signed_url"`
			Error     string `json:"error"`
		} `json:"urls"`
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:sign", map[string]any{
		"objects": []map[string]any{{"name": "a/hello.txt"}, {"name": "missing"}}, "expires_in": 60,
	}, &signed); code != http.StatusOK || len(signed.URLs) != 2 || signed.URLs[1].Error == "" {
		t.Fatalf("sign = %d %+v", code, signed)
	}
	resp, body = anon.do("GET", signed.URLs[0].SignedURL, nil, nil)
	if resp.StatusCode != http.StatusOK || body != "bye" || resp.Header.Get("Expires") == "" {
		t.Errorf("signed download = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, _ := anon.do("GET", strings.Replace(signed.URLs[0].SignedURL, "hello.txt", "other.txt", 1), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("signed download of another key = %d, want 400", resp.StatusCode)
	}
	var up struct {
		SignedURL string `json:"signed_url"`
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:sign_upload", map[string]any{"name": "up.bin"}, &up); code != http.StatusOK {
		t.Fatalf("sign upload = %d", code)
	}
	if resp, body := anon.do("PUT", up.SignedURL, strings.NewReader("signed"), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("signed upload = %d %s", resp.StatusCode, body)
	}
	if _, body := svc.do("GET", "/v1/objects/docs/up.bin", nil, nil); body != "signed" {
		t.Errorf("signed upload content = %q", body)
	}

	// Listing, copy, move and delete through the management API.
	var list struct {
		Objects []struct {
			Name string `json:"name"`
		} `json:"objects"`
		Folders []string `json:"folders"`
	}
	if code := svc.json("GET", "/v1/buckets/docs/objects?delimiter=/", nil, &list); code != http.StatusOK || len(list.Folders) != 1 || len(list.Objects) != 1 {
		t.Errorf("list = %d %+v", code, list)
	}
	var sizes struct {
		Sizes []struct {
			BucketID string `json:"bucket_id"`
			Size     string `json:"size"`
		} `json:"sizes"`
	}
	if code := svc.json("GET", "/v1/buckets:sizes?delete_markers=FILTER_EXCLUDE", nil, &sizes); code != http.StatusOK {
		t.Errorf("bucket sizes = %d", code)
	}
	sized := false
	for _, z := range sizes.Sizes {
		sized = sized || z.BucketID == "docs" && z.Size != "" && z.Size != "0"
	}
	if !sized {
		t.Errorf("bucket sizes = %+v, want a size for docs", sizes)
	}
	var search struct {
		Entries []struct {
			Name   string `json:"name"`
			Object *struct {
				Name string `json:"name"`
			} `json:"object"`
		} `json:"entries"`
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:search", map[string]any{"search": "UP"}, &search); code != http.StatusOK ||
		len(search.Entries) != 1 || search.Entries[0].Name != "up.bin" || search.Entries[0].Object == nil {
		t.Errorf("search = %d %+v", code, search)
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:copy", map[string]any{"name": "up.bin", "destination_name": "copy.bin"}, nil); code != http.StatusOK {
		t.Errorf("copy = %d", code)
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:move", map[string]any{"name": "copy.bin", "destination_name": "moved.bin"}, nil); code != http.StatusOK {
		t.Errorf("move = %d", code)
	}
	var deleted struct {
		Objects []json.RawMessage `json:"objects"`
	}
	if code := svc.json("POST", "/v1/buckets/docs/objects:delete", map[string]any{"objects": []map[string]any{{"name": "moved.bin"}, {"name": "nope"}}}, &deleted); code != http.StatusOK || len(deleted.Objects) != 1 {
		t.Errorf("delete = %d %d", code, len(deleted.Objects))
	}
	if resp, _ := svc.do("GET", "/v1/objects/docs/moved.bin", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("deleted object = %d, want 404", resp.StatusCode)
	}

	// Lifecycle configuration comes with versioning.
	if code := svc.json("PUT", "/v1/buckets/docs/lifecycle", map[string]any{"rules": []map[string]any{{
		"enabled": true, "filter": map[string]any{}, "noncurrent_version_expiration": map[string]any{"noncurrent_days": 3},
	}}}, nil); code != http.StatusOK {
		t.Errorf("put lifecycle = %d", code)
	}
	var lc struct {
		Lifecycle struct {
			Rules []struct {
				ID string `json:"id"`
			} `json:"rules"`
		} `json:"lifecycle"`
	}
	if code := svc.json("GET", "/v1/buckets/docs/lifecycle", nil, &lc); code != http.StatusOK || len(lc.Lifecycle.Rules) != 1 || lc.Lifecycle.Rules[0].ID == "" {
		t.Errorf("get lifecycle = %d %+v", code, lc)
	}
	if code := svc.json("PUT", "/v1/buckets/docs/lifecycle", map[string]any{"rules": []map[string]any{{"enabled": true}}}, nil); code != http.StatusBadRequest {
		t.Errorf("put lifecycle without a filter = %d, want 400", code)
	}

	// The admin port exports the metrics of the requests and pools above.
	ah, err := a.AdminHandler()
	if err != nil {
		t.Fatal(err)
	}
	as := httptest.NewServer(ah)
	defer as.Close()
	metrics := &client{t: t, base: as.URL}
	resp, body = metrics.do("GET", "/metrics", nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics = %d", resp.StatusCode)
	}
	for _, want := range []string{"http_server_request_duration_seconds_count", `gstor_pool="tenant"`} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if strings.Contains(body, `"/healthz"`) {
		t.Error("health checks are measured")
	}

	// The orphan scan finds bytes no row references.
	stray := filepath.Join(cfg.BackendFilePath, "data", cfg.TenancyTenantID, "docs", "stray", "v1")
	if err := os.MkdirAll(filepath.Dir(stray), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	adm := &client{t: t, base: as.URL, token: "admin-key"}
	later := url.QueryEscape(time.Now().Add(time.Hour).Format(time.RFC3339))
	resp, body = adm.do("GET", "/v1/tenants/"+cfg.TenancyTenantID+"/buckets/docs/orphan-objects?before="+later, nil, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `{"kind":"bytes","name":"stray","version":"v1","size":1}`) ||
		!strings.HasSuffix(body, `{"event":"done"}`+"\n") || strings.Contains(body, `"row"`) {
		t.Errorf("orphan scan = %d %s", resp.StatusCode, body)
	}
	if resp, body = adm.do("GET", "/v1/tenants/nope/buckets/docs/orphan-objects", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("orphan scan of an unknown tenant = %d %s", resp.StatusCode, body)
	}
	if resp, _ = metrics.do("GET", "/v1/tenants/"+cfg.TenancyTenantID+"/buckets/docs/orphan-objects", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("orphan scan without the admin key = %d", resp.StatusCode)
	}
	// source: src/test/admin-orphan-objects.test.ts:22, :37, :51, :145, :164
	orphans := "/v1/tenants/" + cfg.TenancyTenantID + "/buckets/docs/orphan-objects"
	service := &client{t: t, base: as.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	if resp, _ = service.do("DELETE", orphans, strings.NewReader(`{"rows":true}`), nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("orphan delete with a service key = %d, want = 401", resp.StatusCode)
	}
	if resp, body = adm.do("GET", orphans+"?before=not-a-date", nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("orphan scan with a bad date = %d %s, want = 400", resp.StatusCode, body)
	}
	for name, payload := range map[string]string{
		"a bad date":         `{"rows":true,"before":"not-a-date"}`,
		"neither kind":       `{"before":"2020-01-01T00:00:00Z"}`,
		"an empty body":      ``,
		"an unknown field":   `{"rows":true,"table":"x"}`,
		"a trailing value":   `{"rows":true} {"bytes":true}`,
		"a trailing garbage": `{"rows":true};DROP TABLE x`,
	} {
		if resp, body = adm.do("DELETE", orphans, strings.NewReader(payload), nil); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("orphan delete with %s = %d %s, want = 400", name, resp.StatusCode, body)
		}
	}

	// The background loops start and stop cleanly.
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(rctx) }()
	time.Sleep(1500 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run() = %v", err)
	}
}

func TestMultiTenant(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.TenancyMultiTenant = true
	cfg.TenancyEncryptionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	cfg.ControlDatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthAdminAPIKeys = []string{"admin-key"}
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	_, icebergURL := newUpstreamCatalog(t, "wh")
	cfg.IcebergCatalogURL, cfg.IcebergCatalogAuthType, cfg.IcebergCatalogToken = icebergURL, config.IcebergAuthToken, "upstream-token"
	cfg.IcebergShards = []string{"wh"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	a, err := app.New(ctx, cfg, nil, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- a.Run(rctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run() = %v", err)
		}
	}()
	ah, err := a.AdminHandler()
	if err != nil {
		t.Fatal(err)
	}
	as := httptest.NewServer(ah)
	defer as.Close()
	ph, err := a.PublicHandler()
	if err != nil {
		t.Fatal(err)
	}
	ps := httptest.NewServer(ph)
	defer ps.Close()

	adm := &client{t: t, base: as.URL, token: "admin-key"}
	if resp, _ := (&client{t: t, base: as.URL, token: "wrong"}).do("POST", "/gstor.admin.v1.TenantService/ListTenants", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("admin with a wrong key = %d, want 401", resp.StatusCode)
	}
	tenantURL := srv.Database(t).Config().ConnString()
	var put struct {
		Tenant struct {
			ID                string `json:"id"`
			MigrationsVersion int    `json:"migrations_version"`
			JWTSecret         string `json:"jwt_secret"`
		} `json:"tenant"`
	}
	if code := adm.json("PUT", "/v1/tenants/acme", map[string]any{
		"database_url": tenantURL, "jwt_secret": secret, "anon_key": "a", "service_key": "s",
		"features": map[string]any{"object_versioning": true},
	}, &put); code != http.StatusOK || put.Tenant.ID != "acme" || put.Tenant.JWTSecret != "" {
		t.Fatalf("put tenant = %d %+v", code, put)
	}
	var cred struct {
		Credential struct {
			AccessKey string `json:"access_key"`
			SecretKey string `json:"secret_key"`
		} `json:"credential"`
	}
	if code := adm.json("POST", "/gstor.admin.v1.TenantService/CreateS3Credential", map[string]any{"tenant_id": "acme", "description": "ci"}, &cred); code != http.StatusOK ||
		cred.Credential.SecretKey == "" {
		t.Errorf("create credential = %d %+v", code, cred)
	}
	var keys struct {
		Key struct {
			Kid       string         `json:"kid"`
			PublicJWK map[string]any `json:"public_jwk"`
		} `json:"key"`
	}
	if code := adm.json("POST", "/gstor.admin.v1.TenantService/RollSigningKey", map[string]any{"tenant_id": "acme", "alg": "ES256"}, &keys); code != http.StatusOK ||
		keys.Key.PublicJWK["d"] != nil || keys.Key.PublicJWK["x"] == nil {
		t.Errorf("roll key = %d %+v", code, keys)
	}
	if code := adm.json("POST", "/gstor.admin.v1.TenantService/MigrateTenant", map[string]any{"tenant_id": "acme"}, &put); code != http.StatusOK || put.Tenant.MigrationsVersion == 0 {
		t.Errorf("migrate = %d %+v", code, put)
	}
	if code := adm.json("POST", "/gstor.admin.v1.TenantService/GetTenant", map[string]any{"tenant_id": "none"}, nil); code != http.StatusNotFound {
		t.Errorf("get unknown tenant = %d, want 404", code)
	}

	// The tenant serves requests addressed to its host, signing URLs with
	// its rolled key.
	svc := &client{t: t, base: ps.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	host := map[string]string{"X-Forwarded-Host": "acme.storage.example"}
	b, _ := json.Marshal(map[string]any{"id": "b"})
	if resp, body := svc.do("POST", "/v1/buckets", bytes.NewReader(b), map[string]string{"X-Forwarded-Host": "acme.storage.example", "Content-Type": "application/json"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("create bucket = %d %s", resp.StatusCode, body)
	}
	if resp, body := svc.do("POST", "/v1/objects/b/k.txt", strings.NewReader("multi"), host); resp.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", resp.StatusCode, body)
	}
	if resp, body := svc.do("GET", "/v1/objects/b/k.txt", nil, host); resp.StatusCode != http.StatusOK || body != "multi" {
		t.Errorf("download = %d %q", resp.StatusCode, body)
	}
	if resp, _ := svc.do("GET", "/v1/objects/b/k.txt", nil, map[string]string{"X-Forwarded-Host": "other.storage.example"}); resp.StatusCode < 400 {
		t.Errorf("download from an unknown tenant = %d, want an error", resp.StatusCode)
	}
	// source: src/test/x-forwarded-host.test.ts:142, :204, :217
	for name, h := range map[string]map[string]string{
		"no host":             nil,
		"a non-matching host": {"X-Forwarded-Host": "_acme.storage.example"},
	} {
		if resp, body := svc.do("GET", "/v1/objects/b/k.txt", nil, h); resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "X-Forwarded-Host") {
			t.Errorf("download with %s = %d %s, want = 400", name, resp.StatusCode, body)
		}
	}
	// source: src/test/well-known-jwks.test.ts:57
	// source: src/test/well-known-jwks.test.ts:101
	// The rolled ES256 key is public; a later HS512 key is never listed.
	if code := adm.json("POST", "/gstor.admin.v1.TenantService/RollSigningKey", map[string]any{"tenant_id": "acme", "alg": "HS512"}, nil); code != http.StatusOK {
		t.Errorf("roll HS512 key = %d", code)
	}
	var jwks struct {
		Keys []map[string]any `json:"keys"`
	}
	resp, body := (&client{t: t, base: ps.URL}).do("GET", "/.well-known/jwks.json", nil, host)
	if err := json.Unmarshal([]byte(body), &jwks); err != nil || resp.StatusCode != http.StatusOK || len(jwks.Keys) != 1 ||
		jwks.Keys[0]["kid"] != keys.Key.Kid || jwks.Keys[0]["kty"] != "EC" || jwks.Keys[0]["d"] != nil || jwks.Keys[0]["x"] == nil {
		t.Errorf("jwks = %d %s, want only the public ES256 key %s", resp.StatusCode, body, keys.Key.Kid)
	}
	if got := resp.Header.Get("Cache-Control"); got != "public, max-age=600" {
		t.Errorf("jwks Cache-Control = %q", got)
	}

	// source: src/test/tenant-jwks.test.ts:1375
	// source: src/test/tenant-jwks.test.ts:1432
	// source: src/test/tenant-jwks.test.ts:1552
	// A standby key is published before it signs; promoted, it signs new
	// URLs while the old ones still verify.
	sign := func() (signedURL, kid string) {
		t.Helper()
		var out struct {
			URLs []struct {
				SignedURL string `json:"signed_url"`
			} `json:"urls"`
		}
		b, _ := json.Marshal(map[string]any{"objects": []map[string]any{{"name": "k.txt"}}, "expires_in": 600})
		resp, body := svc.do("POST", "/v1/buckets/b/objects:sign", bytes.NewReader(b), map[string]string{"X-Forwarded-Host": "acme.storage.example", "Content-Type": "application/json"})
		if err := json.Unmarshal([]byte(body), &out); err != nil || resp.StatusCode != http.StatusOK || len(out.URLs) != 1 {
			t.Fatalf("sign = %d %s", resp.StatusCode, body)
		}
		u, err := url.Parse(out.URLs[0].SignedURL)
		if err != nil {
			t.Fatal(err)
		}
		header, _, _ := strings.Cut(u.Query().Get("token"), ".")
		raw, err := base64.RawURLEncoding.DecodeString(header)
		var h struct {
			Kid string `json:"kid"`
		}
		if err != nil || json.Unmarshal(raw, &h) != nil {
			t.Fatalf("token header %q: %v", header, err)
		}
		return out.URLs[0].SignedURL, h.Kid
	}
	var standby struct {
		Key struct {
			Kid   string `json:"kid"`
			State string `json:"state"`
		} `json:"key"`
	}
	if code := adm.json("POST", "/v1/tenants/acme/signing_keys:standby", map[string]any{"alg": "ES256"}, &standby); code != http.StatusOK ||
		standby.Key.State != "SIGNING_KEY_STATE_STANDBY" {
		t.Fatalf("create standby key = %d %+v", code, standby)
	}
	before, kid := sign()
	if kid == standby.Key.Kid {
		t.Errorf("a standby key signed a URL")
	}
	_, body = (&client{t: t, base: ps.URL}).do("GET", "/.well-known/jwks.json", nil, host)
	if !strings.Contains(body, standby.Key.Kid) {
		t.Errorf("jwks = %s, want the standby key %s", body, standby.Key.Kid)
	}
	if code := adm.json("POST", "/v1/tenants/acme/signing_keys/"+core.NewUUID()+":promote", map[string]any{}, nil); code != http.StatusNotFound {
		t.Errorf("promote an unknown key = %d, want 404", code)
	}
	if code := adm.json("POST", "/v1/tenants/acme/signing_keys/"+standby.Key.Kid+":promote", map[string]any{}, &standby); code != http.StatusOK ||
		standby.Key.State != "SIGNING_KEY_STATE_ACTIVE" {
		t.Fatalf("promote = %d %+v", code, standby)
	}
	after, kid := sign()
	if kid != standby.Key.Kid {
		t.Errorf("signed with %s, want the promoted key %s", kid, standby.Key.Kid)
	}
	for _, u := range []string{before, after} {
		if resp, body := (&client{t: t, base: ps.URL}).do("GET", u, nil, host); resp.StatusCode != http.StatusOK || body != "multi" {
			t.Errorf("signed download = %d %q", resp.StatusCode, body)
		}
	}
	// source: src/test/iceberg.test.ts:40
	if resp, body := svc.do("GET", "/iceberg/bucket", nil, host); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "FeatureNotEnabled") {
		t.Errorf("iceberg without the feature = %d %s, want 403 FeatureNotEnabled", resp.StatusCode, body)
	}
	var reclaim struct {
		RunID  string `json:"run_id"`
		DryRun bool   `json:"dry_run"`
	}
	if code := adm.json("POST", "/v1/iceberg:reclaimShardSlots", map[string]any{"tenant_id": "acme"}, &reclaim); code != http.StatusOK ||
		reclaim.RunID == "" || !reclaim.DryRun {
		t.Errorf("reclaim shard slots = %d %+v, want a dry run", code, reclaim)
	}
	if code := adm.json("POST", "/v1/iceberg:reclaimShardSlots", map[string]any{"after_reservation_id": "nope"}, nil); code != http.StatusBadRequest {
		t.Errorf("reclaim after a bad id = %d, want 400", code)
	}
	// Maintenance: lifecycle wakes, fleet migrations and queue stats.
	var run struct {
		Scheduled []string `json:"scheduled_tenant_ids"`
		Missing   []string `json:"missing_tenant_ids"`
	}
	if code := adm.json("POST", "/v1/lifecycle:run", map[string]any{"tenant_ids": []string{"acme", "none", "acme"}}, &run); code != http.StatusOK ||
		!slices.Equal(run.Scheduled, []string{"acme"}) || !slices.Equal(run.Missing, []string{"none"}) {
		t.Errorf("run lifecycle = %d %+v", code, run)
	}
	if code := adm.json("POST", "/v1/lifecycle:run", map[string]any{"tenant_ids": []string{"none"}}, nil); code != http.StatusNotFound {
		t.Errorf("run lifecycle of unknown tenants = %d, want 404", code)
	}
	var migrate struct {
		Scheduled int `json:"scheduled"`
	}
	if code := adm.json("POST", "/v1/tenants:migrate", map[string]any{}, &migrate); code != http.StatusOK || migrate.Scheduled != 0 {
		t.Errorf("migrate tenants = %d %+v, want none outdated", code, migrate)
	}
	type queueStats struct {
		Queue     string `json:"queue"`
		Available string `json:"available"` // int64 is a JSON string
	}
	var stats struct {
		Queues []queueStats `json:"queues"`
	}
	if code := adm.json("GET", "/v1/queues", nil, &stats); code != http.StatusOK ||
		!slices.Contains(stats.Queues, queueStats{Queue: "lifecycle", Available: "1"}) {
		t.Errorf("queue stats = %d %+v", code, stats)
	}
	if code := adm.json("POST", "/v1/queues/nope:replay", map[string]any{"limit": 1}, nil); code != http.StatusNotFound {
		t.Errorf("replay of an unknown queue = %d, want 404", code)
	}

	// The tenant cache served the requests above.
	if resp, body := adm.do("GET", "/metrics", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("metrics = %d", resp.StatusCode)
	} else {
		for _, want := range []string{
			`gstor_tenant_cache_lookups_total{entry="tenant",`, `outcome="hit"`, `outcome="miss"`,
			`gstor_tenant_cache_entries{entry="tenant",`, `gstor_tenant_cache_invalidations_total{`, `scope="tenant"`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("metrics lack %q", want)
			}
		}
	}

	if code := adm.json("POST", "/gstor.admin.v1.TenantService/DeleteTenant", map[string]any{"tenant_id": "acme"}, nil); code != http.StatusOK {
		t.Errorf("delete tenant = %d", code)
	}
}

// source: src/test/cdn.test.ts
func TestCDNPurge(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	var got []string
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.URL.Path+" "+string(b))
	}))
	defer cdnSrv.Close()
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.CDNPurgeURL = cdnSrv.URL
	cfg.FeaturePurgeCache = true
	a, err := app.New(t.Context(), cfg, nil, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	h, err := a.PublicHandler()
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(h)
	defer hs.Close()
	svc := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	user := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "authenticated", "sub": "u"})}
	anon := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "anon"})}

	tests := []struct {
		c    *client
		path string
		code int
		want string
	}{
		{svc, "/v1/cdn/", http.StatusOK, `/purge {"type":"tenant","tenant":{"ref":"storage-single-tenant"}}`},
		{svc, "/v1/cdn/?transformations=true", http.StatusOK, `/purge {"type":"tenant-transforms","tenant":{"ref":"storage-single-tenant"}}`},
		{svc, "/v1/cdn/b", http.StatusOK, `/purge {"type":"bucket","tenant":{"ref":"storage-single-tenant"},"bucketId":"b"}`},
		{svc, "/v1/cdn/b?transformations=true", http.StatusOK, `/purge {"type":"bucket-transforms","tenant":{"ref":"storage-single-tenant"},"bucketId":"b"}`},
		{svc, "/v1/cdn/b/a/k.png", http.StatusOK, `/purge {"type":"object","tenant":{"ref":"storage-single-tenant"},"bucketId":"b","objectName":"a/k.png"}`},
		{svc, "/v1/cdn/b/k.png?transformations=true", http.StatusOK, `/purge {"type":"object-transforms","tenant":{"ref":"storage-single-tenant"},"bucketId":"b","objectName":"k.png"}`},
		{user, "/v1/cdn/b/test-anon.txt", http.StatusForbidden, ""},
		{anon, "/v1/cdn/b/test-anon.txt", http.StatusForbidden, ""},
		{svc, "/v1/cdn/b/", http.StatusBadRequest, ""},
		{svc, "/v1/cdn/b?transformations=maybe", http.StatusBadRequest, ""},
	}
	for _, tt := range tests {
		got = nil
		resp, body := tt.c.do("DELETE", tt.path, nil, nil)
		if resp.StatusCode != tt.code {
			t.Errorf("DELETE %s = %d %s, want %d", tt.path, resp.StatusCode, body, tt.code)
			continue
		}
		if tt.want == "" {
			if len(got) != 0 {
				t.Errorf("DELETE %s sent %q, want nothing", tt.path, got)
			}
			continue
		}
		if len(got) != 1 || got[0] != tt.want {
			t.Errorf("DELETE %s sent %q, want %q", tt.path, got, tt.want)
		}
		if strings.TrimSpace(body) != `{"message":"success"}` {
			t.Errorf("DELETE %s = %s, want success", tt.path, body)
		}
	}
}
