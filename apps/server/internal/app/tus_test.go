package app_test

import (
	"bytes"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// tusDo sends a TUS request and returns the response with its body read.
func tusDo(t *testing.T, method, target, token string, body []byte, header map[string]string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Tus-Resumable", "1.0.0")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	return resp
}

func text(resp *http.Response) string {
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

func TestTUS(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.TUSPartSize = 5 << 20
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
	tok := jwt(t, map[string]any{"role": "service_role"})
	svc := &client{t: t, base: hs.URL, token: tok}
	if code := svc.json("POST", "/v1/buckets", map[string]any{"id": "media"}, nil); code != http.StatusOK {
		t.Fatalf("create bucket = %d", code)
	}
	base := hs.URL + "/upload/resumable"

	resp := tusDo(t, http.MethodOptions, base, "", nil, map[string]string{"Tus-Resumable": ""})
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Tus-Version") != "1.0.0" ||
		resp.Header.Get("Tus-Extension") != "creation,creation-with-upload,creation-defer-length,termination,expiration" {
		t.Fatalf("OPTIONS = %d %v", resp.StatusCode, resp.Header)
	}
	if resp := tusDo(t, http.MethodPost, base, tok, nil, map[string]string{"Tus-Resumable": "0.2.2"}); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("POST old version = %d, want = %d", resp.StatusCode, http.StatusPreconditionFailed)
	}
	if resp := tusDo(t, http.MethodPost, base, tok, nil, map[string]string{"Upload-Length": "5"}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST without metadata = %d, want = %d", resp.StatusCode, http.StatusBadRequest)
	}
	if resp := tusDo(t, http.MethodPost, base, "", nil, map[string]string{
		"Upload-Length": "5", "Upload-Metadata": "bucketName " + b64("media") + ",objectName " + b64("x"),
	}); resp.StatusCode < 400 {
		t.Fatalf("POST without a token = %d, want an error", resp.StatusCode)
	}

	// Create, then upload in chunks across a part boundary.
	data := bytes.Repeat([]byte("abcdefgh"), (5<<20)/8+2)
	meta := "bucketName " + b64("media") + ",objectName " + b64("videos/clip.bin") + ",contentType " + b64("video/mp4") +
		",cacheControl " + b64("3600") + ",metadata " + b64(`{"camera":"x100"}`)
	resp = tusDo(t, http.MethodPost, base, tok, nil, map[string]string{
		"Upload-Length": strconv.Itoa(len(data)), "Upload-Metadata": meta,
	})
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(loc, base+"/") || resp.Header.Get("Upload-Expires") == "" {
		t.Fatalf("POST = %d %q %s", resp.StatusCode, loc, text(resp))
	}
	patch := func(offset int, chunk []byte) *http.Response {
		return tusDo(t, http.MethodPatch, loc, tok, chunk, map[string]string{
			"Content-Type": "application/offset+octet-stream", "Upload-Offset": strconv.Itoa(offset),
		})
	}
	if resp := patch(0, data[:3<<20]); resp.StatusCode != http.StatusNoContent || resp.Header.Get("Upload-Offset") != strconv.Itoa(3<<20) {
		t.Fatalf("PATCH 1 = %d %v %s", resp.StatusCode, resp.Header, text(resp))
	}
	if resp := patch(0, data[:1]); resp.StatusCode != http.StatusConflict {
		t.Fatalf("PATCH stale offset = %d, want = %d", resp.StatusCode, http.StatusConflict)
	}
	if resp := tusDo(t, http.MethodPatch, loc, tok, data[:1], map[string]string{"Upload-Offset": "0"}); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("PATCH without content type = %d, want = %d", resp.StatusCode, http.StatusForbidden)
	}
	if resp := patch(3<<20, append(bytes.Clone(data[3<<20:]), 'x')); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("PATCH past the length = %d, want = %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
	resp = tusDo(t, http.MethodHead, loc, tok, nil, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Upload-Offset") != strconv.Itoa(3<<20) ||
		resp.Header.Get("Upload-Length") != strconv.Itoa(len(data)) || resp.Header.Get("Upload-Metadata") != meta ||
		resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD = %d %v", resp.StatusCode, resp.Header)
	}
	resp = patch(3<<20, data[3<<20:])
	if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Upload-Offset") != strconv.Itoa(len(data)) || resp.Header.Get("Gstor-Object-Id") == "" {
		t.Fatalf("PATCH 2 = %d %v %s", resp.StatusCode, resp.Header, text(resp))
	}
	r, body := svc.do("GET", "/v1/objects/media/videos/clip.bin", nil, nil)
	if body != string(data) || r.Header.Get("Content-Type") != "video/mp4" || r.Header.Get("Cache-Control") != "max-age=3600" {
		t.Fatalf("download = %d bytes, %v", len(body), r.Header)
	}
	if resp := tusDo(t, http.MethodHead, loc, tok, nil, nil); resp.StatusCode != http.StatusOK ||
		resp.Header.Get("Upload-Offset") != strconv.Itoa(len(data)) || resp.Header.Get("Upload-Length") != strconv.Itoa(len(data)) ||
		resp.Header.Get("Gstor-Object-Id") == "" {
		t.Fatalf("HEAD after completion = %d %v, want = 200 complete", resp.StatusCode, resp.Header)
	}

	// A second create-only upload of the key is refused; X-Upsert allows it.
	create := map[string]string{"Upload-Length": "4", "Upload-Metadata": "bucketName " + b64("media") + ",objectName " + b64("videos/clip.bin")}
	if resp := tusDo(t, http.MethodPost, base, tok, nil, create); resp.StatusCode != http.StatusConflict {
		t.Fatalf("POST over existing = %d %s, want = %d", resp.StatusCode, text(resp), http.StatusConflict)
	}
	// creation-with-upload completes at once.
	create["X-Upsert"] = "true"
	create["Content-Type"] = "application/offset+octet-stream"
	resp = tusDo(t, http.MethodPost, base, tok, []byte("new!"), create)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Upload-Offset") != "4" || resp.Header.Get("Gstor-Object-Version-Id") == "" {
		t.Fatalf("creation-with-upload = %d %v %s", resp.StatusCode, resp.Header, text(resp))
	}
	if _, body := svc.do("GET", "/v1/objects/media/videos/clip.bin", nil, nil); body != "new!" {
		t.Fatalf("upserted content = %q", body)
	}

	// Termination.
	resp = tusDo(t, http.MethodPost, base, tok, nil, map[string]string{
		"Upload-Length": "10", "Upload-Metadata": "bucketName " + b64("media") + ",objectName " + b64("gone.bin"),
	})
	gone := resp.Header.Get("Location")
	if resp := tusDo(t, http.MethodDelete, gone, tok, nil, nil); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", resp.StatusCode, text(resp))
	}
	if resp := tusDo(t, http.MethodHead, gone, tok, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD after DELETE = %d, want = %d", resp.StatusCode, http.StatusNotFound)
	}
	if resp := tusDo(t, http.MethodHead, base+"/not-an-id", tok, nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("HEAD bad ID = %d, want = %d", resp.StatusCode, http.StatusNotFound)
	}

	// A signed upload, without a JWT.
	var up struct {
		SignedURL string `json:"signed_url"`
	}
	if code := svc.json("POST", "/v1/buckets/media/objects:sign_upload", map[string]any{"name": "signed.txt"}, &up); code != http.StatusOK {
		t.Fatalf("sign upload = %d", code)
	}
	u, err := url.Parse(up.SignedURL)
	if err != nil {
		t.Fatal(err)
	}
	sig := u.Query().Get("token")
	signed := map[string]string{
		"X-Signature": sig, "Upload-Length": "6", "Content-Type": "application/offset+octet-stream",
		"Upload-Metadata": "bucketName " + b64("media") + ",objectName " + b64("signed.txt"),
	}
	resp = tusDo(t, http.MethodPost, base+"/sign", "", []byte("signed"), signed)
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(resp.Header.Get("Location"), base+"/sign/") || resp.Header.Get("Upload-Offset") != "6" {
		t.Fatalf("signed POST = %d %v %s", resp.StatusCode, resp.Header, text(resp))
	}
	if _, body := svc.do("GET", "/v1/objects/media/signed.txt", nil, nil); body != "signed" {
		t.Fatalf("signed content = %q", body)
	}
	signed["Upload-Metadata"] = "bucketName " + b64("media") + ",objectName " + b64("other.txt")
	if resp := tusDo(t, http.MethodPost, base+"/sign", "", []byte("signed"), signed); resp.StatusCode < 400 {
		t.Fatalf("signed POST for another key = %d, want an error", resp.StatusCode)
	}
}
