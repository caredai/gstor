package s3

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
)

func TestRoute(t *testing.T) {
	h := New(nil, Config{Prefix: "/s3"})
	tests := []struct {
		method, target string
		header         map[string]string
		form           bool
		wantOp         core.Operation
		wantCode       core.Code
	}{
		{"GET", "/s3", nil, false, core.OpS3ListBuckets, ""},
		{"POST", "/s3", nil, false, "", ""},
		{"GET", "/s3/b", nil, false, core.OpS3ListObjects, ""},
		{"GET", "/s3/b?list-type=2", nil, false, core.OpS3ListObjects, ""},
		{"GET", "/s3/b?versioning", nil, false, core.OpS3GetVersioning, ""},
		{"GET", "/s3/b?uploads", nil, false, core.OpS3ListMultipart, ""},
		{"GET", "/s3/b?location", nil, false, core.OpS3GetLocation, ""},
		{"GET", "/s3/b?lifecycle", nil, false, core.OpS3GetLifecycle, ""},
		{"PUT", "/s3/b", nil, false, core.OpS3CreateBucket, ""},
		{"PUT", "/s3/b?versioning", nil, false, core.OpS3PutVersioning, ""},
		{"PUT", "/s3/b?policy", nil, false, "", core.CodeNotImplemented},
		{"PUT", "/s3/b?lifecycle&versioning", nil, false, "", core.CodeMethodNotAllowed},
		{"DELETE", "/s3/b?lifecycle", nil, false, core.OpS3DeleteLifecycle, ""},
		{"DELETE", "/s3/b", nil, false, core.OpS3DeleteBucket, ""},
		{"HEAD", "/s3/b", nil, false, core.OpS3HeadBucket, ""},
		{"POST", "/s3/b?delete", nil, false, core.OpS3DeleteObjects, ""},
		{"POST", "/s3/b", nil, true, core.OpS3Upload, ""},
		{"POST", "/s3/b", nil, false, "", ""},
		{"PUT", "/s3/b/k", nil, false, core.OpS3Upload, ""},
		{"PUT", "/s3/b/k?acl", nil, false, "", core.CodeNotImplemented},
		{"PUT", "/s3/b/k?uploads", nil, false, "", core.CodeMethodNotAllowed},
		{"PUT", "/s3/b/k?partNumber=1&uploadId=u", nil, false, core.OpS3UploadPart, ""},
		{"PUT", "/s3/b/k?partNumber=1&uploadId=u", map[string]string{"X-Amz-Copy-Source": "b/s"}, false, core.OpS3UploadPartCopy, ""},
		{"PUT", "/s3/b/k", map[string]string{"X-Amz-Copy-Source": "b/s"}, false, core.OpS3CopyObject, ""},
		{"GET", "/s3/b/k", nil, false, core.OpS3GetObject, ""},
		{"GET", "/s3/b/k?acl", nil, false, core.OpS3GetObject, ""},
		{"GET", "/s3/b/k?uploadId=u", nil, false, core.OpS3ListParts, ""},
		{"GET", "/s3/b/k?attributes", nil, false, core.OpS3GetAttributes, ""},
		{"GET", "/s3/b/k?tagging", nil, false, core.OpS3GetTagging, ""},
		{"HEAD", "/s3/b/k", nil, false, core.OpS3HeadObject, ""},
		{"POST", "/s3/b/k?uploads", nil, false, core.OpS3CreateMultipart, ""},
		{"POST", "/s3/b/k?uploadId=u", nil, false, core.OpS3CompleteMultipart, ""},
		{"POST", "/s3/b/k", nil, false, "", ""},
		{"DELETE", "/s3/b/k?uploadId=u", nil, false, core.OpS3AbortMultipart, ""},
		{"DELETE", "/s3/b/k", nil, false, core.OpS3DeleteObject, ""},
		{"DELETE", "/s3/b/k?partNumber=1", nil, false, "", core.CodeMethodNotAllowed},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			r := httptest.NewRequest(tt.method, tt.target, nil)
			for k, v := range tt.header {
				r.Header.Set(k, v)
			}
			c := &call{r: r, q: r.URL.Query()}
			rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/s3"), "/")
			c.bucket, c.key, _ = strings.Cut(rest, "/")
			err := h.route(c, tt.form)
			if tt.wantCode != "" {
				if !core.HasCode(err, tt.wantCode) {
					t.Fatalf("route() error = %v, want = %s", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("route() error = %v", err)
			}
			var got core.Operation
			if c.cmd != nil {
				got = c.cmd.op
			}
			if got != tt.wantOp {
				t.Fatalf("route() op = %q, want = %q", got, tt.wantOp)
			}
		})
	}
}

func TestCopySource(t *testing.T) {
	tests := []struct {
		in, bucket, key string
		wantErr         core.Code
	}{
		{"b/k", "b", "k", ""},
		{"/b/a%20b/c", "b", "a b/c", ""},
		{"b/k?versionId=1", "", "", core.CodeNotSupported},
		{"b", "", "", core.CodeMissingParameter},
	}
	for _, tt := range tests {
		b, k, err := copySource(tt.in)
		if tt.wantErr != "" {
			if !core.HasCode(err, tt.wantErr) {
				t.Errorf("copySource(%q) error = %v, want = %s", tt.in, err, tt.wantErr)
			}
			continue
		}
		if err != nil || b != tt.bucket || k != tt.key {
			t.Errorf("copySource(%q) = %q, %q, %v, want = %q, %q", tt.in, b, k, err, tt.bucket, tt.key)
		}
	}
}
