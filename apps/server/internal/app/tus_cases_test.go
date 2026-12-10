package app_test

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caredai/gstor/apps/server/internal/config"
)

// tusMeta encodes Upload-Metadata for bucket and key.
func tusMeta(bucket, key string) string {
	return "bucketName " + b64(bucket) + ",objectName " + b64(key)
}

func (f *s3fix) setFileSizeLimit(t *testing.T, bucket string, limit int64) {
	t.Helper()
	if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+bucket+"?update_mask=fileSizeLimit", map[string]any{"file_size_limit": limit}, nil); code != http.StatusOK {
		t.Fatalf("set file size limit = %d", code)
	}
}

func TestTUSValidation(t *testing.T) {
	f := newS3Fix(t)
	base := f.base + "/upload/resumable"
	tok := f.svc.token
	offset := map[string]string{"Content-Type": "application/offset+octet-stream"}
	with := func(h map[string]string, kv ...string) map[string]string {
		out := map[string]string{}
		for k, v := range h {
			out[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			out[kv[i]] = kv[i+1]
		}
		return out
	}

	// source: src/test/tus.test.ts:355
	resp := tusDo(t, http.MethodOptions, base, "", nil, map[string]string{"Tus-Resumable": ""})
	if _, err := strconv.ParseInt(resp.Header.Get("Tus-Max-Size"), 10, 64); err != nil || !strings.Contains(resp.Header.Get("Tus-Extension"), "creation-defer-length") {
		t.Errorf("OPTIONS = %v", resp.Header)
	}

	// source: src/test/tus.test.ts:908
	t.Run("a limit lowered to zero refuses new and resumed uploads", func(t *testing.T) {
		b := f.bucket(t, "zero", false)
		f.setFileSizeLimit(t, b, 10)
		meta := tusMeta(b, "pending.txt")
		resp := tusDo(t, http.MethodPost, base, tok, nil, map[string]string{"Upload-Length": "1", "Upload-Metadata": meta})
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST = %d %s", resp.StatusCode, text(resp))
		}
		f.setFileSizeLimit(t, b, 0)
		for name, h := range map[string]map[string]string{
			"declared": {"Upload-Length": "1", "Upload-Metadata": meta},
			"deferred": {"Upload-Defer-Length": "1", "Upload-Metadata": meta},
		} {
			if resp := tusDo(t, http.MethodPost, base, tok, nil, h); resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Errorf("POST %s = %d %s, want = 413", name, resp.StatusCode, text(resp))
			}
		}
		if resp := tusDo(t, http.MethodPatch, loc, tok, []byte("x"), with(offset, "Upload-Offset", "0", "X-Upsert", "true")); resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("PATCH = %d %s, want = 413", resp.StatusCode, text(resp))
		}
		if resp := tusDo(t, http.MethodHead, loc, tok, nil, nil); resp.StatusCode != http.StatusOK || resp.Header.Get("Upload-Offset") != "0" {
			t.Errorf("HEAD = %d %v, want = 200 at 0", resp.StatusCode, resp.Header)
		}
		if resp := tusDo(t, http.MethodDelete, loc, tok, nil, nil); resp.StatusCode != http.StatusNoContent {
			t.Errorf("DELETE = %d, want = 204", resp.StatusCode)
		}
	})

	// source: src/test/tus.test.ts:951
	t.Run("a zero limit accepts an empty upload", func(t *testing.T) {
		b := f.bucket(t, "empty", false)
		f.setFileSizeLimit(t, b, 0)
		for _, tc := range []struct {
			key string
			h   map[string]string
		}{
			{"empty.txt", with(offset, "Upload-Length", "0", "Upload-Metadata", tusMeta(b, "empty.txt"))},
			{"bodyless.txt", map[string]string{"Upload-Length": "0", "Upload-Metadata": tusMeta(b, "bodyless.txt")}},
		} {
			resp := tusDo(t, http.MethodPost, base, tok, nil, tc.h)
			if resp.StatusCode != http.StatusCreated || resp.Header.Get("Tus-Complete") != "1" {
				t.Errorf("POST %s = %d %v", tc.key, resp.StatusCode, resp.Header)
			}
			var info struct {
				Object struct {
					Size string `json:"size"`
				} `json:"object"`
			}
			if code := f.svc.json(http.MethodGet, "/v1/buckets/"+b+"/objects/"+tc.key, nil, &info); code != http.StatusOK {
				t.Errorf("info %s = %d", tc.key, code)
			}
		}
	})

	// source: src/test/tus.test.ts:985
	// source: src/test/tus.test.ts:1032
	// source: src/test/tus.test.ts:1079
	t.Run("limits", func(t *testing.T) {
		b := f.bucket(t, "limited", true)
		f.setFileSizeLimit(t, b, 10<<10)
		up := map[string]string{"X-Upsert": "true"}
		resp := tusDo(t, http.MethodPost, base, tok, nil, with(up, "Upload-Length", "20000", "Upload-Metadata", tusMeta("doesn-exist", "cat.jpeg")))
		if got := text(resp); resp.StatusCode != http.StatusNotFound || got != "Bucket not found" {
			t.Errorf("missing bucket = %d %q, want = 404 Bucket not found", resp.StatusCode, got)
		}
		resp = tusDo(t, http.MethodPost, base, tok, nil, with(up, "Upload-Length", "20000", "Upload-Metadata", tusMeta(b, "cat.jpeg")))
		if got := text(resp); resp.StatusCode != http.StatusRequestEntityTooLarge || got != "Maximum size exceeded\n" {
			t.Errorf("over the bucket limit = %d %q, want = 413 Maximum size exceeded", resp.StatusCode, got)
		}
		resp = tusDo(t, http.MethodPost, base, tok, nil, with(up, "Upload-Defer-Length", "1", "Upload-Metadata", tusMeta(b, "cat.jpeg")))
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("deferred POST = %d %s", resp.StatusCode, text(resp))
		}
		if resp := tusDo(t, http.MethodHead, loc, tok, nil, nil); resp.Header.Get("Upload-Defer-Length") != "1" || resp.Header.Get("Upload-Length") != "" {
			t.Errorf("deferred HEAD = %v", resp.Header)
		}
		resp = tusDo(t, http.MethodPatch, loc, tok, make([]byte, 20000), with(offset, "Upload-Offset", "0", "Upload-Length", "20000"))
		if got := text(resp); resp.StatusCode != http.StatusRequestEntityTooLarge || got != "Maximum size exceeded\n" {
			t.Errorf("deferred over the bucket limit = %d %q, want = 413 Maximum size exceeded", resp.StatusCode, got)
		}
		// A deferred upload declares its length with its last chunk.
		if resp := tusDo(t, http.MethodPatch, loc, tok, []byte("abc"), with(offset, "Upload-Offset", "0")); resp.StatusCode != http.StatusNoContent || resp.Header.Get("Upload-Offset") != "3" {
			t.Fatalf("deferred chunk = %d %s", resp.StatusCode, text(resp))
		}
		resp = tusDo(t, http.MethodPatch, loc, tok, []byte("de"), with(offset, "Upload-Offset", "3", "Upload-Length", "5"))
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Tus-Complete") != "1" {
			t.Fatalf("deferred last chunk = %d %v %s", resp.StatusCode, resp.Header, text(resp))
		}
		if _, body := f.svc.do(http.MethodGet, "/v1/objects/"+b+"/cat.jpeg", nil, nil); body != "abcde" {
			t.Errorf("deferred content = %q, want = abcde", body)
		}
	})

	// source: src/test/tus.test.ts:366
	t.Run("a completed upload stays resumable for an insert-only role", func(t *testing.T) {
		b := f.bucket(t, "insert-only", false)
		role := "tus_insert_" + uid()
		for _, q := range []string{
			`CREATE ROLE "` + role + `" NOLOGIN`,
			`GRANT USAGE ON SCHEMA storage TO "` + role + `"`,
			`GRANT INSERT ON storage.objects TO "` + role + `"`,
			`GRANT "` + role + `" TO CURRENT_USER`,
			`CREATE POLICY "` + role + `_insert" ON storage.objects FOR INSERT TO "` + role + `" WITH CHECK (bucket_id = '` + b + `')`,
		} {
			if _, err := f.db.Exec(t.Context(), q); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
		user := jwt(t, map[string]any{"role": role, "sub": sessionSub})
		resp := tusDo(t, http.MethodPost, base, user, nil, map[string]string{"Upload-Length": "1", "Upload-Metadata": tusMeta(b, "insert-only.txt")})
		loc := resp.Header.Get("Location")
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST = %d %s", resp.StatusCode, text(resp))
		}
		if resp := tusDo(t, http.MethodHead, loc, user, nil, nil); resp.StatusCode != http.StatusOK || resp.Header.Get("Gstor-Object-Version-Id") != "" {
			t.Errorf("partial HEAD = %d %v", resp.StatusCode, resp.Header)
		}
		resp = tusDo(t, http.MethodPatch, loc, user, []byte("x"), with(offset, "Upload-Offset", "0"))
		var id, version string
		if err := f.db.QueryRow(t.Context(), `SELECT id::text, version FROM storage.objects WHERE bucket_id = $1 AND name = 'insert-only.txt'`, b).Scan(&id, &version); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusNoContent || resp.Header.Get("Gstor-Object-Id") != id || resp.Header.Get("Gstor-Object-Version-Id") != version {
			t.Errorf("PATCH = %d %v, want the ids of %s@%s", resp.StatusCode, resp.Header, id, version)
		}
		resp = tusDo(t, http.MethodHead, loc, user, nil, nil)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Upload-Offset") != "1" || resp.Header.Get("Gstor-Object-Id") != "" {
			t.Errorf("completed HEAD = %d %v, want = 200 at 1 without ids", resp.StatusCode, resp.Header)
		}
	})

	// source: src/test/tus.test.ts:1638
	t.Run("refuses a traversal key", func(t *testing.T) {
		b := f.bucket(t, "traversal", false)
		resp := tusDo(t, http.MethodPost, base, tok, nil, map[string]string{"Upload-Length": "1", "Upload-Metadata": tusMeta(b, "../../../escape/x.txt")})
		if got := text(resp); resp.StatusCode != http.StatusBadRequest || !strings.Contains(got, "Invalid key") || resp.Header.Get("Location") != "" {
			t.Errorf("traversal POST = %d %q %v", resp.StatusCode, got, resp.Header)
		}
	})
}

