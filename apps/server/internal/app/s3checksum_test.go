package app_test

import (
	"bytes"
	"crypto/md5" //nolint:gosec // Content-MD5 is MD5 by definition.
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestS3ProtocolChecksums checks that the server verifies the Content-MD5 and
// x-amz-checksum-* digests a client sends, in headers and in aws-chunked
// trailers, and stores nothing when one does not match.
func TestS3ProtocolChecksums(t *testing.T) {
	f := newS3Fix(t)
	// A client with the SDK's default: a checksum on every upload.
	c := s3.New(s3.Options{
		BaseEndpoint: aws.String(f.base + "/s3"), Region: "us-east-1", UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("AKIDTEST", "secret-key", ""),
	})
	b := f.bucket(t, "checksums", true)
	absent := func(t *testing.T, key string) {
		t.Helper()
		if _, err := f.c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &b, Key: &key}); status(err) != http.StatusNotFound {
			t.Errorf("HeadObject %s: got = %v, want = 404", key, err)
		}
	}
	payload := []byte("the quick brown fox")
	md5sum := md5.Sum(payload) //nolint:gosec // see the import.
	goodMD5 := base64.StdEncoding.EncodeToString(md5sum[:])
	crc := func(p []byte) string {
		return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(p)))
	}

	for _, alg := range []types.ChecksumAlgorithm{
		types.ChecksumAlgorithmCrc32, types.ChecksumAlgorithmCrc32c, types.ChecksumAlgorithmCrc64nvme,
		types.ChecksumAlgorithmSha1, types.ChecksumAlgorithmSha256,
	} {
		t.Run("SDK upload with "+string(alg), func(t *testing.T) {
			key := "sdk-" + strings.ToLower(string(alg))
			if _, err := c.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: &b, Key: &key, Body: bytes.NewReader(payload), ChecksumAlgorithm: alg,
			}); err != nil {
				t.Fatalf("PutObject: %v", err)
			}
			if got := f.read(t, b, key); got != string(payload) {
				t.Errorf("body: got = %q, want = %q", got, payload)
			}
			id := f.createUpload(t, b, key+"-mpu", "text/plain")
			if _, err := c.UploadPart(t.Context(), &s3.UploadPartInput{
				Bucket: &b, Key: aws.String(key + "-mpu"), UploadId: &id, PartNumber: aws.Int32(1),
				Body: bytes.NewReader(payload), ChecksumAlgorithm: alg,
			}); err != nil {
				t.Errorf("UploadPart: %v", err)
			}
		})
	}

	t.Run("SDK DeleteObjects", func(t *testing.T) {
		f.put(t, b, "to-delete", "x")
		if _, err := c.DeleteObjects(t.Context(), &s3.DeleteObjectsInput{Bucket: &b, Delete: objectIDs("to-delete")}); err != nil {
			t.Fatalf("DeleteObjects: %v", err)
		}
		absent(t, "to-delete")
	})

	for _, tc := range []struct {
		name   string
		header http.Header
		code   string
	}{
		{"a matching Content-MD5", http.Header{"Content-Md5": {goodMD5}}, ""},
		{"a matching CRC32", http.Header{"X-Amz-Checksum-Crc32": {crc(payload)}}, ""},
		{"a different Content-MD5", http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(make([]byte, 16))}}, "BadDigest"},
		{"a malformed Content-MD5", http.Header{"Content-Md5": {"bm90LW1kNQ=="}}, "InvalidDigest"},
		{"a different CRC32", http.Header{"X-Amz-Checksum-Crc32": {crc([]byte("other"))}}, "BadDigest"},
		{"a malformed CRC32", http.Header{"X-Amz-Checksum-Crc32": {"!"}}, "InvalidRequest"},
		{"one of two digests different", http.Header{"Content-Md5": {goodMD5}, "X-Amz-Checksum-Crc32": {crc(nil)}}, "BadDigest"},
	} {
		t.Run("PUT with "+tc.name, func(t *testing.T) {
			key := "put-" + strings.ReplaceAll(tc.name, " ", "-")
			code, _, body := f.signed(t, http.MethodPut, "/s3/"+b+"/"+key, nil, tc.header, payload)
			if tc.code == "" {
				if code != http.StatusOK || f.read(t, b, key) != string(payload) {
					t.Errorf("PUT: got = %d %s, want = 200 and the body stored", code, body)
				}
				return
			}
			if code != http.StatusBadRequest || !strings.Contains(body, "<Code>"+tc.code+"</Code>") {
				t.Errorf("PUT: got = %d %s, want = 400 %s", code, body, tc.code)
			}
			absent(t, key)
		})
	}

	// The S3 backend reads a body of known length to its end and no further.
	t.Run("PUT to RustFS with a different CRC32", func(t *testing.T) {
		r := newS3Fix(t, withRustFS(t))
		rb := r.bucket(t, "checksums", true)
		code, _, body := r.signed(t, http.MethodPut, "/s3/"+rb+"/bad", nil, http.Header{"X-Amz-Checksum-Crc32": {crc(nil)}}, payload)
		if code != http.StatusBadRequest || !strings.Contains(body, "<Code>BadDigest</Code>") {
			t.Errorf("PUT: got = %d %s, want = 400 BadDigest", code, body)
		}
		if _, err := r.c.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: &rb, Key: aws.String("bad")}); status(err) != http.StatusNotFound {
			t.Errorf("HeadObject: got = %v, want = 404", err)
		}
		code, _, body = r.signed(t, http.MethodPut, "/s3/"+rb+"/good", nil, http.Header{"X-Amz-Checksum-Crc32": {crc(payload)}}, payload)
		if code != http.StatusOK || r.read(t, rb, "good") != string(payload) {
			t.Errorf("PUT: got = %d %s, want = 200 and the body stored", code, body)
		}
	})

	t.Run("UploadPart with a different Content-MD5", func(t *testing.T) {
		id := f.createUpload(t, b, "mpu", "text/plain")
		q := url.Values{"partNumber": {"1"}, "uploadId": {id}}
		code, _, body := f.signed(t, http.MethodPut, "/s3/"+b+"/mpu", q, http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(make([]byte, 16))}}, payload)
		if code != http.StatusBadRequest || !strings.Contains(body, "<Code>BadDigest</Code>") {
			t.Errorf("UploadPart: got = %d %s, want = 400 BadDigest", code, body)
		}
		parts, err := f.c.ListParts(t.Context(), &s3.ListPartsInput{Bucket: &b, Key: aws.String("mpu"), UploadId: &id})
		if err != nil || len(parts.Parts) != 0 {
			t.Errorf("ListParts: got = %v %v, want = no parts", parts, err)
		}
	})

	t.Run("DeleteObjects with a different Content-MD5", func(t *testing.T) {
		f.put(t, b, "kept", "x")
		xml := []byte(`<Delete><Object><Key>kept</Key></Object></Delete>`)
		code, _, body := f.signed(t, http.MethodPost, "/s3/"+b, url.Values{"delete": {""}}, http.Header{"Content-Md5": {goodMD5}}, xml)
		if code != http.StatusBadRequest || !strings.Contains(body, "<Code>BadDigest</Code>") {
			t.Errorf("DeleteObjects: got = %d %s, want = 400 BadDigest", code, body)
		}
		if f.read(t, b, "kept") != "x" {
			t.Error("the object was deleted")
		}
	})

	for _, tc := range []struct {
		name, checksum, code string
	}{
		{"a matching trailer", crc(payload), ""},
		{"a different trailer", crc([]byte("other")), "BadDigest"},
		{"a malformed trailer", "!", "InvalidRequest"},
	} {
		t.Run("aws-chunked PUT with "+tc.name, func(t *testing.T) {
			key := "chunked-" + strings.ReplaceAll(tc.name, " ", "-")
			code, body := f.chunked(t, "/s3/"+b+"/"+key, payload, chunkedOpts{trailer: true, checksum: tc.checksum})
			if tc.code == "" {
				if code != http.StatusOK || f.read(t, b, key) != string(payload) {
					t.Errorf("PUT: got = %d %s, want = 200 and the body stored", code, body)
				}
				return
			}
			if code != http.StatusBadRequest || !strings.Contains(body, "<Code>"+tc.code+"</Code>") {
				t.Errorf("PUT: got = %d %s, want = 400 %s", code, body, tc.code)
			}
			absent(t, key)
		})
	}
}
