package app_test

// Ports of src/test/s3-protocol.test.ts: the S3 protocol through the AWS
// SDK for Go v2 and hand-signed requests, on PostgreSQL and the file
// backend.

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
	"github.com/caredai/gstor/libs/sigv4"
)

// s3fix is a server with the S3 protocol and its clients.
type s3fix struct {
	t      *testing.T
	base   string
	cfg    config.Config
	db     *pgxpool.Pool
	c      *s3.Client
	svc    *client
	tenant string
	app    *app.App
}

func newS3Fix(t *testing.T, opts ...func(*config.Config)) *s3fix {
	t.Helper()
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	db := srv.Database(t)
	cfg := config.Defaults()
	cfg.DatabaseURL = db.Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	cfg.FeatureObjectVersioning = true
	cfg.LogLevel = "error"
	cfg.ServerRegion = "us-east-1"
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
	return &s3fix{
		t: t, base: hs.URL, cfg: cfg, db: db,
		c:      newS3(hs.URL, "AKIDTEST", "secret-key", ""),
		svc:    &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})},
		tenant: cfg.TenancyTenantID,
		app:    a,
	}
}

// session returns a client authenticated by a JWT of role as its session
// token.
func (f *s3fix) session(t testing.TB, role string) *s3.Client {
	return newS3(f.base, f.tenant, f.tenant, jwt(t, map[string]any{"role": role, "sub": "4a4b4c4d-0000-4000-8000-000000000000"}))
}

func uid() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// bucket creates a bucket named after prefix through the S3 protocol.
func (f *s3fix) bucket(t *testing.T, prefix string, public bool) string {
	t.Helper()
	name := prefix + "-" + uid()
	in := &s3.CreateBucketInput{Bucket: aws.String(name)}
	if public {
		in.ACL = types.BucketCannedACLPublicRead
	}
	if _, err := f.c.CreateBucket(t.Context(), in); err != nil {
		t.Fatalf("CreateBucket %s: %v", name, err)
	}
	return name
}

// versionedBucket creates a bucket with versioning enabled.
func (f *s3fix) versionedBucket(t *testing.T, prefix string) string {
	t.Helper()
	name := prefix + "-" + uid()
	if code := f.svc.json(http.MethodPost, "/v1/buckets", map[string]any{"id": name, "versioning": "VERSIONING_ENABLED"}, nil); code != http.StatusOK {
		t.Fatalf("create versioned bucket = %d", code)
	}
	return name
}

// put uploads body to bucket/key.
func (f *s3fix) put(t *testing.T, bucket, key, body string) *s3.PutObjectOutput {
	t.Helper()
	out, err := f.c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body)})
	if err != nil {
		t.Fatalf("PutObject %s/%s: %v", bucket, key, err)
	}
	return out
}

// upload uploads kib KiB of zeros as image/jpg, as upstream's uploadFile.
func (f *s3fix) upload(t *testing.T, bucket, key string, kib int, meta map[string]string) {
	t.Helper()
	_, err := f.c.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), ContentType: aws.String("image/jpg"),
		Body: bytes.NewReader(make([]byte, kib<<10)), Metadata: meta,
	})
	if err != nil {
		t.Fatalf("upload %s/%s: %v", bucket, key, err)
	}
}

// signed sends a request signed with the static credentials over the
// payload hash of body, and returns the status, headers and body.
func (f *s3fix) signed(t *testing.T, method, path string, query url.Values, header http.Header, body []byte) (int, http.Header, string) {
	t.Helper()
	u := f.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(t.Context(), method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	sign(t, req, body)
	return send(t, req)
}

// sign signs req with the static credentials over the payload hash of body.
func sign(t *testing.T, req *http.Request, body []byte) {
	t.Helper()
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	req.Header.Set("X-Amz-Content-Sha256", hash)
	creds := aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret-key"}
	if err := v4.NewSigner().SignHTTP(t.Context(), creds, req, hash, "s3", "us-east-1", time.Now()); err != nil {
		t.Fatal(err)
	}
}

// presign returns a presigned URL of method, path and query, valid for a
// minute.
func (f *s3fix) presign(t *testing.T, method, path string, query url.Values) string {
	t.Helper()
	u := f.base + path
	if len(query) > 0 {
		u += "?" + strings.ReplaceAll(query.Encode(), "=&", "&")
	}
	req, err := http.NewRequestWithContext(t.Context(), method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	q := req.URL.Query()
	q.Set("X-Amz-Expires", "60")
	req.URL.RawQuery = q.Encode()
	creds := aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret-key"}
	signed, _, err := v4.NewSigner().PresignHTTP(t.Context(), creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// send sends req and returns the status, headers and body.
func send(t *testing.T, req *http.Request) (int, http.Header, string) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(b)
}

// fetch sends a plain request, as to a presigned URL.
func fetch(t *testing.T, method, u string, header http.Header, body []byte) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	return send(t, req)
}

// status returns the HTTP status of an SDK error.
func status(err error) int {
	if re, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
		return re.HTTPStatusCode()
	}
	return 0
}

// apiMessage returns the message of an S3 error.
func apiMessage(err error) string {
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		return ae.ErrorMessage()
	}
	return ""
}

