package app_test

// Ports of src/test/uploader.test.ts: upload size limits enforced on
// streamed bodies.

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

// chunked returns a body of n bytes whose length the client cannot know,
// so it is sent with chunked transfer encoding.
func chunked(n int) io.Reader {
	return io.MultiReader(bytes.NewReader(bytes.Repeat([]byte{0xff}, n)))
}

// multipartChunked returns a multipart form with a file of n bytes, sent
// without a Content-Length.
func multipartChunked(t *testing.T, n int) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", "a.bin")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(bytes.Repeat([]byte{0xff}, n))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return io.MultiReader(&buf), w.FormDataContentType()
}

func TestUploadSizeLimit(t *testing.T) {
	f := newS3Fix(t)
	const limit = 1000
	setup := func(t *testing.T) string {
		t.Helper()
		b := "stream-limit-" + uid()
		if code := f.svc.json(http.MethodPost, "/v1/buckets", map[string]any{"id": b, "file_size_limit": limit}, nil); code != http.StatusOK {
			t.Fatalf("create bucket = %d", code)
		}
		return b
	}
	octet := map[string]string{"Content-Type": "application/octet-stream"}
	signed := func(t *testing.T, b, name string) string {
		t.Helper()
		var up struct {
			SignedURL string `json:"signed_url"`
		}
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+b+"/objects:sign_upload", map[string]any{"name": name}, &up); code != http.StatusOK {
			t.Fatalf("sign upload = %d", code)
		}
		return up.SignedURL
	}
	anon := &client{t: t, base: f.base}
	tooLarge := func(t *testing.T, resp *http.Response, body string) {
		t.Helper()
		if resp.StatusCode != http.StatusRequestEntityTooLarge && resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "EntityTooLarge") {
			t.Errorf("response = %d %s, want = EntityTooLarge", resp.StatusCode, body)
		}
	}
	stored := func(t *testing.T, b, name string) bool {
		t.Helper()
		var n int
		if err := f.db.QueryRow(t.Context(), `SELECT count(*) FROM storage.objects WHERE bucket_id = $1 AND name = $2`, b, name).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n > 0
	}

	// source: src/test/uploader.test.ts:1528
	// source: src/test/uploader.test.ts:1539
	// source: src/test/uploader.test.ts:1633
	t.Run("chunked binary uploads", func(t *testing.T) {
		b := setup(t)
		for _, tc := range []struct {
			name string
			size int
			ok   bool
		}{{"too-large.bin", limit * 10, false}, {"one-over.bin", limit + 1, false}, {"at-limit.bin", limit, true}} {
			resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/"+tc.name, chunked(tc.size), octet)
			if tc.ok {
				if resp.StatusCode != http.StatusOK {
					t.Errorf("%s = %d %s, want = 200", tc.name, resp.StatusCode, body)
				}
				continue
			}
			tooLarge(t, resp, body)
			if stored(t, b, tc.name) {
				t.Errorf("%s stored, want none", tc.name)
			}
		}
	})

	// source: src/test/uploader.test.ts:1545
	// source: src/test/uploader.test.ts:1559
	t.Run("chunked signed uploads", func(t *testing.T) {
		b := setup(t)
		resp, body := anon.do(http.MethodPut, signed(t, b, "signed-too-large.bin"), chunked(limit*10), octet)
		tooLarge(t, resp, body)
		if resp, body := anon.do(http.MethodPut, signed(t, b, "signed-at-limit.bin"), chunked(limit), octet); resp.StatusCode != http.StatusOK {
			t.Errorf("at the limit = %d %s, want = 200", resp.StatusCode, body)
		}
	})

	// source: src/test/uploader.test.ts:1572
	t.Run("a chunked update", func(t *testing.T) {
		b := setup(t)
		if resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/update.bin", chunked(limit), octet); resp.StatusCode != http.StatusOK {
			t.Fatalf("upload = %d %s", resp.StatusCode, body)
		}
		resp, body := f.svc.do(http.MethodPut, "/v1/objects/"+b+"/update.bin", chunked(limit*10), octet)
		tooLarge(t, resp, body)
	})

	// source: src/test/uploader.test.ts:1586
	// source: src/test/uploader.test.ts:1601
	t.Run("multipart uploads without a Content-Length", func(t *testing.T) {
		b := setup(t)
		form, ct := multipartChunked(t, limit*10)
		resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/multipart.bin", form, map[string]string{"Content-Type": ct})
		tooLarge(t, resp, body)
		form, ct = multipartChunked(t, limit*10)
		resp, body = anon.do(http.MethodPut, signed(t, b, "signed-multipart.bin"), form, map[string]string{"Content-Type": ct})
		tooLarge(t, resp, body)
	})

	// source: src/test/uploader.test.ts:1616
	t.Run("a declared Content-Length over the limit", func(t *testing.T) {
		b := setup(t)
		resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/declared.bin", bytes.NewReader(bytes.Repeat([]byte{0xff}, limit*10)), octet)
		tooLarge(t, resp, body)
	})
}
