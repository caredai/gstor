package app_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/caredai/gstor/libs/core"
)

// whfix uploads through the REST API as the service role and reads the
// webhook jobs the requests queued.
type whfix struct {
	*s3fix
	b string
}

func newWHFix(t *testing.T) *whfix {
	t.Helper()
	f := &whfix{s3fix: newS3Fix(t)}
	f.b = f.bucket(t, "bucket6", false)
	return f
}

// upload writes size bytes to bucket/key and returns the request ID.
func (f *whfix) upload(t *testing.T, bucket, key string, size int, upsert bool) string {
	t.Helper()
	h := map[string]string{"Content-Type": "image/png"}
	if upsert {
		h["X-Upsert"] = "true"
	}
	resp, body := f.svc.do(http.MethodPost, "/v1/objects/"+bucket+"/"+key, strings.NewReader(strings.Repeat("x", size)), h)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload %s/%s = %d %s", bucket, key, resp.StatusCode, body)
	}
	return resp.Header.Get("X-Request-Id")
}

// post sends a JSON request as the service role and fails the test unless it
// answers 200.
func (f *whfix) post(t *testing.T, path string, in any) {
	t.Helper()
	if code := f.svc.json(http.MethodPost, path, in, nil); code != http.StatusOK {
		t.Fatalf("POST %s = %d", path, code)
	}
}

// one returns the only webhook job of an event type, failing otherwise.
func one(t *testing.T, js []core.WebhookJob, event core.EventType) core.WebhookJob {
	t.Helper()
	got := byEvent(js, event)
	if len(got) != 1 {
		t.Fatalf("%s events = %+v, want one", event, js)
	}
	return got[0]
}

// checkDelta checks the usage deltas and size of a webhook job.
func checkDelta(t *testing.T, j core.WebhookJob, size, bytes, objects int64) {
	t.Helper()
	if j.Metadata == nil || j.Metadata.Size != size {
		t.Errorf("%s metadata = %+v, want size %d", j.Event, j.Metadata, size)
	}
	if j.BytesChanged != bytes || j.ObjectsChanged != objects {
		t.Errorf("%s deltas = %d/%d, want = %d/%d", j.Event, j.BytesChanged, j.ObjectsChanged, bytes, objects)
	}
}

// source: src/test/webhooks.test.ts:58
func TestWebhookUploadCreated(t *testing.T) {
	f := newWHFix(t)
	reqID := f.upload(t, f.b, "public/created.png", 3746, false)
	js := f.events(t, f.b)
	if len(js) != 1 {
		t.Fatalf("events = %+v, want one", js)
	}
	j := one(t, js, core.EventObjectCreatedPost)
	checkDelta(t, j, 3746, 3746, 1)
	if j.Tenant != f.tenant || j.BucketID != f.b || j.Name != "public/created.png" || j.Version == "" {
		t.Errorf("event = %+v", j)
	}
	if j.Metadata.Mimetype != "image/png" || j.Metadata.ContentLength != 3746 || j.Metadata.HTTPStatusCode != http.StatusOK {
		t.Errorf("metadata = %+v", j.Metadata)
	}
	if j.UploadType != core.UploadStandard {
		t.Errorf("upload type = %q, want = %q", j.UploadType, core.UploadStandard)
	}
	// source: src/test/webhooks.test.ts:113 — the payload carries the
	// request ID; gstor sends no separate sbReqId.
	if reqID == "" || j.RequestID != reqID {
		t.Errorf("request ID = %q, want = %q", j.RequestID, reqID)
	}
}

// source: src/test/webhooks.test.ts:143
func TestWebhookUpsertNetsReplacedSize(t *testing.T) {
	f := newWHFix(t)
	f.upload(t, f.b, "public/upsert.png", 111, false)
	f.events(t, f.b)
	f.upload(t, f.b, "public/upsert.png", 3746, true)
	js := f.events(t, f.b)
	if len(js) != 1 {
		t.Fatalf("events = %+v, want one", js)
	}
	j := one(t, js, core.EventObjectCreatedPut)
	checkDelta(t, j, 3746, 3746-111, 0)
	if j.Replaced == nil || j.Replaced.Metadata == nil || j.Replaced.Metadata.Size != 111 {
		t.Fatalf("replaced = %+v, want the 111-byte row", j.Replaced)
	}
	if j.BytesChanged != j.Metadata.Size-j.Replaced.Metadata.Size {
		t.Errorf("bytes changed = %d, want new size minus replaced size", j.BytesChanged)
	}
	// The replaced bytes are deleted by a job.
	if got := f.deleteJobs(t, f.b); len(got) != 1 || !strings.HasPrefix(got[0], "public/upsert.png@"+j.Replaced.Version) {
		t.Errorf("delete jobs = %v, want the replaced version", got)
	}
}

// source: src/test/webhooks.test.ts:220
func TestWebhookUpsertFirstCreateIsPost(t *testing.T) {
	f := newWHFix(t)
	f.upload(t, f.b, "public/first.png", 3746, true)
	j := one(t, f.events(t, f.b), core.EventObjectCreatedPost)
	checkDelta(t, j, 3746, 3746, 1)
	if j.Replaced != nil || j.OldObject != nil {
		t.Errorf("event = %+v, want no replaced or old object", j)
	}
}