func TestS3ProtocolBucket(t *testing.T) {
	f := newS3Fix(t)
	c := f.c

	// source: src/test/s3-protocol.test.ts:366
	t.Run("reads requested object attributes", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		f.put(t, b, "attributes.txt", "hello")
		head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b, Key: aws.String("attributes.txt")})
		if err != nil {
			t.Fatal(err)
		}
		attrs, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
			Bucket: &b, Key: aws.String("attributes.txt"),
			ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectSize, types.ObjectAttributesEtag},
		})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToInt64(attrs.ObjectSize) != 5 || aws.ToString(attrs.ETag) != strings.ReplaceAll(aws.ToString(head.ETag), `"`, "") ||
			attrs.LastModified == nil || attrs.StorageClass != "" {
			t.Errorf("GetObjectAttributes: got = %+v, want = size 5, ETag %s, a date and no storage class", attrs, aws.ToString(head.ETag))
		}
		f.put(t, b, "empty.txt", "")
		empty, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
			Bucket: &b, Key: aws.String("empty.txt"), ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectSize},
		})
		if err != nil || aws.ToInt64(empty.ObjectSize) != 0 {
			t.Errorf("empty GetObjectAttributes: got = %+v, %v, want = size 0", empty, err)
		}
		// The SDK hoists x-amz-object-attributes into a presigned query.
		u := f.presign(t, http.MethodGet, "/s3/"+b+"/attributes.txt", url.Values{"attributes": {""}, "x-amz-object-attributes": {"ObjectSize"}})
		code, _, body := fetch(t, http.MethodGet, u, nil, nil)
		if code != http.StatusOK || !strings.Contains(body, "<ObjectSize>5</ObjectSize>") {
			t.Errorf("presigned GetObjectAttributes: got = %d %s, want = 200 with ObjectSize 5", code, body)
		}
		_, err = c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
			Bucket: &b, Key: aws.String("attributes.txt"), VersionId: aws.String("null"),
			ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectSize},
		})
		if apiCode(err) != "NotSupported" {
			t.Errorf("versioned GetObjectAttributes: got = %v, want = NotSupported", err)
		}
		_, err = c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
			Bucket: &b, Key: aws.String("missing"), ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectSize},
		})
		if apiCode(err) != "NoSuchKey" {
			t.Errorf("missing GetObjectAttributes: got = %v, want = NoSuchKey", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:427
	t.Run("reads the current version and hides a current delete marker", func(t *testing.T) {
		ctx := t.Context()
		b := f.versionedBucket(t, "VersionedBucket")
		key := aws.String("attributes.txt")
		size := []types.ObjectAttributes{types.ObjectAttributesObjectSize}
		f.put(t, b, *key, "first")
		first, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: key, ObjectAttributes: size})
		if err != nil {
			t.Fatal(err)
		}
		f.put(t, b, *key, "second version")
		second, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: key, ObjectAttributes: size})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToInt64(first.ObjectSize) != 5 || aws.ToString(first.VersionId) == "" || aws.ToInt64(second.ObjectSize) != 14 ||
			aws.ToString(second.VersionId) == "" || aws.ToString(second.VersionId) == aws.ToString(first.VersionId) {
			t.Errorf("versions: got = %+v and %+v, want = sizes 5 and 14 with distinct version IDs", first, second)
		}
		_, err = c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: key, VersionId: first.VersionId, ObjectAttributes: size})
		if apiCode(err) != "NotSupported" {
			t.Errorf("GetObjectAttributes of a version: got = %v, want = NotSupported", err)
		}
		if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b, Key: key}); err != nil {
			t.Fatal(err)
		}
		_, err = c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: key, ObjectAttributes: size})
		if apiCode(err) != "NoSuchKey" {
			t.Errorf("GetObjectAttributes under a delete marker: got = %v, want = NoSuchKey", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:481
	t.Run("applies RLS to GetObjectAttributes", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "attributes-rls", false)
		allowed, denied := "allowed/"+uid()+".jpg", "denied/"+uid()+".jpg"
		f.upload(t, b, allowed, 1, nil)
		f.upload(t, b, denied, 1, nil)
		policy := "s3_attributes_" + uid()
		if _, err := f.db.Exec(ctx, fmt.Sprintf(`CREATE POLICY %q ON storage.objects AS PERMISSIVE FOR SELECT TO anon
			USING (bucket_id = '%s' AND name = '%s')`, policy, b, allowed)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = f.db.Exec(t.Context(), fmt.Sprintf(`DROP POLICY IF EXISTS %q ON storage.objects`, policy))
		})
		anon := f.session(t, "anon")
		size := []types.ObjectAttributes{types.ObjectAttributesObjectSize}
		got, err := anon.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: &allowed, ObjectAttributes: size})
		if err != nil || aws.ToInt64(got.ObjectSize) != 1024 {
			t.Errorf("allowed: got = %+v, %v, want = size 1024", got, err)
		}
		_, err = anon.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{Bucket: &b, Key: &denied, ObjectAttributes: size})
		if apiCode(err) != "NoSuchKey" {
			t.Errorf("denied: got = %v, want = NoSuchKey", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:536
	t.Run("CreateBucket returns a location", func(t *testing.T) {
		out, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String("SomeBucket-" + uid()), ACL: types.BucketCannedACLPublicRead})
		if err != nil || aws.ToString(out.Location) == "" {
			t.Errorf("CreateBucket: got = %+v, %v, want = a location", out, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:547
	t.Run("CreateBucket honors an ACL hoisted into a presigned query", func(t *testing.T) {
		name := "SomeBucket-" + uid()
		u := f.presign(t, http.MethodPut, "/s3/"+name, url.Values{"x-amz-acl": {"public-read"}})
		if code, _, body := fetch(t, http.MethodPut, u, nil, nil); code != http.StatusOK {
			t.Fatalf("presigned CreateBucket: got = %d %s, want = 200", code, body)
		}
		var got struct {
			Bucket struct {
				Public bool `json:"public"`
			} `json:"bucket"`
		}
		f.svc.json(http.MethodGet, "/v1/buckets/"+name, nil, &got)
		if !got.Bucket.Public {
			t.Errorf("bucket public: got = false, want = true")
		}
	})

	// source: src/test/s3-protocol.test.ts:567
	t.Run("GetBucketVersioning of an unversioned bucket", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		got, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: &b})
		if err != nil || got.Status != "" || got.MFADelete != "" {
			t.Errorf("GetBucketVersioning: got = %+v, %v, want = no status", got, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:578
	t.Run("GetBucketVersioning reports Enabled and Suspended", func(t *testing.T) {
		b := f.versionedBucket(t, "VersionedBucket")
		got, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: &b})
		if err != nil || got.Status != types.BucketVersioningStatusEnabled || got.MFADelete != "" {
			t.Errorf("enabled: got = %+v, %v, want = Enabled", got, err)
		}
		if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+b+"?update_mask=versioning", map[string]any{"versioning": "VERSIONING_SUSPENDED"}, nil); code != http.StatusOK {
			t.Fatalf("suspend = %d", code)
		}
		got, err = c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: &b})
		if err != nil || got.Status != types.BucketVersioningStatusSuspended {
			t.Errorf("suspended: got = %+v, %v, want = Suspended", got, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:613
	t.Run("GET and HEAD answer 404 under a delete marker", func(t *testing.T) {
		ctx := t.Context()
		b := f.versionedBucket(t, "marker-bucket")
		key := aws.String("marker-" + uid() + ".txt")
		f.put(t, b, *key, "content")
		if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &b, Key: key}); err != nil {
			t.Fatal(err)
		}
		_, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: &b, Key: key})
		if apiCode(err) != "NoSuchKey" || status(err) != http.StatusNotFound {
			t.Errorf("GetObject: got = %v, want = 404 NoSuchKey", err)
		}
		_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b, Key: key})
		if apiCode(err) != "NotFound" || status(err) != http.StatusNotFound {
			t.Errorf("HeadObject: got = %v, want = 404 NotFound", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:650
	t.Run("GetBucketLocation", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		got, err := c.GetBucketLocation(t.Context(), &s3.GetBucketLocationInput{Bucket: &b})
		if err != nil || got.LocationConstraint != "us-east-1" {
			t.Errorf("GetBucketLocation: got = %+v, %v, want = us-east-1", got, err)
		}
		u := f.presign(t, http.MethodGet, "/s3/"+b, url.Values{"location": {""}})
		code, _, body := fetch(t, http.MethodGet, u, http.Header{"Accept": {"application/xml"}}, nil)
		if i := strings.Index(body, "?>"); strings.HasPrefix(body, "<?xml") && i >= 0 {
			body = body[i+2:]
		}
		want := `<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`
		if code != http.StatusOK || strings.TrimSpace(body) != want {
			t.Errorf("raw GetBucketLocation: got = %d %q, want = 200 %q", code, body, want)
		}
	})

	// source: src/test/s3-protocol.test.ts:674
	t.Run("DeleteBucket of an empty bucket", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		code, _, body := f.signed(t, http.MethodDelete, "/s3/"+b, nil, nil, nil)
		if code != http.StatusNoContent {
			t.Errorf("DeleteBucket: got = %d %s, want = 204", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:684
	t.Run("DeleteBucket of a bucket with objects", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 1, nil)
		_, err := c.DeleteBucket(t.Context(), &s3.DeleteBucketInput{Bucket: &b})
		if status(err) != http.StatusConflict || apiCode(err) != "BucketNotEmpty" || apiMessage(err) != "The bucket you tried to delete is not empty" {
			t.Errorf("DeleteBucket: got = %d %v, want = 409 BucketNotEmpty", status(err), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:706
	t.Run("HeadBucket", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		got, err := c.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: &b})
		if err != nil || aws.ToString(got.BucketRegion) != "us-east-1" {
			t.Errorf("HeadBucket: got = %+v, %v, want = region us-east-1", got, err)
		}
		_, err = c.HeadBucket(t.Context(), &s3.HeadBucketInput{Bucket: aws.String("dont-exist-bucket")})
		if status(err) != http.StatusNotFound {
			t.Errorf("HeadBucket missing: got = %v, want = 404", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:740
	t.Run("ListBuckets matches prefixes literally and case-sensitively", func(t *testing.T) {
		base := "list-prefix-" + uid()
		prefix := base + "_"
		matching := []string{prefix + "a", prefix + "b"}
		for _, name := range append(slices.Clone(matching), base+"xc", strings.ToUpper(prefix)+"d") {
			if _, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(name)}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := c.ListBuckets(t.Context(), &s3.ListBucketsInput{Prefix: &prefix})
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, b := range got.Buckets {
			names = append(names, aws.ToString(b.Name))
		}
		slices.Sort(names)
		if !slices.Equal(names, matching) || aws.ToString(got.Prefix) != prefix {
			t.Errorf("ListBuckets: got = %q prefix %q, want = %q", names, aws.ToString(got.Prefix), matching)
		}
	})

	// source: src/test/s3-protocol.test.ts:757
	t.Run("ListBuckets pages in name order", func(t *testing.T) {
		prefix := "list-page-" + uid() + "-"
		var names []string
		for _, s := range []string{"a-c", "ab", "B", "a", "b", "c", "d"} {
			names = append(names, prefix+s)
			if _, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(prefix + s)}); err != nil {
				t.Fatal(err)
			}
		}
		full, err := c.ListBuckets(t.Context(), &s3.ListBucketsInput{Prefix: &prefix})
		if err != nil {
			t.Fatal(err)
		}
		var ordered []string
		for _, b := range full.Buckets {
			ordered = append(ordered, aws.ToString(b.Name))
		}
		if !slices.Equal(slices.Sorted(slices.Values(ordered)), slices.Sorted(slices.Values(names))) {
			t.Fatalf("full list: got = %q, want = %q", ordered, names)
		}
		var pages [][]string
		p := s3.NewListBucketsPaginator(c, &s3.ListBucketsInput{Prefix: &prefix, MaxBuckets: aws.Int32(2)})
		for p.HasMorePages() {
			page, err := p.NextPage(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, b := range page.Buckets {
				got = append(got, aws.ToString(b.Name))
			}
			pages = append(pages, got)
		}
		want := [][]string{ordered[0:2], ordered[2:4], ordered[4:6], ordered[6:]}
		if !slices.EqualFunc(pages, want, slices.Equal) {
			t.Errorf("pages: got = %q, want = %q", pages, want)
		}
	})

	// source: src/test/s3-protocol.test.ts:779
	t.Run("ListBuckets starts over on an empty continuation token", func(t *testing.T) {
		prefix := "list-empty-token-" + uid() + "-"
		names := []string{prefix + "a", prefix + "b"}
		for _, n := range names {
			if _, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(n)}); err != nil {
				t.Fatal(err)
			}
		}
		code, _, body := f.signed(t, http.MethodGet, "/s3/", url.Values{"prefix": {prefix}, "continuation-token": {""}}, nil, nil)
		if code != http.StatusOK || strings.Contains(body, "<ContinuationToken>") {
			t.Fatalf("ListBuckets: got = %d %s, want = 200 without a continuation token", code, body)
		}
		for _, n := range names {
			if !strings.Contains(body, "<Name>"+n+"</Name>") {
				t.Errorf("ListBuckets: got = %s, want = %s listed", body, n)
			}
		}
	})

	// source: src/test/s3-protocol.test.ts:800
	for name, in := range map[string]*s3.ListBucketsInput{
		"a NUL prefix":                  {Prefix: aws.String("logs\x00")},
		"max-buckets 0":                 {MaxBuckets: aws.Int32(0)},
		"an invalid continuation token": {ContinuationToken: aws.String("not-a-token")},
	} {
		t.Run("ListBuckets rejects "+name, func(t *testing.T) {
			if _, err := c.ListBuckets(t.Context(), in); status(err) != http.StatusBadRequest {
				t.Errorf("ListBuckets: got = %v, want = 400", err)
			}
		})
	}
}

func keysOf(objs []types.Object) []string {
	var out []string
	for _, o := range objs {
		out = append(out, aws.ToString(o.Key))
	}
	return out
}

func prefixesOf(ps []types.CommonPrefix) []string {
	var out []string
	for _, p := range ps {
		out = append(out, aws.ToString(p.Prefix))
	}
	return out
}

// tree uploads test-1.jpg under the root and the prefixes given.
func (f *s3fix) tree(t *testing.T, b string, prefixes ...string) {
	t.Helper()
	f.upload(t, b, "test-1.jpg", 1, nil)
	for _, p := range prefixes {
		f.upload(t, b, p+"/test-1.jpg", 1, nil)
	}
}

func TestS3ProtocolList(t *testing.T) {
	f := newS3Fix(t)
	c := f.c

	// source: src/test/s3-protocol.test.ts:813
	t.Run("ListObjects of an empty bucket", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		got, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b})
		if err != nil || len(got.Contents) != 0 {
			t.Errorf("ListObjects: got = %+v, %v, want = no contents", got, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:823
	t.Run("ListObjects lists every key", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3")
		got, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b})
		if err != nil || len(got.Contents) != 3 {
			t.Errorf("ListObjects: got = %q, %v, want = 3 keys", keysOf(got.Contents), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:839
	t.Run("ListObjects pages with markers", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3", "prefix-4")
		p1, err := c.ListObjects(ctx, &s3.ListObjectsInput{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1)})
		if err != nil || len(p1.CommonPrefixes) != 1 || !aws.ToBool(p1.IsTruncated) {
			t.Fatalf("page 1: got = %+v, %v, want = one prefix, truncated", p1, err)
		}
		p2, err := c.ListObjects(ctx, &s3.ListObjectsInput{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(3), Marker: p1.NextMarker})
		if err != nil || aws.ToString(p2.Marker) != aws.ToString(p1.NextMarker) || len(p2.CommonPrefixes) != 2 || len(p2.Contents) != 1 {
			t.Errorf("page 2: got = marker %q, prefixes %q, keys %q, %v, want = marker %q, 2 prefixes, 1 key",
				aws.ToString(p2.Marker), prefixesOf(p2.CommonPrefixes), keysOf(p2.Contents), err, aws.ToString(p1.NextMarker))
		}
	})

	// source: src/test/s3-protocol.test.ts:870
	t.Run("ListObjects omits NextMarker without a delimiter", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		for _, k := range []string{"a.jpg", "b.jpg", "c.jpg"} {
			f.upload(t, b, k, 1, nil)
		}
		got, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b, MaxKeys: aws.Int32(2)})
		if err != nil || !aws.ToBool(got.IsTruncated) || got.NextMarker != nil {
			t.Errorf("ListObjects: got = truncated %v, NextMarker %v, %v, want = truncated without NextMarker", aws.ToBool(got.IsTruncated), got.NextMarker, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:886
	t.Run("ListObjects omits NextMarker when not truncated", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "only.jpg", 1, nil)
		got, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b})
		if err != nil || aws.ToBool(got.IsTruncated) || got.NextMarker != nil {
			t.Errorf("ListObjects: got = truncated %v, NextMarker %v, %v, want = neither", aws.ToBool(got.IsTruncated), got.NextMarker, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:896
	t.Run("ListObjects sets NextMarker when truncated with a delimiter", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		for _, p := range []string{"p1", "p2", "p3"} {
			f.upload(t, b, p+"/test-1.jpg", 1, nil)
		}
		got, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1)})
		if err != nil || !aws.ToBool(got.IsTruncated) || got.NextMarker == nil {
			t.Fatalf("ListObjects: got = %+v, %v, want = truncated with NextMarker", got, err)
		}
		next, err := c.ListObjects(t.Context(), &s3.ListObjectsInput{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(10), Marker: got.NextMarker})
		if err != nil || len(next.CommonPrefixes) == 0 {
			t.Errorf("next page: got = %+v, %v, want = prefixes", next, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:924
	t.Run("ListObjectsV2 of an empty bucket", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b})
		if err != nil || len(got.Contents) != 0 {
			t.Errorf("ListObjectsV2: got = %+v, %v, want = no contents", got, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:934
	t.Run("ListObjectsV2 lists every key", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3")
		got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b})
		if err != nil || len(got.Contents) != 3 {
			t.Errorf("ListObjectsV2: got = %q, %v, want = 3 keys", keysOf(got.Contents), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:950
	t.Run("ListObjectsV2 with AWS URI encoding", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		k1, k2 := "test (1).jpg", "prefix-1/test-1!'(123)*.jpg"
		f.upload(t, b, k1, 1, nil)
		f.upload(t, b, k2, 1, nil)
		all, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b})
		if err != nil || len(all.Contents) != 2 {
			t.Errorf("all: got = %q, %v, want = 2 keys", keysOf(all.Contents), err)
		}
		for prefix, want := range map[string]string{"test (": k1, "prefix-1/test-1!'(123)*": k2} {
			got, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b, Prefix: aws.String(prefix)})
			if err != nil || !slices.Equal(keysOf(got.Contents), []string{want}) {
				t.Errorf("prefix %q: got = %q, %v, want = %q", prefix, keysOf(got.Contents), err, want)
			}
		}
		enc, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: &b, Prefix: aws.String("prefix-1/test-1!'("), Delimiter: aws.String("/"),
			StartAfter: aws.String("prefix-1/test-1!'"), EncodingType: types.EncodingTypeUrl,
		})
		if err != nil {
			t.Fatal(err)
		}
		if aws.ToString(enc.Prefix) != "prefix-1%2Ftest-1%21%27%28" || aws.ToString(enc.Delimiter) != "%2F" ||
			aws.ToString(enc.StartAfter) != "prefix-1%2Ftest-1%21%27" ||
			!slices.Equal(keysOf(enc.Contents), []string{"prefix-1%2Ftest-1%21%27%28123%29%2A.jpg"}) {
			t.Errorf("url encoded: got = prefix %q, delimiter %q, start after %q, keys %q", aws.ToString(enc.Prefix),
				aws.ToString(enc.Delimiter), aws.ToString(enc.StartAfter), keysOf(enc.Contents))
		}
	})

	// source: src/test/s3-protocol.test.ts:1009
	t.Run("ListObjectsV2 lists keys and common prefixes", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3")
		got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b, Delimiter: aws.String("/")})
		if err != nil || len(got.Contents) != 1 || len(got.CommonPrefixes) != 2 || aws.ToInt32(got.KeyCount) != 3 {
			t.Errorf("ListObjectsV2: got = keys %q, prefixes %q, KeyCount %d, %v, want = 1, 2, 3",
				keysOf(got.Contents), prefixesOf(got.CommonPrefixes), aws.ToInt32(got.KeyCount), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:1028
	t.Run("ListObjectsV2 pages keys and common prefixes", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3")
		var token *string
		for i, want := range [][2][]string{{nil, {"prefix-1/"}}, {nil, {"prefix-3/"}}, {{"test-1.jpg"}, nil}} {
			got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1), ContinuationToken: token})
			if err != nil || !slices.Equal(keysOf(got.Contents), want[0]) || !slices.Equal(prefixesOf(got.CommonPrefixes), want[1]) {
				t.Fatalf("page %d: got = keys %q, prefixes %q, %v, want = %q, %q", i+1, keysOf(got.Contents), prefixesOf(got.CommonPrefixes), err, want[0], want[1])
			}
			token = got.NextContinuationToken
		}
	})

	// source: src/test/s3-protocol.test.ts:1074
	t.Run("ListObjectsV2 pages from StartAfter", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		f.tree(t, b, "prefix-1", "prefix-3")
		p1, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1), StartAfter: aws.String("prefix-1/test-1.jpg")})
		if err != nil || len(p1.Contents) != 0 || !slices.Equal(prefixesOf(p1.CommonPrefixes), []string{"prefix-3/"}) ||
			aws.ToString(p1.StartAfter) != "prefix-1/test-1.jpg" || !aws.ToBool(p1.IsTruncated) {
			t.Fatalf("page 1: got = %+v, %v", p1, err)
		}
		p2, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1), ContinuationToken: p1.NextContinuationToken})
		if err != nil || len(p2.Contents) != 1 || len(p2.CommonPrefixes) != 0 {
			t.Fatalf("page 2: got = keys %q, prefixes %q, %v", keysOf(p2.Contents), prefixesOf(p2.CommonPrefixes), err)
		}
		p3, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: &b, Delimiter: aws.String("/"), MaxKeys: aws.Int32(1), ContinuationToken: p2.NextContinuationToken, StartAfter: aws.String("prefix-3/test-1.jpg"),
		})
		if err != nil || !slices.Equal(keysOf(p3.Contents), []string{"test-1.jpg"}) || len(p3.CommonPrefixes) != 0 || aws.ToBool(p3.IsTruncated) {
			t.Errorf("page 3: got = keys %q, prefixes %q, truncated %v, %v", keysOf(p3.Contents), prefixesOf(p3.CommonPrefixes), aws.ToBool(p3.IsTruncated), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:1124
	// Upstream also accepts the legacy token o:asc; gstor rejects it (parity §2).
	t.Run("ListObjectsV2 rejects unsupported token fields", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		for _, part := range []string{"o:asc", "o:desc", "c:created_at", "a:1970-01-01T00:00:00.000Z", "v:version-id", "r:infinity", "n:include", "d:include", "e:true"} {
			token := base64.StdEncoding.EncodeToString([]byte(part))
			_, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b, ContinuationToken: &token})
			if status(err) != http.StatusBadRequest {
				t.Errorf("token %q: got = %v, want = 400", part, err)
			}
		}
	})

	// source: src/test/s3-protocol.test.ts:1160
	t.Run("ListObjectsV2 lists entity-heavy keys", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		const pageSize = 10
		run := strings.Repeat("&", 2000/pageSize)
		var names []string
		for i := range pageSize + 1 {
			name := fmt.Sprintf("key-%02d-%s.txt", i, run)
			names = append(names, name)
			if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: &b, Key: &name, Body: bytes.NewReader([]byte{0}), ContentType: aws.String("text/plain")}); err != nil {
				t.Fatal(err)
			}
		}
		p1, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b, MaxKeys: aws.Int32(pageSize)})
		if err != nil || !slices.Equal(keysOf(p1.Contents), names[:pageSize]) || !aws.ToBool(p1.IsTruncated) || aws.ToString(p1.NextContinuationToken) == "" {
			t.Fatalf("page 1: got = %d keys, truncated %v, %v", len(p1.Contents), aws.ToBool(p1.IsTruncated), err)
		}
		p2, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &b, MaxKeys: aws.Int32(pageSize), ContinuationToken: p1.NextContinuationToken})
		if err != nil || !slices.Equal(keysOf(p2.Contents), names[pageSize:]) || aws.ToBool(p2.IsTruncated) {
			t.Errorf("page 2: got = %q, truncated %v, %v", keysOf(p2.Contents), aws.ToBool(p2.IsTruncated), err)
		}
	})

	// source: src/test/s3-protocol.test.ts:1213
	for _, enc := range []types.EncodingType{types.EncodingTypeUrl, ""} {
		t.Run("ListObjectsV2 pages a folder with encoding "+string(enc), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			const dir = "this/is/the/path/"
			for i := range 11 {
				f.upload(t, b, fmt.Sprintf("%sa-video-file-%d.mp4", dir, i), 1, nil)
			}
			seen := map[string]bool{}
			var token *string
			total, pages := 0, 0
			for {
				got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{
					Bucket: &b, Prefix: aws.String(dir), MaxKeys: aws.Int32(3), ContinuationToken: token, EncodingType: enc, Delimiter: aws.String("/"),
				})
				if err != nil {
					t.Fatal(err)
				}
				total += len(got.Contents)
				pages++
				next := aws.ToString(got.NextContinuationToken)
				if seen[next] {
					t.Fatalf("page %d: token %q seen before", pages, next)
				}
				seen[next] = true
				if !aws.ToBool(got.IsTruncated) {
					break
				}
				if len(got.Contents) == 0 || next == "" {
					t.Fatalf("page %d: got = %d keys, token %q, want = keys and a token", pages, len(got.Contents), next)
				}
				token = got.NextContinuationToken
			}
			if total != 11 || pages != 4 {
				t.Errorf("got = %d keys in %d pages, want = 11 in 4", total, pages)
			}
		})
	}
}

// form is the ordered fields of a POST object form; set replaces a field as
// FormData.set does.
type form [][2]string

func (fm *form) set(k, v string) {
	for i := range *fm {
		if (*fm)[i][0] == k {
			(*fm)[i][1] = v
			return
		}
	}
	*fm = append(*fm, [2]string{k, v})
}

// signPolicy signs policy with the static credentials on longDate.
func signPolicy(t *testing.T, policy map[string]any, longDate string) (encoded, signature, credential string) {
	t.Helper()
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	encoded = base64.StdEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, sigv4.SigningKey("secret-key", longDate[:8], "us-east-1", "s3"))
	mac.Write([]byte(encoded))
	return encoded, hex.EncodeToString(mac.Sum(nil)), "AKIDTEST/" + longDate[:8] + "/us-east-1/s3/aws4_request"
}

