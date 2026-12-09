package jobs

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/core/coretest"
	"github.com/caredai/gstor/libs/naming"
)

type tenants struct {
	tenant core.Tenant
	store  *coretest.Store
}

func (t tenants) Open(_ context.Context, id string) (core.Tenant, core.Store, error) {
	if id != t.tenant.ID {
		return core.Tenant{}, nil, errors.New("no such tenant")
	}
	return t.tenant, t.store.Scoped(core.Scope{Principal: core.Principal{Role: core.RoleService}}), nil
}

type sender struct{ sent []core.WebhookJob }

func (s *sender) Send(_ context.Context, j core.WebhookJob) error {
	s.sent = append(s.sent, j)
	return nil
}

func job[T river.JobArgs](args T) *river.Job[T] {
	return &river.Job[T]{JobRow: &rivertype.JobRow{Attempt: 1}, Args: args}
}

type env struct {
	store   *coretest.Store
	backend *coretest.Backend
	deps    Deps
}

func newEnv(t *testing.T, disabled ...string) *env {
	t.Helper()
	e := &env{store: coretest.NewStore("t", nil), backend: coretest.NewBackend()}
	e.deps = Deps{
		Tenants: tenants{tenant: core.Tenant{ID: "t", Features: core.Features{DisabledEvents: disabled}}, store: e.store},
		Backend: e.backend,
	}
	e.service(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.CreateBucket(ctx, core.Bucket{ID: "b", Name: "b"})
		return err
	})
	return e
}

func (e *env) service(t *testing.T, fn func(ctx context.Context, tx core.Tx) error) {
	t.Helper()
	if err := e.store.Scoped(core.Scope{}).Service(t.Context(), fn); err != nil {
		t.Fatal(err)
	}
}

// put writes an object row and its bytes.
func (e *env) put(t *testing.T, name string) core.Object {
	t.Helper()
	var o core.Object
	e.service(t, func(ctx context.Context, tx core.Tx) error {
		w, err := tx.WriteObject(ctx, core.ObjectWrite{
			BucketID: "b", Name: name, Version: core.NewUUID(),
			Metadata: core.ObjectMetadata{ETag: `"e"`, Size: 3},
		}, core.VersioningDisabled)
		o = w.Object
		return err
	})
	if _, err := e.backend.Put(t.Context(), loc(o), strings.NewReader("abc"), core.PutOptions{Size: 3}); err != nil {
		t.Fatal(err)
	}
	return o
}

func loc(o core.Object) naming.Location {
	return naming.Location{Tenant: "t", Bucket: o.BucketID, Key: o.Name, Version: o.Version}
}

func TestWebhookWorker(t *testing.T) {
	ev := core.WebhookJob{Event: core.EventObjectCreatedPut, Tenant: "t", BucketID: "b", Name: "k"}
	tests := []struct {
		name     string
		disabled []string
		sent     bool
	}{
		{"enabled", nil, true},
		{"other event disabled", []string{"Webhook:ObjectRemoved:Delete"}, true},
		{"event disabled", []string{"Webhook:ObjectCreated:Put"}, false},
		{"key disabled", []string{"Webhook:ObjectCreated:Put:b/k"}, false},
		{"other key disabled", []string{"Webhook:ObjectCreated:Put:b/x"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, tt.disabled...)
			s := &sender{}
			e.deps.Sender = s
			w := &webhookWorker{deps: e.deps, logger: discard}
			if err := w.Work(t.Context(), job(ev)); err != nil {
				t.Fatal(err)
			}
			if got := len(s.sent) == 1; got != tt.sent {
				t.Errorf("sent = %v, want = %v", got, tt.sent)
			}
		})
	}

	// Without a sender, webhooks are dropped.
	w := &webhookWorker{deps: newEnv(t).deps, logger: discard}
	if err := w.Work(t.Context(), job(ev)); err != nil {
		t.Errorf("Work without a sender: %v", err)
	}
}

