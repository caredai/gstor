package app_test

// Ports of src/test/object.test.ts against the object data plane
// (/v1/objects, /v1/public, /v1/signed, /v1/upload/signed) and the object
// management API. Upstream answers every error with 400 and the real
// status in the body; gstor answers with the real status.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/caredai/gstor/apps/server/internal/config"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/storage"
)

// errCode returns the code of a JSON error body.
func errCode(body string) string {
	var e struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(body), &e)
	return e.Code
}

type uploaded struct {
	Name         string         `json:"name"`
	Version      string         `json:"version"`
	ContentType  string         `json:"content_type"`
	CacheControl string         `json:"cache_control"`
	UserMetadata map[string]any `json:"user_metadata"`
}

// upload sends body to bucket/key as c and decodes the object it returns.
func (f *objfix) upload(t *testing.T, c *client, method, bucket, key string, body io.Reader, h map[string]string) (int, uploaded, string) {
	t.Helper()
	resp, b := c.do(method, "/v1/objects/"+bucket+"/"+key, body, h)
	var o uploaded
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal([]byte(b), &o); err != nil {
			t.Fatalf("upload response %q: %v", b, err)
		}
	}
	return resp.StatusCode, o, b
}

// row returns the version and user metadata of the current row of key, or
// "" when there is none.
func (f *objfix) row(t *testing.T, bucket, key string) (version string, um map[string]any) {
	t.Helper()
	rows, err := f.db.Query(t.Context(), `SELECT version, user_metadata FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL`, bucket, key)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := rows.Scan(&version, &um); err != nil {
			t.Fatal(err)
		}
	}
	return version, um
}

func meta(v any) string {
	b, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(b)
}

