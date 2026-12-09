package app_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// vectorClient calls /vector/ operations.
type vectorClient struct {
	t    *testing.T
	base string
	// token is a bearer JWT; without one, requests are signed with sigv4.
	token string
	ak    string
	sk    string
}

func (c *vectorClient) call(op string, in any) (int, string) {
	c.t.Helper()
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(c.t.Context(), http.MethodPost, c.base+"/vector/"+op, bytes.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	switch {
	case c.token != "":
		req.Header.Set("Authorization", "Bearer "+c.token)
	case c.ak != "":
		sum := sha256.Sum256(body)
		err := v4.NewSigner().SignHTTP(c.t.Context(), aws.Credentials{AccessKeyID: c.ak, SecretAccessKey: c.sk},
			req, hex.EncodeToString(sum[:]), "s3vectors", "us-east-1", time.Now())
		if err != nil {
			c.t.Fatal(err)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// source: src/test/vectors.test.ts:168
func TestVectors(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	start := func(enabled bool) *httptest.Server {
		c := cfg
		c.VectorEnabled = enabled
		a, err := app.New(t.Context(), c, nil, app.Options{})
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
		return hs
	}
	// source: src/test/vectors.test.ts:421
	off := start(false)
	if code, _ := (&vectorClient{t: t, base: off.URL, token: jwt(t, map[string]any{"role": "service_role"})}).call("ListVectorBuckets", map[string]any{}); code != http.StatusNotFound {
		t.Errorf("disabled ListVectorBuckets = %d, want 404", code)
	}

	hs := start(true)
	svc := &vectorClient{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	signed := &vectorClient{t: t, base: hs.URL, ak: "AKIDTEST", sk: "secret-key"}
	type step struct {
		name string
		c    *vectorClient
		op   string
		in   string
		code int
		want string // a substring of the body
	}
	user := &vectorClient{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "authenticated", "sub": "u1"})}
	anon := &vectorClient{t: t, base: hs.URL}
	badSig := &vectorClient{t: t, base: hs.URL, ak: "AKIDTEST", sk: "wrong"}
	for _, s := range []step{
		// source: src/test/vectors.test.ts:226
		{"no auth", anon, "ListVectorBuckets", `{}`, 403, "Missing signature"},
		{"user role", user, "ListVectorBuckets", `{}`, 403, "Invalid role"},
		{"bad signature", badSig, "ListVectorBuckets", `{}`, 403, "SignatureDoesNotMatch"},
		{"unknown operation", svc, "PutVectorBucketPolicy", `{}`, 404, ""},
		// source: src/test/vectors.test.ts:529
		{"create bucket", svc, "CreateVectorBucket", `{"vectorBucketName":"docs"}`, 200, ""},
		{"create bucket signed", signed, "CreateVectorBucket", `{"vectorBucketName":"docs-2"}`, 200, ""},
		// source: src/test/vectors.test.ts:594
		{"numeric bucket name", svc, "CreateVectorBucket", `{"vectorBucketName":123}`, 400, "InvalidRequest"},
		{"duplicate bucket", svc, "CreateVectorBucket", `{"vectorBucketName":"docs"}`, 409, `vector bucket \"docs\" already exists`},
		{"get bucket", svc, "GetVectorBucket", `{"vectorBucketName":"docs"}`, 200, `"vectorBucketName":"docs","creationTime":`},
		{"missing bucket", svc, "GetVectorBucket", `{"vectorBucketName":"none"}`, 404, "NotFoundException"},
		{"list buckets", signed, "ListVectorBuckets", `{"maxResults":1}`, 200, `"nextToken":"docs"`},
		// source: src/test/vectors.test.ts:168
		{"create index", svc, "CreateIndex", `{"vectorBucketName":"docs","indexName":"idx","dataType":"float32","dimension":3,"distanceMetric":"cosine","metadataConfiguration":{"nonFilterableMetadataKeys":["body"]}}`, 200, ""},
		{"dimension string", svc, "CreateIndex", `{"vectorBucketName":"docs","indexName":"idx2","dataType":"float32","dimension":"3","distanceMetric":"cosine"}`, 400, "InvalidRequest"},
		{"pgvector dimension cap", svc, "CreateIndex", `{"vectorBucketName":"docs","indexName":"idx2","dataType":"float32","dimension":4096,"distanceMetric":"cosine"}`, 400, "InvalidParameter"},
		{"get index", svc, "GetIndex", `{"vectorBucketName":"docs","indexName":"idx"}`, 200, `"metadataConfiguration":{"nonFilterableMetadataKeys":["body"]}`},
		{"list indexes", svc, "ListIndexes", `{"vectorBucketName":"docs"}`, 200, `"indexName":"idx"`},
		// source: src/test/vectors.test.ts:669
		{"delete non-empty bucket", svc, "DeleteVectorBucket", `{"vectorBucketName":"docs"}`, 400, "VectorBucketNotEmpty"},
		// source: src/test/vectors.test.ts:1826
		{"put vectors", svc, "PutVectors", `{"vectorBucketName":"docs","indexName":"idx","vectors":[
			{"key":"a","data":{"float32":[1,0,0]},"metadata":{"genre":"x","n":12345678901234567890,"body":"long"}},
			{"key":"b","data":{"float32":[0,1,0]},"metadata":{"genre":"y"}}]}`, 200, ""},
		{"empty float32", svc, "PutVectors", `{"vectorBucketName":"docs","indexName":"idx","vectors":[{"key":"c","data":{"float32":[]}}]}`, 400, "InvalidRequest"},
		{"wrong dimension", svc, "PutVectors", `{"vectorBucketName":"docs","indexName":"idx","vectors":[{"key":"c","data":{"float32":[1]}}]}`, 400, "InvalidParameter"},
		{"get vectors", svc, "GetVectors", `{"vectorBucketName":"docs","indexName":"idx","keys":["a","zz"],"returnMetadata":true}`, 200, `"n":12345678901234567890`},
		{"list vectors", svc, "ListVectors", `{"vectorBucketName":"docs","indexName":"idx","maxResults":1}`, 200, `"nextToken":"a"`},
		{"list vectors one segment", svc, "ListVectors", `{"vectorBucketName":"docs","indexName":"idx","segmentCount":2}`, 400, "segmentIndex"},
		// source: src/test/vectors.test.ts:2321
		{"query", svc, "QueryVectors", `{"vectorBucketName":"docs","indexName":"idx","topK":2,"queryVector":{"float32":[1,0,0]},"filter":{"genre":"x"},"returnDistance":true}`, 200, `"vectors":[{"key":"a","distance":0}],"distanceMetric":"cosine"`},
		{"query non-filterable", svc, "QueryVectors", `{"vectorBucketName":"docs","indexName":"idx","topK":2,"queryVector":{"float32":[1,0,0]},"filter":{"body":"x"}}`, 400, "non-filterable"},
		{"query unknown field", svc, "QueryVectors", `{"vectorBucketName":"docs","indexName":"idx","topK":2,"queryVector":{"float32":[1,0,0]},"extra":1}`, 400, "InvalidRequest"},
		{"query topK", svc, "QueryVectors", `{"vectorBucketName":"docs","indexName":"idx","topK":101,"queryVector":{"float32":[1,0,0]}}`, 400, "topK"},
		{"delete vectors", svc, "DeleteVectors", `{"vectorBucketName":"docs","indexName":"idx","keys":["a","zz"]}`, 200, ""},
		{"delete index", svc, "DeleteIndex", `{"vectorBucketName":"docs","indexName":"idx"}`, 200, ""},
		{"missing index", svc, "DeleteIndex", `{"vectorBucketName":"docs","indexName":"idx"}`, 404, "NotFoundException"},
		{"delete bucket", svc, "DeleteVectorBucket", `{"vectorBucketName":"docs"}`, 200, ""},
	} {
		var in any
		d := json.NewDecoder(strings.NewReader(s.in))
		d.UseNumber()
		if err := d.Decode(&in); err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		code, body := s.c.call(s.op, in)
		if code != s.code || !strings.Contains(body, s.want) {
			t.Errorf("%s: %s = %d %s, want = %d with %q", s.name, s.op, code, body, s.code, s.want)
		}
	}
}
