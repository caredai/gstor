package app_test

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// renderFix serves the public API with image transformation enabled in
// front of an imgproxy stand-in, with a private bucket pics holding
// a.png and a public bucket pub holding b.png.
type renderFix struct {
	img       *fakeImgproxy
	svc, anon *client
}

func newRenderFix(t *testing.T, imgproxy http.Handler, opts ...func(*config.Config)) *renderFix {
	t.Helper()
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	f := &renderFix{img: &fakeImgproxy{}}
	if imgproxy == nil {
		imgproxy = f.img
	}
	is := httptest.NewServer(imgproxy)
	t.Cleanup(is.Close)
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.FeatureImageTransformation = true
	cfg.FeatureObjectVersioning = true
	cfg.TransformImgproxyURL = is.URL
	cfg.LogLevel = "error"
	for _, o := range opts {
		o(&cfg)
	}
	a, err := app.New(t.Context(), cfg, nil, app.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	h, err := a.PublicHandler()
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(h)
	t.Cleanup(hs.Close)
	f.svc = &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	f.anon = &client{t: t, base: hs.URL}
	for _, b := range []map[string]any{
		{"id": "pics", "versioning": "VERSIONING_ENABLED"},
		{"id": "pub", "public": true, "versioning": "VERSIONING_ENABLED"},
	} {
		if code := f.svc.json(http.MethodPost, "/v1/buckets", b, nil); code != http.StatusOK {
			t.Fatalf("create bucket %v = %d", b["id"], code)
		}
	}
	f.upload(t, "pics", "a.png")
	f.upload(t, "pub", "b.png")
	return f
}

// upload writes an image to bucket/key and returns its version.
func (f *renderFix) upload(t *testing.T, bucket, key string) string {
	t.Helper()
	var out struct {
		Object struct {
			Version string `json:"version"`
		} `json:"object"`
	}
	resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+bucket+"/"+key, strings.NewReader("png"), map[string]string{"Content-Type": "image/png", "X-Upsert": "true"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s/%s = %d %s", bucket, key, resp.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out.Object.Version
}

// sign returns a signed render URL of bucket/key.
func (f *renderFix) sign(t *testing.T, bucket string, target map[string]any, transformations string) string {
	t.Helper()
	var signed struct {
		URLs []struct {
			SignedURL string `json:"signed_url"`
		} `json:"urls"`
	}
	if code := f.svc.json(http.MethodPost, "/v1/buckets/"+bucket+"/objects:sign", map[string]any{
		"objects": []map[string]any{target}, "expires_in": 60, "transformations": transformations,
	}, &signed); code != http.StatusOK || len(signed.URLs) != 1 || signed.URLs[0].SignedURL == "" {
		t.Fatalf("sign = %d %+v", code, signed)
	}
	return signed.URLs[0].SignedURL
}

// signedToken forges a signed URL token with the JWT secret.
func signedToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	return jwt(t, claims)
}

func TestRenderVersions(t *testing.T) {
	f := newRenderFix(t, nil)
	old := f.upload(t, "pics", "v.png")
	f.upload(t, "pics", "v.png")
	pubOld := f.upload(t, "pub", "v.png")
	f.upload(t, "pub", "v.png")

	tests := []struct {
		name string
		c    *client
		path string
		want int
	}{
		// source: src/test/render-routes.test.ts:197
		{"authenticated version", f.svc, "/v1/render/authenticated/pics/v.png?version=" + old + "&width=100", http.StatusOK},
		// source: src/test/render-routes.test.ts:237
		{"authenticated missing version", f.svc, "/v1/render/authenticated/pics/a.png?version=does-not-exist&width=100", http.StatusNotFound},
		// source: src/test/render-routes.test.ts:280
		{"public version", f.anon, "/v1/render/public/pub/v.png?version=" + pubOld + "&width=100", http.StatusOK},
		// source: src/test/render-routes.test.ts:317
		{"public missing version", f.anon, "/v1/render/public/pub/b.png?version=does-not-exist&width=100", http.StatusNotFound},
		// source: src/test/render-routes.test.ts:332
		{"signed version", f.anon, f.sign(t, "pics", map[string]any{"name": "v.png", "version": old}, "width:100"), http.StatusOK},
		// source: src/test/render-routes.test.ts:371
		{"signed missing version", f.anon, "/v1/render/signed/pics/a.png?token=" + signedToken(t, map[string]any{
			"url": "pics/a.png", "version_id": "does-not-exist", "scope": "download",
		}), http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := tt.c.do(http.MethodGet, tt.path, nil, nil)
			if resp.StatusCode != tt.want {
				t.Fatalf("render = %d %s, want = %d", resp.StatusCode, body, tt.want)
			}
			if tt.want == http.StatusNotFound && errCode(body) != "NoSuchKey" {
				t.Errorf("error = %s, want NoSuchKey", body)
			}
		})
	}
}