// source: src/test/webhooks.test.ts:247, :694, :765
func TestWebhookDelete(t *testing.T) {
	f := newWHFix(t)
	names := []string{"a.png", "b.png", "c.png"}
	for _, n := range names {
		f.upload(t, f.b, n, 3746, false)
	}
	versions := map[string]string{}
	for _, j := range f.events(t, f.b) {
		versions[j.Name] = j.Version
	}

	t.Run("one", func(t *testing.T) {
		f.post(t, "/v1/buckets/"+f.b+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": "a.png"}}})
		j := one(t, f.events(t, f.b), core.EventObjectRemoved)
		checkDelta(t, j, 3746, -3746, -1)
		if j.Name != "a.png" || j.Version != versions["a.png"] {
			t.Errorf("event = %s@%s, want = a.png@%s", j.Name, j.Version, versions["a.png"])
		}
	})
	t.Run("many", func(t *testing.T) {
		f.post(t, "/v1/buckets/"+f.b+"/objects:delete", map[string]any{"objects": []map[string]any{{"name": "b.png"}, {"name": "c.png"}}})
		js := byEvent(f.events(t, f.b), core.EventObjectRemoved)
		if len(js) != 2 {
			t.Fatalf("events = %+v, want two", js)
		}
		for _, j := range js {
			checkDelta(t, j, 3746, -3746, -1)
			if j.Version != versions[j.Name] {
				t.Errorf("event = %s@%s, want version %s", j.Name, j.Version, versions[j.Name])
			}
		}
	})
}

// source: src/test/webhooks.test.ts:293, :399
func TestWebhookMove(t *testing.T) {
	f := newWHFix(t)
	other := f.bucket(t, "bucket2", false)
	tests := []struct {
		name, dest string
	}{
		{"same bucket", f.b},
		{"cross bucket", other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "src-" + uid()
			f.upload(t, f.b, src, 3746, false)
			f.events(t, f.b)
			req := map[string]any{"name": src, "destination_name": src + "-moved"}
			if tt.dest != f.b {
				req["destination_bucket_id"] = tt.dest
			}
			f.post(t, "/v1/buckets/"+f.b+"/objects:move", req)
			js := f.events(t, f.b)
			if tt.dest != f.b {
				js = append(js, f.events(t, tt.dest)...)
			}
			removed := one(t, js, core.EventObjectRemovedMove)
			checkDelta(t, removed, 3746, -3746, -1)
			if removed.BucketID != f.b || removed.Name != src || removed.Version == "" {
				t.Errorf("removed = %+v", removed)
			}
			created := one(t, js, core.EventObjectCreatedMove)
			checkDelta(t, created, 3746, 3746, 1)
			if created.BucketID != tt.dest || created.Name != src+"-moved" || created.Version == "" {
				t.Errorf("created = %+v", created)
			}
			if created.OldObject == nil || created.OldObject.Name != src || created.OldBucketID != f.b {
				t.Errorf("old object = %+v in %q, want %s in %s", created.OldObject, created.OldBucketID, src, f.b)
			}
		})
	}
}

// source: src/test/webhooks.test.ts:441, :498, :535
func TestWebhookCopy(t *testing.T) {
	f := newWHFix(t)
	other := f.bucket(t, "bucket2", false)
	f.upload(t, f.b, "src.png", 3746, false)
	f.upload(t, f.b, "dest.png", 111, false)
	f.events(t, f.b)

	tests := []struct {
		name, dest, key string
		upsert          bool
		bytes, objects  int64
		replaced        int64
	}{
		{name: "same bucket", dest: f.b, key: "copied.png", bytes: 3746, objects: 1},
		{name: "cross bucket", dest: other, key: "copied.png", bytes: 3746, objects: 1},
		{name: "overwrite", dest: f.b, key: "dest.png", upsert: true, bytes: 3746 - 111, replaced: 111},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := map[string]any{"name": "src.png", "destination_name": tt.key, "upsert": tt.upsert}
			if tt.dest != f.b {
				req["destination_bucket_id"] = tt.dest
			}
			f.post(t, "/v1/buckets/"+f.b+"/objects:copy", req)
			js := f.events(t, tt.dest)
			if len(js) != 1 {
				t.Fatalf("events = %+v, want one", js)
			}
			j := one(t, js, core.EventObjectCreatedCopy)
			checkDelta(t, j, 3746, tt.bytes, tt.objects)
			if j.BucketID != tt.dest || j.Name != tt.key {
				t.Errorf("event = %s/%s, want = %s/%s", j.BucketID, j.Name, tt.dest, tt.key)
			}
			switch {
			case tt.replaced == 0 && j.Replaced != nil:
				t.Errorf("replaced = %+v, want none", j.Replaced)
			case tt.replaced != 0 && (j.Replaced == nil || j.Replaced.Metadata == nil || j.Replaced.Metadata.Size != tt.replaced):
				t.Errorf("replaced = %+v, want size %d", j.Replaced, tt.replaced)
			}
		})
	}
}