// presignedPost returns the URL and fields of a presigned POST the way the
// AWS SDK for JavaScript's createPresignedPost builds them: every field gets
// an exact condition, and a key ending in ${filename} a starts-with one.
func (f *s3fix) presignedPost(t *testing.T, bucket, key string, fields form, conds ...any) (string, form) {
	t.Helper()
	longDate := time.Now().UTC().Format("20060102T150405Z")
	credential := "AKIDTEST/" + longDate[:8] + "/us-east-1/s3/aws4_request"
	all := append([]any{}, conds...)
	for _, fl := range fields {
		all = append(all, map[string]string{fl[0]: fl[1]})
	}
	all = append(all, map[string]string{"bucket": bucket})
	if p, ok := strings.CutSuffix(key, "${filename}"); ok {
		all = append(all, []any{"starts-with", "$key", p})
	} else {
		all = append(all, map[string]string{"key": key})
	}
	all = append(all,
		map[string]string{"X-Amz-Algorithm": "AWS4-HMAC-SHA256"},
		map[string]string{"X-Amz-Credential": credential},
		map[string]string{"X-Amz-Date": longDate})
	policy, sig, _ := signPolicy(t, map[string]any{"expiration": time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "conditions": all}, longDate)
	out := append(form{}, fields...)
	out = append(out, form{
		{"bucket", bucket},
		{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"},
		{"X-Amz-Credential", credential},
		{"X-Amz-Date", longDate},
		{"key", key},
		{"Policy", policy},
		{"X-Amz-Signature", sig},
	}...)
	return f.base + "/s3/" + bucket, out
}

// submit posts fields and file as multipart/form-data to u.
func submit(t *testing.T, u string, fields form, file []byte, filename string) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, fl := range fields {
		_ = mw.WriteField(fl[0], fl[1])
	}
	fw, _ := mw.CreateFormFile("file", filename)
	_, _ = fw.Write(file)
	_ = mw.Close()
	code, _, out := fetch(t, http.MethodPost, u, http.Header{"Content-Type": {mw.FormDataContentType()}}, body.Bytes())
	return code, out
}

func TestS3ProtocolPostObject(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	headErr := func(t *testing.T, b, k string) error {
		_, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &k})
		return err
	}

	// source: src/test/s3-protocol.test.ts:1279
	t.Run("uploads with multipart/form-data", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.jpg", form{{"Content-Type", "image/jpg"}, {"X-Amz-Meta-Custom", "meta-field"}})
		if code, body := submit(t, u, fields, make([]byte, 1024), "test.jpg"); code != http.StatusOK {
			t.Fatalf("POST: got = %d %s, want = 200", code, body)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("test.jpg")})
		if err != nil || aws.ToInt64(h.ContentLength) != 1024 || aws.ToString(h.ContentType) != "image/jpg" || h.Metadata["custom"] != "meta-field" {
			t.Errorf("HeadObject: got = %+v, %v, want = 1024 bytes of image/jpg with custom metadata", h, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:1323
	t.Run("stores the Content-Encoding field", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.gz", form{{"Content-Type", "application/octet-stream"}, {"Content-Encoding", "gzip"}})
		if code, body := submit(t, u, fields, []byte("\x1f\x8b payload"), "test.gz"); code != http.StatusOK {
			t.Fatalf("POST: got = %d %s, want = 200", code, body)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("test.gz")})
		if err != nil || aws.ToString(h.ContentEncoding) != "gzip" {
			t.Errorf("HeadObject: got = %v, %v, want = gzip", h.ContentEncoding, err)
		}
	})

	limited := newS3Fix(t, func(c *config.Config) { c.UploadFileSizeLimit = 1024 })

	// source: src/test/s3-protocol.test.ts:1349
	t.Run("rejects files over the upload limit", func(t *testing.T) {
		b := limited.bucket(t, "TestBucket", true)
		u, fields := limited.presignedPost(t, b, "test.jpg", form{{"Content-Type", "image/jpg"}})
		if code, body := submit(t, u, fields, make([]byte, 2048), "test.jpg"); code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST: got = %d %s, want = 413", code, body)
		}
	})

	sized := func(t *testing.T, f *s3fix, b string, size, lo, hi int) (int, string) {
		u, fields := f.presignedPost(t, b, "sized.bin", nil, []any{"content-length-range", lo, hi})
		return submit(t, u, fields, make([]byte, size), "sized.bin")
	}

	// source: src/test/s3-protocol.test.ts:1393, 1401
	for _, size := range []int{50, 10, 100} {
		t.Run(fmt.Sprintf("accepts %d bytes within the range", size), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			if code, body := sized(t, f, b, size, 10, 100); code != http.StatusOK {
				t.Errorf("POST: got = %d %s, want = 200", code, body)
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:1409
	t.Run("keeps the tenant limit when the range allows more", func(t *testing.T) {
		b := limited.bucket(t, "TestBucket", true)
		if code, body := sized(t, limited, b, 2048, 0, 4096); code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST: got = %d %s, want = 413", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1418
	t.Run("keeps the bucket limit when the range allows more", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+b+"?update_mask=fileSizeLimit", map[string]any{"file_size_limit": 1024}, nil); code != http.StatusOK {
			t.Fatalf("PATCH bucket = %d", code)
		}
		if code, body := sized(t, f, b, 2048, 0, 4096); code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST: got = %d %s, want = 413", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1434
	t.Run("rejects a file larger than the range", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if code, body := sized(t, f, b, 101, 10, 100); code != http.StatusRequestEntityTooLarge {
			t.Errorf("POST: got = %d %s, want = 413", code, body)
		}
		if headErr(t, b, "sized.bin") == nil {
			t.Error("HeadObject: got = stored, want = absent")
		}
	})

	// source: src/test/s3-protocol.test.ts:1445
	t.Run("rejects a file smaller than the range without storing it", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if code, body := sized(t, f, b, 9, 10, 100); code != http.StatusBadRequest || !strings.Contains(body, "EntityTooSmall") {
			t.Errorf("POST: got = %d %s, want = 400 EntityTooSmall", code, body)
		}
		if headErr(t, b, "sized.bin") == nil {
			t.Error("HeadObject: got = stored, want = absent")
		}
	})

	// source: src/test/s3-protocol.test.ts:1458
	t.Run("rejects a policy replayed against another bucket", func(t *testing.T) {
		signed, other := f.bucket(t, "TestBucket", true), f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, signed, "allowed/test.jpg", form{{"Content-Type", "image/jpg"}})
		u = strings.Replace(u, "/s3/"+signed, "/s3/"+other, 1)
		if code, body := submit(t, u, fields, make([]byte, 16), "object.txt"); code != http.StatusForbidden {
			t.Errorf("POST: got = %d %s, want = 403", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1481
	t.Run("rejects a key outside the signed starts-with", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "allowed/${filename}", form{{"Content-Type", "image/jpg"}})
		fields.set("key", "outside/object.txt")
		if code, body := submit(t, u, fields, make([]byte, 16), "object.txt"); code != http.StatusForbidden {
			t.Errorf("POST: got = %d %s, want = 403", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1505
	t.Run("rejects a Content-Type list outside the signed starts-with", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.jpg", nil, []any{"starts-with", "$Content-Type", "image/"})
		fields.set("Content-Type", "image/png,text/html")
		if code, body := submit(t, u, fields, make([]byte, 16), "test.jpg"); code != http.StatusForbidden || !strings.Contains(body, "does not start with") {
			t.Errorf("POST: got = %d %s, want = 403 does not start with", code, body)
		}
	})

	manual := func(t *testing.T, b, key string, policy map[string]any, longDate string) (int, string) {
		encoded, sig, credential := signPolicy(t, policy, longDate)
		fields := form{
			{"key", key},
			{"Policy", encoded},
			{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"},
			{"X-Amz-Credential", credential},
			{"X-Amz-Date", longDate},
			{"X-Amz-Signature", sig},
		}
		return submit(t, f.base+"/s3/"+b, fields, make([]byte, 16), "object.txt")
	}

	// source: src/test/s3-protocol.test.ts:1528
	t.Run("rejects an expired policy despite a future X-Amz-Date", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		code, body := manual(t, b, "some-key.txt", map[string]any{
			"expiration": "2020-01-01T00:00:00Z",
			"conditions": []any{map[string]string{"bucket": b}, []any{"starts-with", "$key", ""}},
		}, "99991231T235959Z")
		if code != http.StatusBadRequest || !strings.Contains(body, "<Code>ExpiredToken</Code>") {
			t.Errorf("POST: got = %d %s, want = 400 ExpiredToken", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1556
	t.Run("rejects a key violating an eq condition", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		code, body := manual(t, b, "allowed/different.txt", map[string]any{
			"expiration": "2099-01-01T00:00:00Z",
			"conditions": []any{map[string]string{"bucket": b}, []any{"eq", "$key", "allowed/exact.txt"}},
		}, time.Now().UTC().Format("20060102T150405Z"))
		if code != http.StatusForbidden || !strings.Contains(body, "<Code>AccessDenied</Code>") || !strings.Contains(body, `Policy condition failed: &#34;key&#34; does not match`) &&
			!strings.Contains(body, `Policy condition failed: "key" does not match`) {
			t.Errorf("POST: got = %d %s, want = 403 AccessDenied key does not match", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1582
	t.Run("ignores a covered field it does not act on", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.jpg", form{{"acl", "public-read"}})
		if code, body := submit(t, u, fields, make([]byte, 16), "test.jpg"); code != http.StatusOK {
			t.Errorf("POST: got = %d %s, want = 200", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1606
	t.Run("rejects a field no condition covers", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.jpg", form{{"Content-Type", "image/jpg"}})
		fields.set("x-amz-meta-extra", "value")
		if code, body := submit(t, u, fields, make([]byte, 16), "test.jpg"); code != http.StatusForbidden {
			t.Errorf("POST: got = %d %s, want = 403", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1629
	t.Run("allows an uncovered x-ignore- field", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u, fields := f.presignedPost(t, b, "test.jpg", form{{"Content-Type", "image/jpg"}})
		fields.set("x-ignore-toolkit-field", "anything")
		if code, body := submit(t, u, fields, make([]byte, 16), "test.jpg"); code != http.StatusOK {
			t.Errorf("POST: got = %d %s, want = 200", code, body)
		}
	})
}

// chunkedOpts shapes an aws-chunked PUT.
type chunkedOpts struct {
	query    url.Values
	encoding string // Content-Encoding; aws-chunked when empty
	decoded  *int   // x-amz-decoded-content-length; the payload length when nil
	omit     bool   // leave x-amz-decoded-content-length out
	trailer  bool   // declare a checksum trailer
	checksum string // the x-amz-checksum-crc32 trailer sent; none when empty
}

// chunked PUTs payload to path as one signed aws-chunked chunk, as upstream's
// sendAwsChunkedRequest.
func (f *s3fix) chunked(t *testing.T, path string, payload []byte, o chunkedOpts) (int, string) {
	t.Helper()
	stream := "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	if o.trailer {
		stream += "-TRAILER"
	}
	u := f.base + path
	if len(o.query) > 0 {
		u += "?" + o.query.Encode()
	}
	now := time.Now().UTC()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Amz-Content-Sha256", stream)
	req.Header.Set("Content-Encoding", cmp.Or(o.encoding, "aws-chunked"))
	if !o.omit {
		n := len(payload)
		if o.decoded != nil {
			n = *o.decoded
		}
		req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(n))
	}
	if o.trailer {
		req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
	}
	creds := aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret-key"}
	if err := v4.NewSigner().SignHTTP(t.Context(), creds, req, stream, "s3", "us-east-1", now); err != nil {
		t.Fatal(err)
	}
	_, prev, _ := strings.Cut(req.Header.Get("Authorization"), "Signature=")
	longDate := now.Format("20060102T150405Z")
	scope := sigv4.Scope{AccessKey: "AKIDTEST", Date: longDate[:8], Region: "us-east-1", Service: "s3"}
	key := sigv4.SigningKey("secret-key", scope.Date, scope.Region, scope.Service)
	var body bytes.Buffer
	for _, chunk := range [][]byte{payload, nil} {
		sum := sha256.Sum256(chunk)
		prev = sigv4.ChunkSignature(key, longDate, scope, prev, hex.EncodeToString(sum[:]))
		if chunk == nil && o.checksum != "" {
			fmt.Fprintf(&body, "0;chunk-signature=%s\r\nx-amz-checksum-crc32:%s\r\n\r\n", prev, o.checksum)
			break
		}
		fmt.Fprintf(&body, "%x;chunk-signature=%s\r\n%s\r\n", len(chunk), prev, chunk)
	}
	req.Body = io.NopCloser(&body)
	req.ContentLength = int64(body.Len())
	code, _, out := send(t, req)
	return code, out
}

// createUpload starts a multipart upload of key.
func (f *s3fix) createUpload(t *testing.T, b, key, contentType string) string {
	t.Helper()
	out, err := f.c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{
		Bucket: &b, Key: &key, ContentType: aws.String(contentType), CacheControl: aws.String("max-age=2000"),
	})
	if err != nil || aws.ToString(out.UploadId) == "" {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	return *out.UploadId
}

// uploadPart uploads body as part n.
func (f *s3fix) uploadPart(t *testing.T, b, key, id string, n int32, body []byte) string {
	t.Helper()
	out, err := f.c.UploadPart(t.Context(), &s3.UploadPartInput{
		Bucket: &b, Key: &key, UploadId: &id, PartNumber: &n, Body: bytes.NewReader(body), ContentLength: aws.Int64(int64(len(body))),
	})
	if err != nil || aws.ToString(out.ETag) == "" {
		t.Fatalf("UploadPart %d: %v", n, err)
	}
	return *out.ETag
}

// complete completes upload id from parts given as ETags in order.
func (f *s3fix) complete(t *testing.T, b, key, id string, etags ...string) (*s3.CompleteMultipartUploadOutput, error) {
	t.Helper()
	var parts []types.CompletedPart
	for i, e := range etags {
		parts = append(parts, types.CompletedPart{PartNumber: aws.Int32(int32(i + 1)), ETag: aws.String(e)})
	}
	return f.c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
		Bucket: &b, Key: &key, UploadId: &id, MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
}

// get downloads bucket/key.
func (f *s3fix) get(t *testing.T, in *s3.GetObjectInput) (*s3.GetObjectOutput, []byte) {
	t.Helper()
	out, err := f.c.GetObject(t.Context(), in)
	if err != nil {
		t.Fatalf("GetObject %s: %v", aws.ToString(in.Key), err)
	}
	defer func() { _ = out.Body.Close() }()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return out, data
}

// pending checks that upload id has not completed: the object is absent and
// the one part etag is still listed.
func (f *s3fix) pending(t *testing.T, b, key, id, etag string) {
	t.Helper()
	if _, err := f.c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key}); status(err) != http.StatusNotFound {
		t.Errorf("HeadObject: got = %v, want = 404", err)
	}
	parts, err := f.c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: &b, Key: &key, UploadId: &id})
	if err != nil || len(parts.Parts) != 1 || aws.ToString(parts.Parts[0].ETag) != etag {
		t.Errorf("ListParts: got = %+v, %v, want = the one part %s", parts, err, etag)
	}
}

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = io.WriteString(w, s)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestS3ProtocolMultipart(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	absent := func(t *testing.T, f *s3fix, b, key string) {
		t.Helper()
		if _, err := f.c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key}); status(err) != http.StatusNotFound {
			t.Errorf("HeadObject: got = %v, want = 404", err)
		}
	}
	tooLarge := func(t *testing.T, err error) {
		t.Helper()
		if status(err) != http.StatusRequestEntityTooLarge || apiCode(err) != "EntityTooLarge" || apiMessage(err) != "The object exceeded the maximum allowed size" {
			t.Errorf("got = %v, want = 413 EntityTooLarge", err)
		}
	}

	// source: src/test/s3-protocol.test.ts:1659
	t.Run("keeps Content-Encoding through a multipart upload", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		key, data := "multipart-compressed-object.gz", gzipped(t, strings.Repeat("multipart payload", 100))
		out, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{
			Bucket: &b, Key: &key, ContentType: aws.String("application/octet-stream"), ContentEncoding: aws.String("gzip"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.complete(t, b, key, *out.UploadId, f.uploadPart(t, b, key, *out.UploadId, 1, data)); err != nil {
			t.Fatal(err)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil || aws.ToString(h.ContentEncoding) != "gzip" || aws.ToInt64(h.ContentLength) != int64(len(data)) {
			t.Errorf("HeadObject: got = %v %d, %v, want = gzip %d", h.ContentEncoding, aws.ToInt64(h.ContentLength), err, len(data))
		}
		g, got := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: &key})
		if aws.ToString(g.ContentEncoding) != "gzip" || !bytes.Equal(got, data) {
			t.Errorf("GetObject: got = %v, %d bytes, want = gzip, the same bytes", g.ContentEncoding, len(got))
		}
	})

	// source: src/test/s3-protocol.test.ts:1700, 1712
	for _, key := range []string{"test-1.jpg", "test-1.json"} {
		t.Run("creates a multipart upload of "+key, func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			f.createUpload(t, b, key, map[bool]string{true: "application/json", false: "image/jpg"}[strings.HasSuffix(key, ".json")])
		})
	}

	// source: src/test/s3-protocol.test.ts:1725
	t.Run("creates an upload with a percent-encoded uploads query", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		key := "test-encoded-uploads-query.json"
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.base+"/s3/"+b+"/"+key+"?uploads=", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = 0
		sign(t, req, nil)
		req.URL.RawQuery = "up%6Co%61ds"
		code, _, body := send(t, req)
		id, _, _ := strings.Cut(strings.SplitAfterN(body, "<UploadId>", 2)[min(1, strings.Count(body, "<UploadId>"))], "</UploadId>")
		if code != http.StatusOK || !strings.Contains(body, "<InitiateMultipartUploadResult") || id == "" {
			t.Fatalf("POST ?up%%6Co%%61ds: got = %d %s, want = 200 with an UploadId", code, body)
		}
		if _, err := c.AbortMultipartUpload(t.Context(), &s3.AbortMultipartUploadInput{Bucket: &b, Key: &key, UploadId: &id}); err != nil {
			t.Error(err)
		}
	})

	// source: src/test/s3-protocol.test.ts:1771
	t.Run("rejects an empty JSON POST without the uploads query", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		code, _, body := f.signed(t, http.MethodPost, "/s3/"+b+"/test-empty-json-without-uploads-query.json", nil, http.Header{"Content-Type": {"application/json"}}, nil)
		if code != http.StatusBadRequest || !strings.Contains(body, "<Code>InvalidRequest</Code>") ||
			!strings.Contains(body, "<Message>Body cannot be empty when content-type is set to &#39;application/json&#39;</Message>") &&
				!strings.Contains(body, "<Message>Body cannot be empty when content-type is set to 'application/json'</Message>") {
			t.Errorf("POST: got = %d %s, want = 400 InvalidRequest", code, body)
		}
	})

	// source: src/test/s3-protocol.test.ts:1794, 1820, 2187
	t.Run("uploads, completes and aborts", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		id := f.createUpload(t, b, "test-1.jpg", "image/jpg")
		out, err := f.complete(t, b, "test-1.jpg", id, f.uploadPart(t, b, "test-1.jpg", id, 1, make([]byte, 5<<10)))
		if err != nil || aws.ToString(out.Key) != "test-1.jpg" {
			t.Fatalf("CompleteMultipartUpload: got = %+v, %v", out, err)
		}
		id = f.createUpload(t, b, "test-2.jpg", "image/jpg")
		f.uploadPart(t, b, "test-2.jpg", id, 1, make([]byte, 5<<10))
		if _, err := c.AbortMultipartUpload(t.Context(), &s3.AbortMultipartUploadInput{Bucket: &b, Key: aws.String("test-2.jpg"), UploadId: &id}); err != nil {
			t.Errorf("AbortMultipartUpload: %v", err)
		}
	})

	malformed := []struct {
		name, contentType, body, code, message string
	}{
		// source: src/test/s3-protocol.test.ts:1880
		{"malformed XML", "application/xml", "<CompleteMultipartUpload><Part></CompleteMultipartUpload>", "MalformedXML", "<Message>Invalid XML payload:"},
		// source: src/test/s3-protocol.test.ts:2024
		{"malformed JSON", "application/json", `{"Parts":`, "InvalidRequest", "<Message>Body is not valid JSON but content-type is set to"},
		// source: src/test/s3-protocol.test.ts:2107
		{"empty JSON", "application/json", "", "InvalidRequest", "<Message>Body cannot be empty when content-type is set to"},
	}
	for _, tc := range malformed {
		t.Run("does not complete on a "+tc.name+" body", func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			key := "test-complete.bin"
			id := f.createUpload(t, b, key, tc.contentType)
			part := bytes.Repeat([]byte("a"), 5<<10)
			etag := f.uploadPart(t, b, key, id, 1, part)
			code, _, body := f.signed(t, http.MethodPost, "/s3/"+b+"/"+key, url.Values{"uploadId": {id}}, http.Header{"Content-Type": {tc.contentType}}, []byte(tc.body))
			if code != http.StatusBadRequest || !strings.Contains(body, "<Code>"+tc.code+"</Code>") || !strings.Contains(body, tc.message) {
				t.Errorf("complete: got = %d %s, want = 400 %s", code, body, tc.code)
			}
			f.pending(t, b, key, id, etag)
			if _, err := f.complete(t, b, key, id, etag); err != nil {
				t.Fatal(err)
			}
			if _, got := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: &key}); !bytes.Equal(got, part) {
				t.Errorf("GetObject: got = %d bytes, want = the part", len(got))
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:1938
	t.Run("rejects invalid part numbers", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		key := "test-non-decimal-part-number.bin"
		id := f.createUpload(t, b, key, "application/octet-stream")
		etag := f.uploadPart(t, b, key, id, 1, bytes.Repeat([]byte("p"), 5<<10))
		for _, n := range []string{"<PartNumber>   </PartNumber>", "<PartNumber/>", "<PartNumber>Infinity</PartNumber>", "<PartNumber>" + strings.Repeat("9", 400) + "</PartNumber>"} {
			body := "<CompleteMultipartUpload><Part>" + n + "<ETag>" + etag + "</ETag></Part></CompleteMultipartUpload>"
			code, _, out := f.signed(t, http.MethodPost, "/s3/"+b+"/"+key, url.Values{"uploadId": {id}}, http.Header{"Content-Type": {"application/xml"}}, []byte(body))
			if code != http.StatusBadRequest || !strings.Contains(out, "<Code>InvalidRequest</Code>") || !strings.Contains(out, "PartNumber") {
				t.Errorf("%s: got = %d %s, want = 400 InvalidRequest about PartNumber", n, code, out)
			}
		}
		f.pending(t, b, key, id, etag)
	})

	// source: src/test/s3-protocol.test.ts:2219, 2311
	t.Run("puts objects with custom metadata", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: &b, Key: aws.String("test-1-put-object.jpg"), Body: bytes.NewReader(make([]byte, 12<<10)),
			Metadata: map[string]string{"nice": "1111", "test2": "test3"},
		}); err != nil {
			t.Fatal(err)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("test-1-put-object.jpg")})
		if err != nil || h.Metadata["nice"] != "1111" || h.Metadata["test2"] != "test3" {
			t.Errorf("HeadObject: got = %v, %v, want = the metadata", h.Metadata, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:2247
	t.Run("keeps Content-Encoding and no-transform through reads and ranges", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		key, data := "compressed-object.gz", gzipped(t, strings.Repeat("compressed object payload", 100))
		if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: &b, Key: &key, Body: bytes.NewReader(data), ContentType: aws.String("application/octet-stream"),
			ContentEncoding: aws.String("gzip"), CacheControl: aws.String("no-transform"),
		}); err != nil {
			t.Fatal(err)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil || aws.ToString(h.ContentEncoding) != "gzip" || aws.ToString(h.CacheControl) != "no-transform" || aws.ToInt64(h.ContentLength) != int64(len(data)) {
			t.Errorf("HeadObject: got = %v %v %d, %v", h.ContentEncoding, h.CacheControl, aws.ToInt64(h.ContentLength), err)
		}
		g, got := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: &key})
		if aws.ToString(g.ContentEncoding) != "gzip" || !bytes.Equal(got, data) {
			t.Errorf("GetObject: got = %v, %d bytes", g.ContentEncoding, len(got))
		}
		g, got = f.get(t, &s3.GetObjectInput{Bucket: &b, Key: &key, Range: aws.String("bytes=0-9")})
		if aws.ToString(g.ContentEncoding) != "gzip" || aws.ToString(g.ContentRange) == "" || !bytes.Equal(got, data[:10]) {
			t.Errorf("ranged GetObject: got = %v %v, %x", g.ContentEncoding, g.ContentRange, got)
		}
	})

	// source: src/test/s3-protocol.test.ts:2280
	t.Run("strips aws-chunked and keeps gzip", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		key, data := "streamed-compressed-object.gz", gzipped(t, strings.Repeat("streamed compressed payload", 100))
		if code, body := f.chunked(t, "/s3/"+b+"/"+key, data, chunkedOpts{encoding: "aws-chunked,gzip"}); code != http.StatusOK {
			t.Fatalf("PUT: got = %d %s", code, body)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil || aws.ToString(h.ContentEncoding) != "gzip" || aws.ToInt64(h.ContentLength) != int64(len(data)) {
			t.Errorf("HeadObject: got = %v %d, %v, want = gzip %d", h.ContentEncoding, aws.ToInt64(h.ContentLength), err, len(data))
		}
	})

	// source: src/test/s3-protocol.test.ts:2297
	t.Run("puts a broken JSON body", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: &b, Key: aws.String("test-1-put-object.jpg"), ContentType: aws.String("application/json"), Body: strings.NewReader(`{"hello": "world"`),
		}); err != nil {
			t.Error(err)
		}
	})

	lim10 := newS3Fix(t, func(c *config.Config) { c.UploadFileSizeLimit = 10 << 10 })

	// source: src/test/s3-protocol.test.ts:2354, 2451
	// lib-storage's Upload sends a body under one part as a single PutObject.
	t.Run("rejects a PutObject over the upload limit", func(t *testing.T) {
		b := lim10.bucket(t, "TestBucket", true)
		_, err := lim10.c.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: &b, Key: aws.String("test-1-put-object.jpg"), ContentType: aws.String("image/jpg"), Body: bytes.NewReader(make([]byte, 12<<10)),
		})
		tooLarge(t, err)
	})

	// source: src/test/s3-protocol.test.ts:2481
	t.Run("rejects a part over the upload limit", func(t *testing.T) {
		b := lim10.bucket(t, "try-test-1", true)
		id := lim10.createUpload(t, b, "test-1.jpg", "image/jpg")
		_, err := lim10.c.UploadPart(t.Context(), &s3.UploadPartInput{
			Bucket: &b, Key: aws.String("test-1.jpg"), UploadId: &id, PartNumber: aws.Int32(1),
			Body: bytes.NewReader(make([]byte, 12<<10)), ContentLength: aws.Int64(12 << 10),
		})
		tooLarge(t, err)
	})

	lim150 := newS3Fix(t, func(c *config.Config) { c.UploadFileSizeLimit = 150 })
	payload := bytes.Repeat([]byte{1}, 123)

	// source: src/test/s3-protocol.test.ts:2380
	for _, tc := range []struct {
		decoded *int
		code    string
	}{{aws.Int(122), "EntityTooLarge"}, {aws.Int(123), ""}, {aws.Int(124), "EntityTooSmall"}, {aws.Int(200), "EntityTooLarge"}, {nil, "MissingContentLength"}} {
		t.Run(fmt.Sprintf("checks an aws-chunked PutObject declaring %v bytes", aws.ToInt(tc.decoded)), func(t *testing.T) {
			b := lim150.bucket(t, "TestBucket", true)
			key := "test-aws-chunked-put-object.jpg"
			code, body := lim150.chunked(t, "/s3/"+b+"/"+key, payload, chunkedOpts{decoded: tc.decoded, omit: tc.decoded == nil})
			if tc.code == "" {
				h, err := lim150.c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
				if code != http.StatusOK || err != nil || aws.ToInt64(h.ContentLength) != 123 {
					t.Errorf("PUT: got = %d %s, head %v, want = 123 bytes stored", code, body, err)
				}
				return
			}
			want := http.StatusBadRequest
			if tc.code == "EntityTooLarge" {
				want = http.StatusRequestEntityTooLarge
			}
			if code != want || !strings.Contains(body, "<Code>"+tc.code+"</Code>") {
				t.Errorf("PUT: got = %d %s, want = %d %s", code, body, want, tc.code)
			}
			absent(t, lim150, b, key)
		})
	}

	// source: src/test/s3-protocol.test.ts:2425
	t.Run("rejects a trailer-mode aws-chunked body without a trailer", func(t *testing.T) {
		b := lim150.bucket(t, "TestBucket", true)
		key := "test-aws-chunked-put-object-empty-trailer.jpg"
		if code, body := lim150.chunked(t, "/s3/"+b+"/"+key, payload, chunkedOpts{trailer: true}); code < 400 {
			t.Errorf("PUT: got = %d %s, want = an error", code, body)
		}
		absent(t, lim150, b, key)
	})

	// source: src/test/s3-protocol.test.ts:2533
	for _, decoded := range []int{123, 124} {
		t.Run(fmt.Sprintf("checks an aws-chunked UploadPart declaring %d bytes", decoded), func(t *testing.T) {
			b := lim150.bucket(t, "chunked-part", true)
			key := "test-aws-chunked-upload-part.jpg"
			id := lim150.createUpload(t, b, key, "image/jpg")
			q := url.Values{"uploadId": {id}, "partNumber": {"1"}}
			code, body := lim150.chunked(t, "/s3/"+b+"/"+key, payload, chunkedOpts{query: q, decoded: &decoded})
			ok := decoded == len(payload)
			if ok && code != http.StatusOK || !ok && (code != http.StatusBadRequest || !strings.Contains(body, "<Code>EntityTooSmall</Code>")) {
				t.Errorf("PUT part: got = %d %s", code, body)
			}
			parts, err := lim150.c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: &b, Key: &key, UploadId: &id})
			if err != nil {
				t.Fatal(err)
			}
			if ok != (len(parts.Parts) == 1 && aws.ToInt64(parts.Parts[0].Size) == 123) || !ok && len(parts.Parts) != 0 {
				t.Errorf("ListParts: got = %+v", parts.Parts)
			}
			if !ok {
				if code, body := lim150.chunked(t, "/s3/"+b+"/"+key, payload, chunkedOpts{query: q}); code != http.StatusOK {
					t.Errorf("retry: got = %d %s, want = 200", code, body)
				}
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:2611
	t.Run("uploads with a multipart uploader", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		id := f.createUpload(t, b, "test-1.jpg", "image/jpg")
		if _, err := f.complete(t, b, "test-1.jpg", id,
			f.uploadPart(t, b, "test-1.jpg", id, 1, make([]byte, 5<<20)), f.uploadPart(t, b, "test-1.jpg", id, 2, make([]byte, 12<<10))); err != nil {
			t.Fatal(err)
		}
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		if err != nil || aws.ToInt64(h.ContentLength) != 5<<20+12<<10 {
			t.Errorf("HeadObject: got = %v, want = %d bytes", err, 5<<20+12<<10)
		}
	})
}

