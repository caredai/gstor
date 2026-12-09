package webhooks_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/webhooks"
)

var (
	at     = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sentAt = time.Date(2026, 1, 1, 0, 0, 1, 500e6, time.UTC)
	md     = &core.ObjectMetadata{ETag: `"e"`, Size: 3, Mimetype: "text/plain", CacheControl: "max-age=3600", ContentLength: 3, HTTPStatusCode: 200}
)

const mdJSON = `{"eTag":"\"e\"","size":3,"mimetype":"text/plain","cacheControl":"max-age=3600","contentLength":3,"httpStatusCode":200}`

func TestEnvelope(t *testing.T) {
	tests := []struct {
		name string
		job  core.WebhookJob
		want string
	}{
		{
			name: "created",
			job: core.WebhookJob{
				Event: core.EventObjectCreatedPut, Tenant: "t", BucketID: "b", Name: "k", Version: "v2",
				Metadata: md, BytesChanged: 3, ObjectsChanged: 1, RequestID: "r", At: at,
				Replaced: &core.ReplacedRow{Version: "v1", Metadata: md},
			},
			want: `{"type":"Webhook","event":{"type":"ObjectCreated:Put","region":"us-east-1","$version":"v1","applyTime":1767225600000,
				"payload":{"tenant":{"ref":"t","host":"t.example.com"},"name":"k","version":"v2","bucketId":"b","metadata":` + mdJSON + `,
				"uploadType":"standard","bytesChanged":3,"objectsChanged":1,"replacedObject":{"version":"v1","metadata":` + mdJSON + `},"reqId":"r"}},
				"sentAt":"2026-01-01T00:00:01.500Z","tenant":{"ref":"t","host":"t.example.com"}}`,
		},
		{
			name: "moved",
			job: core.WebhookJob{
				Event: core.EventObjectCreatedMove, Tenant: "t", BucketID: "b2", Name: "new", Version: "v",
				Metadata: md, UploadType: core.UploadS3, OldObject: &core.ObjectTarget{Name: "old", Version: "v"},
				OldBucketID: "b1", At: at,
			},
			want: `{"type":"Webhook","event":{"type":"ObjectCreated:Move","region":"us-east-1","$version":"v1","applyTime":1767225600000,
				"payload":{"tenant":{"ref":"t","host":"t.example.com"},"name":"new","version":"v","bucketId":"b2","metadata":` + mdJSON + `,
				"uploadType":"s3","bytesChanged":0,"objectsChanged":0,"oldObject":{"name":"old","bucketId":"b1","version":"v","metadata":` + mdJSON + `}}},
				"sentAt":"2026-01-01T00:00:01.500Z","tenant":{"ref":"t","host":"t.example.com"}}`,
		},
		{
			name: "removed without version",
			job: core.WebhookJob{
				Event: core.EventObjectRemoved, Tenant: "t", BucketID: "b", Name: "k",
				BytesChanged: -3, ObjectsChanged: -1, At: at,
			},
			want: `{"type":"Webhook","event":{"type":"ObjectRemoved:Delete","region":"us-east-1","$version":"v1","applyTime":1767225600000,
				"payload":{"tenant":{"ref":"t","host":"t.example.com"},"name":"k","version":null,"bucketId":"b","metadata":null,
				"bytesChanged":-3,"objectsChanged":-1}},
				"sentAt":"2026-01-01T00:00:01.500Z","tenant":{"ref":"t","host":"t.example.com"}}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(webhooks.Envelope(tt.job, "us-east-1", "t.example.com", sentAt))
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(t, got, []byte(tt.want)) {
				t.Errorf("Envelope =\n%s\nwant =\n%s", got, tt.want)
			}
		})
	}
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

func TestSend(t *testing.T) {
	var gotAuth, gotType string
	var gotBody []byte
	status := http.StatusNoContent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotType = r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
	}))
	defer srv.Close()

	s, err := webhooks.New(webhooks.Config{
		URL: srv.URL, APIKey: "key", Region: "r",
		Host: func(id string) string { return id + ".example.com" },
		Now:  func() time.Time { return sentAt },
	})
	if err != nil {
		t.Fatal(err)
	}
	job := core.WebhookJob{Event: core.EventObjectRemoved, Tenant: "t", BucketID: "b", Name: "k", At: at}
	if err := s.Send(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer key" || gotType != "application/json" {
		t.Errorf("headers: Authorization = %q, Content-Type = %q", gotAuth, gotType)
	}
	want, _ := json.Marshal(webhooks.Envelope(job, "r", "t.example.com", sentAt))
	if string(gotBody) != string(want) {
		t.Errorf("body = %s, want = %s", gotBody, want)
	}

	status = http.StatusBadGateway
	if err := s.Send(t.Context(), job); err == nil {
		t.Error("Send succeeded on a 502")
	}

	if _, err := webhooks.New(webhooks.Config{}); err == nil {
		t.Error("New without a URL succeeded")
	}
}
