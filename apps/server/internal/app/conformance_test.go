package app_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// conformanceServer runs a single-tenant server on PostgreSQL with a
// RustFS bucket as its backend, and returns its URL; opts adjust the
// configuration.
func conformanceServer(t *testing.T, opts ...func(*config.Config)) string {
	t.Helper()
	if srv == nil || rustfs == nil {
		t.Skip("no PostgreSQL or RustFS server (Docker unavailable or -short)")
	}
	b := rustfs.Bucket(t)
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendS3Bucket, cfg.BackendS3Endpoint = "s3", b.Bucket, b.Endpoint
	cfg.BackendS3ForcePathStyle, cfg.BackendS3AccessKeyID, cfg.BackendS3SecretAccessKey = true, b.AccessKeyID, b.SecretAccessKey
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	cfg.TUSPartSize = 5 << 20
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
	return hs.URL
}

// sdkClient is an S3 client with the SDK's default options, checksums
// included, as applications use it.
func sdkClient(base string) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(base + "/s3"),
		Region:       "us-east-1",
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDTEST", "secret-key", ""),
	})
}

func errorCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func readAll(t *testing.T, out *s3.GetObjectOutput, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestConformanceS3 drives the S3 endpoint with the AWS SDK for Go v2 and
// its transfer manager, the bytes landing in RustFS.
func TestConformanceS3(t *testing.T) {
	base := conformanceServer(t)
	ctx := t.Context()
	c := sdkClient(base)
	bucket := aws.String("conformance")
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: bucket}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}

	t.Run("objects", func(t *testing.T) {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{
			Bucket: bucket, Key: aws.String("docs/readme.txt"), Body: strings.NewReader("hello, conformance"),
			ContentType: aws.String("text/plain"), CacheControl: aws.String("max-age=60"),
			Metadata: map[string]string{"owner": "qa"}, ChecksumAlgorithm: types.ChecksumAlgorithmCrc32,
		})
		if err != nil {
			t.Fatalf("PutObject: %v", err)
		}
		head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String("docs/readme.txt")})
		if err != nil {
			t.Fatalf("HeadObject: %v", err)
		}
		if aws.ToInt64(head.ContentLength) != 18 || aws.ToString(head.ContentType) != "text/plain" ||
			aws.ToString(head.CacheControl) != "max-age=60" || head.Metadata["owner"] != "qa" {
			t.Errorf("HeadObject = %d %q %q %v", aws.ToInt64(head.ContentLength), aws.ToString(head.ContentType),
				aws.ToString(head.CacheControl), head.Metadata)
		}
		out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("docs/readme.txt"), Range: aws.String("bytes=7-17")})
		if got := readAll(t, out, err); got != "conformance" || aws.ToString(out.ContentRange) != "bytes 7-17/18" {
			t.Errorf("ranged GetObject = %q %q, want = conformance bytes 7-17/18", got, aws.ToString(out.ContentRange))
		}
		_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("docs/readme.txt"), IfNoneMatch: head.ETag})
		if errorCode(err) != "NotModified" {
			t.Errorf("GetObject If-None-Match = %v, want = NotModified", err)
		}
		_, err = c.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket: bucket, Key: aws.String("docs/copy.txt"), CopySource: aws.String("conformance/docs/readme.txt"),
			MetadataDirective: types.MetadataDirectiveReplace, ContentType: aws.String("text/markdown"),
		})
		if err != nil {
			t.Fatalf("CopyObject: %v", err)
		}
		out, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("docs/copy.txt")})
		if got := readAll(t, out, err); got != "hello, conformance" || aws.ToString(out.ContentType) != "text/markdown" {
			t.Errorf("copied GetObject = %q %q", got, aws.ToString(out.ContentType))
		}
		_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("docs/none")})
		var nsk *types.NoSuchKey
		if !errors.As(err, &nsk) {
			t.Errorf("GetObject of a missing key = %v, want = NoSuchKey", err)
		}
	})

	t.Run("listing", func(t *testing.T) {
		var want []string
		for i := range 12 {
			key := fmt.Sprintf("list/%c/item-%02d", 'a'+i%3, i)
			want = append(want, key)
			if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String(key), Body: strings.NewReader("x")}); err != nil {
				t.Fatalf("PutObject %s: %v", key, err)
			}
		}
		slices.Sort(want)
		var keys []string
		p := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String("list/"), MaxKeys: aws.Int32(5)})
		pages := 0
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				t.Fatalf("ListObjectsV2: %v", err)
			}
			pages++
			for _, o := range page.Contents {
				keys = append(keys, aws.ToString(o.Key))
			}
		}
		if !slices.Equal(keys, want) || pages != 3 {
			t.Errorf("listed %d pages %v, want = 3 pages %v", pages, keys, want)
		}
		page, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String("list/"), Delimiter: aws.String("/")})
		if err != nil {
			t.Fatalf("ListObjectsV2 with a delimiter: %v", err)
		}
		var prefixes []string
		for _, cp := range page.CommonPrefixes {
			prefixes = append(prefixes, aws.ToString(cp.Prefix))
		}
		if !slices.Equal(prefixes, []string{"list/a/", "list/b/", "list/c/"}) || len(page.Contents) != 0 {
			t.Errorf("delimited listing = %v and %d objects", prefixes, len(page.Contents))
		}
		var ids []types.ObjectIdentifier
		for _, k := range want {
			ids = append(ids, types.ObjectIdentifier{Key: aws.String(k)})
		}
		del, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: bucket, Delete: &types.Delete{Objects: ids}})
		if err != nil || len(del.Deleted) != len(want) || len(del.Errors) != 0 {
			t.Fatalf("DeleteObjects = %+v, %v", del, err)
		}
		left, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: bucket, Prefix: aws.String("list/")})
		if err != nil || aws.ToInt32(left.KeyCount) != 0 {
			t.Errorf("after DeleteObjects: %+v, %v", left, err)
		}
	})

	t.Run("multipart", func(t *testing.T) {
		data := bytes.Repeat([]byte("0123456789abcdef"), (12<<20)/16+7)
		tm := transfermanager.New(c, func(o *transfermanager.Options) {
			o.PartSizeBytes, o.MultipartUploadThreshold, o.Concurrency = 5<<20, 5<<20, 3
		})
		res, err := tm.UploadObject(ctx, &transfermanager.UploadObjectInput{Bucket: bucket, Key: aws.String("big/blob.bin"), Body: bytes.NewReader(data)})
		if err != nil {
			t.Fatalf("Upload: %v", err)
		}
		if !strings.HasSuffix(aws.ToString(res.ETag), `-3"`) {
			t.Errorf("multipart ETag = %s, want = a 3-part ETag", aws.ToString(res.ETag))
		}
		out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("big/blob.bin")})
		if got := readAll(t, out, err); sha256.Sum256([]byte(got)) != sha256.Sum256(data) {
			t.Errorf("downloaded %d bytes, want = the %d uploaded", len(got), len(data))
		}

		// An abandoned upload is listed, its parts too, until aborted.
		cm, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: bucket, Key: aws.String("big/abandoned.bin")})
		if err != nil {
			t.Fatalf("CreateMultipartUpload: %v", err)
		}
		_, err = c.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: bucket, Key: aws.String("big/abandoned.bin"), UploadId: cm.UploadId, PartNumber: aws.Int32(1),
			Body: bytes.NewReader(data[:5<<20]),
		})
		if err != nil {
			t.Fatalf("UploadPart: %v", err)
		}
		parts, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: bucket, Key: aws.String("big/abandoned.bin"), UploadId: cm.UploadId})
		if err != nil || len(parts.Parts) != 1 || aws.ToInt64(parts.Parts[0].Size) != 5<<20 {
			t.Errorf("ListParts = %+v, %v", parts, err)
		}
		uploads, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: bucket})
		if err != nil || len(uploads.Uploads) != 1 || aws.ToString(uploads.Uploads[0].UploadId) != aws.ToString(cm.UploadId) {
			t.Errorf("ListMultipartUploads = %+v, %v", uploads, err)
		}
		if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: bucket, Key: aws.String("big/abandoned.bin"), UploadId: cm.UploadId}); err != nil {
			t.Fatalf("AbortMultipartUpload: %v", err)
		}
		uploads, err = c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: bucket})
		if err != nil || len(uploads.Uploads) != 0 {
			t.Errorf("ListMultipartUploads after abort = %+v, %v", uploads, err)
		}
	})

	t.Run("presigned", func(t *testing.T) {
		ps := s3.NewPresignClient(c)
		put, err := ps.PresignPutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("signed/note.txt")}, s3.WithPresignExpires(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if code := presigned(t, put.Method, put.URL, "signed body"); code != http.StatusOK {
			t.Fatalf("presigned PUT = %d", code)
		}
		get, err := ps.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("signed/note.txt")}, s3.WithPresignExpires(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequestWithContext(ctx, get.Method, get.URL, http.NoBody)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(b) != "signed body" {
			t.Errorf("presigned GET = %d %q", resp.StatusCode, b)
		}
		tampered := strings.Replace(get.URL, "note.txt", "other.txt", 1)
		req, _ = http.NewRequestWithContext(ctx, http.MethodGet, tampered, http.NoBody)
		if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("tampered presigned GET = %v, %v, want = 403", resp, err)
		} else {
			_ = resp.Body.Close()
		}
	})
}