// read returns the body of bucket/key.
func (f *s3fix) read(t *testing.T, b, key string) string {
	t.Helper()
	_, data := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: &key})
	return string(data)
}

// withRustFS makes the fixture store objects in a RustFS bucket.
func withRustFS(t *testing.T) func(*config.Config) {
	t.Helper()
	if rustfs == nil {
		t.Skip("no RustFS server (Docker unavailable or -short)")
	}
	b := rustfs.Bucket(t)
	return func(c *config.Config) {
		c.BackendType, c.BackendS3Bucket, c.BackendS3Endpoint = "s3", b.Bucket, b.Endpoint
		c.BackendS3ForcePathStyle, c.BackendS3AccessKeyID, c.BackendS3SecretAccessKey = true, b.AccessKeyID, b.SecretAccessKey
	}
}

func TestS3ProtocolObjects(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	createOnly := func(t *testing.T, b, key, body string) (*s3.PutObjectOutput, error) {
		return c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: &key, Body: strings.NewReader(body), IfNoneMatch: aws.String("*")})
	}
	failed := func(t *testing.T, err error, code int, name string) {
		t.Helper()
		if status(err) != code || apiCode(err) != name {
			t.Errorf("got = %v, want = %d %s", err, code, name)
		}
	}

	// source: src/test/s3-protocol.test.ts:2741
	t.Run("puts with If-None-Match * only while the key is free", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		created, err := createOnly(t, b, "state.tflock", "owner=A")
		if err != nil {
			t.Fatal(err)
		}
		_, err = createOnly(t, b, "state.tflock", "owner=B")
		failed(t, err, http.StatusPreconditionFailed, "PreconditionFailed")
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("state.tflock")})
		if err != nil || aws.ToString(h.ETag) != aws.ToString(created.ETag) || f.read(t, b, "state.tflock") != "owner=A" {
			t.Errorf("HeadObject: got = %v, %v, want = the first write", h, err)
		}
	})

	// source: src/test/s3-protocol.test.ts:2755
	t.Run("lets one of several concurrent create-only puts win", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		errs := make([]error, 8)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Go(func() { _, errs[i] = createOnly(t, b, "race.tflock", fmt.Sprintf("writer-%d", i)) })
		}
		wg.Wait()
		var winners []string
		for i, err := range errs {
			if err == nil {
				winners = append(winners, fmt.Sprintf("writer-%d", i))
			} else {
				failed(t, err, http.StatusPreconditionFailed, "PreconditionFailed")
			}
		}
		if len(winners) != 1 || f.read(t, b, "race.tflock") != winners[0] {
			t.Errorf("winners: got = %q, want = one, stored", winners)
		}
	})

	// source: src/test/s3-protocol.test.ts:2776
	t.Run("treats a current delete marker as no object", func(t *testing.T) {
		b := f.versionedBucket(t, "CreateOnlyVersioned")
		if _, err := createOnly(t, b, "object.txt", "first"); err != nil {
			t.Fatal(err)
		}
		if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &b, Key: aws.String("object.txt")}); err != nil {
			t.Fatal(err)
		}
		if _, err := createOnly(t, b, "object.txt", "second"); err != nil {
			t.Fatalf("over a delete marker: %v", err)
		}
		_, err := createOnly(t, b, "object.txt", "third")
		failed(t, err, http.StatusPreconditionFailed, "PreconditionFailed")
		if got := f.read(t, b, "object.txt"); got != "second" {
			t.Errorf("body: got = %q, want = second", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:2797
	t.Run("rejects If-None-Match other than * without writing", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		created := f.put(t, b, "object.txt", "first")
		_, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: aws.String("object.txt"), Body: strings.NewReader("second"), IfNoneMatch: created.ETag})
		failed(t, err, http.StatusBadRequest, "InvalidArgument")
		if got := f.read(t, b, "object.txt"); got != "first" {
			t.Errorf("body: got = %q, want = first", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:2817
	t.Run("keeps an upload open when its create-only completion is rejected", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		start := func(body string) func(ifNoneMatch *string) error {
			out, err := c.CreateMultipartUpload(t.Context(), &s3.CreateMultipartUploadInput{Bucket: &b, Key: aws.String("object.bin")})
			if err != nil {
				t.Fatal(err)
			}
			etag := f.uploadPart(t, b, "object.bin", *out.UploadId, 1, []byte(body))
			return func(ifNoneMatch *string) error {
				_, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{
					Bucket: &b, Key: aws.String("object.bin"), UploadId: out.UploadId, IfNoneMatch: ifNoneMatch,
					MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{{PartNumber: aws.Int32(1), ETag: &etag}}},
				})
				return err
			}
		}
		first, second := start("first"), start("second")
		if err := first(aws.String("*")); err != nil {
			t.Fatal(err)
		}
		failed(t, second(aws.String("*")), http.StatusPreconditionFailed, "PreconditionFailed")
		if got := f.read(t, b, "object.bin"); got != "first" {
			t.Errorf("body: got = %q, want = first", got)
		}
		if err := second(nil); err != nil {
			t.Fatalf("unconditional completion: %v", err)
		}
		if got := f.read(t, b, "object.bin"); got != "second" {
			t.Errorf("body: got = %q, want = second", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:2858
	t.Run("gets an object", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 1, nil)
		out, data := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		if len(data) != 1024 || aws.ToString(out.ETag) == "" {
			t.Errorf("GetObject: got = %d bytes, ETag %v", len(data), out.ETag)
		}
	})

	// source: src/test/s3-protocol.test.ts:2873
	t.Run("reports a missing object", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		_, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		failed(t, err, http.StatusNotFound, "NoSuchKey")
		if apiMessage(err) != "Object not found" {
			t.Errorf("message: got = %q, want = Object not found", apiMessage(err))
		}
	})

	// source: src/test/s3-protocol.test.ts:2891
	t.Run("gets a range", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 1, nil)
		out, data := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-1.jpg"), Range: aws.String("bytes=0-100")})
		if len(data) != 101 || aws.ToString(out.ContentRange) != "bytes 0-100/1024" || aws.ToString(out.ETag) == "" {
			t.Errorf("GetObject: got = %d bytes, %v, ETag %v", len(data), out.ContentRange, out.ETag)
		}
	})

	// source: src/test/s3-protocol.test.ts:2909, 2936, 2953
	t.Run("checks read preconditions", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		key := aws.String("test-1.jpg")
		f.upload(t, b, *key, 1, nil)
		h, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b, Key: key})
		if err != nil {
			t.Fatal(err)
		}
		f.get(t, &s3.GetObjectInput{Bucket: &b, Key: key, IfMatch: h.ETag})
		_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: &b, Key: key, IfMatch: aws.String(`"not-the-current-etag"`), Range: aws.String("bytes=0-100")})
		failed(t, err, http.StatusPreconditionFailed, "PreconditionFailed")

		_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: &b, Key: key, IfNoneMatch: h.ETag})
		var re *smithyhttp.ResponseError
		if !errors.As(err, &re) || re.HTTPStatusCode() != http.StatusNotModified || re.Response.Header.Get("ETag") != aws.ToString(h.ETag) ||
			strings.Contains(re.Response.Header.Get("Content-Type"), "xml") {
			t.Errorf("If-None-Match: got = %v, want = 304 with the ETag and no XML", err)
		}

		f.get(t, &s3.GetObjectInput{Bucket: &b, Key: key, IfUnmodifiedSince: aws.Time(h.LastModified.Add(time.Minute))})
		_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: &b, Key: key, IfUnmodifiedSince: aws.Time(h.LastModified.Add(-time.Minute))})
		failed(t, err, http.StatusPreconditionFailed, "PreconditionFailed")
	})

	// source: src/test/s3-protocol.test.ts:2982, 3021
	t.Run("deletes objects, present or not", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 1, nil)
		for _, key := range []string{"test-1.jpg", uid() + ".jpg"} {
			if _, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: &b, Key: &key}); err != nil {
				t.Errorf("DeleteObject %s: %v", key, err)
			}
		}
		_, err := c.GetObject(t.Context(), &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		failed(t, err, http.StatusNotFound, "NoSuchKey")
	})

	// source: src/test/s3-protocol.test.ts:3033
	t.Run("reports a missing bucket on delete", func(t *testing.T) {
		_, err := c.DeleteObject(t.Context(), &s3.DeleteObjectInput{Bucket: aws.String("missing-bucket-" + uid()), Key: aws.String(uid() + ".jpg")})
		failed(t, err, http.StatusNotFound, "NoSuchBucket")
	})

	// source: src/test/s3-protocol.test.ts:3070
	t.Run("rejects unsupported subresources without side effects", func(t *testing.T) {
		ctx := t.Context()
		b := f.bucket(t, "TestBucket", true)
		f.put(t, b, "a.txt", "hello")
		_, err := c.PutObjectTagging(ctx, &s3.PutObjectTaggingInput{Bucket: &b, Key: aws.String("a.txt"), Tagging: &types.Tagging{TagSet: []types.Tag{{Key: aws.String("env"), Value: aws.String("prod")}}}})
		failed(t, err, http.StatusNotImplemented, "NotImplemented")
		_, err = c.DeleteObjectTagging(ctx, &s3.DeleteObjectTaggingInput{Bucket: &b, Key: aws.String("a.txt")})
		failed(t, err, http.StatusNotImplemented, "NotImplemented")
		if got := f.read(t, b, "a.txt"); got != "hello" {
			t.Errorf("body: got = %q, want = hello", got)
		}
		_, err = c.DeleteBucketCors(ctx, &s3.DeleteBucketCorsInput{Bucket: &b})
		failed(t, err, http.StatusNotImplemented, "NotImplemented")
		if _, err := c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &b}); err != nil {
			t.Errorf("HeadBucket: %v", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:3053
	t.Run("returns the backend error code", func(t *testing.T) {
		r := newS3Fix(t, withRustFS(t))
		b := r.bucket(t, "TestBucket", true)
		_, err := r.c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: aws.String(strings.Repeat("a", 1000)), Body: strings.NewReader("hello")})
		failed(t, err, http.StatusBadRequest, "KeyTooLongError")
		if apiMessage(err) != "KeyTooLongError" {
			t.Errorf("message: got = %q, want = KeyTooLongError", apiMessage(err))
		}
	})
}

