package app_test

// Ports of src/test/object.test.ts copy cases against the object
// management API.

import (
	"net/http"
	"strings"
	"testing"
)

func TestObjectCopyMetadata(t *testing.T) {
	f := newS3Fix(t)
	b := f.bucket(t, "copy", false)
	if resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/src.txt", strings.NewReader("hello"), map[string]string{
		"Content-Type": "text/plain", "Cache-Control": "max-age=60", "X-Metadata": `eyJ0YWciOiJhIn0=`,
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("upload = %d %s", resp.StatusCode, body)
	}
	type object struct {
		ContentType  string         `json:"content_type"`
		CacheControl string         `json:"cache_control"`
		UserMetadata map[string]any `json:"user_metadata"`
	}
	cp := func(t *testing.T, in map[string]any) object {
		t.Helper()
		in["name"] = "src.txt"
		var out struct {
			Object object `json:"object"`
		}
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+b+"/objects:copy", in, &out); code != http.StatusOK {
			t.Fatalf("copy %v = %d", in, code)
		}
		return out.Object
	}

	// source: src/http/routes/object/copyObject.ts:89
	t.Run("keeps the source metadata by default", func(t *testing.T) {
		got := cp(t, map[string]any{"destination_name": "default.txt"})
		if got.ContentType != "text/plain" || got.CacheControl != "max-age=60" || got.UserMetadata["tag"] != "a" {
			t.Errorf("copy = %+v, want the source metadata", got)
		}
	})

	// source: src/test/object.test.ts:2003
	// source: src/test/object.test.ts:2030
	t.Run("replaces only the fields set without copy_metadata", func(t *testing.T) {
		got := cp(t, map[string]any{"destination_name": "replaced.txt", "copy_metadata": false, "content_type": "text/csv"})
		if got.ContentType != "text/csv" || got.CacheControl != "max-age=60" || len(got.UserMetadata) != 0 {
			t.Errorf("copy = %+v, want the request's content type and the source's Cache-Control, no user metadata", got)
		}
	})
}