// source: src/test/render-routes.test.ts:388
func TestRenderDeleteMarker(t *testing.T) {
	f := newRenderFix(t, nil)
	f.upload(t, "pics", "m.png")
	f.upload(t, "pub", "m.png")
	url := f.sign(t, "pics", map[string]any{"name": "m.png"}, "")
	for _, b := range []string{"pics", "pub"} {
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+b+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": "m.png"}}}, nil); code != http.StatusOK {
			t.Fatalf("delete %s/m.png = %d", b, code)
		}
	}
	for _, tc := range []struct {
		c    *client
		path string
	}{
		{f.svc, "/v1/render/authenticated/pics/m.png?width=100"},
		{f.anon, "/v1/render/public/pub/m.png?width=100"},
		{f.anon, url},
	} {
		resp, body := tc.c.do(http.MethodGet, tc.path, nil, nil)
		if resp.StatusCode != http.StatusNotFound || errCode(body) != "NoSuchKey" {
			t.Errorf("render %s = %d %s, want = 404 NoSuchKey", tc.path, resp.StatusCode, body)
		}
	}
}

// source: src/test/render-routes.test.ts:445, :542
func TestRenderPaths(t *testing.T) {
	f := newRenderFix(t, nil)
	tests := []struct {
		name  string
		c     *client
		path  string
		query string
		want  string
	}{
		{
			"authenticated gravity", f.svc, "/v1/render/authenticated/pics/a.png", "resize=cover&gravity=sm&x_offset=12&y_offset=-4",
			"/public/height:100/width:100/resizing_type:fill/gravity:sm/plain/",
		},
		{
			"public gravity", f.anon, "/v1/render/public/pub/b.png", "resize=cover&gravity=sm&x_offset=12&y_offset=-4",
			"/public/height:100/width:100/resizing_type:fill/gravity:sm/plain/",
		},
		{
			"public focal point", f.anon, "/v1/render/public/pub/b.png", "resize=cover&gravity=fp&x_offset=0.25&y_offset=0.75",
			"/public/height:100/width:100/resizing_type:fill/gravity:fp:0.25:0.75/plain/",
		},
		{
			"format origin", f.anon, "/v1/render/public/pub/b.png", "format=origin",
			"/public/height:100/width:100/resizing_type:fill/plain/",
		},
		{
			"format webp", f.anon, "/v1/render/public/pub/b.png", "format=webp",
			"/public/height:100/width:100/resizing_type:fill/format:webp/plain/",
		},
		{
			"format avif", f.anon, "/v1/render/public/pub/b.png", "format=avif",
			"/public/height:100/width:100/resizing_type:fill/format:avif/plain/",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := tt.c.do(http.MethodGet, tt.path+"?width=100&height=100&"+tt.query, nil, nil)
			if resp.StatusCode != http.StatusOK || body != "IMG" {
				t.Fatalf("render = %d %s", resp.StatusCode, body)
			}
			if path, _ := f.img.last(); !strings.HasPrefix(path, tt.want) {
				t.Errorf("imgproxy path = %q, want prefix %q", path, tt.want)
			}
		})
	}
}

// source: src/test/render-routes.test.ts:566, :612
func TestRenderSigned(t *testing.T) {
	f := newRenderFix(t, nil)
	tests := []struct {
		name, transformations, path, accept string
	}{
		{"contain", "width:100,height:100,resize:contain", "/public/height:100/width:100/resizing_type:fit/plain/", "image/avif,image/webp"},
		{"format origin", "width:100,height:100,format:origin", "/public/height:100/width:100/resizing_type:fill/plain/", ""},
		{"format unset", "width:100,height:100", "/public/height:100/width:100/resizing_type:fill/plain/", "image/avif,image/webp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			url := f.sign(t, "pics", map[string]any{"name": "a.png"}, tt.transformations)
			resp, body := f.anon.do(http.MethodGet, url, nil, map[string]string{"Accept": "image/avif,image/webp"})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("render = %d %s", resp.StatusCode, body)
			}
			path, accept := f.img.last()
			if !strings.HasPrefix(path, tt.path) || accept != tt.accept {
				t.Errorf("imgproxy = %q Accept %q, want = %q Accept %q", path, accept, tt.path, tt.accept)
			}
		})
	}
}