// policy creates an RLS policy on storage.objects for anon, dropped when t
// ends.
func (f *s3fix) policy(t *testing.T, command, using string) {
	t.Helper()
	name := "s3_" + strings.ToLower(command) + "_" + uid()
	if _, err := f.db.Exec(t.Context(), fmt.Sprintf(`CREATE POLICY %q ON storage.objects AS PERMISSIVE FOR %s TO anon USING (%s)`, name, command, using)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.db.Exec(context.Background(), fmt.Sprintf(`DROP POLICY IF EXISTS %q ON storage.objects`, name))
	})
}

func deleted(out *s3.DeleteObjectsOutput) []string {
	var keys []string
	for _, d := range out.Deleted {
		keys = append(keys, aws.ToString(d.Key))
	}
	return keys
}

func objectIDs(keys ...string) *types.Delete {
	d := &types.Delete{}
	for _, k := range keys {
		d.Objects = append(d.Objects, types.ObjectIdentifier{Key: aws.String(k)})
	}
	return d
}

func TestS3ProtocolDeleteObjects(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	empty := func(t *testing.T, b string) {
		t.Helper()
		got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b})
		if err != nil || len(got.Contents) != 0 {
			t.Errorf("ListObjectsV2: got = %q, %v, want = none", keysOf(got.Contents), err)
		}
	}

	// source: src/test/s3-protocol.test.ts:3115, 3227, 3292
	for _, keys := range [][]string{{"test-1.jpg"}, {"test-1.jpg", "test-2.jpg", "test-3.jpg"}} {
		t.Run(fmt.Sprintf("deletes %d objects", len(keys)), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			for _, k := range keys {
				f.upload(t, b, k, 1, nil)
			}
			out, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: &b, Delete: objectIDs(keys...)})
			if err != nil || !slices.Equal(deleted(out), keys) {
				t.Fatalf("DeleteObjects: got = %q, %v, want = %q", deleted(out), err, keys)
			}
			empty(t, b)
		})
	}

	// source: src/test/s3-protocol.test.ts:3292
	t.Run("reports missing objects as deleted", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 1, nil)
		keys := []string{"test-1.jpg", "test-2.jpg", "test-3.jpg"}
		out, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: &b, Delete: objectIDs(keys...)})
		if err != nil || !slices.Equal(deleted(out), keys) || len(out.Errors) != 0 {
			t.Fatalf("DeleteObjects: got = %q, errors %v, %v, want = %q", deleted(out), out.Errors, err, keys)
		}
		empty(t, b)
	})

	// source: src/test/s3-protocol.test.ts:3160
	t.Run("keeps whitespace, numeric and boolean looking keys", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		refs := []string{"0", "1"}
		keys := append([]string{"   ", " file ", "007", "1e3", "0x10", "12345678901234567890", "true", "FALSE"}, refs...)
		for _, k := range keys {
			f.put(t, b, k, "x")
		}
		code, _, body := f.signed(t, http.MethodPost, "/s3/"+b, url.Values{"delete": {""}}, http.Header{"Content-Type": {"application/xml"}},
			[]byte("<Delete><Object><Key>&#48;</Key></Object><Object><Key>&#x31;</Key></Object></Delete>"))
		if code != http.StatusOK || !strings.Contains(body, "<Key>0</Key>") || !strings.Contains(body, "<Key>1</Key>") {
			t.Fatalf("entity delete: got = %d %s", code, body)
		}
		rest := keys[:len(keys)-len(refs)]
		got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b})
		if err != nil || !slices.Equal(keysOf(got.Contents), slices.Sorted(slices.Values(rest))) {
			t.Fatalf("ListObjectsV2: got = %q, %v, want = %q", keysOf(got.Contents), err, rest)
		}
		out, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: &b, Delete: objectIDs(rest...)})
		if err != nil || !slices.Equal(deleted(out), rest) {
			t.Fatalf("DeleteObjects: got = %q, %v, want = %q", deleted(out), err, rest)
		}
		empty(t, b)
	})

	// source: src/test/s3-protocol.test.ts:3332
	t.Run("reports a missing bucket", func(t *testing.T) {
		_, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: aws.String("missing-bucket-" + uid()), Delete: objectIDs("test-1.jpg")})
		if status(err) != http.StatusNotFound || apiCode(err) != "NoSuchBucket" {
			t.Errorf("got = %v, want = 404 NoSuchBucket", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:3350
	t.Run("reports objects RLS keeps as AccessDenied", func(t *testing.T) {
		b := f.bucket(t, "delete-permission", false)
		allowed, denied, missing := "allowed/delete-me.jpg", "denied/keep-me.jpg", "missing/not-there.jpg"
		f.upload(t, b, allowed, 1, nil)
		f.upload(t, b, denied, 1, nil)
		using := fmt.Sprintf("bucket_id = '%s' AND name = '%s'", b, allowed)
		f.policy(t, "SELECT", using)
		f.policy(t, "DELETE", using)
		out, err := f.session(t, "anon").DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: &b, Delete: objectIDs(allowed, missing, denied)})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(deleted(out), []string{allowed, missing}) || len(out.Errors) != 1 || aws.ToString(out.Errors[0].Key) != denied ||
			aws.ToString(out.Errors[0].Code) != "AccessDenied" || aws.ToString(out.Errors[0].Message) != "Access Denied" {
			t.Errorf("DeleteObjects: got = deleted %q, errors %+v, want = %q and AccessDenied for %s", deleted(out), out.Errors, []string{allowed, missing}, denied)
		}
		for key, want := range map[string]int{allowed: 0, denied: 1} {
			got, err := c.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: &b, Prefix: aws.String(key)})
			if err != nil || len(got.Contents) != want {
				t.Errorf("ListObjectsV2 %s: got = %q, %v, want = %d", key, keysOf(got.Contents), err, want)
			}
		}
	})
}

