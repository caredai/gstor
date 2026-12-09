package jobs

import (
	"context"
	"errors"
	"log/slog"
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

// source: src/storage/events/objects/backup-object.test.ts
func TestObjectBackupWorker(t *testing.T) {
	e := newEnv(t)
	w := &objectBackupWorker{deps: e.deps, logger: slog.New(slog.DiscardHandler)}
	kept := e.put(t, "kept")
	if err := w.Work(t.Context(), job(core.ObjectBackupJob{Tenant: "t", BucketID: "b", Name: kept.Name, Version: kept.Version, DeleteOriginal: true})); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.backend.Bytes(loc(kept)); !ok {
		t.Error("bytes of a referenced version were deleted")
	}
	if _, ok := e.backend.Bytes(loc(kept).Backup()); ok {
		t.Error("bytes of a referenced version were backed up")
	}

	orphan := e.put(t, "orphan")
	e.service(t, func(ctx context.Context, tx core.Tx) error {
		_, _, err := tx.DeleteVersions(ctx, "b", []core.ObjectTarget{{Name: orphan.Name, Version: orphan.Version}}, false)
		return err
	})
	want, _ := e.backend.Bytes(loc(orphan))
	for range 2 { // a retry finds the source gone and the backup there
		if err := w.Work(t.Context(), job(core.ObjectBackupJob{Tenant: "t", BucketID: "b", Name: orphan.Name, Version: orphan.Version, DeleteOriginal: true})); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := e.backend.Bytes(loc(orphan)); ok {
		t.Error("bytes of an orphan were kept")
	}
	if got, ok := e.backend.Bytes(loc(orphan).Backup()); !ok || string(got) != string(want) {
		t.Errorf("backup = %q, %v, want = %q", got, ok, want)
	}

	// Neither source nor backup: nothing to do.
	if err := w.Work(t.Context(), job(core.ObjectBackupJob{Tenant: "t", BucketID: "b", Name: "none", Version: "v", DeleteOriginal: true})); err != nil {
		t.Errorf("Work without source and backup error = %v", err)
	}
	if err := w.Work(t.Context(), job(core.ObjectBackupJob{Tenant: "t", BucketID: "b", Name: "none", Version: "v"})); err == nil {
		t.Error("Work without source nor DeleteOriginal succeeded")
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

type lifecycleFake struct {
	due   []string
	next  time.Time
	again bool
	ran   []string
}

func (l *lifecycleFake) Tenants(context.Context) ([]string, error) { return []string{"t", "u"}, nil }

func (l *lifecycleFake) DueBuckets(_ context.Context, _ string, limit int) ([]string, time.Time, error) {
	return l.due[:min(len(l.due), limit)], l.next, nil
}

func (l *lifecycleFake) RunBucket(_ context.Context, tenant, bucket string) (bool, time.Time, error) {
	l.ran = append(l.ran, tenant+"/"+bucket)
	return l.again, l.next, nil
}

// inserted records follow-up inserts as kind(args)@scheduled.
type inserted struct{ got []string }

func (r *inserted) insert(_ context.Context, params []river.InsertManyParams) error {
	for _, p := range params {
		if !p.InsertOpts.UniqueOpts.ByArgs || p.InsertOpts.Queue != QueueLifecycle {
			return errors.New("lifecycle follow-ups must be unique by args on the lifecycle queue")
		}
		s := p.Args.Kind()
		switch a := p.Args.(type) {
		case core.LifecycleWakeJob:
			s += "(" + a.Tenant + ")"
		case core.LifecycleBucketRunJob:
			s += "(" + a.Tenant + "/" + a.BucketID + ")"
		}
		r.got = append(r.got, s+"@"+p.InsertOpts.ScheduledAt.Format(time.TimeOnly))
	}
	return nil
}

func TestPurgeWorker(t *testing.T) {
	e := newEnv(t)
	p := &purger{}
	if err := (&purgeWorker{deps: e.deps, logger: discard}).Work(t.Context(), job(core.PurgeCacheJob{Tenant: "t", BucketID: "b"})); err != nil {
		t.Errorf("purge without a purger: %v", err)
	}
	e.deps.Purger = p
	if err := (&purgeWorker{deps: e.deps, logger: discard}).Work(t.Context(), job(core.PurgeCacheJob{Tenant: "t", BucketID: "b", Name: "k"})); err != nil {
		t.Fatal(err)
	}
	if len(p.got) != 1 || p.got[0] != "t/b/k" {
		t.Errorf("purged %v", p.got)
	}
}

func TestLifecycleWorkers(t *testing.T) {
	e := newEnv(t)
	if err := (&wakeWorker{deps: e.deps}).Work(t.Context(), job(core.LifecycleWakeJob{Tenant: "t"})); err != nil {
		t.Errorf("wake without lifecycle: %v", err)
	}
	next := time.Now().Add(time.Hour).Truncate(time.Second).UTC()
	l := &lifecycleFake{due: []string{"a", "b"}, next: next}
	e.deps.Lifecycle = l
	at := next.Format(time.TimeOnly)

	r := &inserted{}
	if err := (&scanWorker{deps: e.deps, insert: r.insert}).Work(t.Context(), job(lifecycleScan{})); err != nil {
		t.Fatal(err)
	}
	if len(r.got) != 2 || !strings.HasPrefix(r.got[0], "lifecycle_tenant_wake(t)@") || !strings.HasPrefix(r.got[1], "lifecycle_tenant_wake(u)@") {
		t.Errorf("scan inserted %v, want = a wake per tenant", r.got)
	}

	r = &inserted{}
	if err := (&wakeWorker{deps: e.deps, insert: r.insert}).Work(t.Context(), job(core.LifecycleWakeJob{Tenant: "t"})); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.got, " "); !strings.HasPrefix(r.got[0], "lifecycle_bucket_run(t/a)@") ||
		!strings.HasPrefix(r.got[1], "lifecycle_bucket_run(t/b)@") || r.got[2] != "lifecycle_tenant_wake(t)@"+at {
		t.Errorf("wake inserted %s, want = runs of a and b, then a wake at %s", got, at)
	}

	for _, again := range []bool{true, false} {
		r = &inserted{}
		l.again = again
		w := &bucketRunWorker{deps: e.deps, logger: discard, insert: r.insert}
		if err := w.Work(t.Context(), job(core.LifecycleBucketRunJob{Tenant: "t", BucketID: "a"})); err != nil {
			t.Fatal(err)
		}
		want := "lifecycle_tenant_wake(t)@" + at
		if again {
			want = "lifecycle_bucket_run(t/a)@" + at
		}
		if len(r.got) != 1 || r.got[0] != want {
			t.Errorf("run (again = %t) inserted %v, want = [%s]", again, r.got, want)
		}
	}
	if len(l.ran) != 2 {
		t.Errorf("ran %v, want = two runs", l.ran)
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

type icebergFake struct {
	deleted []string
	runs    []core.IcebergReclaimJob
	next    string
}

func (f *icebergFake) DeleteCatalog(_ context.Context, tenant, catalog string) error {
	f.deleted = append(f.deleted, tenant+"/"+catalog)
	return nil
}

func (f *icebergFake) Reclaim(_ context.Context, j core.IcebergReclaimJob) (string, error) {
	f.runs = append(f.runs, j)
	return f.next, nil
}

func TestIcebergWorkers(t *testing.T) {
	e := newEnv(t)
	if err := (&catalogDeleteWorker{deps: e.deps}).Work(t.Context(), job(core.IcebergCatalogDeleteJob{Tenant: "t", CatalogID: "c"})); err != nil {
		t.Errorf("delete without iceberg: %v", err)
	}
	f := &icebergFake{next: "r9"}
	e.deps.Iceberg = f
	if err := (&catalogDeleteWorker{deps: e.deps}).Work(t.Context(), job(core.IcebergCatalogDeleteJob{Tenant: "t", CatalogID: "c"})); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 1 || f.deleted[0] != "t/c" {
		t.Errorf("deleted = %v, want = [t/c]", f.deleted)
	}
	var got []river.InsertManyParams
	w := &reclaimWorker{deps: e.deps, insert: func(_ context.Context, p []river.InsertManyParams) error {
		got = append(got, p...)
		return nil
	}}
	if err := w.Work(t.Context(), job(core.IcebergReclaimJob{RunID: "run", DryRun: true})); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("inserted = %v, want = one continuation", got)
	}
	a := got[0].Args.(rawArgs)
	if a.Kind() != core.JobIcebergReclaim || a.InsertOpts().Queue != QueueIceberg ||
		string(a.payload) != `{"RunID":"run","DryRun":true,"After":"r9"}` {
		t.Errorf("continuation = %s %s", a.Kind(), a.payload)
	}
	f.next, got = "", nil
	if err := w.Work(t.Context(), job(core.IcebergReclaimJob{RunID: "run", After: "r9"})); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("inserted = %v after the last batch", got)
	}
}
