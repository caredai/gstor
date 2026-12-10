package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/caredai/gstor/apps/server/internal/app"
	"github.com/caredai/gstor/apps/server/internal/config"
)

// upstreamCatalog is an in-memory Iceberg REST catalog of one warehouse.
type upstreamCatalog struct {
	mu     sync.Mutex
	tables map[string]map[string]bool // namespace → tables
	calls  []string
}

func icebergError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": typ, "code": status}})
}

func icebergJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func newUpstreamCatalog(t *testing.T, warehouse string) (*upstreamCatalog, string) {
	t.Helper()
	u := &upstreamCatalog{tables: map[string]map[string]bool{}}
	mux := http.NewServeMux()
	prefix := "/iceberg/v1/" + warehouse
	handle := func(pattern string, fn func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer upstream-token" {
				icebergError(w, http.StatusUnauthorized, "NotAuthorizedException", "bad token")
				return
			}
			u.mu.Lock()
			defer u.mu.Unlock()
			u.calls = append(u.calls, r.Method+" "+strings.TrimPrefix(r.URL.Path, prefix))
			fn(w, r)
		})
	}
	handle("GET "+prefix+"/namespaces", func(w http.ResponseWriter, _ *http.Request) {
		icebergJSON(w, `{"namespaces":[]}`)
	})
	handle("POST "+prefix+"/namespaces", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Namespace []string `json:"namespace"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if _, ok := u.tables[in.Namespace[0]]; ok {
			icebergError(w, http.StatusConflict, "AlreadyExistsException", "Namespace already exists")
			return
		}
		u.tables[in.Namespace[0]] = map[string]bool{}
		icebergJSON(w, `{"namespace":["`+in.Namespace[0]+`"],"properties":{}}`)
	})
	handle("DELETE "+prefix+"/namespaces/{ns}", func(w http.ResponseWriter, r *http.Request) {
		delete(u.tables, r.PathValue("ns"))
		w.WriteHeader(http.StatusNoContent)
	})
	handle("GET "+prefix+"/namespaces/{ns}/tables", func(w http.ResponseWriter, r *http.Request) {
		var ids []string
		for name := range u.tables[r.PathValue("ns")] {
			ids = append(ids, `{"namespace":["`+r.PathValue("ns")+`"],"name":"`+name+`"}`)
		}
		icebergJSON(w, `{"identifiers":[`+strings.Join(ids, ",")+`]}`)
	})
	handle("POST "+prefix+"/namespaces/{ns}/tables", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		ns, ok := u.tables[r.PathValue("ns")]
		if !ok {
			icebergError(w, http.StatusNotFound, "NoSuchNamespaceException", "Namespace does not exist")
			return
		}
		ns[in.Name] = true
		icebergJSON(w, `{"metadata-location":"s3://abc--table-s3/metadata/0.json","metadata":{"format-version":2,"table-uuid":"uuid-`+in.Name+
			`","location":"s3://abc`+in.Name+`--table-s3","current-snapshot-id":9223372036854775807}}`)
	})
	table := func(w http.ResponseWriter, r *http.Request) bool {
		if !u.tables[r.PathValue("ns")][r.PathValue("t")] {
			icebergError(w, http.StatusNotFound, "NoSuchTableException", "Table does not exist")
			return false
		}
		return true
	}
	handle("GET "+prefix+"/namespaces/{ns}/tables/{t}", func(w http.ResponseWriter, r *http.Request) {
		if table(w, r) {
			icebergJSON(w, `{"metadata":{"current-snapshot-id":9223372036854775807}}`)
		}
	})
	handle("HEAD "+prefix+"/namespaces/{ns}/tables/{t}", func(w http.ResponseWriter, r *http.Request) {
		if table(w, r) {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	handle("POST "+prefix+"/namespaces/{ns}/tables/{t}", func(w http.ResponseWriter, r *http.Request) {
		if table(w, r) {
			b, _ := io.ReadAll(r.Body)
			icebergJSON(w, `{"metadata":{},"echo":`+string(b)+`}`)
		}
	})
	handle("DELETE "+prefix+"/namespaces/{ns}/tables/{t}", func(w http.ResponseWriter, r *http.Request) {
		if table(w, r) {
			delete(u.tables[r.PathValue("ns")], r.PathValue("t"))
			w.WriteHeader(http.StatusNoContent)
		}
	})
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return u, hs.URL + "/iceberg/v1"
}

// source: src/test/iceberg.test.ts:88
func TestIceberg(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	upstream, url := newUpstreamCatalog(t, "wh")
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendFilePath = "file", t.TempDir()
	cfg.IcebergEnabled, cfg.IcebergWarehouse = true, "wh"
	cfg.IcebergCatalogURL, cfg.IcebergCatalogAuthType, cfg.IcebergCatalogToken = url, config.IcebergAuthToken, "upstream-token"
	cfg.IcebergMaxTables = 2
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

	svc := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	user := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "authenticated", "sub": "u1"})}
	anon := &client{t: t, base: hs.URL}
	type step struct {
		name   string
		c      *client
		method string
		path   string
		body   string
		code   int
		want   string // a substring of the body
	}
	const ns = "/iceberg/v1/cat/namespaces"
	for _, s := range []step{
		// source: src/test/iceberg.test.ts:60
		{"no auth", anon, "GET", "/iceberg/bucket", "", 400, `"type":"InvalidJWT","code":400`},
		{"user role", user, "GET", "/iceberg/bucket", "", 403, `"type":"AccessDenied"`},
		// source: src/test/iceberg.test.ts:88
		{"create bucket", svc, "POST", "/iceberg/bucket", `{"name":"cat"}`, 200, `{"id":"cat","name":"cat","created_at":"`},
		{"missing name", svc, "POST", "/iceberg/bucket", `{}`, 400, `required property 'name'`},
		{"duplicate bucket", svc, "POST", "/iceberg/bucket", `{"name":"cat"}`, 409, `"type":"ResourceAlreadyExists"`},
		{"reserved suffix", svc, "POST", "/iceberg/bucket", `{"name":"x--table-s3"}`, 400, `"type":"InvalidBucketName"`},
		{"list buckets", svc, "GET", "/iceberg/bucket?sortColumn=name&sortOrder=asc", "", 200, `[{"id":"cat","name":"cat","type":"ANALYTICS","format":"ICEBERG",`},
		{"bad sort", svc, "GET", "/iceberg/bucket?sortColumn=size", "", 400, `querystring/sortColumn`},
		// source: src/test/iceberg.test.ts:312
		{"config", svc, "GET", "/iceberg/v1/config?warehouse=cat", "", 200, `"overrides":{"prefix":"cat"}`},
		{"config of a missing catalog", svc, "GET", "/iceberg/v1/config?warehouse=none", "", 404, `"type":"NoSuchCatalog"`},
		// source: src/test/iceberg.test.ts:366
		{"create namespace", svc, "POST", ns, `{"namespace":"ns1","properties":{"a":"b"}}`, 200, `{"namespace":["ns1"],"properties":{"a":"b"}}`},
		{"reserved namespace", svc, "POST", ns, `{"namespace":"aws_x"}`, 400, `reserved prefix`},
		{"list namespaces", svc, "GET", ns, "", 200, `{"namespaces":[["ns1"]]}`},
		{"load namespace", svc, "GET", ns + "/ns1", "", 200, `"properties":{"a":"b"}`},
		{"namespace exists", svc, "HEAD", ns + "/ns1", "", 204, ""},
		{"missing namespace", svc, "HEAD", ns + "/zz", "", 404, ""},
		// source: src/test/iceberg.test.ts:629
		{"create table", svc, "POST", ns + "/ns1/tables", `{"name":"t1","schema":{"type":"struct","fields":[]}}`, 200, `"current-snapshot-id":9223372036854775807`},
		{"duplicate table", svc, "POST", ns + "/ns1/tables", `{"name":"t1","schema":{"type":"struct","fields":[]}}`, 409, `"type":"AlreadyExistsException"`},
		{"table without schema", svc, "POST", ns + "/ns1/tables", `{"name":"t2"}`, 400, `"type":"InvalidRequest"`},
		{"table with a location", svc, "POST", ns + "/ns1/tables", `{"name":"t2","schema":{"type":"struct","fields":[]},"location":"s3://abct1--table-s3"}`, 400, `body/location is not supported`},
		{"list tables", svc, "GET", ns + "/ns1/tables", "", 200, `{"identifiers":[{"namespace":["ns1"],"name":"t1"}]}`},
		{"load table", svc, "GET", ns + "/ns1/tables/t1", "", 200, `9223372036854775807`},
		{"table exists", svc, "HEAD", ns + "/ns1/tables/t1", "", 204, ""},
		{"commit", svc, "POST", ns + "/ns1/tables/t1", `{"requirements":[],"updates":[{"action":"x","snapshot-id":9223372036854775807}]}`, 200, `"snapshot-id":9223372036854775807`},
		{"commit without updates", svc, "POST", ns + "/ns1/tables/t1", `{"requirements":[]}`, 400, `required property 'updates'`},
		{"non-empty namespace", svc, "DELETE", ns + "/ns1", "", 400, `"type":"IcebergResourceNotEmpty"`},
		{"create t2", svc, "POST", ns + "/ns1/tables", `{"name":"t2","schema":{}}`, 200, ""},
		{"table limit", svc, "POST", ns + "/ns1/tables", `{"name":"t3","schema":{}}`, 409, `"type":"IcebergMaximumResourceLimit"`},
		// source: src/test/iceberg.test.ts:844
		{"drop table", svc, "DELETE", ns + "/ns1/tables/t1?purgeRequested=True", "", 204, ""},
		{"drop t2", svc, "DELETE", ns + "/ns1/tables/t2", "", 204, ""},
		{"dropped table", svc, "GET", ns + "/ns1/tables/t1", "", 404, `"type":"NoSuchTableException"`},
		{"drop namespace", svc, "DELETE", ns + "/ns1", "", 204, ""},
		// source: src/test/iceberg.test.ts:129
		{"delete bucket", svc, "DELETE", "/iceberg/bucket/cat", "", 200, `{"message":"Successfully deleted"}`},
		{"delete missing bucket", svc, "DELETE", "/iceberg/bucket/cat", "", 404, `"type":"NoSuchBucket"`},
	} {
		var body io.Reader
		if s.body != "" {
			body = strings.NewReader(s.body)
		}
		resp, got := s.c.do(s.method, s.path, body, map[string]string{"Content-Type": "application/json"})
		if resp.StatusCode != s.code || !strings.Contains(got, s.want) {
			t.Errorf("%s: got = %d %s, want = %d with %s", s.name, resp.StatusCode, got, s.code, s.want)
		}
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.tables) != 0 {
		t.Errorf("upstream = %v, want = empty", upstream.tables)
	}
	var purged bool
	for _, c := range upstream.calls {
		purged = purged || strings.HasPrefix(c, "DELETE ") && strings.HasSuffix(c, "/t1")
	}
	if !purged {
		t.Errorf("calls = %v, want = a drop of t1", upstream.calls)
	}
}