// source: src/test/render-routes.test.ts:664
func TestRenderSignedWithURLSigningJWK(t *testing.T) {
	k := make([]byte, 64)
	_, _ = rand.Read(k)
	jwk := `{"kty":"oct","kid":"qwerty-09876","alg":"HS512","k":"` + base64.RawURLEncoding.EncodeToString(k) + `"}`
	f := newRenderFix(t, nil, func(c *config.Config) { c.AuthURLSigningJWK = jwk })
	url := f.sign(t, "pics", map[string]any{"name": "a.png"}, "width:100,height:100,resize:contain")
	tok := url[strings.Index(url, "token=")+len("token="):]
	raw, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[0])
	if err != nil {
		t.Fatal(err)
	}
	var header struct{ Alg, Kid string }
	if err := json.Unmarshal(raw, &header); err != nil {
		t.Fatal(err)
	}
	if header.Alg != "HS512" || header.Kid != "qwerty-09876" {
		t.Errorf("token header = %+v, want the signing JWK", header)
	}
	if resp, body := f.anon.do(http.MethodGet, url, nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("render = %d %s", resp.StatusCode, body)
	}
	if path, _ := f.img.last(); !strings.HasPrefix(path, "/public/height:100/width:100/resizing_type:fit/plain/") {
		t.Errorf("imgproxy path = %q", path)
	}
}

// source: src/test/render-routes.test.ts:712
func TestRenderRevalidation(t *testing.T) {
	f := newRenderFix(t, nil)
	const path = "/v1/render/public/pub/b.png?width=100&height=100"
	accept := map[string]string{"Accept": "image/avif,image/webp"}
	resp, _ := f.anon.do(http.MethodGet, path, nil, accept)
	etag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("render = %d ETag %q", resp.StatusCode, etag)
	}
	n := f.img.calls()
	resp, body := f.anon.do(http.MethodGet, path, nil, map[string]string{"Accept": accept["Accept"], "If-None-Match": etag})
	if resp.StatusCode != http.StatusNotModified || body != "" || resp.Header.Get("Content-Type") != "" ||
		resp.Header.Get("ETag") != etag || resp.Header.Get("Vary") != "Accept" ||
		resp.Header.Get("X-Transformations") != "height:100,width:100,resizing_type:fill" {
		t.Errorf("revalidation = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	resp, body = f.anon.do(http.MethodGet, path, nil, map[string]string{"Accept": accept["Accept"], "If-Match": `"stale"`, "If-None-Match": etag})
	if resp.StatusCode != http.StatusPreconditionFailed || errCode(body) != "PreconditionFailed" {
		t.Errorf("If-Match = %d %s, want = 412 PreconditionFailed", resp.StatusCode, body)
	}
	if got := f.img.calls(); got != n {
		t.Errorf("imgproxy calls = %d, want = %d", got, n)
	}
}

// source: src/test/render-routes.test.ts:766, :777, :797, :815
func TestRenderRejects(t *testing.T) {
	f := newRenderFix(t, nil)
	upload := signedToken(t, map[string]any{"url": "pics/a.png", "owner": "317eadce-631a-4429-a0bb-f19a7a517b4a", "scope": "upload"})
	other := signedToken(t, map[string]any{"url": "not/the/correct/url-path.png", "transformations": "height:100,width:100,resize:contain", "scope": "download"})
	tests := []struct {
		name, path, code, message string
	}{
		{"malformed jwt", "/v1/render/signed/pics/a.png?token=this%20is%20not%20a%20jwt", "InvalidJWT", ""},
		{"upload token", "/v1/render/signed/pics/a.png?token=" + upload, "InvalidSignature", ""},
		{"other url", "/v1/render/signed/pics/a.png?token=" + other, "InvalidSignature", ""},
		// Upstream's route schema names x_offset; gstor answers with the
		// renderer's message.
		{"focal point without offsets", "/v1/render/public/pub/b.png?gravity=fp", "", "Focal point requires x and y coordinates"},
		{"focal point out of range", "/v1/render/public/pub/b.png?gravity=fp&x_offset=1.1&y_offset=0.5", "", "Focal point requires x and y coordinates"},
		{"unknown gravity", "/v1/render/public/pub/b.png?gravity=obj", "", "gravity"},
		{"format with a newline", "/v1/render/public/pub/b.png?format=avif%0Amalicious", "", "format"},
		{"resize with a newline", "/v1/render/public/pub/b.png?resize=cover%0Amalicious", "", "resize"},
	}
	n := f.img.calls()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp, body := f.anon.do(http.MethodGet, tt.path, nil, nil)
			if resp.StatusCode != http.StatusBadRequest || (tt.code != "" && errCode(body) != tt.code) || !strings.Contains(body, tt.message) {
				t.Errorf("render = %d %s, want = 400 %s %q", resp.StatusCode, body, tt.code, tt.message)
			}
		})
	}
	if got := f.img.calls(); got != n {
		t.Errorf("imgproxy calls = %d, want none", got-n)
	}
}

// source: src/test/render-routes.test.ts:501
func TestRenderAbortsTruncatedBody(t *testing.T) {
	f := newRenderFix(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("partial-body"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	resp, err := http.Get(f.anon.base + "/v1/render/public/pub/b.png?width=100&height=100")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("render = %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if string(body) != "partial-body" || err == nil {
		t.Errorf("body = %q, error = %v, want the partial body and an error", body, err)
	}
}
