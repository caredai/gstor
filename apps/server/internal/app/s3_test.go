package app_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
	"github.com/caredai/gstor/libs/sigv4"
)

func newS3(base, ak, sk, session string) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(base + "/s3"),
		Region:       "us-east-1",
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(ak, sk, session),
		// Checksums on every request are optional for S3-compatible servers.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

// putStreaming uploads chunks as a signed aws-chunked payload declaring
// decoded bytes, and returns the status.
func putStreaming(t *testing.T, base, path string, chunks []string, decoded int) int {
	t.Helper()
	const stream = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	now := time.Now().UTC()
	req, err := http.NewRequest(http.MethodPut, base+"/s3/"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Amz-Content-Sha256", stream)
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(decoded))
	req.Header.Set("Content-Encoding", "aws-chunked")
	creds := aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "secret-key"}
	if err := v4.NewSigner().SignHTTP(t.Context(), creds, req, stream, "s3", "us-east-1", now); err != nil {
		t.Fatal(err)
	}
	_, seed, _ := strings.Cut(req.Header.Get("Authorization"), "Signature=")
	longDate := now.Format("20060102T150405Z")
	scope := sigv4.Scope{AccessKey: "AKIDTEST", Date: longDate[:8], Region: "us-east-1", Service: "s3"}
	key := sigv4.SigningKey("secret-key", scope.Date, scope.Region, scope.Service)
	var body bytes.Buffer
	prev := seed
	for _, chunk := range append(chunks, "") {
		sum := sha256.Sum256([]byte(chunk))
		prev = sigv4.ChunkSignature(key, longDate, scope, prev, hex.EncodeToString(sum[:]))
		fmt.Fprintf(&body, "%x;chunk-signature=%s\r\n%s\r\n", len(chunk), prev, chunk)
	}
	req.Body = io.NopCloser(&body)
	req.ContentLength = int64(body.Len())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Logf("streaming PUT %s = %d %s", path, resp.StatusCode, b)
	}
	return resp.StatusCode
}