func presigned(t *testing.T, method, target, body string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// tusClient is a TUS 1.0 core and creation client: it creates an upload,
// asks the server for its offset, and sends the rest in chunks.
type tusClient struct {
	t        *testing.T
	endpoint string
	token    string
	chunk    int
}

func (c *tusClient) do(method, target string, body []byte, header map[string]string) *http.Response {
	c.t.Helper()
	req, err := http.NewRequestWithContext(c.t.Context(), method, target, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Authorization", "Bearer "+c.token)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

// create creates an upload of size bytes and returns its URL.
func (c *tusClient) create(size int, meta map[string]string) string {
	c.t.Helper()
	var pairs []string
	for _, k := range slices.Sorted(maps.Keys(meta)) {
		pairs = append(pairs, k+" "+base64.StdEncoding.EncodeToString([]byte(meta[k])))
	}
	resp := c.do(http.MethodPost, c.endpoint, nil, map[string]string{
		"Upload-Length": strconv.Itoa(size), "Upload-Metadata": strings.Join(pairs, ","), "X-Upsert": "true",
	})
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Location") == "" {
		c.t.Fatalf("create = %d %v", resp.StatusCode, resp.Header)
	}
	loc, err := url.Parse(c.endpoint)
	if err != nil {
		c.t.Fatal(err)
	}
	ref, err := loc.Parse(resp.Header.Get("Location"))
	if err != nil {
		c.t.Fatal(err)
	}
	return ref.String()
}

// offset asks the server how much of an upload it holds.
func (c *tusClient) offset(upload string) int {
	c.t.Helper()
	resp := c.do(http.MethodHead, upload, nil, nil)
	n, err := strconv.Atoi(resp.Header.Get("Upload-Offset"))
	if resp.StatusCode != http.StatusOK || err != nil {
		c.t.Fatalf("HEAD = %d %v", resp.StatusCode, resp.Header)
	}
	return n
}

// send uploads data from the server's offset, at most max chunks; max < 0
// sends everything.
func (c *tusClient) send(upload string, data []byte, maxChunks int) int {
	c.t.Helper()
	off := c.offset(upload)
	for n := 0; off < len(data) && n != maxChunks; n++ {
		end := min(off+c.chunk, len(data))
		resp := c.do(http.MethodPatch, upload, data[off:end], map[string]string{
			"Content-Type": "application/offset+octet-stream", "Upload-Offset": strconv.Itoa(off),
		})
		next, err := strconv.Atoi(resp.Header.Get("Upload-Offset"))
		if resp.StatusCode != http.StatusNoContent || err != nil || next != end {
			c.t.Fatalf("PATCH at %d = %d %v", off, resp.StatusCode, resp.Header)
		}
		off = next
	}
	return off
}

// TestConformanceTUS uploads over TUS 1.0, resuming an interrupted upload
// from the offset the server reports, the bytes landing in RustFS.
func TestConformanceTUS(t *testing.T) {
	base := conformanceServer(t)
	tok := jwt(t, map[string]any{"role": "service_role"})
	svc := &client{t: t, base: base, token: tok}
	if code := svc.json("POST", "/v1/buckets", map[string]any{"id": "media"}, nil); code != http.StatusOK {
		t.Fatalf("create bucket = %d", code)
	}
	data := bytes.Repeat([]byte("tus-conformance!"), (14<<20)/16)
	tc := &tusClient{t: t, endpoint: base + "/upload/resumable", token: tok, chunk: 6 << 20}
	upload := tc.create(len(data), map[string]string{
		"bucketName": "media", "objectName": "clips/take-1.bin", "contentType": "application/octet-stream",
	})
	if off := tc.send(upload, data, 1); off != 6<<20 {
		t.Fatalf("offset after one chunk = %d, want = %d", off, 6<<20)
	}
	// A client that lost its state resumes from the server's offset.
	resumed := &tusClient{t: t, endpoint: tc.endpoint, token: tok, chunk: 4 << 20}
	if off := resumed.offset(upload); off != 6<<20 {
		t.Errorf("resumed at %d, want = %d", off, 6<<20)
	}
	if off := resumed.send(upload, data, -1); off != len(data) {
		t.Fatalf("offset after the rest = %d, want = %d", off, len(data))
	}
	resp, got := svc.do("GET", "/v1/objects/media/clips/take-1.bin", nil, nil)
	if resp.StatusCode != http.StatusOK || sha256.Sum256([]byte(got)) != sha256.Sum256(data) {
		t.Errorf("download = %d, %d bytes, want = 200 and the %d uploaded", resp.StatusCode, len(got), len(data))
	}
}

// TestConformanceIcebergS3 reads and writes Iceberg table data with the
// AWS SDK through gstor, the bytes landing in the table's own RustFS
// bucket under their bare keys.
func TestConformanceIcebergS3(t *testing.T) {
	if rustfs == nil {
		t.Skip("no RustFS server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	const warehouse = "abct1--table-s3" // the location the fake catalog gives table t1
	if _, err := rustfs.Client().CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(warehouse)}); err != nil {
		t.Skipf("RustFS refuses the bucket name %s: %v", warehouse, err)
	}
	_, catalog := newUpstreamCatalog(t, "wh")
	base := conformanceServer(t, func(cfg *config.Config) {
		cfg.IcebergEnabled, cfg.IcebergWarehouse = true, "wh"
		cfg.IcebergCatalogURL, cfg.IcebergCatalogAuthType, cfg.IcebergCatalogToken = catalog, config.IcebergAuthToken, "upstream-token"
		cfg.IcebergS3DeleteEnabled = true
	})
	svc := &client{t: t, base: base, token: jwt(t, map[string]any{"role": "service_role"})}
	for _, s := range [][2]string{
		{"/iceberg/bucket", `{"name":"cat"}`},
		{"/iceberg/v1/cat/namespaces", `{"namespace":"ns1"}`},
		{"/iceberg/v1/cat/namespaces/ns1/tables", `{"name":"t1","schema":{}}`},
	} {
		if resp, body := svc.do("POST", s[0], strings.NewReader(s[1]), map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d %s", s[0], resp.StatusCode, body)
		}
	}
	c := sdkClient(base)
	data := bytes.Repeat([]byte("parquet!"), (11<<20)/8)
	tm := transfermanager.New(c, func(o *transfermanager.Options) { o.PartSizeBytes, o.MultipartUploadThreshold = 5<<20, 5<<20 })
	if _, err := tm.UploadObject(ctx, &transfermanager.UploadObjectInput{Bucket: aws.String(warehouse), Key: aws.String("data/00000.parquet"), Body: bytes.NewReader(data)}); err != nil {
		t.Fatalf("multipart Upload: %v", err)
	}
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(warehouse), Key: aws.String("metadata/v1.json"), Body: strings.NewReader(`{}`)}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	// The bytes are in the warehouse bucket under the keys the client chose.
	direct, err := rustfs.Client().GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(warehouse), Key: aws.String("data/00000.parquet")})
	if got := readAll(t, direct, err); sha256.Sum256([]byte(got)) != sha256.Sum256(data) {
		t.Errorf("warehouse object has %d bytes, want = the %d uploaded", len(got), len(data))
	}
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(warehouse), Key: aws.String("metadata/v1.json"), Range: aws.String("bytes=0-0")})
	if got := readAll(t, out, err); got != "{" {
		t.Errorf("ranged GetObject = %q, want = {", got)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(warehouse), Key: aws.String("metadata/v1.json")}); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(warehouse), Key: aws.String("metadata/v1.json")})
	if errorCode(err) != "NotFound" {
		t.Errorf("HeadObject after delete = %v, want = NotFound", err)
	}
}