func TestTUSSigned(t *testing.T) {
	f := newS3Fix(t)
	base := f.base + "/upload/resumable"
	b := f.bucket(t, "signed", false)
	user := &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": sessionSub})}
	f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL TO authenticated USING (bucket_id = '`+b+`') WITH CHECK (bucket_id = '`+b+`')`)
	sign := func(c *client, key string, upsert bool) string {
		t.Helper()
		var out struct {
			Token string `json:"token"`
		}
		if code := c.json(http.MethodPost, "/v1/buckets/"+b+"/objects:sign_upload", map[string]any{"name": key, "upsert": upsert}, &out); code != http.StatusOK {
			t.Fatalf("sign upload = %d", code)
		}
		return out.Token
	}
	post := func(target, key, sig string) *http.Response {
		h := map[string]string{
			"Upload-Length": "3", "Content-Type": "application/offset+octet-stream", "Upload-Metadata": tusMeta(b, key) + ",contentType " + b64("text/plain"),
		}
		if sig != "" {
			h["X-Signature"] = sig
		}
		return tusDo(t, http.MethodPost, target, "", []byte("cat"), h)
	}

	// source: src/test/tus.test.ts:1223
	t.Run("honours the owner", func(t *testing.T) {
		if resp := post(base+"/sign", "owned.txt", sign(user, "owned.txt", false)); resp.StatusCode != http.StatusCreated {
			t.Fatalf("signed POST = %d %s", resp.StatusCode, text(resp))
		}
		var owner string
		if err := f.db.QueryRow(t.Context(), `SELECT owner_id FROM storage.objects WHERE bucket_id = $1 AND name = 'owned.txt'`, b).Scan(&owner); err != nil || owner != sessionSub {
			t.Errorf("owner_id = %q, %v, want = %s", owner, err, sessionSub)
		}
	})

	// source: src/test/tus.test.ts:1292
	// source: src/test/tus.test.ts:1347
	// source: src/test/tus.test.ts:1393
	for name, tc := range map[string]struct {
		sig  string
		body string
	}{
		"an expired token": {jwtAt(t, map[string]any{"url": b + "/denied.txt", "scope": "upload"}, time.Now().Add(-time.Hour), 1), ""},
		"an invalid token": {"xxx", ""},
		"no token":         {"", "Missing x-signature header"},
	} {
		resp := post(base+"/sign", "denied.txt", tc.sig)
		if got := text(resp); resp.StatusCode != http.StatusBadRequest || (tc.body != "" && got != tc.body) {
			t.Errorf("signed POST with %s = %d %q, want = 400 %q", name, resp.StatusCode, got, tc.body)
		}
	}

	// source: src/test/tus.test.ts:1436
	t.Run("requires a signature on every route to the signed scope", func(t *testing.T) {
		targets := []string{"/upload/resumable/sign/", "/upload/resumable/%73ign/", "/upload/resumable/sig%6E/", "/upload/%72esumable/%73ign/"}
		for _, p := range targets {
			resp := post(f.base+p, "private.txt", "")
			if got := text(resp); resp.StatusCode != http.StatusBadRequest || got != "Missing x-signature header" {
				t.Errorf("unsigned POST %s = %d %q, want = 400 Missing x-signature header", p, resp.StatusCode, got)
			}
		}
		if v, _ := (&objfix{s3fix: f}).row(t, b, "private.txt"); v != "" {
			t.Fatalf("an unsigned upload created a row")
		}
		tok := sign(f.svc, "private.txt", true)
		for _, p := range []string{targets[1], targets[0]} {
			resp := post(f.base+p, "private.txt", tok)
			if resp.StatusCode != http.StatusCreated || !strings.Contains(resp.Header.Get("Location"), "/upload/resumable/sign/") {
				t.Errorf("signed POST %s = %d %v %s", p, resp.StatusCode, resp.Header, text(resp))
			}
		}
	})
}

// source: src/test/tus.test.ts:1874
// source: src/test/tus.test.ts:1898
// source: src/test/tus-timeout.test.ts:65
func TestTUSBodyIdleTimeout(t *testing.T) {
	const idle = 300 * time.Millisecond
	f := newS3Fix(t, func(c *config.Config) { c.TUSBodyIdleTimeout = idle })
	base := f.base + "/upload/resumable"
	b := f.bucket(t, "idle", false)
	create := func(key string, length int) string {
		t.Helper()
		resp := tusDo(t, http.MethodPost, base, f.svc.token, nil, map[string]string{"Upload-Length": strconv.Itoa(length), "Upload-Metadata": tusMeta(b, key)})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("POST = %d %s", resp.StatusCode, text(resp))
		}
		return resp.Header.Get("Location")
	}
	// patch sends the head of a PATCH and the chunks with a pause before
	// each, then returns the status line.
	patch := func(loc string, length int, pause time.Duration, chunks ...string) string {
		t.Helper()
		u, err := url.Parse(loc)
		if err != nil {
			t.Fatal(err)
		}
		conn, err := net.Dial("tcp", u.Host)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = fmt.Fprintf(conn, "PATCH %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nTus-Resumable: 1.0.0\r\nUpload-Offset: 0\r\n"+
			"Content-Type: application/offset+octet-stream\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", u.RequestURI(), u.Host, f.svc.token, length)
		for _, c := range chunks {
			time.Sleep(pause)
			_, _ = conn.Write([]byte(c))
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return strings.TrimSpace(line)
	}

	// Bytes trickling in under the timeout keep the request alive.
	loc := create("slow.txt", 4)
	if got := patch(loc, 4, idle/2, "a", "b", "c", "d"); !strings.Contains(got, " 204 ") {
		t.Errorf("slow PATCH = %q, want = 204", got)
	}
	// A body that stops is cut off, keeping what arrived.
	loc = create("stalled.txt", 4)
	if got := patch(loc, 4, 0, "ab"); !strings.Contains(got, " 408 ") {
		t.Errorf("stalled PATCH = %q, want = 408", got)
	}
	if resp := tusDo(t, http.MethodHead, loc, f.svc.token, nil, nil); resp.Header.Get("Upload-Offset") != "2" {
		t.Errorf("HEAD after a stall = %v, want offset 2", resp.Header)
	}
}
