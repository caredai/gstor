package app_test

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// benchServer runs a single-tenant server on the file backend.
func benchServer(b *testing.B) string {
	b.Helper()
	if srv == nil {
		b.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(b).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", b.TempDir()
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	cfg.LogLevel = "error"
	a, err := app.New(b.Context(), cfg, nil, app.Options{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(a.Close)
	h, err := a.PublicHandler()
	if err != nil {
		b.Fatal(err)
	}
	hs := httptest.NewServer(h)
	b.Cleanup(hs.Close)
	return hs.URL
}

func benchDo(b *testing.B, method, target, token string, body []byte, header map[string]string) {
	b.Helper()
	req, err := http.NewRequestWithContext(b.Context(), method, target, bytes.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		b.Fatalf("%s %s = %d", method, target, resp.StatusCode)
	}
}

// BenchmarkObjects measures the object data plane and the S3 endpoint
// end to end: HTTP, authorization, metadata in PostgreSQL and bytes on
// the file backend.
func BenchmarkObjects(b *testing.B) {
	base := benchServer(b)
	tok := jwt(b, map[string]any{"role": "service_role"})
	benchDo(b, http.MethodPost, base+"/v1/buckets", tok, []byte(`{"id":"bench"}`), map[string]string{"Content-Type": "application/json"})
	for _, size := range []int{1 << 10, 1 << 20, 16 << 20} {
		data := bytes.Repeat([]byte{'x'}, size)
		name := fmt.Sprintf("size=%dKiB", size>>10)
		benchDo(b, http.MethodPut, base+"/v1/objects/bench/"+name, tok, data, map[string]string{"Content-Type": "application/octet-stream"})
		b.Run("upload/"+name, func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				benchDo(b, http.MethodPut, base+"/v1/objects/bench/"+name, tok, data, map[string]string{"Content-Type": "application/octet-stream"})
			}
		})
		b.Run("download/"+name, func(b *testing.B) {
			b.SetBytes(int64(size))
			b.ReportAllocs()
			for b.Loop() {
				benchDo(b, http.MethodGet, base+"/v1/objects/bench/"+name, tok, nil, nil)
			}
		})
	}
	b.Run("s3/head", func(b *testing.B) {
		c := newS3(base, "AKIDTEST", "secret-key", "")
		b.ReportAllocs()
		for b.Loop() {
			if _, err := c.HeadObject(b.Context(), &s3.HeadObjectInput{Bucket: aws.String("bench"), Key: aws.String("size=1KiB")}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("s3/list", func(b *testing.B) {
		c := newS3(base, "AKIDTEST", "secret-key", "")
		b.ReportAllocs()
		for b.Loop() {
			if _, err := c.ListObjectsV2(b.Context(), &s3.ListObjectsV2Input{Bucket: aws.String("bench")}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