func TestS3ProtocolCopyObject(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	head := func(t *testing.T, b, key string) *s3.HeadObjectOutput {
		t.Helper()
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil {
			t.Fatalf("HeadObject %s: %v", key, err)
		}
		return h
	}
	copied := func(t *testing.T, in *s3.CopyObjectInput) {
		t.Helper()
		out, err := c.CopyObject(t.Context(), in)
		if err != nil || out.CopyObjectResult == nil || aws.ToString(out.CopyObjectResult.ETag) == "" {
			t.Fatalf("CopyObject: got = %v, want = an ETag", err)
		}
	}

	// source: src/test/s3-protocol.test.ts:3462
	for _, tc := range []struct {
		directive *string
		code      int
	}{
		{nil, 200},
		{aws.String("COPY"), 200},
		{aws.String("REPLACE"), 200},
		{aws.String("UNKNOWN"), 400},
		{aws.String("copy"), 400},
		{aws.String("replace"), 400},
		{aws.String(""), 400},
		{aws.String("COPY,REPLACE"), 400},
	} {
		t.Run(fmt.Sprintf("checks metadata directive %q", aws.ToString(tc.directive)), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: &b, Key: aws.String("source.txt"), Body: strings.NewReader("metadata directive"),
				ContentType: aws.String("text/plain"), CacheControl: aws.String("max-age=60"), Metadata: map[string]string{"origin": "source"},
			}); err != nil {
				t.Fatal(err)
			}
			header := http.Header{
				"X-Amz-Copy-Source": {b + "/source.txt"}, "Content-Type": {"application/json"},
				"Cache-Control": {"max-age=200"}, "X-Amz-Meta-Origin": {"replacement"},
			}
			if tc.directive != nil {
				header.Set("X-Amz-Metadata-Directive", *tc.directive)
			}
			code, _, body := f.signed(t, http.MethodPut, "/s3/"+b+"/copied.txt", nil, header, nil)
			if code != tc.code {
				t.Fatalf("PUT copy: got = %d %s, want = %d", code, body, tc.code)
			}
			if code == http.StatusBadRequest {
				if !strings.Contains(body, "<Code>InvalidRequest</Code>") {
					t.Errorf("body: got = %s, want = InvalidRequest", body)
				}
				if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("copied.txt")}); status(err) != http.StatusNotFound {
					t.Errorf("HeadObject: got = %v, want = 404", err)
				}
				return
			}
			if !strings.Contains(body, "<CopyObjectResult ") {
				t.Errorf("body: got = %s, want = CopyObjectResult", body)
			}
			h := head(t, b, "copied.txt")
			want := []string{"text/plain", "max-age=60", "source"}
			if aws.ToString(tc.directive) == "REPLACE" {
				want = []string{"application/json", "max-age=200", "replacement"}
			}
			got := []string{aws.ToString(h.ContentType), aws.ToString(h.CacheControl), h.Metadata["origin"]}
			if !slices.Equal(got, want) || len(h.Metadata) != 1 {
				t.Errorf("copy: got = %q %v, want = %q", got, h.Metadata, want)
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:3532, 3561
	t.Run("copies within and across buckets", func(t *testing.T) {
		b1, b2 := f.bucket(t, "TestBucket", true), f.bucket(t, "TestBucket", true)
		f.upload(t, b1, "test-copy-1.jpg", 1, nil)
		for _, dst := range []string{b1, b2} {
			copied(t, &s3.CopyObjectInput{Bucket: &dst, Key: aws.String("test-copied-2.jpg"), CopySource: aws.String(b1 + "/test-copy-1.jpg")})
		}
	})

	// source: src/test/s3-protocol.test.ts:3576
	t.Run("replaces the metadata", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-copy-1.jpg", 1, nil)
		copied(t, &s3.CopyObjectInput{
			Bucket: &b, Key: aws.String("test-copied-2.png"), CopySource: aws.String(b + "/test-copy-1.jpg"),
			ContentType: aws.String("image/png"), CacheControl: aws.String("max-age=2009"), Metadata: map[string]string{"color": "blue"},
			MetadataDirective: types.MetadataDirectiveReplace,
		})
		h := head(t, b, "test-copied-2.png")
		if aws.ToString(h.ContentType) != "image/png" || aws.ToString(h.CacheControl) != "max-age=2009" || h.Metadata["color"] != "blue" {
			t.Errorf("HeadObject: got = %v %v %v", h.ContentType, h.CacheControl, h.Metadata)
		}
	})

	// source: src/test/s3-protocol.test.ts:3604
	t.Run("drops omitted metadata on replace", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-copy-1.jpg", 1, nil)
		copied(t, &s3.CopyObjectInput{
			Bucket: &b, Key: aws.String("test-copied-2.jpg"), CopySource: aws.String(b + "/test-copy-1.jpg"),
			CacheControl: aws.String("max-age=2009"), MetadataDirective: types.MetadataDirectiveReplace,
		})
		out, _ := f.get(t, &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-copied-2.jpg")})
		if aws.ToString(out.CacheControl) != "max-age=2009" || aws.ToString(out.ContentType) != "application/octet-stream" {
			t.Errorf("GetObject: got = %v %v, want = max-age=2009 application/octet-stream", out.CacheControl, out.ContentType)
		}
	})

	// source: src/test/s3-protocol.test.ts:3634
	t.Run("copies an object onto itself to change its metadata", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-copy-1.jpg", 1, nil)
		copied(t, &s3.CopyObjectInput{
			Bucket: &b, Key: aws.String("test-copy-1.jpg"), CopySource: aws.String(b + "/test-copy-1.jpg"),
			ContentType: aws.String("image/png"), CacheControl: aws.String("max-age=2009"), MetadataDirective: types.MetadataDirectiveReplace,
		})
		h := head(t, b, "test-copy-1.jpg")
		if aws.ToString(h.ContentType) != "image/png" || aws.ToString(h.CacheControl) != "max-age=2009" {
			t.Errorf("HeadObject: got = %v %v", h.ContentType, h.CacheControl)
		}
	})

	// source: src/test/s3-protocol.test.ts:3661
	t.Run("reports a missing source", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		_, err := c.CopyObject(t.Context(), &s3.CopyObjectInput{Bucket: &b, Key: aws.String("test-copied-2.jpg"), CopySource: aws.String(b + "/test-doesnt-exist.jpg")})
		if status(err) != http.StatusNotFound || apiMessage(err) != "Object not found" {
			t.Errorf("CopyObject: got = %v, want = 404 Object not found", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:3681
	for _, sep := range []string{"/", "%2F"} {
		t.Run("copies an encoded source with "+sep+" separators", func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: aws.String("folder/my file+1?.txt"), Body: strings.NewReader("encoded-copy-source"), ContentType: aws.String("text/plain")}); err != nil {
				t.Fatal(err)
			}
			src := b + sep + "folder" + sep + "my%20file%2B1%3F.txt"
			if code, _, body := f.signed(t, http.MethodPut, "/s3/"+b+"/copied.txt", nil, http.Header{"X-Amz-Copy-Source": {src}}, nil); code != http.StatusOK {
				t.Fatalf("PUT copy: got = %d %s", code, body)
			}
			if got := f.read(t, b, "copied.txt"); got != "encoded-copy-source" {
				t.Errorf("body: got = %q", got)
			}
		})
	}
}

func uploadKeys(us []types.MultipartUpload) []string {
	var out []string
	for _, u := range us {
		out = append(out, aws.ToString(u.Key))
	}
	return out
}

func TestS3ProtocolListUploads(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	list := func(t *testing.T, in *s3.ListMultipartUploadsInput) *s3.ListMultipartUploadsOutput {
		t.Helper()
		out, err := c.ListMultipartUploads(t.Context(), in)
		if err != nil {
			t.Fatalf("ListMultipartUploads: %v", err)
		}
		return out
	}
	start := func(t *testing.T, b string, keys ...string) {
		t.Helper()
		for _, k := range keys {
			f.createUpload(t, b, k, "image/jpg")
		}
	}
	four := []string{"test-1.jpg", "test-2.jpg", "test-3.jpg", "nested/test-4.jpg"}

	// source: src/test/s3-protocol.test.ts:3729
	t.Run("lists uploads", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		start(t, b, four...)
		got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b})
		if want := []string{"nested/test-4.jpg", "test-1.jpg", "test-2.jpg", "test-3.jpg"}; !slices.Equal(uploadKeys(got.Uploads), want) {
			t.Errorf("uploads: got = %q, want = %q", uploadKeys(got.Uploads), want)
		}
	})

	// source: src/test/s3-protocol.test.ts:3757
	t.Run("lists uploads with a delimiter", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		start(t, b, four...)
		got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Delimiter: aws.String("/")})
		if !slices.Equal(uploadKeys(got.Uploads), four[:3]) || !slices.Equal(prefixesOf(got.CommonPrefixes), []string{"nested/"}) {
			t.Errorf("got = %q %q", uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes))
		}
		const enc = "encoded !'()*/"
		start(t, b, enc+"file.txt", enc+"folder/file.txt")
		got = list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Prefix: aws.String(enc), Delimiter: aws.String("/"), EncodingType: types.EncodingTypeUrl})
		if aws.ToString(got.Prefix) != "encoded%20%21%27%28%29%2A%2F" || aws.ToString(got.Delimiter) != "%2F" ||
			!slices.Equal(uploadKeys(got.Uploads), []string{"encoded%20%21%27%28%29%2A%2Ffile.txt"}) ||
			!slices.Equal(prefixesOf(got.CommonPrefixes), []string{"encoded%20%21%27%28%29%2A%2Ffolder%2F"}) {
			t.Errorf("url encoded: got = %q %q %q %q", aws.ToString(got.Prefix), aws.ToString(got.Delimiter), uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes))
		}
	})

	// source: src/test/s3-protocol.test.ts:3806
	t.Run("treats % in a prefix literally", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		start(t, b, "percent-"+uid()+".jpg", "percent-"+uid()+".jpg")
		got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Delimiter: aws.String("/"), Prefix: aws.String("%")})
		if len(got.Uploads) != 0 || len(got.CommonPrefixes) != 0 {
			t.Errorf("got = %q %q, want = none", uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes))
		}
	})

	// source: src/test/s3-protocol.test.ts:3830
	t.Run("treats _ in a prefix literally", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		run := uid()
		hit := "wild_" + run + "/hit.jpg"
		start(t, b, hit, "wildX"+run+"/miss.jpg")
		got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Delimiter: aws.String("/"), Prefix: aws.String("wild_" + run + "/")})
		if !slices.Equal(uploadKeys(got.Uploads), []string{hit}) || len(got.CommonPrefixes) != 0 {
			t.Errorf("got = %q %q, want = %s", uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes), hit)
		}
	})

	// source: src/test/s3-protocol.test.ts:3860
	for _, delim := range []*string{nil, aws.String("/")} {
		t.Run(fmt.Sprintf("matches prefixes case-sensitively with delimiter %q", aws.ToString(delim)), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			prefix := "Case-" + uid() + "/"
			start(t, b, prefix+"hit.jpg", strings.ToLower(prefix)+"miss.jpg")
			got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Prefix: &prefix, Delimiter: delim})
			if !slices.Equal(uploadKeys(got.Uploads), []string{prefix + "hit.jpg"}) || len(got.CommonPrefixes) != 0 {
				t.Errorf("got = %q %q", uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes))
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:3895
	t.Run("pages uploads with a delimiter", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		start(t, b, four...)
		var marker *string
		for i, want := range [][2][]string{{nil, {"nested/"}}, {{"test-1.jpg"}, nil}, {{"test-2.jpg"}, nil}, {{"test-3.jpg"}, nil}} {
			got := list(t, &s3.ListMultipartUploadsInput{Bucket: &b, Delimiter: aws.String("/"), MaxUploads: aws.Int32(1), KeyMarker: marker})
			if !slices.Equal(uploadKeys(got.Uploads), want[0]) || !slices.Equal(prefixesOf(got.CommonPrefixes), want[1]) {
				t.Fatalf("page %d: got = %q %q, want = %q %q", i+1, uploadKeys(got.Uploads), prefixesOf(got.CommonPrefixes), want[0], want[1])
			}
			marker = got.NextKeyMarker
		}
	})
}

func TestS3ProtocolListParts(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	parts := func(t *testing.T, in *s3.ListPartsInput) *s3.ListPartsOutput {
		t.Helper()
		out, err := c.ListParts(t.Context(), in)
		if err != nil {
			t.Fatalf("ListParts: %v", err)
		}
		return out
	}

	// source: src/test/s3-protocol.test.ts:3965
	t.Run("reports a missing upload", func(t *testing.T) {
		_, err := c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: aws.String("no-bucket"), Key: aws.String("test-1.jpg"), UploadId: aws.String("test-upload-id")})
		if status(err) != http.StatusNotFound || apiMessage(err) != "Upload not found" {
			t.Errorf("got = %v, want = 404 Upload not found", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:3981, 4022
	t.Run("lists and pages parts", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		id := f.createUpload(t, b, "test-1.jpg", "image/jpg")
		for n := range int32(3) {
			f.uploadPart(t, b, "test-1.jpg", id, n+1, make([]byte, 5<<10))
		}
		all := parts(t, &s3.ListPartsInput{Bucket: &b, Key: aws.String("test-1.jpg"), UploadId: &id})
		if len(all.Parts) != 3 {
			t.Fatalf("parts: got = %d, want = 3", len(all.Parts))
		}
		for _, p := range all.Parts {
			if aws.ToInt64(p.Size) != 5<<10 {
				t.Errorf("part %d size: got = %d", aws.ToInt32(p.PartNumber), aws.ToInt64(p.Size))
			}
		}
		var marker *string
		for want := int32(1); want <= 3; want++ {
			got := parts(t, &s3.ListPartsInput{Bucket: &b, Key: aws.String("test-1.jpg"), UploadId: &id, MaxParts: aws.Int32(1), PartNumberMarker: marker})
			if len(got.Parts) != 1 || aws.ToInt32(got.Parts[0].PartNumber) != want {
				t.Fatalf("page %d: got = %+v", want, got.Parts)
			}
			marker = got.NextPartNumberMarker
		}
	})

	// source: src/test/s3-protocol.test.ts:4086
	t.Run("lists the latest upload of a part", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		id := f.createUpload(t, b, "test-1.jpg", "image/jpg")
		f.uploadPart(t, b, "test-1.jpg", id, 1, bytes.Repeat([]byte("a"), 5<<10))
		latest := f.uploadPart(t, b, "test-1.jpg", id, 1, bytes.Repeat([]byte("b"), 5<<10))
		f.uploadPart(t, b, "test-1.jpg", id, 2, bytes.Repeat([]byte("c"), 5<<10))
		got := parts(t, &s3.ListPartsInput{Bucket: &b, Key: aws.String("test-1.jpg"), UploadId: &id, MaxParts: aws.Int32(2)})
		if len(got.Parts) != 2 || aws.ToInt32(got.Parts[0].PartNumber) != 1 || aws.ToInt32(got.Parts[1].PartNumber) != 2 ||
			aws.ToString(got.Parts[0].ETag) != latest || aws.ToBool(got.IsTruncated) {
			t.Errorf("parts: got = %+v, truncated %v, want = 1 (%s) and 2", got.Parts, aws.ToBool(got.IsTruncated), latest)
		}
	})

	// source: src/test/s3-protocol.test.ts:4126
	t.Run("completes with the latest upload of a part when no list is sent", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		id := f.createUpload(t, b, "test-1.jpg", "image/jpg")
		f.uploadPart(t, b, "test-1.jpg", id, 1, bytes.Repeat([]byte("a"), 1024))
		f.uploadPart(t, b, "test-1.jpg", id, 1, bytes.Repeat([]byte("b"), 1024))
		if _, err := c.CompleteMultipartUpload(t.Context(), &s3.CompleteMultipartUploadInput{Bucket: &b, Key: aws.String("test-1.jpg"), UploadId: &id}); err != nil {
			t.Fatal(err)
		}
		if got := f.read(t, b, "test-1.jpg"); got != strings.Repeat("b", 1024) {
			t.Errorf("body: got = %d bytes, want = 1024 of b", len(got))
		}
	})
}

