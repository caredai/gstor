package app_test

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"testing"

	"github.com/caredai/gstor/apps/server/internal/config"
)

// objfix mirrors upstream's object test seed (src/test/db/02-dummy-data.sql):
// a private bucket whose authenticated/ folder only authenticated users may
// use and whose public/ folder anyone may use, a public bucket, and clients
// for each caller.
type objfix struct {
	*s3fix
	priv, pub        string
	user, anon, none *client
}

func newObjFix(t *testing.T, opts ...func(*config.Config)) *objfix {
	t.Helper()
	f := &objfix{s3fix: newS3Fix(t, opts...)}
	f.user = &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "authenticated", "sub": sessionSub})}
	f.anon = &client{t: t, base: f.base, token: jwt(t, map[string]any{"role": "anon"})}
	f.none = &client{t: t, base: f.base}
	f.priv = f.bucket(t, "bucket2", false)
	f.pub = f.bucket(t, "public-bucket", true)
	f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL TO authenticated
		USING (bucket_id = '`+f.priv+`' AND (storage.foldername(name))[1] = 'authenticated')
		WITH CHECK (bucket_id = '`+f.priv+`' AND (storage.foldername(name))[1] = 'authenticated')`)
	f.createPolicy(t, `CREATE POLICY %s ON storage.objects FOR ALL
		USING (bucket_id = '`+f.priv+`' AND (storage.foldername(name))[1] = 'public')
		WITH CHECK (bucket_id = '`+f.priv+`' AND (storage.foldername(name))[1] = 'public')`)
	f.seed(t, f.priv, "authenticated/casestudy.png", "image/png", "casestudy")
	f.seed(t, f.priv, "public/sadcat-upload23.png", "image/png", "sadcat")
	f.seed(t, f.pub, "favicon.ico", "image/x-icon", "favicon")
	return f
}

// seed uploads body to bucket/key as the service role.
func (f *objfix) seed(t *testing.T, bucket, key, contentType, body string) {
	t.Helper()
	if resp, b := f.svc.do(http.MethodPost, "/v1/objects/"+bucket+"/"+key, bytes.NewReader([]byte(body)),
		map[string]string{"Content-Type": contentType, "X-Upsert": "true"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed %s/%s = %d %s", bucket, key, resp.StatusCode, b)
	}
}

// multipartForm returns a multipart body with a file part and extra fields.
func multipartForm(t *testing.T, file []byte, fields map[string]string) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	p, err := w.CreateFormFile("file", "file")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = p.Write(file)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}