func TestObjectReads(t *testing.T) {
	f := newObjFix(t)
	key := "/v1/objects/" + f.priv + "/authenticated/casestudy.png"
	info := "/v1/buckets/" + f.priv + "/objects/authenticated/casestudy.png"
	version, _ := f.row(t, f.priv, "authenticated/casestudy.png")

	// source: src/test/object.test.ts:177
	// source: src/test/object.test.ts:192
	// source: src/test/object.test.ts:229
	// source: src/test/object.test.ts:244
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		resp, body := f.user.do(method, key, nil, nil)
		if resp.StatusCode != http.StatusOK || resp.Header.Get("ETag") == "" || resp.Header.Get("Last-Modified") == "" ||
			resp.Header.Get("X-Robots-Tag") != "none" || resp.Header.Get("Cache-Control") != "no-cache" || resp.Header.Get("Content-Length") != "9" {
			t.Errorf("authenticated %s = %d %v", method, resp.StatusCode, resp.Header)
		}
		if method == http.MethodGet && body != "casestudy" {
			t.Errorf("authenticated GET body = %q", body)
		}
	}

	// source: src/test/object.test.ts:206
	t.Run("forwards conditional headers", func(t *testing.T) {
		resp, _ := f.user.do(http.MethodGet, key, nil, nil)
		resp, _ = f.user.do(http.MethodGet, key, nil, map[string]string{"If-None-Match": resp.Header.Get("ETag")})
		if resp.StatusCode != http.StatusNotModified {
			t.Errorf("If-None-Match = %d, want = 304", resp.StatusCode)
		}
		resp, _ = f.user.do(http.MethodGet, key, nil, map[string]string{"If-Modified-Since": time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)})
		if resp.StatusCode != http.StatusNotModified {
			t.Errorf("If-Modified-Since = %d, want = 304", resp.StatusCode)
		}
	})

	// source: src/test/object.test.ts:475
	// source: src/test/object.test.ts:491
	t.Run("forces a download", func(t *testing.T) {
		for q, want := range map[string]string{
			"?download":              "attachment;",
			"?download=testname.png": "attachment; filename=testname.png; filename*=UTF-8''testname.png",
		} {
			if resp, _ := f.user.do(http.MethodGet, key+q, nil, nil); resp.Header.Get("Content-Disposition") != want {
				t.Errorf("%s Content-Disposition = %q, want = %q", q, resp.Header.Get("Content-Disposition"), want)
			}
		}
	})

	// source: src/test/object.test.ts:259
	// source: src/test/object.test.ts:278
	// source: src/test/object.test.ts:314
	// source: src/test/object.test.ts:331
	// source: src/test/object.test.ts:366
	// source: src/test/object.test.ts:383
	// source: src/test/object.test.ts:423
	// source: src/test/object.test.ts:437
	// source: src/test/object.test.ts:445
	// source: src/test/object.test.ts:460
	// source: src/test/object.test.ts:507
	// source: src/test/object.test.ts:519
	// source: src/test/object.test.ts:531
	// source: src/test/object.test.ts:540
	// source: src/test/object.test.ts:549
	// source: src/test/object.test.ts:561
	for _, tc := range []struct {
		name   string
		c      *client
		method string
		path   string
		status int
		code   string
	}{
		{"by version", f.user, http.MethodGet, key + "?version=" + version, http.StatusOK, ""},
		{"by a missing version", f.user, http.MethodGet, key + "?version=does-not-exist", http.StatusNotFound, "NoSuchKey"},
		{"info by version", f.user, http.MethodGet, info + "?version=" + version, http.StatusOK, ""},
		{"info by a missing version", f.user, http.MethodGet, info + "?version=does-not-exist", http.StatusNotFound, ""},
		{"info of a missing object", f.user, http.MethodGet, "/v1/buckets/" + f.priv + "/objects/authenticated/notfound-info.png", http.StatusNotFound, ""},
		{"info without a JWT", f.none, http.MethodGet, info, http.StatusBadRequest, ""},
		{"HEAD without a JWT", f.none, http.MethodHead, key, http.StatusBadRequest, ""},
		{"public HEAD", f.none, http.MethodHead, "/v1/public/" + f.pub + "/favicon.ico", http.StatusOK, ""},
		{"public by a missing version", f.none, http.MethodGet, "/v1/public/" + f.pub + "/favicon.ico?version=does-not-exist", http.StatusNotFound, "NoSuchKey"},
		{"public of a private bucket", f.none, http.MethodGet, "/v1/public/" + f.priv + "/authenticated/casestudy.png", http.StatusNotFound, ""},
		{"anon", f.anon, http.MethodGet, key, http.StatusNotFound, "NoSuchKey"},
		{"no JWT", f.none, http.MethodGet, key, http.StatusBadRequest, "InvalidJWT"},
		{"a missing object", f.anon, http.MethodGet, "/v1/objects/" + f.priv + "/authenticated/notfound", http.StatusNotFound, "NoSuchKey"},
		{"a missing bucket", f.anon, http.MethodGet, "/v1/objects/notfound/authenticated/casestudy.png", http.StatusNotFound, "NoSuchKey"},
	} {
		resp, body := tc.c.do(tc.method, tc.path, nil, nil)
		if resp.StatusCode != tc.status || (tc.code != "" && errCode(body) != tc.code) {
			t.Errorf("%s = %d %s, want = %d %s", tc.name, resp.StatusCode, body, tc.status, tc.code)
		}
	}

	// source: src/test/object.test.ts:3656
	t.Run("a current delete marker reads as missing", func(t *testing.T) {
		b := f.versionedBucket(t, "marker")
		f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL USING (bucket_id = '`+b+`')`)
		f.seed(t, b, "gone.png", "image/png", "gone")
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+b+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": "gone.png"}}}, nil); code != http.StatusOK {
			t.Fatalf("delete = %d", code)
		}
		if _, err := f.db.Exec(t.Context(), `UPDATE storage.buckets SET public = true WHERE id = $1`, b); err != nil {
			t.Fatal(err)
		}
		tok := jwt(t, map[string]any{"url": b + "/gone.png", "scope": "download"})
		for _, r := range []struct {
			c      *client
			method string
			path   string
		}{
			{f.user, http.MethodGet, "/v1/objects/" + b + "/gone.png"},
			{f.user, http.MethodHead, "/v1/objects/" + b + "/gone.png"},
			{f.user, http.MethodGet, "/v1/buckets/" + b + "/objects/gone.png"},
			{f.none, http.MethodGet, "/v1/signed/" + b + "/gone.png?token=" + tok},
			{f.none, http.MethodGet, "/v1/public/" + b + "/gone.png"},
		} {
			if resp, body := r.c.do(r.method, r.path, nil, nil); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s = %d %s, want = 404", r.method, r.path, resp.StatusCode, body)
			}
		}
	})
}

func TestObjectUploads(t *testing.T) {
	f := newObjFix(t)
	png := map[string]string{"Content-Type": "image/png"}
	limited := f.bucket(t, "public-limit", true)
	if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+limited+"?update_mask=allowedMimeTypes,fileSizeLimit",
		map[string]any{"allowed_mime_types": []string{"image/jpeg"}, "file_size_limit": 10}, nil); code != http.StatusOK {
		t.Fatalf("limit bucket = %d", code)
	}

	// source: src/test/object.test.ts:579
	// source: src/test/object.test.ts:609
	// source: src/test/object.test.ts:635
	// source: src/test/object.test.ts:649
	// source: src/test/object.test.ts:666
	// source: src/test/object.test.ts:1054
	// source: src/test/object.test.ts:1100
	// source: src/test/object.test.ts:1167
	// source: src/test/object.test.ts:1200
	// source: src/test/object.test.ts:1228
	// source: src/test/object.test.ts:1247
	// source: src/test/object.test.ts:1267
	// source: src/test/object.test.ts:1287
	// source: src/test/object.test.ts:1392
	// source: src/test/object.test.ts:1465
	// source: src/test/object.test.ts:1494
	// source: src/test/object.test.ts:1513
	// source: src/test/object.test.ts:1527
	// source: src/test/object.test.ts:1545
	// source: src/test/object.test.ts:1568
	// source: src/test/object.test.ts:1658
	// source: src/test/object.test.ts:1678
	// source: src/test/object.test.ts:1697
	// source: src/test/object.test.ts:1717
	upsert := map[string]string{"Content-Type": "image/png", "X-Upsert": "true"}
	for _, tc := range []struct {
		name   string
		c      *client
		method string
		bucket string
		key    string
		h      map[string]string
		status int
		code   string
	}{
		{"authenticated", f.user, http.MethodPost, f.priv, "authenticated/casestudy1.png", png, http.StatusOK, ""},
		{"authenticated update", f.user, http.MethodPut, f.priv, "authenticated/casestudy.png", png, http.StatusOK, ""},
		{"anon", f.anon, http.MethodPost, f.priv, "authenticated/casestudy.png", upsert, http.StatusForbidden, "AccessDenied"},
		{"anon update", f.anon, http.MethodPut, f.priv, "authenticated/casestudy.png", png, http.StatusForbidden, "AccessDenied"},
		{"no JWT", f.none, http.MethodPost, f.priv, "authenticated/casestudy.png", png, http.StatusBadRequest, "InvalidJWT"},
		{"no JWT update", f.none, http.MethodPut, f.priv, "authenticated/casestudy.png", png, http.StatusBadRequest, "InvalidJWT"},
		{"a missing bucket", f.anon, http.MethodPost, "notfound", "authenticated/casestudy.png", png, http.StatusNotFound, "NoSuchBucket"},
		{"update in a missing bucket", f.user, http.MethodPut, "notfound", "authenticated/notfound.jpg", png, http.StatusNotFound, "NoSuchBucket"},
		{"a duplicate", f.anon, http.MethodPost, f.priv, "public/sadcat-upload23.png", png, http.StatusConflict, "KeyAlreadyExists"},
		{"an upsert of a duplicate", f.anon, http.MethodPost, f.priv, "public/sadcat-upload23.png", upsert, http.StatusOK, ""},
		{"no file name", f.anon, http.MethodPost, f.priv, "", png, http.StatusBadRequest, "InvalidKey"},
	} {
		code, _, body := f.upload(t, tc.c, tc.method, tc.bucket, tc.key, strings.NewReader("x"), tc.h)
		if code != tc.status || (tc.code != "" && errCode(body) != tc.code) {
			t.Errorf("%s = %d %s, want = %d %s", tc.name, code, body, tc.status, tc.code)
		}
	}

	// source: src/test/object.test.ts:579
	t.Run("returns the stored object", func(t *testing.T) {
		code, o, body := f.upload(t, f.user, http.MethodPost, f.priv, "authenticated/casestudy2.png", strings.NewReader("x"), png)
		if v, _ := f.row(t, f.priv, "authenticated/casestudy2.png"); code != http.StatusOK || o.Version != v || o.Name != "authenticated/casestudy2.png" {
			t.Errorf("upload = %d %s, want the row of version %s", code, body, v)
		}
	})

	// source: src/test/object.test.ts:683
	// source: src/test/object.test.ts:701
	// source: src/test/object.test.ts:725
	// source: src/test/object.test.ts:854
	// source: src/test/object.test.ts:873
	// source: src/test/object.test.ts:891
	// source: src/test/object.test.ts:916
	// source: src/test/object.test.ts:941
	// source: src/test/object.test.ts:1004
	// source: src/test/object.test.ts:1029
	jpeg := map[string]string{"Content-Type": "image/jpeg", "X-Upsert": "true"}
	formBody := func(fields map[string]string) (io.Reader, map[string]string) {
		r, ct := multipartForm(t, []byte("cat"), fields)
		return r, map[string]string{"Content-Type": ct, "X-Upsert": "true"}
	}
	pngForm, pngFormH := formBody(map[string]string{"contentType": "image/png"})
	jpegForm, jpegFormH := formBody(map[string]string{"contentType": "image/jpeg"})
	for _, tc := range []struct {
		name   string
		key    string
		body   io.Reader
		h      map[string]string
		status int
		msg    string
	}{
		{"within the size limit", "sadcat-upload25.png", strings.NewReader("small"), jpeg, http.StatusOK, ""},
		{"over the size limit", "sadcat-upload23.png", strings.NewReader("larger than ten bytes"), jpeg, http.StatusRequestEntityTooLarge, "The object exceeded the maximum allowed size"},
		{"an allowed mime type", "sadcat-upload24.png", jpegForm, jpegFormH, http.StatusOK, ""},
		{"an empty folder", "nested/.emptyFolderPlaceholder", strings.NewReader(""), map[string]string{"Content-Type": "application/octet-stream", "X-Upsert": "true"}, http.StatusOK, ""},
		{"a non-empty folder", "nested-2/.emptyFolderPlaceholder", strings.NewReader("x"), map[string]string{"Content-Type": "application/octet-stream", "X-Upsert": "true"}, http.StatusRequestEntityTooLarge, "The object exceeded the maximum allowed size"},
		{"a binary of a disallowed type", "sadcat-upload23.png", strings.NewReader("x"), map[string]string{"Content-Type": "image/png", "X-Upsert": "true"}, http.StatusUnsupportedMediaType, "mime type image/png is not supported"},
		{"a form of a disallowed type", "sadcat-upload23.png", pngForm, pngFormH, http.StatusUnsupportedMediaType, "mime type image/png is not supported"},
		{"a malformed type", "sadcat-upload23.png", strings.NewReader("x"), map[string]string{"Content-Type": "thisisnotarealmimetype"}, http.StatusUnsupportedMediaType, "Invalid Content-Type header"},
		{"a type with a tab", "sadcat-upload23.png", strings.NewReader("x"), map[string]string{"Content-Type": "image/\tjpg"}, http.StatusUnsupportedMediaType, "Invalid Content-Type header"},
	} {
		code, _, body := f.upload(t, f.svc, http.MethodPost, limited, tc.key, tc.body, tc.h)
		if code != tc.status || (tc.msg != "" && !strings.Contains(body, tc.msg)) {
			t.Errorf("%s = %d %s, want = %d %q", tc.name, code, body, tc.status, tc.msg)
		}
	}
	// The malformed type is refused on any bucket.
	if code, _, body := f.upload(t, f.svc, http.MethodPost, f.priv, "malformed.png", strings.NewReader("x"), map[string]string{"Content-Type": "thisisnotarealmimetype"}); code != http.StatusUnsupportedMediaType || errCode(body) != "InvalidMimeType" {
		t.Errorf("malformed type on an unlimited bucket = %d %s, want = 415 InvalidMimeType", code, body)
	}

	// source: src/test/object.test.ts:744
	// source: src/test/object.test.ts:780
	// source: src/test/object.test.ts:814
	// source: src/test/object.test.ts:1600
	t.Run("user metadata", func(t *testing.T) {
		want := map[string]any{"test1": "test1", "test2": "test2"}
		r, h := formBody(map[string]string{"metadata": `{"test1":"test1","test2":"test2"}`})
		if code, _, body := f.upload(t, f.svc, http.MethodPost, f.priv, "sadcat-upload3012.png", r, h); code != http.StatusOK {
			t.Fatalf("form upload = %d %s", code, body)
		}
		if _, um := f.row(t, f.priv, "sadcat-upload3012.png"); fmt.Sprint(um) != fmt.Sprint(want) {
			t.Errorf("form user metadata = %v, want = %v", um, want)
		}
		if code, _, body := f.upload(t, f.svc, http.MethodPost, f.priv, "sadcat-upload3018.png", strings.NewReader("x"),
			map[string]string{"Content-Type": "image/jpeg", "X-Metadata": meta(want)}); code != http.StatusOK {
			t.Fatalf("binary upload = %d %s", code, body)
		}
		var got struct {
			Object uploaded `json:"object"`
		}
		if code := f.svc.json(http.MethodGet, "/v1/buckets/"+f.priv+"/objects/sadcat-upload3018.png", nil, &got); code != http.StatusOK ||
			fmt.Sprint(got.Object.UserMetadata) != fmt.Sprint(want) {
			t.Errorf("info = %d %+v, want user metadata %v", code, got.Object, want)
		}
		replaced := map[string]any{"fresh": "present", "keep": true}
		if code, _, body := f.upload(t, f.svc, http.MethodPut, f.priv, "sadcat-upload3018.png", strings.NewReader("x"),
			map[string]string{"Content-Type": "image/jpeg", "X-Metadata": meta(replaced)}); code != http.StatusOK {
			t.Fatalf("update = %d %s", code, body)
		}
		if _, um := f.row(t, f.priv, "sadcat-upload3018.png"); fmt.Sprint(um) != fmt.Sprint(replaced) {
			t.Errorf("updated user metadata = %v, want = %v", um, replaced)
		}
	})

	// source: src/test/object.test.ts:1071
	// source: src/test/object.test.ts:1308
	// source: src/test/object.test.ts:1338
	t.Run("server upload limit", func(t *testing.T) {
		small := newS3Fix(t, func(c *config.Config) { c.UploadFileSizeLimit = 1 })
		b := small.bucket(t, "limit", true)
		for name, h := range map[string]map[string]string{
			"binary":                 {"Content-Type": "image/jpeg"},
			"spoofed decoded length": {"Content-Type": "image/jpeg", "X-Amz-Decoded-Content-Length": "1"},
		} {
			resp, body := small.svc.do(http.MethodPost, "/v1/objects/"+b+"/public/sadcat.jpg", strings.NewReader("sadcat"), h)
			if resp.StatusCode != http.StatusRequestEntityTooLarge || errCode(body) != "EntityTooLarge" {
				t.Errorf("%s = %d %s, want = 413 EntityTooLarge", name, resp.StatusCode, body)
			}
		}
		r, ct := multipartForm(t, []byte("sadcat"), nil)
		if resp, body := small.svc.do(http.MethodPost, "/v1/objects/"+b+"/public/sadcat55.jpg", r, map[string]string{"Content-Type": ct}); resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("form = %d %s, want = 413", resp.StatusCode, body)
		}
	})

	// source: src/test/object.test.ts:5535
	// source: src/test/object.test.ts:5559
	// source: src/test/object.test.ts:5584
	// source: src/test/object.test.ts:5631
	t.Run("X-Robots-Tag", func(t *testing.T) {
		robots := func(key string) string {
			resp, _ := f.svc.do(http.MethodGet, "/v1/objects/"+f.priv+"/"+key, nil, nil)
			return resp.Header.Get("X-Robots-Tag")
		}
		f.seed(t, f.priv, "robots-1.txt", "text/plain", "test")
		if got := robots("robots-1.txt"); got != "none" {
			t.Errorf("default X-Robots-Tag = %q, want = none", got)
		}
		for _, v := range []string{"all", "max-snippet: 10, notranslate", "nofollow"} {
			if code, _, body := f.upload(t, f.svc, http.MethodPost, f.priv, "robots-2.txt", strings.NewReader("test"),
				map[string]string{"Content-Type": "text/plain", "X-Upsert": "true", "X-Robots-Tag": v}); code != http.StatusOK {
				t.Fatalf("upload with %q = %d %s", v, code, body)
			}
			if got := robots("robots-2.txt"); got != v {
				t.Errorf("X-Robots-Tag = %q, want = %q", got, v)
			}
		}
		code, _, body := f.upload(t, f.svc, http.MethodPost, f.priv, "robots-3.txt", strings.NewReader("test"),
			map[string]string{"Content-Type": "text/plain", "X-Robots-Tag": "invalidrule"})
		if code != http.StatusBadRequest || !strings.Contains(body, `Invalid X-Robots-Tag rule: \"invalidrule\"`) {
			t.Errorf("invalid X-Robots-Tag = %d %s, want = 400", code, body)
		}
	})
}

