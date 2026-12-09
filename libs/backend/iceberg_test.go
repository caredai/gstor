package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// catalogServer records requests and answers them with handler.
type catalogServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []recorded
}

type recorded struct {
	Method, URI string
	Header      http.Header
	Body        string
}

func newCatalogServer(t *testing.T, handler http.HandlerFunc) *catalogServer {
	t.Helper()
	s := &catalogServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, recorded{r.Method, r.RequestURI, r.Header.Clone(), string(b)})
		s.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *catalogServer) last(t *testing.T) recorded {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.requests) == 0 {
		t.Fatal("no request")
	}
	return s.requests[len(s.requests)-1]
}

func jsonReply(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func newTestCatalog(t *testing.T, url string, mod func(*IcebergRESTConfig)) *IcebergREST {
	t.Helper()
	cfg := IcebergRESTConfig{URL: url + "/iceberg/v1/", Token: "tok"}
	if mod != nil {
		mod(&cfg)
	}
	c, err := NewIcebergREST(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestIcebergRequests(t *testing.T) {
	ctx := context.Background()
	big := `{"metadata":{"location":"s3://w/t","current-snapshot-id":9223372036854775807}}`
	s := newCatalogServer(t, jsonReply(200, big))
	c := newTestCatalog(t, s.URL, nil)
	tests := []struct {
		name       string
		call       func() error
		method     string
		uri        string
		body       string
		hasType    bool
		wantResult bool
	}{
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:50
		{
			"list namespaces keeps base path", func() error { _, _, err := c.ListNamespaces(ctx, "wh", "", 1); return err },
			"GET", "/iceberg/v1/wh/namespaces?pageSize=1", "", false, false,
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:215
		{
			"segments are escaped", func() error { return c.DropNamespace(ctx, "w h", "a/b") },
			"DELETE", "/iceberg/v1/w%20h/namespaces/a%2Fb", "", false, false,
		},
		{
			"create namespace sends empty properties", func() error { return c.CreateNamespace(ctx, "wh", "t1_ns") },
			"POST", "/iceberg/v1/wh/namespaces", `{"namespace":["t1_ns"],"properties":{}}`, true, false,
		},
		{
			"drop table with purge", func() error { return c.DropTable(ctx, "wh", "ns", "t", true) },
			"DELETE", "/iceberg/v1/wh/namespaces/ns/tables/t?purgeRequested=true", "", false, false,
		},
		{
			"drop table without purge", func() error { return c.DropTable(ctx, "wh", "ns", "t", false) },
			"DELETE", "/iceberg/v1/wh/namespaces/ns/tables/t", "", false, false,
		},
		{
			"table exists", func() error { return c.TableExists(ctx, "wh", "ns", "t") },
			"HEAD", "/iceberg/v1/wh/namespaces/ns/tables/t", "", false, false,
		},
		{
			"load table", func() error { _, err := c.LoadTable(ctx, "wh", "ns", "t", "all"); return err },
			"GET", "/iceberg/v1/wh/namespaces/ns/tables/t?snapshots=all", "", false, true,
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:385
		{"update table passes big integers through", func() error {
			out, err := c.UpdateTable(ctx, "wh", "ns", "t", json.RawMessage(`{"requirements":[],"updates":[{"snapshot-id":9223372036854775807}]}`))
			if err == nil && string(out) != big {
				t.Errorf("response = %s, want = %s", out, big)
			}
			return err
		}, "POST", "/iceberg/v1/wh/namespaces/ns/tables/t", `{"requirements":[],"updates":[{"snapshot-id":9223372036854775807}]}`, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); err != nil {
				t.Fatal(err)
			}
			r := s.last(t)
			if r.Method != tt.method || r.URI != tt.uri {
				t.Errorf("request = %s %s, want = %s %s", r.Method, r.URI, tt.method, tt.uri)
			}
			if r.Body != tt.body {
				t.Errorf("body = %q, want = %q", r.Body, tt.body)
			}
			// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:129
			if got := r.Header.Get("Content-Type") != ""; got != tt.hasType {
				t.Errorf("has Content-Type = %v, want = %v", got, tt.hasType)
			}
			// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:250, 277
			if got := r.Header.Get("Accept"); got != "application/json" {
				t.Errorf("Accept = %q, want = application/json", got)
			}
			if got := r.Header.Get("Authorization"); got != "Bearer tok" {
				t.Errorf("Authorization = %q, want = Bearer tok", got)
			}
		})
	}
}

// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:289
func TestIcebergSigV4(t *testing.T) {
	s := newCatalogServer(t, jsonReply(204, ""))
	c := newTestCatalog(t, s.URL, func(cfg *IcebergRESTConfig) {
		cfg.Token, cfg.AccessKeyID, cfg.SecretAccessKey, cfg.SessionToken = "", "AK", "SK", "ST"
		cfg.Region = "ap-southeast-1"
	})
	if err := c.CreateNamespace(context.Background(), "wh", "ns"); err != nil {
		t.Fatal(err)
	}
	h := s.last(t).Header
	auth := h.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AK/") || !strings.Contains(auth, "/ap-southeast-1/s3tables/aws4_request") {
		t.Errorf("Authorization = %q, want = a SigV4 signature for s3tables", auth)
	}
	for _, k := range []string{"X-Amz-Date", "X-Amz-Content-Sha256", "X-Amz-Security-Token"} {
		if h.Get(k) == "" {
			t.Errorf("header %s missing", k)
		}
	}
}

func TestIcebergResponses(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name    string
		handler http.HandlerFunc
		strict  bool
		call    func(c *IcebergREST) error
		code    core.Code
		status  int
		message string
	}{
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:491
		{"non-JSON success", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html>")
		}, false, loadT, core.CodeInternalError, 500, "Unexpected non-JSON response from Iceberg catalog"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:583
		{"malformed JSON", jsonReply(200, `{"a":`), false, loadT, core.CodeInternalError, 500, "Invalid JSON response from Iceberg catalog"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:525, 545
		{"empty required body", jsonReply(200, ""), false, loadT, core.CodeInternalError, 500, "Iceberg catalog returned an empty response body"},
		{"null required body", jsonReply(200, "null"), false, loadT, core.CodeInternalError, 500, "Iceberg catalog returned an empty response body"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:746
		{
			"envelope wins over status", jsonReply(400, `{"error":{"message":"bad","type":"ValidationException","code":422}}`), false, loadT,
			"ValidationException", 422, "bad",
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:773
		{
			"string code", jsonReply(404, `{"error":{"message":"gone","type":"NoSuchWarehouseException","code":"404"}}`), false, loadT,
			"NoSuchWarehouseException", 404, "gone",
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:800
		{"empty code", jsonReply(404, `{"error":{"message":"x","type":"T","code":""}}`), false, loadT, "T", 500, "x"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:707, 725
		{"empty object falls back to status", jsonReply(404, `{}`), false, loadT, core.CodeNoSuchTable, 404, "Table not found"},
		{"non-spec shape falls back", jsonReply(409, `{"message":"x"}`), false, createNS, core.CodeIcebergAlreadyExists, 409, "Namespace already exists"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:657, 673
		{
			"non-JSON 404 on a namespace", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, false, dropNS,
			core.CodeNoSuchNamespace, 404, "Namespace not found",
		},
		{
			"empty 404 on a table", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, false, loadT,
			core.CodeNoSuchTable, 404, "Table not found",
		},
		{
			"409 on a table", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusConflict) }, false, createT,
			core.CodeIcebergAlreadyExists, 409, "Table already exists",
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:825, 839
		{"500", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, false, loadT, "InternalServerError", 500, "Internal server error"},
		{"503", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }, false, loadT, "SlowDownException", 503, "Service Unavailable"},
		{"401", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }, false, loadT, "NotAuthorizedException", 401, "Unauthorized"},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.contract.test.ts:29
		{
			"strict without envelope", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }, true, dropT,
			core.CodeInternalError, 500, "Iceberg catalog error envelope is missing or disagrees with HTTP status",
		},
		{
			"strict with disagreeing envelope", jsonReply(500, `{"error":{"message":"x","type":"NoSuchTableException","code":404}}`), true, dropT,
			core.CodeInternalError, 500, "Iceberg catalog error envelope is missing or disagrees with HTTP status",
		},
		{
			"strict with envelope", jsonReply(404, `{"error":{"message":"x","type":"NoSuchTableException","code":404}}`), true, dropT,
			core.CodeNoSuchTable, 404, "x",
		},
		// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.contract.test.ts:88, 119
		{"strict HEAD 404 confirmed by GET 404", func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			jsonReply(404, `{"error":{"message":"no","type":"NoSuchWarehouseException","code":404}}`)(w, r)
		}, true, headT, "NoSuchWarehouseException", 404, "no"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newCatalogServer(t, tt.handler)
			c := newTestCatalog(t, s.URL, func(cfg *IcebergRESTConfig) { cfg.Strict = tt.strict })
			err := tt.call(c)
			ce := core.AsError(err)
			if ce == nil {
				t.Fatalf("err = %v, want = a core error", err)
			}
			if ce.Code != tt.code || ce.Status != tt.status || ce.Message != tt.message {
				t.Errorf("err = %s %d %q, want = %s %d %q", ce.Code, ce.Status, ce.Message, tt.code, tt.status, tt.message)
			}
			_ = ctx
		})
	}
}

func loadT(c *IcebergREST) error {
	_, err := c.LoadTable(context.Background(), "wh", "ns", "t", "")
	return err
}

func createT(c *IcebergREST) error {
	_, err := c.CreateTable(context.Background(), "wh", "ns", json.RawMessage(`{"name":"t"}`))
	return err
}

func createNS(c *IcebergREST) error { return c.CreateNamespace(context.Background(), "wh", "ns") }
func dropNS(c *IcebergREST) error   { return c.DropNamespace(context.Background(), "wh", "ns") }
func dropT(c *IcebergREST) error    { return c.DropTable(context.Background(), "wh", "ns", "t", true) }
func headT(c *IcebergREST) error    { return c.TableExists(context.Background(), "wh", "ns", "t") }

// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.contract.test.ts:136
func TestIcebergStrictHeadConfirmed(t *testing.T) {
	s := newCatalogServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		jsonReply(200, `{"metadata":{}}`)(w, r)
	})
	c := newTestCatalog(t, s.URL, func(cfg *IcebergRESTConfig) { cfg.Strict = true })
	if err := headT(c); err != nil {
		t.Errorf("err = %v, want = nil", err)
	}
}

// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:887, 902
func TestIcebergTimeoutAndAbort(t *testing.T) {
	release := make(chan struct{})
	s := newCatalogServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	c := newTestCatalog(t, s.URL, func(cfg *IcebergRESTConfig) { cfg.Timeout = 50 * time.Millisecond })
	if got := core.AsError(loadT(c)); got == nil || got.Message != "Iceberg catalog request timed out" {
		t.Errorf("err = %v, want = timed out", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err := c.With(false, time.Hour).LoadTable(ctx, "wh", "ns", "t", "")
	if got := core.AsError(err); got == nil || got.Message != "Iceberg catalog request aborted" {
		t.Errorf("err = %v, want = aborted", err)
	}
}

// source: src/storage/protocols/iceberg/catalog/rest-catalog-client.test.ts:920
func TestIcebergNetworkError(t *testing.T) {
	s := newCatalogServer(t, jsonReply(200, "{}"))
	url := s.URL
	s.Close()
	err := loadT(newTestCatalog(t, url, nil))
	if got := core.AsError(err); got == nil || got.Message != "Network error reaching Iceberg catalog" {
		t.Errorf("err = %v, want = network error", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want = not a deadline", err)
	}
}

func TestIcebergListPages(t *testing.T) {
	s := newCatalogServer(t, jsonReply(200, `{"identifiers":[{"namespace":["ns"],"name":"a"},{"namespace":["ns"],"name":"b"}],"next-page-token":"n2"}`))
	names, next, err := newTestCatalog(t, s.URL, nil).ListTables(context.Background(), "wh", "ns", "n1", 2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "a,b" || next != "n2" {
		t.Errorf("page = %v %q, want = [a b] n2", names, next)
	}
	if got, want := s.last(t).URI, "/iceberg/v1/wh/namespaces/ns/tables?pageSize=2&pageToken=n1"; got != want {
		t.Errorf("uri = %s, want = %s", got, want)
	}
}