// postPolicy uploads content as a browser form under a policy allowing at
// most limit bytes, and returns the status.
func postPolicy(t *testing.T, base, bucket, key, content string, limit int) int {
	t.Helper()
	now := time.Now().UTC()
	longDate := now.Format("20060102T150405Z")
	credential := "AKIDTEST/" + longDate[:8] + "/us-east-1/s3/aws4_request"
	policy, err := json.Marshal(map[string]any{
		"expiration": now.Add(time.Hour).Format(time.RFC3339),
		"conditions": []any{
			map[string]string{"bucket": bucket},
			[]any{"eq", "$key", key},
			[]any{"content-length-range", 0, limit},
			map[string]string{"x-amz-algorithm": "AWS4-HMAC-SHA256"},
			map[string]string{"x-amz-credential": credential},
			map[string]string{"x-amz-date": longDate},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded := base64.StdEncoding.EncodeToString(policy)
	mac := hmac.New(sha256.New, sigv4.SigningKey("secret-key", longDate[:8], "us-east-1", "s3"))
	mac.Write([]byte(encoded))
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for _, f := range [][2]string{
		{"key", key},
		{"X-Amz-Algorithm", "AWS4-HMAC-SHA256"},
		{"X-Amz-Credential", credential},
		{"X-Amz-Date", longDate},
		{"Policy", encoded},
		{"X-Amz-Signature", hex.EncodeToString(mac.Sum(nil))},
	} {
		_ = mw.WriteField(f[0], f[1])
	}
	fw, _ := mw.CreateFormFile("file", key)
	_, _ = io.WriteString(fw, content)
	_ = mw.Close()
	resp, err := http.Post(base+"/s3/"+bucket, mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Logf("POST policy %s = %d %s", key, resp.StatusCode, b)
	}
	return resp.StatusCode
}

func apiCode(err error) string {
	if ae, ok := errors.AsType[smithy.APIError](err); ok {
		return ae.ErrorCode()
	}
	return ""
}

func TestS3(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	cfg.FeatureObjectVersioning = true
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
	c := newS3(hs.URL, "AKIDTEST", "secret-key", "")

	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	if _, err := c.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("HeadBucket: %v", err)
	}
	lb, err := c.ListBuckets(ctx, &s3.ListBucketsInput{})
	if err != nil || len(lb.Buckets) != 1 || aws.ToString(lb.Buckets[0].Name) != "photos" {
		t.Fatalf("ListBuckets = %+v, %v", lb, err)
	}

	// PutObject, plain and streaming-signed (unsigned payload over TLS is
	// not available here, so the SDK signs the body hash).
	_, err = c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("a/cat.txt"), Body: strings.NewReader("meow"),
		ContentType: aws.String("text/plain"), Metadata: map[string]string{"owner": "tom"},
	})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	_, err = c.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("a/cat.txt"), Body: strings.NewReader("x"),
		IfNoneMatch: aws.String("*"),
	})
	if apiCode(err) != "PreconditionFailed" {
		t.Fatalf("PutObject If-None-Match = %v, want PreconditionFailed", err)
	}
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a/cat.txt")})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	body, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if string(body) != "meow" || aws.ToString(got.ContentType) != "text/plain" || got.Metadata["owner"] != "tom" {
		t.Fatalf("GetObject = %q %q %v", body, aws.ToString(got.ContentType), got.Metadata)
	}
	rng, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a/cat.txt"), Range: aws.String("bytes=1-2")})
	if err != nil {
		t.Fatalf("GetObject range: %v", err)
	}
	body, _ = io.ReadAll(rng.Body)
	_ = rng.Body.Close()
	if string(body) != "eo" {
		t.Fatalf("GetObject range = %q, want = %q", body, "eo")
	}
	head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("a/cat.txt")})
	if err != nil || aws.ToInt64(head.ContentLength) != 4 {
		t.Fatalf("HeadObject = %+v, %v", head, err)
	}
	if _, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("missing")}); err == nil {
		t.Fatal("HeadObject missing: want error")
	}
	_, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("missing")})
	if apiCode(err) != "NoSuchKey" {
		t.Fatalf("GetObject missing = %v, want NoSuchKey", err)
	}

	// A streaming (aws-chunked) upload, and one whose body is longer than
	// it declares.
	if code := putStreaming(t, hs.URL, "photos/streamed.txt", []string{"hello, ", "chunks"}, 13); code != http.StatusOK {
		t.Fatalf("streaming PUT = %d", code)
	}
	if head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("streamed.txt")}); err != nil || aws.ToInt64(head.ContentLength) != 13 {
		t.Fatalf("HeadObject streamed = %+v, %v", head, err)
	}
	if code := putStreaming(t, hs.URL, "photos/long.txt", []string{"hello, ", "chunks"}, 5); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("too long streaming PUT = %d, want = %d", code, http.StatusRequestEntityTooLarge)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("streamed.txt")}); err != nil {
		t.Fatal(err)
	}

	// A browser POST upload under a signed policy.
	if code := postPolicy(t, hs.URL, "photos", "form.txt", "posted", 100); code != http.StatusOK {
		t.Fatalf("POST policy = %d", code)
	}
	if head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("form.txt")}); err != nil || aws.ToInt64(head.ContentLength) != 6 {
		t.Fatalf("HeadObject form = %+v, %v", head, err)
	}
	if code := postPolicy(t, hs.URL, "photos", "big-form.txt", "posted", 3); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST over policy limit = %d, want = %d", code, http.StatusRequestEntityTooLarge)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("form.txt")}); err != nil {
		t.Fatal(err)
	}

	// Copy, list, attributes, tagging.
	cp, err := c.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket: aws.String("photos"), Key: aws.String("b/dog.txt"), CopySource: aws.String("photos/a/cat.txt"),
	})
	if err != nil || cp.CopyObjectResult == nil || aws.ToString(cp.CopyObjectResult.ETag) == "" {
		t.Fatalf("CopyObject = %+v, %v", cp, err)
	}
	l2, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("photos"), Delimiter: aws.String("/")})
	if err != nil || len(l2.CommonPrefixes) != 2 || len(l2.Contents) != 0 {
		t.Fatalf("ListObjectsV2 = %+v, %v", l2, err)
	}
	l2, err = c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("photos"), MaxKeys: aws.Int32(1)})
	if err != nil || len(l2.Contents) != 1 || !aws.ToBool(l2.IsTruncated) || l2.NextContinuationToken == nil {
		t.Fatalf("ListObjectsV2 page = %+v, %v", l2, err)
	}
	l2, err = c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("photos"), ContinuationToken: l2.NextContinuationToken})
	if err != nil || len(l2.Contents) != 1 || aws.ToString(l2.Contents[0].Key) != "b/dog.txt" {
		t.Fatalf("ListObjectsV2 page 2 = %+v, %v", l2, err)
	}
	l1, err := c.ListObjects(ctx, &s3.ListObjectsInput{Bucket: aws.String("photos"), Prefix: aws.String("a/")})
	if err != nil || len(l1.Contents) != 1 {
		t.Fatalf("ListObjects = %+v, %v", l1, err)
	}
	attrs, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
		Bucket: aws.String("photos"), Key: aws.String("a/cat.txt"),
		ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesObjectSize, types.ObjectAttributesEtag},
	})
	if err != nil || aws.ToInt64(attrs.ObjectSize) != 4 || strings.Contains(aws.ToString(attrs.ETag), `"`) {
		t.Fatalf("GetObjectAttributes = %+v, %v", attrs, err)
	}
	tags, err := c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("photos"), Key: aws.String("a/cat.txt")})
	if err != nil || len(tags.TagSet) != 0 {
		t.Fatalf("GetObjectTagging = %+v, %v", tags, err)
	}

	// Multipart upload.
	mpu, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("photos"), Key: aws.String("big.bin")})
	if err != nil {
		t.Fatalf("CreateMultipartUpload: %v", err)
	}
	part1 := bytes.Repeat([]byte("a"), 5<<20)
	p1, err := c.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), UploadId: mpu.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader(part1),
	})
	if err != nil {
		t.Fatalf("UploadPart 1: %v", err)
	}
	p2, err := c.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), UploadId: mpu.UploadId,
		PartNumber: aws.Int32(2), CopySource: aws.String("photos/a/cat.txt"), CopySourceRange: aws.String("bytes=0-1"),
	})
	if err != nil {
		t.Fatalf("UploadPartCopy: %v", err)
	}
	ups, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String("photos")})
	if err != nil || len(ups.Uploads) != 1 {
		t.Fatalf("ListMultipartUploads = %+v, %v", ups, err)
	}
	parts, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("photos"), Key: aws.String("big.bin"), UploadId: mpu.UploadId})
	if err != nil || len(parts.Parts) != 2 {
		t.Fatalf("ListParts = %+v, %v", parts, err)
	}
	done, err := c.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String("photos"), Key: aws.String("big.bin"), UploadId: mpu.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: []types.CompletedPart{
			{PartNumber: aws.Int32(1), ETag: p1.ETag},
			{PartNumber: aws.Int32(2), ETag: p2.CopyPartResult.ETag},
		}},
	})
	if err != nil || aws.ToString(done.ETag) == "" {
		t.Fatalf("CompleteMultipartUpload etag = %s, %v", aws.ToString(done.ETag), err)
	}
	head, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("photos"), Key: aws.String("big.bin")})
	if err != nil || aws.ToInt64(head.ContentLength) != 5<<20+2 {
		t.Fatalf("HeadObject big = %+v, %v", head, err)
	}
	abort, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("photos"), Key: aws.String("gone.bin")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String("photos"), Key: aws.String("gone.bin"), UploadId: abort.UploadId}); err != nil {
		t.Fatalf("AbortMultipartUpload: %v", err)
	}

	// Versioning and lifecycle configuration.
	ver, err := c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String("photos")})
	if err != nil || ver.Status != "" {
		t.Fatalf("GetBucketVersioning = %+v, %v", ver, err)
	}
	_, err = c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("photos")})
	if apiCode(err) != "NoSuchLifecycleConfiguration" {
		t.Fatalf("GetBucketLifecycleConfiguration = %v, want NoSuchLifecycleConfiguration", err)
	}
	_, err = c.PutBucketLifecycleConfiguration(ctx, &s3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String("photos"),
		LifecycleConfiguration: &types.BucketLifecycleConfiguration{Rules: []types.LifecycleRule{{
			ID: aws.String("tmp"), Status: types.ExpirationStatusEnabled,
			Filter:                      &types.LifecycleRuleFilter{},
			NoncurrentVersionExpiration: &types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(7)},
		}}},
	})
	if err != nil {
		t.Fatalf("PutBucketLifecycleConfiguration: %v", err)
	}
	lc, err := c.GetBucketLifecycleConfiguration(ctx, &s3.GetBucketLifecycleConfigurationInput{Bucket: aws.String("photos")})
	if err != nil || len(lc.Rules) != 1 || lc.Rules[0].NoncurrentVersionExpiration == nil || aws.ToInt32(lc.Rules[0].NoncurrentVersionExpiration.NoncurrentDays) != 7 {
		t.Fatalf("GetBucketLifecycleConfiguration = %+v, %v", lc, err)
	}
	if _, err := c.DeleteBucketLifecycle(ctx, &s3.DeleteBucketLifecycleInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("DeleteBucketLifecycle: %v", err)
	}

	// Presigned GET.
	ps, err := s3.NewPresignClient(c).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("photos"), Key: aws.String("a/cat.txt")},
		s3.WithPresignExpires(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(ps.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "meow" {
		t.Fatalf("presigned GET = %d %q", resp.StatusCode, body)
	}

	// Errors: a bad secret, no signature, unsupported subresource.
	_, err = newS3(hs.URL, "AKIDTEST", "wrong", "").ListBuckets(ctx, &s3.ListBucketsInput{})
	if apiCode(err) != "SignatureDoesNotMatch" {
		t.Fatalf("bad secret = %v, want SignatureDoesNotMatch", err)
	}
	_, err = newS3(hs.URL, "OTHER", "secret-key", "").ListBuckets(ctx, &s3.ListBucketsInput{})
	if apiCode(err) != "InvalidAccessKeyId" {
		t.Fatalf("bad access key = %v, want InvalidAccessKeyId", err)
	}
	resp, err = http.Get(hs.URL + "/s3/photos")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "<Code>AccessDenied</Code>") {
		t.Fatalf("unsigned = %d %s", resp.StatusCode, body)
	}
	_, err = c.PutBucketPolicy(ctx, &s3.PutBucketPolicyInput{Bucket: aws.String("photos"), Policy: aws.String("{}")})
	if apiCode(err) != "NotImplemented" {
		t.Fatalf("PutBucketPolicy = %v, want NotImplemented", err)
	}

	// Session-token access as a user JWT: the token's role applies.
	tenant := cfg.TenancyTenantID
	svcS3 := newS3(hs.URL, tenant, tenant, jwt(t, map[string]any{"role": "service_role"}))
	if lb, err := svcS3.ListBuckets(ctx, &s3.ListBucketsInput{}); err != nil || len(lb.Buckets) != 1 {
		t.Fatalf("session ListBuckets = %+v, %v", lb, err)
	}
	anonS3 := newS3(hs.URL, tenant, tenant, jwt(t, map[string]any{"role": "anon"}))
	if lb, err := anonS3.ListBuckets(ctx, &s3.ListBucketsInput{}); err != nil || len(lb.Buckets) != 0 {
		t.Fatalf("anon session ListBuckets = %+v, %v", lb, err)
	}
	_, err = newS3(hs.URL, tenant, tenant, "not-a-jwt").ListBuckets(ctx, &s3.ListBucketsInput{})
	if err == nil {
		t.Fatal("bad session token: want error")
	}
	// Deletes.
	dl, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String("photos"), Delete: &types.Delete{Objects: []types.ObjectIdentifier{
		{Key: aws.String("a/cat.txt")}, {Key: aws.String("b/dog.txt")}, {Key: aws.String("nope")},
	}}})
	if err != nil || len(dl.Deleted) != 3 || len(dl.Errors) != 0 {
		t.Fatalf("DeleteObjects = %+v, %v", dl, err)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("big.bin")}); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String("photos"), Key: aws.String("big.bin")}); err != nil {
		t.Fatalf("DeleteObject again: %v", err)
	}
	if _, err := c.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String("photos")}); err != nil {
		t.Fatalf("DeleteBucket: %v", err)
	}
}
