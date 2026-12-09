package app_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// fakeImgproxy records render requests and answers them with "IMG", or
// with a 404 when the path asks for quality 21, or a 503 for quality 22
// that recovers on retry.
type fakeImgproxy struct {
	mu       sync.Mutex
	paths    []string
	accepts  []string
	failures int
}

func (f *fakeImgproxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.EscapedPath())
	f.accepts = append(f.accepts, r.Header.Get("Accept"))
	f.failures++
	fail := f.failures
	f.mu.Unlock()
	switch {
	case strings.Contains(r.URL.Path, "/quality:21/"):
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Not found"))
		return
	case strings.Contains(r.URL.Path, "/quality:22/") && fail%2 == 1:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/webp")
	_, _ = w.Write([]byte("IMG"))
}

func (f *fakeImgproxy) last() (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paths[len(f.paths)-1], f.accepts[len(f.accepts)-1]
}

func (f *fakeImgproxy) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.paths)
}

func TestRender(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	img := &fakeImgproxy{}
	is := httptest.NewServer(img)
	defer is.Close()
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.FeatureImageTransformation = true
	cfg.FeatureMaxResolution = 12.5
	cfg.TransformImgproxyURL = is.URL
	cfg.TransformLimitMaxSize = 500
	a, err := app.New(ctx, cfg, nil, app.Options{})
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
	for _, b := range []map[string]any{{"id": "pics"}, {"id": "pub", "public": true}} {
		if code := svc.json("POST", "/v1/buckets", b, nil); code != http.StatusOK {
			t.Fatalf("create bucket %v = %d", b["id"], code)
		}
	}
	for _, p := range []string{"/v1/objects/pics/a.png", "/v1/objects/pub/b.png"} {
		if resp, body := svc.do("POST", p, strings.NewReader("png"), map[string]string{"Content-Type": "image/png", "Cache-Control": "max-age=60"}); resp.StatusCode != http.StatusOK {
			t.Fatalf("upload %s = %d %s", p, resp.StatusCode, body)
		}
	}
	if resp, body := svc.do("POST", "/v1/objects/pics/z.png", strings.NewReader("png"), map[string]string{"Content-Type": "image/png", "Content-Encoding": "gzip"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("upload encoded = %d %s", resp.StatusCode, body)
	}

	// An authenticated render with Accept negotiation.
	resp, body := svc.do("GET", "/v1/render/authenticated/pics/a.png?width=100&height=900&resize=contain&download=", nil,
		map[string]string{"Accept": "image/avif,text/html,image/webp"})
	if resp.StatusCode != http.StatusOK || body != "IMG" || resp.Header.Get("Content-Type") != "image/webp" ||
		resp.Header.Get("X-Transformations") != "height:500,width:100,resizing_type:fit" || resp.Header.Get("Vary") != "Accept" ||
		resp.Header.Get("Cache-Control") != "max-age=60" || resp.Header.Get("Content-Disposition") != "attachment;" ||
		!strings.HasPrefix(resp.Header.Get("ETag"), `W/"`) {
		t.Fatalf("render = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	path, accept := img.last()
	if !strings.HasPrefix(path, "/public/height:500/width:100/resizing_type:fit/max_src_resolution:12.5/plain/local:///") || accept != "image/avif,image/webp" {
		t.Errorf("imgproxy request = %q, Accept = %q", path, accept)
	}
	etag := resp.Header.Get("ETag")

	// Conditional requests are answered without imgproxy.
	n := img.calls()
	if resp, _ := svc.do("GET", "/v1/render/authenticated/pics/a.png?width=100&height=900&resize=contain", nil,
		map[string]string{"Accept": "image/avif,image/webp", "If-None-Match": etag}); resp.StatusCode != http.StatusNotModified || resp.Header.Get("ETag") != etag {
		t.Errorf("If-None-Match = %d %v", resp.StatusCode, resp.Header)
	}
	if resp, _ := svc.do("GET", "/v1/render/authenticated/pics/a.png?width=100&height=900&resize=contain", nil,
		map[string]string{"Accept": "image/webp", "If-None-Match": etag}); resp.StatusCode != http.StatusOK {
		t.Errorf("If-None-Match with other formats = %d, want = %d", resp.StatusCode, http.StatusOK)
	}
	if resp, _ := svc.do("GET", "/v1/render/authenticated/pics/a.png?width=10", nil, map[string]string{"If-Match": etag}); resp.StatusCode != http.StatusPreconditionFailed {
		t.Errorf("If-Match = %d, want = %d", resp.StatusCode, http.StatusPreconditionFailed)
	}
	if got := img.calls(); got != n+1 {
		t.Errorf("imgproxy calls = %d, want = %d", got, n+1)
	}

	// format=origin fixes the format: no Accept, no Vary.
	resp, _ = svc.do("GET", "/v1/render/authenticated/pics/a.png?format=origin&quality=80", nil, map[string]string{"Accept": "image/avif"})
	if _, accept := img.last(); resp.StatusCode != http.StatusOK || resp.Header.Get("Vary") != "" || accept != "" {
		t.Errorf("origin render = %d %v, imgproxy Accept = %q", resp.StatusCode, resp.Header, accept)
	}

	// Errors.
	for _, tc := range []struct {
		name, path string
		c          *client
		want       int
	}{
		{"bad width", "/v1/render/authenticated/pics/a.png?width=abc", svc, http.StatusBadRequest},
		{"bad quality", "/v1/render/authenticated/pics/a.png?quality=5", svc, http.StatusBadRequest},
		{"focal point", "/v1/render/authenticated/pics/a.png?gravity=fp&x_offset=2&y_offset=0", svc, http.StatusBadRequest},
		{"missing", "/v1/render/authenticated/pics/none.png", svc, http.StatusNotFound},
		{"anonymous", "/v1/render/authenticated/pics/a.png", anon, http.StatusBadRequest},
		{"content-encoded", "/v1/render/authenticated/pics/z.png", svc, http.StatusBadRequest},
		{"imgproxy 404", "/v1/render/authenticated/pics/a.png?quality=21", svc, http.StatusNotFound},
		{"private via public", "/v1/render/public/pics/a.png", anon, http.StatusNotFound},
	} {
		if resp, body := tc.c.do("GET", tc.path, nil, nil); resp.StatusCode != tc.want {
			t.Errorf("%s: got = %d %s, want = %d", tc.name, resp.StatusCode, body, tc.want)
		}
	}

	// A transient imgproxy failure is retried.
	if resp, body := svc.do("GET", "/v1/render/authenticated/pics/a.png?quality=22", nil, nil); resp.StatusCode != http.StatusOK || body != "IMG" {
		t.Errorf("retried render = %d %q", resp.StatusCode, body)
	}

	// Public render.
	if resp, body := anon.do("GET", "/v1/render/public/pub/b.png?width=20", nil, nil); resp.StatusCode != http.StatusOK || body != "IMG" {
		t.Errorf("public render = %d %q", resp.StatusCode, body)
	}

	// A signed URL with transformations points at the render route, which
	// applies the token's transformations and ignores the query's.
	var signed struct {
		URLs []struct {
			SignedURL string `json:"signed_url"`
		} `json:"urls"`
	}
	if code := svc.json("POST", "/v1/buckets/pics/objects:sign", map[string]any{
		"objects": []map[string]any{{"name": "a.png"}}, "expires_in": 60, "transformations": "width:30,resize:fill,format:origin",
	}, &signed); code != http.StatusOK || len(signed.URLs) != 1 || !strings.HasPrefix(signed.URLs[0].SignedURL, "/v1/render/signed/pics/a.png?token=") {
		t.Fatalf("sign = %d %+v", code, signed)
	}
	resp, body = anon.do("GET", signed.URLs[0].SignedURL+"&width=99", nil, nil)
	if resp.StatusCode != http.StatusOK || body != "IMG" || resp.Header.Get("X-Transformations") != "width:30,resizing_type:force" ||
		resp.Header.Get("Expires") == "" || resp.Header.Get("Cache-Control") != "" {
		t.Errorf("signed render = %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp, _ := anon.do("GET", strings.Replace(signed.URLs[0].SignedURL, "a.png", "b.png", 1), nil, nil); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("signed render of another key = %d, want = %d", resp.StatusCode, http.StatusBadRequest)
	}

	// The feature switch and the rate limit.
	serve := func(cfg config.Config) *client {
		a, err := app.New(ctx, cfg, nil, app.Options{})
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
		return &client{t: t, base: hs.URL}
	}
	off := cfg
	off.FeatureImageTransformation = false
	if resp, body := serve(off).do("GET", "/v1/render/public/pub/b.png", nil, nil); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "FeatureNotEnabled") {
		t.Errorf("render without the feature = %d %s", resp.StatusCode, body)
	}
	limited := cfg
	limited.RateLimitRenderPerSecond, limited.RateLimitRenderBurst = 0.5, 1
	lc := serve(limited)
	if resp, _ := lc.do("GET", "/v1/render/public/pub/b.png", nil, nil); resp.StatusCode != http.StatusOK {
		t.Errorf("first limited render = %d", resp.StatusCode)
	}
	if resp, body := lc.do("GET", "/v1/render/public/pub/b.png", nil, nil); resp.StatusCode != http.StatusTooManyRequests ||
		!strings.Contains(body, "Rate limit exceeded, retry in 2 seconds") {
		t.Errorf("second limited render = %d %s", resp.StatusCode, body)
	}
}