func TestS3ProtocolUploadPartCopy(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	copyPart := func(t *testing.T, b, key, id string, header http.Header) (int, http.Header, string) {
		t.Helper()
		return f.signed(t, http.MethodPut, "/s3/"+b+"/"+key, url.Values{"partNumber": {"1"}, "uploadId": {id}}, header, nil)
	}
	partSizes := func(t *testing.T, b, key, id string) ([]int64, []string) {
		t.Helper()
		out, err := c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: &b, Key: &key, UploadId: &id})
		if err != nil {
			t.Fatal(err)
		}
		var sizes []int64
		var etags []string
		for _, p := range out.Parts {
			sizes, etags = append(sizes, aws.ToInt64(p.Size)), append(etags, aws.ToString(p.ETag))
		}
		return sizes, etags
	}

	// source: src/test/s3-protocol.test.ts:4173
	t.Run("returns CopyPartResult as the XML root", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.put(t, b, "source.txt", "source")
		id := f.createUpload(t, b, "copy.txt", "text/plain")
		code, h, body := copyPart(t, b, "copy.txt", id, http.Header{"X-Amz-Copy-Source": {b + "/source.txt"}})
		if code != http.StatusOK || !strings.Contains(h.Get("Content-Type"), "application/xml") ||
			!strings.Contains(body, `?><CopyPartResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`) {
			t.Errorf("got = %d %s %s", code, h.Get("Content-Type"), body)
		}
	})

	// source: src/test/s3-protocol.test.ts:4229
	t.Run("copies inclusive source ranges", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.put(t, b, "source.txt", "0123456789")
		for _, tc := range []struct{ rng, want string }{
			{"bytes=0-0", "0"}, {"bytes=9-9", "9"}, {"bytes=0-9", "0123456789"}, {"bytes=2-5", "2345"},
		} {
			key := "range-copy-" + uid() + ".txt"
			id := f.createUpload(t, b, key, "text/plain")
			out, err := c.UploadPartCopy(t.Context(), &s3.UploadPartCopyInput{
				Bucket: &b, Key: &key, UploadId: &id, PartNumber: aws.Int32(1),
				CopySource: aws.String(b + "/source.txt"), CopySourceRange: aws.String(tc.rng),
			})
			if err != nil || out.CopyPartResult == nil || aws.ToString(out.CopyPartResult.ETag) == "" {
				t.Fatalf("%s: UploadPartCopy: %v", tc.rng, err)
			}
			if _, err := f.complete(t, b, key, id, aws.ToString(out.CopyPartResult.ETag)); err != nil {
				t.Fatalf("%s: complete: %v", tc.rng, err)
			}
			if got := f.read(t, b, key); got != tc.want {
				t.Errorf("%s: got = %q, want = %q", tc.rng, got, tc.want)
			}
		}
	})

	// source: src/test/s3-protocol.test.ts:4294
	t.Run("counts source ranges inclusively against the size limit", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.put(t, b, "source.txt", "0123456789")
		if code := f.svc.json(http.MethodPatch, "/v1/buckets/"+b+"?update_mask=fileSizeLimit", map[string]any{"file_size_limit": 1}, nil); code != http.StatusOK {
			t.Fatalf("PATCH bucket: got = %d", code)
		}
		id := f.createUpload(t, b, "limit.txt", "text/plain")
		_, err := c.UploadPartCopy(t.Context(), &s3.UploadPartCopyInput{
			Bucket: &b, Key: aws.String("limit.txt"), UploadId: &id, PartNumber: aws.Int32(1),
			CopySource: aws.String(b + "/source.txt"), CopySourceRange: aws.String("bytes=0-1"),
		})
		if status(err) != http.StatusRequestEntityTooLarge || apiCode(err) != "EntityTooLarge" || apiMessage(err) != "The object exceeded the maximum allowed size" {
			t.Errorf("got = %v, want = 413 EntityTooLarge", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:4351
	t.Run("copies a range of an object as a part", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "source.jpg", 12, nil)
		id := f.createUpload(t, b, "new.jpg", "image/jpg")
		code, _, body := copyPart(t, b, "new.jpg", id, http.Header{
			"X-Amz-Copy-Source": {b + "/source.jpg"}, "X-Amz-Copy-Source-Range": {"bytes=0-4096"}, "Accept": {"application/xml"},
		})
		body = body[strings.Index(body, "?>")+2:]
		if code != http.StatusOK || !strings.HasPrefix(body, "<CopyPartResult") || !strings.Contains(body, "<ETag>") ||
			!strings.Contains(body, "<LastModified>") || !strings.HasSuffix(body, "</CopyPartResult>") {
			t.Errorf("got = %d %s", code, body)
		}
		if sizes, _ := partSizes(t, b, "new.jpg", id); !slices.Equal(sizes, []int64{4097}) {
			t.Errorf("parts: got = %v, want = [4097]", sizes)
		}
	})

	// source: src/test/s3-protocol.test.ts:4407
	for _, sep := range []string{"/", "%2F"} {
		t.Run("copies a part with "+sep+" source separators", func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			const payload = "encoded-part-copy-source"
			f.put(t, b, "folder/my file+1?.txt", payload)
			id := f.createUpload(t, b, "copy.txt", "text/plain")
			src := b + sep + "folder" + sep + "my%20file%2B1%3F.txt"
			if code, _, body := copyPart(t, b, "copy.txt", id, http.Header{"X-Amz-Copy-Source": {src}}); code != http.StatusOK {
				t.Fatalf("copy: got = %d %s", code, body)
			}
			sizes, etags := partSizes(t, b, "copy.txt", id)
			if !slices.Equal(sizes, []int64{int64(len(payload))}) {
				t.Fatalf("parts: got = %v", sizes)
			}
			if _, err := f.complete(t, b, "copy.txt", id, etags...); err != nil {
				t.Fatal(err)
			}
			if got := f.read(t, b, "copy.txt"); got != payload {
				t.Errorf("body: got = %q", got)
			}
		})
	}
}

func TestS3ProtocolSessionToken(t *testing.T) {
	f := newS3Fix(t)
	anon := jwt(t, map[string]any{"role": "anon"})
	list := func(secret, token string) error {
		_, err := newS3(f.base, f.tenant, secret, token).ListBuckets(t.Context(), &s3.ListBucketsInput{})
		return err
	}

	// source: src/test/s3-protocol.test.ts:4520 (the anon key as secret is
	// dropped legacy behavior, parity §2)
	t.Run("authenticates a request signed with the tenant ID", func(t *testing.T) {
		if err := list(f.tenant, anon); err != nil {
			t.Error(err)
		}
	})

	// source: src/test/s3-protocol.test.ts:4534
	t.Run("rejects an unknown secret", func(t *testing.T) {
		if err := list("unknown-secret", anon); status(err) != http.StatusForbidden || apiCode(err) != "SignatureDoesNotMatch" {
			t.Errorf("got = %v, want = 403 SignatureDoesNotMatch", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:4549
	t.Run("rejects a session token that is not a JWT", func(t *testing.T) {
		if err := list(f.tenant, "not-a-jwt"); status(err) != http.StatusForbidden || apiCode(err) != "AccessDenied" {
			t.Errorf("got = %v, want = 403 AccessDenied", err)
		}
	})
}

// tampered sends a request signed over header and body, with extra headers
// added after signing.
func (f *s3fix) tampered(t *testing.T, method, path string, query url.Values, header, extra http.Header, body []byte) (int, string) {
	t.Helper()
	u := f.base + path
	if len(query) > 0 {
		u += "?" + strings.ReplaceAll(query.Encode(), "=&", "&")
	}
	req, err := http.NewRequestWithContext(t.Context(), method, u, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	sign(t, req, body)
	for k, v := range extra {
		req.Header[k] = v
	}
	code, _, out := send(t, req)
	return code, out
}

func TestS3ProtocolPresigned(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	pc := s3.NewPresignClient(c)
	head := func(t *testing.T, b, key string) *s3.HeadObjectOutput {
		t.Helper()
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil {
			t.Fatalf("HeadObject %s: %v", key, err)
		}
		return h
	}
	body := make([]byte, 1024)

	// source: src/test/s3-protocol.test.ts:4563
	t.Run("calls a method through a presigned URL", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		if code, _, out := fetch(t, http.MethodGet, f.presign(t, http.MethodGet, "/s3/"+b, url.Values{"versioning": {""}}), nil, nil); code != http.StatusOK {
			t.Errorf("got = %d %s", code, out)
		}
	})

	// source: src/test/s3-protocol.test.ts:4574
	t.Run("rejects an expired presigned URL", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		req, err := pc.PresignGetObject(t.Context(), &s3.GetObjectInput{Bucket: &b, Key: aws.String("k")}, s3.WithPresignExpires(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		if code, _, out := fetch(t, http.MethodGet, req.URL, nil, nil); code != http.StatusBadRequest {
			t.Errorf("got = %d %s, want = 400", code, out)
		}
	})

	// source: src/test/s3-protocol.test.ts:4587
	t.Run("counts metadata it cannot return", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "test-1.jpg", 2, map[string]string{"invalid-header-r": strings.Repeat("a", 9<<10)})
		if h := head(t, b, "test-1.jpg"); aws.ToInt32(h.MissingMeta) != 1 {
			t.Errorf("MissingMeta: got = %d, want = 1", aws.ToInt32(h.MissingMeta))
		}
	})

	// source: src/test/s3-protocol.test.ts:4605, 4839
	t.Run("uploads and fetches through presigned URLs", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		put, err := pc.PresignPutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		if err != nil {
			t.Fatal(err)
		}
		if code, _, out := fetch(t, http.MethodPut, put.URL, nil, make([]byte, 2048)); code != http.StatusOK {
			t.Fatalf("PUT: got = %d %s", code, out)
		}
		get, err := pc.PresignGetObject(t.Context(), &s3.GetObjectInput{Bucket: &b, Key: aws.String("test-1.jpg")})
		if err != nil {
			t.Fatal(err)
		}
		if code, _, out := fetch(t, http.MethodGet, get.URL, nil, nil); code != http.StatusOK || len(out) != 2048 {
			t.Errorf("GET: got = %d, %d bytes", code, len(out))
		}
		// source: src/test/s3-protocol.test.ts:4859, 4886
		bearer := http.Header{"Authorization": {"Bearer not-a-sigv4-value"}}
		if code, _, out := fetch(t, http.MethodGet, get.URL, bearer, nil); code != http.StatusOK {
			t.Errorf("GET with a bearer header: got = %d %s", code, out)
		}
		if code, _, out := fetch(t, http.MethodPut, put.URL, bearer, body); code != http.StatusOK {
			t.Errorf("PUT with a bearer header: got = %d %s", code, out)
		}
	})

	// source: src/test/s3-protocol.test.ts:4913
	t.Run("rejects a bearer header without a query signature", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		code, _, out := fetch(t, http.MethodGet, f.base+"/s3/"+b+"/test-key", http.Header{"Authorization": {"Bearer not-a-sigv4-value"}}, nil)
		if code != http.StatusForbidden || !strings.Contains(out, "AccessDenied") {
			t.Errorf("got = %d %s, want = 403 AccessDenied", code, out)
		}
	})

	// source: src/test/s3-protocol.test.ts:4631
	for _, v := range []string{"alpha,beta", ""} {
		t.Run(fmt.Sprintf("keeps presigned metadata value %q", v), func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			u := f.presign(t, http.MethodPut, "/s3/"+b+"/test-meta.jpg", url.Values{"x-amz-meta-foo": {v}})
			if code, _, out := fetch(t, http.MethodPut, u, nil, body); code != http.StatusOK {
				t.Fatalf("PUT: got = %d %s", code, out)
			}
			if h := head(t, b, "test-meta.jpg"); !maps.Equal(h.Metadata, map[string]string{"foo": v}) {
				t.Errorf("metadata: got = %v", h.Metadata)
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:4658
	t.Run("rejects repeated presigned metadata values", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u := f.presign(t, http.MethodPut, "/s3/"+b+"/k.jpg", url.Values{"x-amz-meta-foo": {"alpha", "beta"}})
		code, _, out := fetch(t, http.MethodPut, u, nil, body)
		if code != http.StatusBadRequest || !strings.Contains(out, "<Code>InvalidRequest</Code>") || !strings.Contains(out, "single string value") {
			t.Errorf("got = %d %s, want = 400 InvalidRequest", code, out)
		}
		if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("k.jpg")}); status(err) != http.StatusNotFound {
			t.Errorf("HeadObject: got = %v, want = 404", err)
		}
	})

	// source: src/test/s3-protocol.test.ts:4697
	t.Run("prefers query metadata over a header", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u := f.presign(t, http.MethodPut, "/s3/"+b+"/k.jpg", url.Values{"x-amz-meta-foo": {"bar"}})
		if code, _, out := fetch(t, http.MethodPut, u, http.Header{"X-Amz-Meta-Foo": {"baz"}}, body); code != http.StatusOK {
			t.Fatalf("PUT: got = %d %s", code, out)
		}
		if h := head(t, b, "k.jpg"); !maps.Equal(h.Metadata, map[string]string{"foo": "bar"}) {
			t.Errorf("metadata: got = %v", h.Metadata)
		}
	})

	// source: src/test/s3-protocol.test.ts:4719
	t.Run("routes a presigned copy URL to CopyObject", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		f.upload(t, b, "source.jpg", 1, nil)
		f.upload(t, b, "dest.jpg", 2, nil)
		u := f.presign(t, http.MethodPut, "/s3/"+b+"/dest.jpg", url.Values{
			"x-amz-copy-source": {b + "/source.jpg"}, "x-amz-metadata-directive": {"REPLACE"}, "x-amz-meta-copied": {"yes"},
		})
		if code, _, out := fetch(t, http.MethodPut, u, nil, nil); code != http.StatusOK {
			t.Fatalf("PUT: got = %d %s", code, out)
		}
		if h := head(t, b, "dest.jpg"); aws.ToInt64(h.ContentLength) != 1024 || !maps.Equal(h.Metadata, map[string]string{"copied": "yes"}) {
			t.Errorf("HeadObject: got = %d %v", aws.ToInt64(h.ContentLength), h.Metadata)
		}
	})

	// source: src/test/s3-protocol.test.ts:4745, 4769
	for name, edit := range map[string]func(url.Values){
		"a tampered metadata value": func(q url.Values) { q.Set("x-amz-meta-foo", "tampered") },
		"injected metadata":         func(q url.Values) { q.Set("x-amz-meta-injected", "attacker-controlled") },
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			b := f.bucket(t, "TestBucket", true)
			u, err := url.Parse(f.presign(t, http.MethodPut, "/s3/"+b+"/k.jpg", url.Values{"x-amz-meta-foo": {"bar"}}))
			if err != nil {
				t.Fatal(err)
			}
			q := u.Query()
			edit(q)
			u.RawQuery = q.Encode()
			if code, _, out := fetch(t, http.MethodPut, u.String(), nil, body); code != http.StatusForbidden || !strings.Contains(out, "SignatureDoesNotMatch") {
				t.Errorf("got = %d %s, want = 403 SignatureDoesNotMatch", code, out)
			}
		})
	}

	// source: src/test/s3-protocol.test.ts:4792
	t.Run("completes a multipart upload through presigned URLs", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		path := "/s3/" + b + "/presigned-mpu.jpg"
		code, _, out := fetch(t, http.MethodPost, f.presign(t, http.MethodPost, path, url.Values{"uploads": {""}, "x-amz-meta-foo": {"bar"}}), nil, nil)
		m := regexp.MustCompile(`<UploadId>([^<]+)</UploadId>`).FindStringSubmatch(out)
		if code != http.StatusOK || m == nil {
			t.Fatalf("create: got = %d %s", code, out)
		}
		code, h, out := fetch(t, http.MethodPut, f.presign(t, http.MethodPut, path, url.Values{"partNumber": {"1"}, "uploadId": {m[1]}}), nil, bytes.Repeat([]byte("a"), 1024))
		if code != http.StatusOK {
			t.Fatalf("part: got = %d %s", code, out)
		}
		xml := `<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Part><PartNumber>1</PartNumber><ETag>` +
			h.Get("ETag") + `</ETag></Part></CompleteMultipartUpload>`
		if code, _, out := fetch(t, http.MethodPost, f.presign(t, http.MethodPost, path, url.Values{"uploadId": {m[1]}}),
			http.Header{"Content-Type": {"application/xml"}}, []byte(xml)); code != http.StatusOK {
			t.Fatalf("complete: got = %d %s", code, out)
		}
		if h := head(t, b, "presigned-mpu.jpg"); aws.ToInt64(h.ContentLength) != 1024 || !maps.Equal(h.Metadata, map[string]string{"foo": "bar"}) {
			t.Errorf("HeadObject: got = %d %v", aws.ToInt64(h.ContentLength), h.Metadata)
		}
	})

	// source: src/test/s3-protocol.test.ts:4930
	t.Run("rejects a presigned PUT with an unsigned copy source", func(t *testing.T) {
		src, dst := f.bucket(t, "TestBucket", true), f.bucket(t, "TestBucket", true)
		f.put(t, src, "secret.txt", "THIS-IS-THE-VICTIM-FILE")
		f.put(t, dst, "target.txt", "PLACEHOLDER-ORIGINAL-CONTENT")
		u := f.presign(t, http.MethodPut, "/s3/"+dst+"/target.txt", nil)
		code, _, out := fetch(t, http.MethodPut, u, http.Header{"X-Amz-Copy-Source": {src + "/secret.txt"}}, nil)
		if code != http.StatusForbidden || !strings.Contains(out, "AccessDenied") {
			t.Errorf("got = %d %s, want = 403 AccessDenied", code, out)
		}
		if got := f.read(t, dst, "target.txt"); got != "PLACEHOLDER-ORIGINAL-CONTENT" {
			t.Errorf("target: got = %q", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:5446
	t.Run("takes an unsigned content type on a presigned upload", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		u := f.presign(t, http.MethodPut, "/s3/"+b+"/target.png", nil)
		if code, _, out := fetch(t, http.MethodPut, u, http.Header{"Content-Type": {"image/png"}}, []byte("fake-png-bytes")); code != http.StatusOK {
			t.Fatalf("PUT: got = %d %s", code, out)
		}
		if h := head(t, b, "target.png"); aws.ToString(h.ContentType) != "image/png" {
			t.Errorf("ContentType: got = %v", aws.ToString(h.ContentType))
		}
	})
}

func TestS3ProtocolUnsignedHeaders(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	contentType := func(t *testing.T, b, key string) *s3.HeadObjectOutput {
		t.Helper()
		h, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key})
		if err != nil {
			t.Fatalf("HeadObject %s: %v", key, err)
		}
		return h
	}
	copySrc := func(b string) http.Header { return http.Header{"X-Amz-Copy-Source": {b + "/source.txt"}} }
	replace := func(b string) http.Header {
		h := copySrc(b)
		h.Set("X-Amz-Metadata-Directive", "REPLACE")
		return h
	}
	withSource := func(t *testing.T) string {
		t.Helper()
		b := f.bucket(t, "TestBucket", true)
		if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{Bucket: &b, Key: aws.String("source.txt"), Body: strings.NewReader("0123456789"), ContentType: aws.String("text/plain")}); err != nil {
			t.Fatal(err)
		}
		return b
	}
	part := func(t *testing.T, b string) url.Values {
		t.Helper()
		return url.Values{"partNumber": {"1"}, "uploadId": {f.createUpload(t, b, "target.txt", "text/plain")}}
	}
	denied := func(t *testing.T) func(int, string) {
		t.Helper()
		return func(code int, out string) {
			t.Helper()
			if code != http.StatusForbidden || !strings.Contains(out, "AccessDenied") {
				t.Errorf("got = %d %s, want = 403 AccessDenied", code, out)
			}
		}
	}
	allowed := func(t *testing.T) func(int, string) {
		t.Helper()
		return func(code int, out string) {
			t.Helper()
			if code != http.StatusOK {
				t.Fatalf("got = %d %s, want = 200", code, out)
			}
		}
	}
	obj := func(b string) string { return "/s3/" + b + "/target.txt" }
	hello := []byte("hello-world")

	// source: src/test/s3-protocol.test.ts:4973
	t.Run("rejects an unsigned copy source on a PUT", func(t *testing.T) {
		src, dst := withSource(t), f.bucket(t, "TestBucket", true)
		denied(t)(f.tampered(t, http.MethodPut, obj(dst), nil, nil, copySrc(src), nil))
	})

	// source: src/test/s3-protocol.test.ts:5001
	t.Run("rejects an unsigned copy source on an UploadPart", func(t *testing.T) {
		src, dst := withSource(t), f.bucket(t, "TestBucket", true)
		denied(t)(f.tampered(t, http.MethodPut, obj(dst), part(t, dst), nil, copySrc(src), nil))
	})

	// source: src/test/s3-protocol.test.ts:5043, 5073, 5176
	for name, extra := range map[string]http.Header{
		"copy-source-if-none-match": {"X-Amz-Copy-Source-If-None-Match": {"*"}},
		"x-amz-metadata-directive":  {"X-Amz-Metadata-Directive": {"REPLACE"}},
	} {
		t.Run("rejects an unsigned "+name+" on a CopyObject", func(t *testing.T) {
			b := withSource(t)
			denied(t)(f.tampered(t, http.MethodPut, obj(b), nil, copySrc(b), extra, nil))
		})
	}
	t.Run("rejects unsigned metadata on a REPLACE CopyObject", func(t *testing.T) {
		b := withSource(t)
		denied(t)(f.tampered(t, http.MethodPut, obj(b), nil, replace(b), http.Header{"X-Amz-Meta-Injected": {"attacker-controlled"}}, nil))
	})

	// source: src/test/s3-protocol.test.ts:5103, 5140
	t.Run("takes an unsigned content type on a CopyObject only with REPLACE", func(t *testing.T) {
		b := withSource(t)
		html := http.Header{"Content-Type": {"text/html"}}
		allowed(t)(f.tampered(t, http.MethodPut, "/s3/"+b+"/replaced.txt", nil, replace(b), html, nil))
		allowed(t)(f.tampered(t, http.MethodPut, "/s3/"+b+"/copied.txt", nil, copySrc(b), html, nil))
		if got := aws.ToString(contentType(t, b, "replaced.txt").ContentType); got != "text/html" {
			t.Errorf("REPLACE: got = %s, want = text/html", got)
		}
		if got := aws.ToString(contentType(t, b, "copied.txt").ContentType); got != "text/plain" {
			t.Errorf("COPY: got = %s, want = text/plain", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:5207, 5228
	t.Run("requires x-amz-acl to be signed on CreateBucket", func(t *testing.T) {
		acl := http.Header{"X-Amz-Acl": {"public-read"}}
		denied(t)(f.tampered(t, http.MethodPut, "/s3/sbio-test-"+uid(), nil, nil, acl, nil))
		b := "sbio-test-" + uid()
		allowed(t)(f.tampered(t, http.MethodPut, "/s3/"+b, nil, acl, nil, nil))
		t.Cleanup(func() { _, _ = c.DeleteBucket(context.Background(), &s3.DeleteBucketInput{Bucket: &b}) })
	})

	// source: src/test/s3-protocol.test.ts:5248, 5292
	t.Run("requires the copy source range to be signed on UploadPartCopy", func(t *testing.T) {
		b := withSource(t)
		denied(t)(f.tampered(t, http.MethodPut, obj(b), part(t, b), copySrc(b), http.Header{"X-Amz-Copy-Source-Range": {"bytes=0-3"}}, nil))
		allowed(t)(f.tampered(t, http.MethodPut, obj(b), part(t, b), copySrc(b), http.Header{"Content-Type": {"text/html"}}, nil))
	})

	// source: src/test/s3-protocol.test.ts:5335, 5364
	t.Run("rejects unsigned metadata on uploads", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		meta := http.Header{"X-Amz-Meta-Injected": {"attacker-controlled"}}
		denied(t)(f.tampered(t, http.MethodPut, obj(b), nil, nil, meta, hello))
		if _, err := c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: aws.String("target.txt")}); err == nil {
			t.Error("HeadObject: got = the object, want = none")
		}
		denied(t)(f.tampered(t, http.MethodPost, obj(b), url.Values{"uploads": {""}}, nil, meta, nil))
	})

	// source: src/test/s3-protocol.test.ts:5390, 5419
	t.Run("takes an unsigned content type and encoding on a PutObject", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		allowed(t)(f.tampered(t, http.MethodPut, "/s3/"+b+"/a.txt", nil, nil, http.Header{"Content-Type": {"text/html"}}, hello))
		allowed(t)(f.tampered(t, http.MethodPut, "/s3/"+b+"/b.txt", nil, nil, http.Header{"Content-Encoding": {"gzip, aws-chunked"}}, hello))
		if got := aws.ToString(contentType(t, b, "a.txt").ContentType); got != "text/html" {
			t.Errorf("ContentType: got = %s", got)
		}
		if got := aws.ToString(contentType(t, b, "b.txt").ContentEncoding); got != "gzip" {
			t.Errorf("ContentEncoding: got = %s", got)
		}
	})

	// source: src/test/s3-protocol.test.ts:5468, 5493
	t.Run("takes an unsigned content type and encoding on a CreateMultipartUpload", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		for _, h := range []http.Header{{"Content-Type": {"application/json"}}, {"Content-Encoding": {"gzip, aws-chunked"}}} {
			allowed(t)(f.tampered(t, http.MethodPost, obj(b), url.Values{"uploads": {""}}, nil, h, nil))
		}
	})

	// source: src/test/s3-protocol.test.ts:5518
	t.Run("rejects an unsigned decoded content length on an UploadPart", func(t *testing.T) {
		b := f.bucket(t, "TestBucket", true)
		denied(t)(f.tampered(t, http.MethodPut, obj(b), part(t, b), nil, http.Header{"X-Amz-Decoded-Content-Length": {"999999"}}, []byte("part-body")))
	})
}

