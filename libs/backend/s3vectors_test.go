package backend_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/backend"
	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

type s3vCall struct {
	op   string
	body map[string]any
}

func newS3Vectors(t *testing.T, status int, header http.Header, resp string) (*backend.S3Vectors, *[]s3vCall) {
	t.Helper()
	var calls []s3vCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKID/") ||
			!strings.Contains(r.Header.Get("Authorization"), "/us-west-2/s3vectors/aws4_request") {
			t.Errorf("Authorization = %q", r.Header.Get("Authorization"))
		}
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("body %s: %v", data, err)
		}
		calls = append(calls, s3vCall{op: strings.TrimPrefix(r.URL.Path, "/"), body: body})
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	e, err := backend.NewS3Vectors(backend.S3VectorsConfig{
		Region: "us-west-2", Endpoint: srv.URL, AccessKeyID: "AKID", SecretAccessKey: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	return e, &calls
}

var at = core.PhysicalIndex{Bucket: "shard-1", Index: "tenant-idx"}

func TestS3VectorsCreateIndex(t *testing.T) {
	for _, tc := range []struct {
		name string
		keys []string
		want string
	}{
		{"without metadata configuration", nil, `null`},
		{"empty keys dropped", []string{}, `null`},
		{"keys", []string{"a"}, `{"nonFilterableMetadataKeys":["a"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, calls := newS3Vectors(t, 200, nil, `{}`)
			cfg := vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 3, DistanceMetric: vector.Cosine, NonFilterableKeys: tc.keys}
			if err := e.CreateIndex(t.Context(), at, cfg); err != nil {
				t.Fatal(err)
			}
			c := (*calls)[0]
			if c.op != "CreateIndex" || c.body["vectorBucketName"] != "shard-1" || c.body["indexName"] != "tenant-idx" ||
				c.body["dimension"] != 3.0 || c.body["distanceMetric"] != "cosine" || c.body["dataType"] != "float32" {
				t.Errorf("call = %+v", c)
			}
			if got := jsonText(c.body["metadataConfiguration"]); got != tc.want {
				t.Errorf("metadataConfiguration = %s, want = %s", got, tc.want)
			}
		})
	}
}

func jsonText(v any) string { b, _ := json.Marshal(v); return string(b) }

// source: src/storage/protocols/vector/adapter/s3-vector.test.ts:22
func TestS3VectorsErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		body   string
		code   core.Code
		msg    string
	}{
		{"validation", 400, http.Header{"X-Amzn-Errortype": {"ValidationException:http://internal"}}, `{"message":"Invalid vector dimension"}`, core.CodeInvalidParameter, "Invalid vector dimension"},
		{"conflict", 409, nil, `{"__type":"com.amazonaws.s3vectors#ConflictException","message":"exists"}`, core.CodeConflictException, `vector-index "tenant-idx" already exists`},
		{"not found", 404, nil, `{"code":"NotFoundException","Message":"no index"}`, core.CodeNotFoundException, ""},
		{"access denied", 403, http.Header{"X-Amzn-Errortype": {"AccessDeniedException"}}, `{}`, core.CodeAccessDenied, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := newS3Vectors(t, tc.status, tc.header, tc.body)
			err := e.DeleteIndex(t.Context(), at)
			if !core.HasCode(err, tc.code) {
				t.Fatalf("error = %v, want code %s", err, tc.code)
			}
			if ce, _ := errors.AsType[*core.Error](err); tc.msg != "" && (ce == nil || ce.Message != tc.msg) {
				t.Errorf("message = %v, want = %q", err, tc.msg)
			}
		})
	}
	e, _ := newS3Vectors(t, 500, nil, `{"__type":"InternalServerException","message":"boom"}`)
	err := e.DeleteIndex(t.Context(), at)
	if se, ok := errors.AsType[*backend.S3VectorsError](err); !ok || se.Type != "InternalServerException" || se.Status != 500 {
		t.Errorf("error = %#v", err)
	}
}

// source: src/http/routes/vector/index.test.ts:155
func TestS3VectorsNumbers(t *testing.T) {
	e, calls := newS3Vectors(t, 200, nil, `{"vectors":[{"key":"a","distance":0.12345678901234567890,
		"metadata":{"big":123456789012345678901234567890,"tiny":1e300}}],"distanceMetric":"cosine","nextToken":"n2"}`)
	res, err := e.QueryVectors(t.Context(), at, core.VectorQuery{
		Vector: []float32{1, 2}, TopK: 3, RawFilter: json.RawMessage(`{"genre":{"$eq":"x"}}`), NextToken: "n1",
		ReturnDistance: true, ReturnMetadata: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.NextToken != "n2" || res.DistanceMetric != vector.Cosine || len(res.Vectors) != 1 {
		t.Fatalf("result = %+v", res)
	}
	got, _ := json.Marshal(res.Vectors[0])
	if want := `{"Key":"a","Distance":0.12345678901234567890,"Metadata":{"big":123456789012345678901234567890,"tiny":1e300}}`; string(got) != want {
		t.Errorf("match = %s, want = %s", got, want)
	}
	// source: src/storage/protocols/vector/adapter/s3-vector.test.ts:52
	c := (*calls)[0]
	if c.op != "QueryVectors" || c.body["nextToken"] != "n1" || c.body["topK"] != 3.0 || jsonText(c.body["filter"]) != `{"genre":{"$eq":"x"}}` ||
		jsonText(c.body["queryVector"]) != `{"float32":[1,2]}` {
		t.Errorf("call = %+v", c)
	}
}

func TestS3VectorsData(t *testing.T) {
	e, calls := newS3Vectors(t, 200, nil, `{"vectors":[{"key":"a","data":{"float32":[0.5,1]},"metadata":{"n":7}},{"key":"b"}],"nextToken":"t"}`)
	page, err := e.ListVectors(t.Context(), at, core.VectorListQuery{Limit: 2, After: "t0", ReturnData: true, ReturnMetadata: true})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextToken != "t" || len(page.Vectors) != 2 || page.Vectors[0].Data[0] != 0.5 ||
		page.Vectors[0].Metadata["n"] != json.Number("7") || page.Vectors[1].Data != nil {
		t.Errorf("page = %+v", page)
	}
	if c := (*calls)[0]; c.body["maxResults"] != 2.0 || c.body["nextToken"] != "t0" || c.body["segmentCount"] != nil {
		t.Errorf("call = %+v", c)
	}
	if err := e.PutVectors(t.Context(), at, []vector.Vector{{Key: "k", Data: []float32{1}, Metadata: map[string]any{"a": "<b>"}}}); err != nil {
		t.Fatal(err)
	}
	if got := jsonText((*calls)[1].body["vectors"]); got != `[{"data":{"float32":[1]},"key":"k","metadata":{"a":"\u003cb\u003e"}}]` {
		t.Errorf("vectors = %s", got)
	}
	if err := e.DeleteVectors(t.Context(), at, []string{"k"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.GetVectors(t.Context(), at, []string{"a"}, true, false); err != nil {
		t.Fatal(err)
	}
	if c := (*calls)[3]; c.op != "GetVectors" || c.body["returnData"] != true || c.body["returnMetadata"] != false {
		t.Errorf("call = %+v", c)
	}
}
