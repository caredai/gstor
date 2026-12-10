package app_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5"
)

// source: src/test/jwt-role.test.ts:105, :172, :188
func TestJWTRoles(t *testing.T) {
	f := newS3Fix(t)
	ctx := t.Context()
	custom := "storage_role_" + strings.ReplaceAll(uid(), "-", "")
	for _, q := range []string{
		`CREATE ROLE ` + custom + ` NOLOGIN INHERIT NOBYPASSRLS`,
		`GRANT authenticated TO ` + custom,
		`GRANT ` + custom + ` TO current_user`,
	} {
		if _, err := f.db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		ctx := t.Context()
		for _, q := range []string{`DROP OWNED BY ` + custom, `DROP ROLE ` + custom} {
			if _, err := f.db.Exec(ctx, q); err != nil {
				t.Log(err)
			}
		}
	})
	b := f.bucket(t, "roles", false)
	created := "roles-created-" + uid()
	for _, q := range []string{
		`CREATE POLICY role_objects ON storage.objects TO ` + custom + ` USING (bucket_id = '` + b + `') WITH CHECK (bucket_id = '` + b + `')`,
		`CREATE POLICY role_buckets ON storage.buckets TO ` + custom + ` USING (id IN ('` + b + `', '` + created + `')) WITH CHECK (id IN ('` + b + `', '` + created + `'))`,
	} {
		if _, err := f.db.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	const body = "private role regression fixture"
	if resp, out := f.svc.do(http.MethodPost, "/v1/objects/"+b+"/seed.txt", strings.NewReader(body), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("seed = %d %s", resp.StatusCode, out)
	}
	owner := func(query, id string, args ...any) (string, bool) {
		t.Helper()
		var o *string
		err := f.db.QueryRow(ctx, query, append([]any{id}, args...)...).Scan(&o)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false
		}
		if err != nil {
			t.Fatal(err)
		}
		if o == nil {
			return "", true
		}
		return *o, true
	}

	sub := uid()
	for _, tc := range []struct {
		name string
		role any
		ok   bool
	}{
		{"none", "none", false},
		{"authenticated", "authenticated", false},
		{"anon", "anon", false},
		{"empty", "", false},
		{"missing", nil, false},
		{"service_role", "service_role", true},
		{"custom role", custom, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := map[string]any{"sub": sub}
			if tc.role != nil {
				claims["role"] = tc.role
			}
			c := &client{t: t, base: f.base, token: jwt(t, claims)}
			check := func(op string, resp *http.Response, out string) {
				t.Helper()
				switch {
				case tc.ok && resp.StatusCode != http.StatusOK:
					t.Errorf("%s = %d %s, want = 200", op, resp.StatusCode, out)
				case !tc.ok && resp.StatusCode < 400:
					t.Errorf("%s = %d %s, want an error", op, resp.StatusCode, out)
				case tc.role == "none" && (resp.StatusCode != http.StatusForbidden || errCode(out) != "AccessDenied" && reason(out) != "AccessDenied"):
					t.Errorf("%s = %d %s, want = 403 AccessDenied", op, resp.StatusCode, out)
				}
			}

			resp, out := c.do(http.MethodGet, "/v1/objects/"+b+"/seed.txt", nil, nil)
			check("read", resp, out)
			if tc.ok && out != body {
				t.Errorf("read = %q, want = %q", out, body)
			}

			name := "upload-" + tc.name + ".txt"
			resp, out = c.do(http.MethodPost, "/v1/objects/"+b+"/"+name, strings.NewReader(body), nil)
			check("upload", resp, out)
			o, found := owner(`SELECT owner_id FROM storage.objects WHERE bucket_id = $1 AND name = $2`, b, name)
			if found != tc.ok || tc.ok && o != sub {
				t.Errorf("uploaded row = %q %v, want = %v owned by %s", o, found, tc.ok, sub)
			}

			resp, out = c.do(http.MethodPost, "/v1/buckets", strings.NewReader(`{"id":"`+created+`"}`), map[string]string{"Content-Type": "application/json"})
			check("create bucket", resp, out)
			o, found = owner(`SELECT owner_id FROM storage.buckets WHERE id = $1`, created)
			if found != tc.ok || tc.ok && o != sub {
				t.Errorf("created bucket = %q %v, want = %v owned by %s", o, found, tc.ok, sub)
			}
			if found {
				if resp, out := f.svc.do(http.MethodDelete, "/v1/buckets/"+created, nil, nil); resp.StatusCode != http.StatusOK {
					t.Fatalf("delete bucket = %d %s", resp.StatusCode, out)
				}
			}
		})
	}

	none := jwt(t, map[string]any{"sub": sub, "role": "none"})
	meta := "bucketName " + base64.StdEncoding.EncodeToString([]byte(b)) + ",objectName " + base64.StdEncoding.EncodeToString([]byte("tus.txt"))
	resp, out := (&client{t: t, base: f.base, token: none}).do(http.MethodPost, "/upload/resumable", nil, map[string]string{
		"Tus-Resumable": "1.0.0", "Upload-Length": "1", "Upload-Metadata": meta,
	})
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("TUS create with role none = %d %s, want = 403", resp.StatusCode, out)
	}

	_, err := newS3(f.base, f.tenant, f.tenant, none).GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b), Key: aws.String("seed.txt")})
	if code := apiCode(err); code != "AccessDenied" {
		t.Errorf("S3 session with role none = %v, want = AccessDenied", err)
	}
}