// fakeS3 is an in-memory S3 server of plain objects, path-style.
type fakeS3 struct {
	mu      sync.Mutex
	objects map[string]string // bucket/key → body
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/")
	if r.Method == http.MethodGet && r.URL.Query().Has("uploadId") {
		// One part of any upload, past the marker 0.
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Get("part-number-marker") != "0" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `<ListPartsResult><Bucket>main</Bucket><Key>k</Key><UploadId>`+r.URL.Query().Get("uploadId")+
			`</UploadId><IsTruncated>true</IsTruncated><Part><PartNumber>1</PartNumber><ETag>"p1"</ETag><Size>5</Size>`+
			`<LastModified>2026-01-02T03:04:05.000Z</LastModified></Part></ListPartsResult>`)
		return
	}
	switch r.Method {
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		f.objects[path] = string(b)
		w.Header().Set("ETag", `"e"`)
	case http.MethodGet, http.MethodHead:
		body, ok := f.objects[path]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>gone</Message></Error>`)
			}
			return
		}
		w.Header().Set("ETag", `"e"`)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, body)
		}
	case http.MethodDelete:
		delete(f.objects, path)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

// source: src/test/iceberg-s3.test.ts:1
func TestIcebergS3(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	_, url := newUpstreamCatalog(t, "wh")
	store := &fakeS3{objects: map[string]string{}}
	s3srv := httptest.NewServer(store)
	t.Cleanup(s3srv.Close)
	cfg := config.Defaults()
	cfg.DatabaseURL = srv.Database(t).Config().ConnString()
	cfg.AuthJWTSecret = secret
	cfg.AuthAnonKey, cfg.AuthServiceKey = "anon", "service"
	cfg.BackendType, cfg.BackendS3Bucket, cfg.BackendS3Endpoint = "s3", "main", s3srv.URL
	cfg.BackendS3ForcePathStyle, cfg.BackendS3AccessKeyID, cfg.BackendS3SecretAccessKey = true, "ak", "sk"
	cfg.S3AccessKeyID, cfg.S3SecretAccessKey = "AKIDTEST", "secret-key"
	cfg.IcebergEnabled, cfg.IcebergWarehouse = true, "wh"
	cfg.IcebergCatalogURL, cfg.IcebergCatalogAuthType, cfg.IcebergCatalogToken = url, config.IcebergAuthToken, "upstream-token"
	a, err := app.New(ctx, cfg, nil, app.Options{})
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
	svc := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "service_role"})}
	for _, s := range [][3]string{
		{"/iceberg/bucket", `{"name":"cat"}`},
		{"/iceberg/v1/cat/namespaces", `{"namespace":"ns1"}`},
		{"/iceberg/v1/cat/namespaces/ns1/tables", `{"name":"t1","schema":{}}`},
	} {
		if resp, body := svc.do("POST", s[0], strings.NewReader(s[1]), map[string]string{"Content-Type": "application/json"}); resp.StatusCode != http.StatusOK {
			t.Fatalf("POST %s = %d %s", s[0], resp.StatusCode, body)
		}
	}

	// The upstream table lives at s3://abct1--table-s3.
	c := newS3(hs.URL, "AKIDTEST", "secret-key", "")
	bucket := aws.String("abct1--table-s3")
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: bucket, Key: aws.String("data/0.parquet"), Body: strings.NewReader("rows")}); err != nil {
		t.Fatalf("PutObject: %v", err)
	}
	store.mu.Lock()
	stored := store.objects["abct1--table-s3/data/0.parquet"]
	store.mu.Unlock()
	if stored != "rows" {
		t.Errorf("warehouse object = %q, want = rows", stored)
	}
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: bucket, Key: aws.String("data/0.parquet")})
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	b, _ := io.ReadAll(got.Body)
	_ = got.Body.Close()
	if string(b) != "rows" {
		t.Errorf("GetObject = %q, want = rows", b)
	}
	if h, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: bucket, Key: aws.String("data/0.parquet")}); err != nil || aws.ToInt64(h.ContentLength) != 4 {
		t.Errorf("HeadObject = %+v, %v", h, err)
	}
	// source: src/http/routes/s3/commands/get-object-attributes.ts:28
	attrs, err := c.GetObjectAttributes(ctx, &s3.GetObjectAttributesInput{
		Bucket: bucket, Key: aws.String("data/0.parquet"),
		ObjectAttributes: []types.ObjectAttributes{types.ObjectAttributesEtag, types.ObjectAttributesObjectSize},
	})
	if err != nil || aws.ToString(attrs.ETag) != "e" || aws.ToInt64(attrs.ObjectSize) != 4 {
		t.Errorf("GetObjectAttributes = %+v, %v", attrs, err)
	}
	// source: src/http/routes/s3/commands/list-parts.ts:31
	parts, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: bucket, Key: aws.String("data/0.parquet"), UploadId: aws.String("up-1")})
	if err != nil || aws.ToString(parts.UploadId) != "up-1" || len(parts.Parts) != 1 || aws.ToInt32(parts.Parts[0].PartNumber) != 1 ||
		aws.ToInt64(parts.Parts[0].Size) != 5 || !aws.ToBool(parts.IsTruncated) || aws.ToString(parts.NextPartNumberMarker) != "1" {
		t.Errorf("ListParts = %+v, %v", parts, err)
	}
	// source: src/storage/protocols/s3/copy-object.ts:31
	_, err = c.CopyObject(ctx, &s3.CopyObjectInput{Bucket: bucket, Key: aws.String("b"), CopySource: aws.String("abct1--table-s3/data/0.parquet")})
	if apiCode(err) != "NotSupported" {
		t.Errorf("CopyObject = %v, want = NotSupported", err)
	}
	_, err = c.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: bucket})
	if apiCode(err) != "InvalidRequest" || !strings.Contains(err.Error(), "Standard buckets") {
		t.Errorf("GetBucketVersioning = %v, want = InvalidRequest for Standard buckets only", err)
	}
	// Deletes are off by default and the command is unknown.
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: bucket, Key: aws.String("data/0.parquet")}); err == nil {
		t.Error("DeleteObject = nil, want = an error while deletes are off")
	}
	// A bucket with the suffix but no table is an ordinary bucket.
	_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("none--table-s3"), Key: aws.String("k")})
	if err == nil {
		t.Error("HeadObject of no table = nil, want = an error")
	}
	// Only the service role reaches table data.
	user := &client{t: t, base: hs.URL, token: jwt(t, map[string]any{"role": "authenticated", "sub": "u1"})}
	if resp, body := user.do("GET", "/s3/abct1--table-s3/data/0.parquet", nil, nil); resp.StatusCode != http.StatusForbidden || !strings.Contains(body, "AccessDenied") {
		t.Errorf("user GetObject = %d %s, want = 403 AccessDenied", resp.StatusCode, body)
	}
}