// failBackend fails every Put.
type failBackend struct{ core.Backend }

func (failBackend) Put(context.Context, naming.Location, io.Reader, core.PutOptions) (core.ObjectMetadata, error) {
	return core.ObjectMetadata{}, errors.New("Unknown error")
}

// source: src/test/object.test.ts:1117
// source: src/test/object.test.ts:1413
func TestObjectUploadBackendFailure(t *testing.T) {
	f := newObjFix(t)
	env := f.app.Env()
	tn, err := env.Tenants.Tenant(t.Context(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	svc := storage.New(tn.DB.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleService}}), failBackend{env.Backend}, tn.Tenant, env.Storage)
	_, err = svc.Upload(t.Context(), storage.UploadRequest{
		BucketID: f.priv, Name: "public/should-not-insert/sadcat.jpg", Body: strings.NewReader("cat"), Size: 3,
		ContentType: "image/jpeg", UploadType: core.UploadStandard,
	})
	if err == nil {
		t.Fatal("Upload() through a failing backend succeeded")
	}
	if v, _ := f.row(t, f.priv, "public/should-not-insert/sadcat.jpg"); v != "" {
		t.Errorf("row of a failed upload = %s, want none", v)
	}
}

func TestObjectCopyMoveDelete(t *testing.T) {
	f := newObjFix(t)
	other := f.bucket(t, "bucket3", false)
	f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL TO authenticated
		USING (bucket_id = '`+other+`' AND (storage.foldername(name))[1] = 'authenticated')
		WITH CHECK (bucket_id = '`+other+`' AND (storage.foldername(name))[1] = 'authenticated')`)
	for _, k := range []string{"move-orig.png", "move-orig-2.png", "move-orig-3.png", "move-orig-4.png", "move-orig-5.png", "delete.png", "delete-2.png", "delete-3.png"} {
		f.seed(t, f.priv, "authenticated/"+k, "image/png", k)
	}
	type obj struct {
		Object uploaded `json:"object"`
	}
	call := func(t *testing.T, c *client, op string, in map[string]any) (int, string) {
		t.Helper()
		b, _ := json.Marshal(in)
		resp, body := c.do(http.MethodPost, "/v1/buckets/"+f.priv+"/objects:"+op, strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
		return resp.StatusCode, body
	}

	// source: src/test/object.test.ts:1855
	// source: src/test/object.test.ts:1874
	// source: src/test/object.test.ts:2109
	// source: src/test/object.test.ts:2126
	// source: src/test/object.test.ts:2143
	// source: src/test/object.test.ts:2157
	// source: src/test/object.test.ts:2174
	// source: src/test/object.test.ts:2236
	// source: src/test/object.test.ts:3733
	// source: src/test/object.test.ts:3752
	// source: src/test/object.test.ts:3820
	// source: src/test/object.test.ts:3839
	// source: src/test/object.test.ts:3857
	// source: src/test/object.test.ts:3872
	// source: src/test/object.test.ts:3890
	// source: src/test/object.test.ts:3908
	// source: src/test/object.test.ts:4074
	for _, tc := range []struct {
		name   string
		c      *client
		op     string
		in     map[string]any
		status int
	}{
		{"copy", f.user, "copy", map[string]any{"name": "authenticated/casestudy.png", "destination_name": "authenticated/casestudy11.png"}, http.StatusOK},
		{"copy across buckets", f.user, "copy", map[string]any{"name": "authenticated/casestudy.png", "destination_bucket_id": other, "destination_name": "authenticated/casestudy11.png"}, http.StatusOK},
		{"copy across buckets denied by RLS", f.user, "copy", map[string]any{"name": "authenticated/casestudy.png", "destination_bucket_id": other, "destination_name": "somekey/casestudy11.png"}, http.StatusForbidden},
		{"copy as anon", f.anon, "copy", map[string]any{"name": "authenticated/casestudy.png", "destination_name": "authenticated/casestudy12.png"}, http.StatusNotFound},
		{"copy without a JWT", f.none, "copy", map[string]any{"name": "authenticated/casestudy.png", "destination_name": "authenticated/casestudy12.png"}, http.StatusBadRequest},
		{"copy a missing key", f.user, "copy", map[string]any{"name": "authenticated/notfound.png", "destination_name": "authenticated/casestudy12.png"}, http.StatusNotFound},
		{"copy a missing version", f.user, "copy", map[string]any{"name": "authenticated/casestudy.png", "version": "does-not-exist", "destination_name": "authenticated/casestudy13.png"}, http.StatusNotFound},
		{"move", f.user, "move", map[string]any{"name": "authenticated/move-orig.png", "destination_name": "authenticated/move-new.png"}, http.StatusOK},
		{"move across buckets", f.user, "move", map[string]any{"name": "authenticated/move-orig-4.png", "destination_bucket_id": other, "destination_name": "authenticated/move-new.png"}, http.StatusOK},
		{"move across buckets denied by RLS", f.user, "move", map[string]any{"name": "authenticated/move-orig-5.png", "destination_bucket_id": other, "destination_name": "somekey/move-new.png"}, http.StatusForbidden},
		{"move as anon", f.anon, "move", map[string]any{"name": "authenticated/move-orig-2.png", "destination_name": "authenticated/move-new-2.png"}, http.StatusNotFound},
		{"move without a JWT", f.none, "move", map[string]any{"name": "authenticated/move-orig-2.png", "destination_name": "authenticated/move-new-2.png"}, http.StatusBadRequest},
		{"move a missing key", f.user, "move", map[string]any{"name": "authenticated/notfound.png", "destination_name": "authenticated/move-new-2.png"}, http.StatusNotFound},
		{"move onto an existing key", f.user, "move", map[string]any{"name": "authenticated/move-orig-2.png", "destination_name": "authenticated/move-orig-3.png"}, http.StatusConflict},
		{"move a missing version", f.user, "move", map[string]any{"name": "authenticated/move-orig-2.png", "version": "does-not-exist", "destination_name": "authenticated/move-new-3.png"}, http.StatusNotFound},
	} {
		if code, body := call(t, tc.c, tc.op, tc.in); code != tc.status {
			t.Errorf("%s = %d %s, want = %d", tc.name, code, body, tc.status)
		}
	}
	resp, _ := f.svc.do(http.MethodPost, "/v1/buckets/notfound/objects:copy", strings.NewReader(`{"name":"authenticated/casestudy.png","destination_name":"x.png"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("copy from a missing bucket = %d, want = 404", resp.StatusCode)
	}
	resp, _ = f.user.do(http.MethodPost, "/v1/buckets/notfound/objects:move", strings.NewReader(`{"name":"authenticated/casestudy.png","destination_name":"x.png"}`), map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("move in a missing bucket = %d, want = 404", resp.StatusCode)
	}
	if v, _ := f.row(t, f.priv, "authenticated/move-orig-3.png"); v == "" {
		t.Errorf("a refused move replaced its destination")
	}

	// source: src/test/object.test.ts:1936
	t.Run("copies onto itself replacing the metadata", func(t *testing.T) {
		f.seed(t, f.priv, "authenticated/casestudy-2349.png", "image/png", "x")
		b, _ := json.Marshal(map[string]any{
			"name": "authenticated/casestudy-2349.png", "destination_name": "authenticated/casestudy-2349.png", "upsert": true,
			"copy_metadata": false, "cache_control": "max-age=999", "content_type": "image/gif", "user_metadata": map[string]any{"newMetadata": "test1"},
		})
		resp, body := f.user.do(http.MethodPost, "/v1/buckets/"+f.priv+"/objects:copy", strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
		var out obj
		_ = json.Unmarshal([]byte(body), &out)
		if resp.StatusCode != http.StatusOK || out.Object.CacheControl != "max-age=999" || out.Object.ContentType != "image/gif" || out.Object.UserMetadata["newMetadata"] != "test1" {
			t.Errorf("copy onto itself = %d %s", resp.StatusCode, body)
		}
	})

	// source: src/test/object.test.ts:2191
	// source: src/test/object.test.ts:4017
	t.Run("copies and moves a version", func(t *testing.T) {
		old, _ := f.row(t, f.priv, "authenticated/delete-3.png")
		var out obj
		if code := f.user.json(http.MethodPost, "/v1/buckets/"+f.priv+"/objects:copy", map[string]any{"name": "authenticated/delete-3.png", "version": old, "destination_name": "authenticated/by-version.png"}, &out); code != http.StatusOK {
			t.Fatalf("copy by version = %d", code)
		}
		if code := f.user.json(http.MethodPost, "/v1/buckets/"+f.priv+"/objects:move", map[string]any{"name": "authenticated/by-version.png", "version": out.Object.Version, "destination_name": "authenticated/by-version-moved.png"}, nil); code != http.StatusOK {
			t.Fatalf("move by version = %d", code)
		}
		if v, _ := f.row(t, f.priv, "authenticated/by-version-moved.png"); v == "" {
			t.Errorf("moved version missing")
		}
	})

	// source: src/test/object.test.ts:3960
	t.Run("moves an object onto itself", func(t *testing.T) {
		v, _ := f.row(t, f.priv, "authenticated/move-orig-2.png")
		var out obj
		if code := f.user.json(http.MethodPost, "/v1/buckets/"+f.priv+"/objects:move", map[string]any{"name": "authenticated/move-orig-2.png", "destination_name": "authenticated/move-orig-2.png"}, &out); code != http.StatusOK || out.Object.Version != v {
			t.Errorf("move onto itself = %d %+v, want version %s", code, out.Object, v)
		}
	})

	// source: src/test/object.test.ts:2264
	// source: src/test/object.test.ts:2276
	// source: src/test/object.test.ts:2288
	// source: src/test/object.test.ts:2297
	// source: src/test/object.test.ts:2309
	// source: src/test/object.test.ts:2321
	// source: src/test/object.test.ts:2360
	// source: src/test/object.test.ts:2442
	// source: src/test/object.test.ts:2459
	// source: src/test/object.test.ts:2471
	// source: src/test/object.test.ts:2486
	// source: src/test/object.test.ts:2503
	// source: src/test/object.test.ts:2521
	t.Run("deletes", func(t *testing.T) {
		del := func(c *client, bucket string, targets ...map[string]any) (int, []string) {
			b, _ := json.Marshal(map[string]any{"objects": targets})
			resp, body := c.do(http.MethodPost, "/v1/buckets/"+bucket+"/objects:delete", strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
			var out struct {
				Objects []uploaded `json:"objects"`
			}
			_ = json.Unmarshal([]byte(body), &out)
			var names []string
			for _, o := range out.Objects {
				names = append(names, o.Name)
			}
			return resp.StatusCode, names
		}
		n := func(name string) map[string]any { return map[string]any{"name": name} }
		if code, got := del(f.anon, f.priv, n("authenticated/delete.png")); code != http.StatusOK || len(got) != 0 {
			t.Errorf("anon delete = %d %v, want nothing deleted", code, got)
		}
		if code, _ := del(f.none, f.priv, n("authenticated/delete.png")); code != http.StatusBadRequest {
			t.Errorf("delete without a JWT = %d, want = 400", code)
		}
		if code, got := del(f.user, "notfound", n("authenticated/delete.png")); code != http.StatusOK || len(got) != 0 {
			t.Errorf("delete in a missing bucket = %d %v, want nothing deleted", code, got)
		}
		if code, got := del(f.user, f.priv, n("authenticated/notfound.png")); code != http.StatusOK || len(got) != 0 {
			t.Errorf("delete a missing key = %d %v, want nothing deleted", code, got)
		}
		if code, got := del(f.user, f.priv, n("authenticated/delete.png"), n("public/sadcat-upload23.png"), n("somewhere/else.png")); code != http.StatusOK || strings.Join(got, ",") != "authenticated/delete.png,public/sadcat-upload23.png" {
			t.Errorf("mixed permissions = %d %v", code, got)
		}
		wrong, _ := f.row(t, f.priv, "authenticated/delete-3.png")
		right, _ := f.row(t, f.priv, "authenticated/delete-2.png")
		code, got := del(f.user, f.priv, n("authenticated/move-orig-3.png"),
			map[string]any{"name": "authenticated/delete-2.png", "version": right},
			map[string]any{"name": "authenticated/delete-3.png", "version": core.NewUUID()})
		if code != http.StatusOK || len(got) != 2 {
			t.Errorf("plain and versioned targets = %d %v, want two deleted", code, got)
		}
		if v, _ := f.row(t, f.priv, "authenticated/delete-3.png"); v != wrong {
			t.Errorf("a wrong version deleted the current row")
		}
	})
}

// claims decodes the payload of a JWT without verifying it.
func claims(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q is not a JWT", tok)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestObjectSigning(t *testing.T) {
	f := newObjFix(t)
	type signed struct {
		URLs []struct {
			Name      string `json:"name"`
			SignedURL string `json:"signed_url"`
			Error     string `json:"error"`
		} `json:"urls"`
	}
	sign := func(t *testing.T, c *client, bucket string, in map[string]any) (int, signed, string) {
		t.Helper()
		if _, ok := in["expires_in"]; !ok {
			in["expires_in"] = 1000
		}
		b, _ := json.Marshal(in)
		resp, body := c.do(http.MethodPost, "/v1/buckets/"+bucket+"/objects:sign", strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
		var out signed
		_ = json.Unmarshal([]byte(body), &out)
		return resp.StatusCode, out, body
	}
	one := func(name string) map[string]any {
		return map[string]any{"objects": []map[string]any{{"name": name}}}
	}
	path := f.priv + "/authenticated/casestudy.png"

	// source: src/test/object.test.ts:2605
	// source: src/test/object.test.ts:2655
	// source: src/test/object.test.ts:2669
	// source: src/test/object.test.ts:2680
	// source: src/test/object.test.ts:2694
	// source: src/test/object.test.ts:3211
	// source: src/test/object.test.ts:3270
	// source: src/test/object.test.ts:3329
	// source: src/test/object.test.ts:3359
	// source: src/test/object.test.ts:3376
	t.Run("signs download URLs", func(t *testing.T) {
		code, out, body := sign(t, f.user, f.priv, one("authenticated/casestudy.png"))
		if code != http.StatusOK || len(out.URLs) != 1 || out.URLs[0].Error != "" || !strings.Contains(out.URLs[0].SignedURL, "?token=") {
			t.Fatalf("sign = %d %s", code, body)
		}
		tok := out.URLs[0].SignedURL[strings.Index(out.URLs[0].SignedURL, "?token=")+7:]
		if c := claims(t, tok); c["url"] != path || c["scope"] != "download" {
			t.Errorf("claims = %v", c)
		}
		// A single object fails the request; several fail per object.
		for name, tc := range map[string]struct {
			c      *client
			bucket string
			key    string
		}{
			"anon":           {f.anon, f.priv, "authenticated/casestudy.png"},
			"missing key":    {f.user, f.priv, "authenticated/notfound.jpg"},
			"missing bucket": {f.user, "notfound", "authenticated/casestudy.png"},
		} {
			if code, _, body := sign(t, tc.c, tc.bucket, one(tc.key)); code != http.StatusNotFound || !strings.Contains(body, "NoSuchKey") {
				t.Errorf("sign %s = %d %s, want = 404 NoSuchKey", name, code, body)
			}
			code, out, body := sign(t, tc.c, tc.bucket, map[string]any{"objects": []map[string]any{{"name": tc.key}, {"name": "authenticated/other.png"}}})
			if code != http.StatusOK || len(out.URLs) != 2 || out.URLs[0].Error == "" || out.URLs[0].SignedURL != "" {
				t.Errorf("sign many %s = %d %s, want an error for the object", name, code, body)
			}
		}
		if code, _, body := sign(t, f.none, f.priv, one("authenticated/casestudy.png")); code != http.StatusBadRequest {
			t.Errorf("sign without a JWT = %d %s, want = 400", code, body)
		}
	})

	// source: src/test/object.test.ts:2708
	// source: src/test/object.test.ts:2724
	// source: src/test/object.test.ts:3393
	t.Run("refuses an oversized expiry", func(t *testing.T) {
		for _, exp := range []any{1e21, int64(1) << 53} {
			in := one("authenticated/casestudy.png")
			in["expires_in"] = exp
			if code, _, body := sign(t, f.user, f.priv, in); code != http.StatusBadRequest {
				t.Errorf("sign expiring in %v = %d %s, want = 400", exp, code, body)
			}
		}
	})

	// source: src/test/object.test.ts:3228
	// source: src/test/object.test.ts:3341
	t.Run("signs up to the request cap", func(t *testing.T) {
		names := make([]string, 1000)
		for i := range names {
			names[i] = fmt.Sprintf("authenticated/bulk-sign/%d", i)
		}
		if _, err := f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, metadata)
			SELECT $1, n, gen_random_uuid()::text, '{"size": 1}' FROM unnest($2::text[]) n`, f.priv, names); err != nil {
			t.Fatal(err)
		}
		targets := make([]map[string]any, len(names))
		for i, n := range names {
			targets[i] = map[string]any{"name": n}
		}
		code, out, _ := sign(t, f.user, f.priv, map[string]any{"objects": targets})
		ok := code == http.StatusOK && len(out.URLs) == 1000
		for _, u := range out.URLs {
			ok = ok && u.Error == "" && u.SignedURL != ""
		}
		if !ok {
			t.Errorf("sign 1000 = %d, %d URLs, want all signed", code, len(out.URLs))
		}
		targets = append(targets, map[string]any{"name": "authenticated/one-too-many"})
		if code, _, _ := sign(t, f.user, f.priv, map[string]any{"objects": targets}); code != http.StatusBadRequest {
			t.Errorf("sign 1001 = %d, want = 400", code)
		}
	})

	// source: src/test/object.test.ts:2740
	// source: src/test/object.test.ts:2785
	// source: src/test/object.test.ts:3604
	// source: src/test/object.test.ts:3638
	t.Run("pins a version", func(t *testing.T) {
		v, _ := f.row(t, f.priv, "authenticated/casestudy.png")
		code, out, body := sign(t, f.user, f.priv, map[string]any{"objects": []map[string]any{{"name": "authenticated/casestudy.png", "version": v}}})
		if code != http.StatusOK || out.URLs[0].SignedURL == "" {
			t.Fatalf("sign a version = %d %s", code, body)
		}
		if resp, got := f.none.do(http.MethodGet, out.URLs[0].SignedURL, nil, nil); resp.StatusCode != http.StatusOK || got != "casestudy" {
			t.Errorf("download a pinned version = %d %q", resp.StatusCode, got)
		}
		if code, _, body := sign(t, f.user, f.priv, map[string]any{"objects": []map[string]any{{"name": "authenticated/casestudy.png", "version": "does-not-exist"}}}); code != http.StatusNotFound {
			t.Errorf("sign a missing version = %d %s, want = 404", code, body)
		}
		tok := jwt(t, map[string]any{"url": path, "scope": "download", "version_id": "does-not-exist"})
		if resp, body := f.none.do(http.MethodGet, "/v1/signed/"+path+"?token="+tok, nil, nil); resp.StatusCode != http.StatusNotFound || errCode(body) != "NoSuchKey" {
			t.Errorf("download a missing pinned version = %d %s, want = 404 NoSuchKey", resp.StatusCode, body)
		}
	})

	// source: src/test/object.test.ts:3287
	t.Run("does not sign a delete marker", func(t *testing.T) {
		b := f.versionedBucket(t, "sign-marker")
		f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL USING (bucket_id = '`+b+`')`)
		f.seed(t, b, "gone.png", "image/png", "gone")
		if code := f.svc.json(http.MethodPost, "/v1/buckets/"+b+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": "gone.png"}}}, nil); code != http.StatusOK {
			t.Fatalf("delete = %d", code)
		}
		if code, _, body := sign(t, f.user, b, one("gone.png")); code != http.StatusNotFound {
			t.Errorf("sign a delete marker = %d %s, want = 404", code, body)
		}
	})

	// source: src/test/object.test.ts:3452
	// source: src/test/object.test.ts:3497
	// source: src/test/object.test.ts:3521
	// source: src/test/object.test.ts:3566
	// source: src/test/object.test.ts:3578
	// source: src/test/object.test.ts:3586
	// source: src/test/object.test.ts:3594
	t.Run("downloads with a token", func(t *testing.T) {
		_, out, _ := sign(t, f.user, f.priv, one("authenticated/casestudy.png"))
		u := out.URLs[0].SignedURL
		resp, body := f.none.do(http.MethodGet, u, nil, nil)
		if resp.StatusCode != http.StatusOK || body != "casestudy" || resp.Header.Get("X-Robots-Tag") != "none" || resp.Header.Get("ETag") == "" {
			t.Fatalf("signed download = %d %q %v", resp.StatusCode, body, resp.Header)
		}
		if resp, _ := f.none.do(http.MethodGet, u, nil, map[string]string{"If-None-Match": resp.Header.Get("ETag")}); resp.StatusCode != http.StatusNotModified {
			t.Errorf("conditional signed download = %d, want = 304", resp.StatusCode)
		}
		for name, tc := range map[string]struct {
			token string
			code  string
		}{
			"upload scope": {jwt(t, map[string]any{"url": path, "scope": "upload", "owner": sessionSub}), "InvalidSignature"},
			"another url":  {jwt(t, map[string]any{"url": "some/other/weird-path.png", "scope": "download"}), "InvalidSignature"},
			"no token":     {"", ""},
			"malformed":    {"xxx", "InvalidJWT"},
			"expired":      {jwtAt(t, map[string]any{"url": path, "scope": "download"}, time.Now().Add(-time.Hour), 1), "InvalidJWT"},
		} {
			resp, body := f.none.do(http.MethodGet, "/v1/signed/"+path+"?token="+tc.token, nil, nil)
			if resp.StatusCode != http.StatusBadRequest || (tc.code != "" && errCode(body) != tc.code) {
				t.Errorf("download with %s = %d %s, want = 400 %s", name, resp.StatusCode, body, tc.code)
			}
		}
	})

	// source: src/test/object.test.ts:2811
	// source: src/test/object.test.ts:2831
	// source: src/test/object.test.ts:2857
	// source: src/test/object.test.ts:2865
	// source: src/test/object.test.ts:2876
	// source: src/test/object.test.ts:2887
	// source: src/test/object.test.ts:2904
	// source: src/test/object.test.ts:2942
	// source: src/test/object.test.ts:2959
	// source: src/test/object.test.ts:2976
	// source: src/test/object.test.ts:3060
	// source: src/test/object.test.ts:3087
	// source: src/test/object.test.ts:3124
	// source: src/test/object.test.ts:3169
	t.Run("signed uploads", func(t *testing.T) {
		signUpload := func(c *client, bucket, name string, upsert bool) (int, string, string) {
			b, _ := json.Marshal(map[string]any{"name": name, "upsert": upsert})
			resp, body := c.do(http.MethodPost, "/v1/buckets/"+bucket+"/objects:sign_upload", strings.NewReader(string(b)), map[string]string{"Content-Type": "application/json"})
			var out struct {
				Token string `json:"token"`
			}
			_ = json.Unmarshal([]byte(body), &out)
			return resp.StatusCode, out.Token, body
		}
		code, tok, body := signUpload(f.user, f.priv, "authenticated/cat1.jpg", false)
		if code != http.StatusOK || tok == "" {
			t.Fatalf("sign upload = %d %s", code, body)
		}
		if v, _ := f.row(t, f.priv, "authenticated/cat1.jpg"); v != "" {
			t.Errorf("signing an upload created a row")
		}
		for name, tc := range map[string]struct {
			c      *client
			bucket string
			key    string
			status int
		}{
			"anon":             {f.anon, f.priv, "authenticated/cat1.jpg", http.StatusForbidden},
			"no JWT":           {f.none, f.priv, "authenticated/cat1.jpg", http.StatusBadRequest},
			"a missing bucket": {f.user, "notfound", "authenticated/cat1.jpg", http.StatusNotFound},
			"an existing key":  {f.user, f.priv, "authenticated/casestudy.png", http.StatusConflict},
		} {
			if code, _, body := signUpload(tc.c, tc.bucket, tc.key, false); code != tc.status {
				t.Errorf("sign upload as %s = %d %s, want = %d", name, code, body, tc.status)
			}
		}
		put := func(key, tok string) (int, string) {
			resp, body := f.none.do(http.MethodPut, "/v1/upload/signed/"+f.priv+"/"+key+"?token="+tok, strings.NewReader("cat"), map[string]string{"Content-Type": "image/jpeg"})
			return resp.StatusCode, body
		}
		target := "authenticated/cat1.jpg"
		for name, tc := range map[string]struct {
			token string
			code  string
		}{
			"no token":       {"", ""},
			"malformed":      {"xxx", "InvalidJWT"},
			"download scope": {jwt(t, map[string]any{"url": f.priv + "/" + target, "scope": "download"}), "InvalidSignature"},
			"expired":        {jwtAt(t, map[string]any{"url": f.priv + "/" + target, "scope": "upload"}, time.Now().Add(-time.Hour), 1), "InvalidJWT"},
			"tampered":       {tok[:len(tok)-4] + "AAAA", ""},
		} {
			if code, body := put(target, tc.token); code != http.StatusBadRequest || (tc.code != "" && errCode(body) != tc.code) {
				t.Errorf("signed upload with %s = %d %s, want = 400 %s", name, code, body, tc.code)
			}
		}
		if code, body := put(target, tok); code != http.StatusOK {
			t.Errorf("signed upload = %d %s", code, body)
		}
		f.seed(t, f.priv, "signed/sadcat-upload-signed-2.png", "image/png", "x")
		_, upsertTok, _ := signUpload(f.svc, f.priv, "signed/sadcat-upload-signed-2.png", true)
		if code, body := put("signed/sadcat-upload-signed-2.png", upsertTok); code != http.StatusOK {
			t.Errorf("signed upsert onto an existing key = %d %s", code, body)
		}
		plain := jwt(t, map[string]any{"url": f.priv + "/signed/sadcat-upload-signed-2.png", "scope": "upload", "owner": sessionSub})
		if code, body := put("signed/sadcat-upload-signed-2.png", plain); code != http.StatusConflict {
			t.Errorf("signed upload onto an existing key without upsert = %d %s, want = 409", code, body)
		}
	})
}