func TestObjectDeleteWorker(t *testing.T) {
	e := newEnv(t)
	w := &objectDeleteWorker{deps: e.deps}
	kept := e.put(t, "kept")
	if err := w.Work(t.Context(), job(core.ObjectDeleteJob{Tenant: "t", BucketID: "b", Name: kept.Name, Version: kept.Version})); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.backend.Bytes(loc(kept)); !ok {
		t.Error("bytes of a referenced version were deleted")
	}

	gone := e.put(t, "gone")
	e.service(t, func(ctx context.Context, tx core.Tx) error {
		_, _, err := tx.DeleteVersions(ctx, "b", []core.ObjectTarget{{Name: gone.Name, Version: gone.Version}}, false)
		return err
	})
	for range 2 { // idempotent
		if err := w.Work(t.Context(), job(core.ObjectDeleteJob{Tenant: "t", BucketID: "b", Name: gone.Name, Version: gone.Version})); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := e.backend.Bytes(loc(gone)); ok {
		t.Error("bytes of an unreferenced version were kept")
	}

	err := w.Work(t.Context(), job(core.ObjectDeleteJob{Tenant: "other", BucketID: "b", Name: "x", Version: "v"}))
	if err == nil {
		t.Error("Work for an unknown tenant succeeded")
	}
}

func TestDeleteAllBeforeWorker(t *testing.T) {
	e := newEnv(t)
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		e.put(t, n)
	}
	before := time.Now().Add(time.Hour)
	args := core.ObjectDeleteAllBeforeJob{Tenant: "t", BucketID: "b", Before: before}

	// A spent budget stops after one batch and queues the job again.
	w := &deleteAllBeforeWorker{deps: e.deps, batch: 2, budget: 0}
	if err := w.Work(t.Context(), job(args)); err != nil {
		t.Fatal(err)
	}
	if n := len(e.store.Objects()); n != 3 {
		t.Errorf("rows left = %d, want = 3", n)
	}
	jobs := e.store.Jobs()
	if len(jobs) != 5 || jobs[4] != core.Job(args) {
		t.Fatalf("jobs = %+v, want two webhooks, two deletes and the continuation", jobs)
	}
	if wh := jobs[0].(core.WebhookJob); wh.Event != core.EventObjectRemoved || wh.BytesChanged != -3 || wh.ObjectsChanged != -1 {
		t.Errorf("webhook = %+v", wh)
	}

	// A budget left runs batches until the rows are gone.
	w.budget = time.Minute
	if err := w.Work(t.Context(), job(args)); err != nil {
		t.Fatal(err)
	}
	if n := len(e.store.Objects()); n != 0 {
		t.Errorf("rows left = %d, want = 0", n)
	}
	for _, j := range e.store.Jobs() {
		if j.Kind() == core.JobObjectDeleteAllBefore {
			t.Error("a finished run queued itself again")
		}
	}
}

type purger struct{ got []string }

func (p *purger) Purge(_ context.Context, tenant, bucket, name string) error {
	p.got = append(p.got, tenant+"/"+bucket+"/"+name)
	return nil
}

type waker struct{ got []string }

func (w *waker) Wake(_ context.Context, tenant string) error {
	w.got = append(w.got, tenant)
	return nil
}

func TestPurgeAndWakeWorkers(t *testing.T) {
	e := newEnv(t)
	p, k := &purger{}, &waker{}
	if err := (&purgeWorker{deps: e.deps, logger: discard}).Work(t.Context(), job(core.PurgeCacheJob{Tenant: "t", BucketID: "b"})); err != nil {
		t.Errorf("purge without a purger: %v", err)
	}
	if err := (&wakeWorker{deps: e.deps}).Work(t.Context(), job(core.LifecycleWakeJob{Tenant: "t"})); err != nil {
		t.Errorf("wake without a waker: %v", err)
	}
	e.deps.Purger, e.deps.Waker = p, k
	if err := (&purgeWorker{deps: e.deps, logger: discard}).Work(t.Context(), job(core.PurgeCacheJob{Tenant: "t", BucketID: "b", Name: "k"})); err != nil {
		t.Fatal(err)
	}
	if err := (&wakeWorker{deps: e.deps}).Work(t.Context(), job(core.LifecycleWakeJob{Tenant: "t"})); err != nil {
		t.Fatal(err)
	}
	if len(p.got) != 1 || p.got[0] != "t/b/k" || len(k.got) != 1 || k.got[0] != "t" {
		t.Errorf("purged %v, woke %v", p.got, k.got)
	}
}

func TestBackoff(t *testing.T) {
	now := time.Unix(0, 0)
	tests := []struct {
		b       backoff
		attempt int
		want    time.Duration
	}{
		{defaultBackoff, 1, time.Second},
		{defaultBackoff, 4, 8 * time.Second},
		{defaultBackoff, 20, 32768 * time.Second},
		{defaultBackoff, 100, 32768 * time.Second},
		{backoff{base: time.Second, limit: time.Minute}, 0, time.Second},
	}
	for _, tt := range tests {
		if got := tt.b.next(now, tt.attempt).Sub(now); got != tt.want {
			t.Errorf("next(%d) = %v, want = %v", tt.attempt, got, tt.want)
		}
	}
	for attempt := 1; attempt < 30; attempt++ {
		d := cleanupBackoff.next(now, attempt).Sub(now)
		full := min(30*time.Second<<(attempt-1), 6*time.Hour)
		if d < full/2 || d >= full {
			t.Errorf("cleanup next(%d) = %v, want in [%v, %v)", attempt, d, full/2, full)
		}
	}
}

func TestNewArgs(t *testing.T) {
	if _, err := newArgs("nope", []byte(`{}`)); err == nil {
		t.Error("newArgs accepted an unknown kind")
	}
	if _, err := newArgs(core.JobWebhook, []byte(`{`)); err == nil {
		t.Error("newArgs accepted invalid JSON")
	}
	a, err := argsOf(core.PurgeCacheJob{Tenant: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if o := a.InsertOpts(); o.Queue != QueueCDNPurge || o.MaxAttempts != maxAttempts {
		t.Errorf("InsertOpts = %+v", o)
	}
}