func TestS3ProtocolResponseOverrides(t *testing.T) {
	f := newS3Fix(t)
	b := f.bucket(t, "TestBucket", true)
	f.upload(t, b, "test.jpg", 2, nil)
	get := func(t *testing.T, in s3.GetObjectInput) *s3.GetObjectOutput {
		t.Helper()
		in.Bucket, in.Key = &b, aws.String("test.jpg")
		out, _ := f.get(t, &in)
		return out
	}

	// source: src/test/s3-protocol.test.ts:5558, 5597, 5614, 5631
	t.Run("overrides response headers", func(t *testing.T) {
		out := get(t, s3.GetObjectInput{
			ResponseContentDisposition: aws.String(`inline; filename="test.txt"`), ResponseContentType: aws.String("application/octet-stream"),
			ResponseCacheControl: aws.String("max-age=0"), ResponseContentLanguage: aws.String("en-US"), ResponseContentEncoding: aws.String("gzip"),
		})
		got := []string{
			aws.ToString(out.ContentDisposition), aws.ToString(out.ContentType), aws.ToString(out.CacheControl),
			aws.ToString(out.ContentLanguage), aws.ToString(out.ContentEncoding),
		}
		if want := []string{`inline; filename="test.txt"`, "application/octet-stream", "max-age=0", "en-US", "gzip"}; !slices.Equal(got, want) {
			t.Errorf("got = %q, want = %q", got, want)
		}
	})

	// source: src/test/s3-protocol.test.ts:5575
	t.Run("overrides the disposition through a presigned URL", func(t *testing.T) {
		req, err := s3.NewPresignClient(f.c).PresignGetObject(t.Context(), &s3.GetObjectInput{
			Bucket: &b, Key: aws.String("test.jpg"), ResponseContentDisposition: aws.String(`attachment; filename="presigned.pdf"`),
		})
		if err != nil {
			t.Fatal(err)
		}
		code, h, _ := fetch(t, http.MethodGet, req.URL, nil, nil)
		if code != http.StatusOK || h.Get("Content-Disposition") != `attachment; filename="presigned.pdf"` {
			t.Errorf("got = %d %q", code, h.Get("Content-Disposition"))
		}
	})

	// source: src/test/s3-protocol.test.ts:5656
	t.Run("overrides Expires", func(t *testing.T) {
		exp := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		if got := aws.ToString(get(t, s3.GetObjectInput{ResponseExpires: &exp}).ExpiresString); got != exp.Format(http.TimeFormat) {
			t.Errorf("got = %q, want = %q", got, exp.Format(http.TimeFormat))
		}
	})

	// source: src/test/s3-protocol.test.ts:5675-5762
	t.Run("drops overrides with invalid characters", func(t *testing.T) {
		out := get(t, s3.GetObjectInput{
			ResponseContentDisposition: aws.String("attachment; filename=\"test\n\r\x00.txt\""),
			ResponseContentType:        aws.String("text/html\nX-Evil: injection\r\x00"),
			ResponseCacheControl:       aws.String("no-cache\nX-Evil: header\r\x00"),
			ResponseContentEncoding:    aws.String("gzip\nX-Evil: header\r\x00"),
			ResponseContentLanguage:    aws.String("en-US\nX-Evil: header\r\x00"),
		})
		if out.ContentDisposition != nil || out.ContentEncoding != nil || out.ContentLanguage != nil ||
			aws.ToString(out.ContentType) != "image/jpg" || aws.ToString(out.CacheControl) != "no-cache" {
			t.Errorf("got = %v %v %v %v %v", out.ContentDisposition, out.ContentEncoding, out.ContentLanguage, aws.ToString(out.ContentType), aws.ToString(out.CacheControl))
		}
	})
}

func TestS3BucketVersioning(t *testing.T) {
	f := newS3Fix(t)
	c := f.c
	create := func(t *testing.T, status types.BucketVersioningStatus) string {
		t.Helper()
		b := "versioning-" + uid()
		if _, err := c.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &b}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = c.DeleteBucket(context.Background(), &s3.DeleteBucketInput{Bucket: &b}) })
		if status != "" {
			if _, err := c.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
				Bucket: &b, VersioningConfiguration: &types.VersioningConfiguration{Status: status},
			}); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	statusOf := func(t *testing.T, b string) types.BucketVersioningStatus {
		t.Helper()
		out, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: &b})
		if err != nil {
			t.Fatal(err)
		}
		return out.Status
	}
	putXML := func(t *testing.T, b, xml string) (int, string) {
		t.Helper()
		code, _, out := f.signed(t, http.MethodPut, "/s3/"+b, url.Values{"versioning": {""}}, nil, []byte(xml))
		return code, out
	}
	const ns = `xmlns="http://s3.amazonaws.com/doc/2006-03-01/"`

	// source: src/test/s3-object-versioning.test.ts:84
	t.Run("reports a never-configured bucket as empty", func(t *testing.T) {
		b := create(t, "")
		out, err := c.GetBucketVersioning(t.Context(), &s3.GetBucketVersioningInput{Bucket: &b})
		if err != nil || out.Status != "" || out.MFADelete != "" {
			t.Fatalf("got = %+v %v", out, err)
		}
		code, _, body := fetch(t, http.MethodGet, f.presign(t, http.MethodGet, "/s3/"+b, url.Values{"versioning": {""}}), http.Header{"Accept": {"application/xml"}}, nil)
		// encoding/xml writes an empty element as a start and end tag, where
		// upstream self-closes it; the documents are equal.
		if body = body[strings.Index(body, "?>")+2:]; code != http.StatusOK || body != `<VersioningConfiguration `+ns+`></VersioningConfiguration>` {
			t.Errorf("raw: got = %d %s", code, body)
		}
	})

	// source: src/test/s3-object-versioning.test.ts:100
	t.Run("enables and suspends versioning", func(t *testing.T) {
		b := create(t, types.BucketVersioningStatusEnabled)
		if got := statusOf(t, b); got != types.BucketVersioningStatusEnabled {
			t.Errorf("got = %q, want = Enabled", got)
		}
		if _, err := c.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
			Bucket: &b, VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusSuspended},
		}); err != nil {
			t.Fatal(err)
		}
		if got := statusOf(t, b); got != types.BucketVersioningStatusSuspended {
			t.Errorf("got = %q, want = Suspended", got)
		}
	})

	// source: src/test/s3-object-versioning.test.ts:117
	t.Run("rejects an unknown status", func(t *testing.T) {
		b := create(t, "")
		_, err := c.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{
			Bucket: &b, VersioningConfiguration: &types.VersioningConfiguration{Status: "Disabled"},
		})
		if status(err) != http.StatusBadRequest || apiCode(err) != "MalformedXML" {
			t.Errorf("got = %v, want = 400 MalformedXML", err)
		}
	})

	// source: src/test/s3-object-versioning.test.ts:157
	for name, xml := range map[string]string{
		"text content":                     `<VersioningConfiguration ` + ns + `>garbage</VersioningConfiguration>`,
		"an unknown element":               `<VersioningConfiguration ` + ns + `><Foo/></VersioningConfiguration>`,
		"an unknown element beside Status": `<VersioningConfiguration ` + ns + `><Status>Enabled</Status><Foo/></VersioningConfiguration>`,
		"a padded Status":                  `<VersioningConfiguration ` + ns + `><Status> Enabled </Status></VersioningConfiguration>`,
		"an invalid MfaDelete":             `<VersioningConfiguration ` + ns + `><Status>Enabled</Status><MfaDelete>garbage</MfaDelete></VersioningConfiguration>`,
		"an invalid MfaDelete alone":       `<VersioningConfiguration ` + ns + `><MfaDelete>garbage</MfaDelete></VersioningConfiguration>`,
	} {
		t.Run("rejects "+name+" as MalformedXML", func(t *testing.T) {
			b := create(t, "")
			if code, out := putXML(t, b, xml); code != http.StatusBadRequest || !strings.Contains(out, "<Code>MalformedXML</Code>") {
				t.Errorf("got = %d %s, want = 400 MalformedXML", code, out)
			}
			if got := statusOf(t, b); got != "" {
				t.Errorf("status: got = %q, want = none", got)
			}
		})
	}

	// source: src/test/s3-object-versioning.test.ts:186
	for name, xml := range map[string]string{
		"an empty configuration":   `<VersioningConfiguration ` + ns + `/>`,
		"an empty unqualified one": `<VersioningConfiguration/>`,
		"only whitespace":          "<VersioningConfiguration " + ns + ">\n  </VersioningConfiguration>",
		"only MfaDelete":           `<VersioningConfiguration ` + ns + `><MfaDelete>Disabled</MfaDelete></VersioningConfiguration>`,
	} {
		t.Run("rejects "+name+" without a Status", func(t *testing.T) {
			b := create(t, "")
			code, out := putXML(t, b, xml)
			if code != http.StatusBadRequest || !strings.Contains(out, "<Code>IllegalVersioningConfigurationException</Code>") ||
				!strings.Contains(out, "<Message>The Versioning element must be specified</Message>") {
				t.Errorf("got = %d %s", code, out)
			}
		})
	}

	// source: src/test/s3-object-versioning.test.ts:203, 214
	for name, xml := range map[string]string{
		"MfaDelete Disabled beside a Status": `<VersioningConfiguration ` + ns + `><Status>Enabled</Status><MfaDelete>Disabled</MfaDelete></VersioningConfiguration>`,
		"whitespace between elements":        "<VersioningConfiguration " + ns + ">\n  <Status>Enabled</Status>\n</VersioningConfiguration>",
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			b := create(t, "")
			if code, out := putXML(t, b, xml); code != http.StatusOK {
				t.Fatalf("got = %d %s", code, out)
			}
			if got := statusOf(t, b); got != types.BucketVersioningStatusEnabled {
				t.Errorf("status: got = %q, want = Enabled", got)
			}
		})
	}
}
