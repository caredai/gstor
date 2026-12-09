package storage_test

import (
	"context"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/storage"
)

func keepOneNewer(days int64) lifecycle.Configuration {
	return lifecycle.Configuration{Rules: []lifecycle.Rule{{
		ID: "r", Status: lifecycle.StatusEnabled, NoncurrentDays: days, NewerNoncurrentVersions: 1,
	}}}
}

func TestRunLifecycle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	for _, body := range []string{"1", "22", "333", "4444"} {
		e.upload(t, "b", "k", body, true)
	}
	e.upload(t, "b", "j", "a", true)
	e.upload(t, "b", "j", "b", true)
	if err := e.svc.PutLifecycle(ctx, "b", keepOneNewer(1)); err != nil {
		t.Fatalf("PutLifecycle() error = %v", err)
	}
	e.store.Jobs()

	now := time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC)
	svc := e.service(core.Scope{Principal: core.Principal{Role: core.RoleService}}, storage.WithClock(func() time.Time { return now }))
	due, _, err := svc.DueLifecycleBuckets(ctx, 10)
	if err != nil || len(due) != 1 || due[0] != "b" {
		t.Fatalf("DueLifecycleBuckets() = %v, %v, want = [b]", due, err)
	}

	run, err := svc.RunLifecycle(ctx, "b", storage.LifecycleConfig{PageSize: 2, BatchSize: 1})
	if err != nil {
		t.Fatalf("RunLifecycle() error = %v", err)
	}
	if !run.Claimed || run.Again || run.Outcome != storage.LifecycleCompleted {
		t.Errorf("RunLifecycle() = %+v, want claimed and finished", run)
	}
	if got, want := e.rows("b"), "j@v005 j@v006* k@v003 k@v004*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
	if got, want := e.jobs(), "rm(k@v001) rm(k@v002)"; got != want {
		t.Errorf("jobs = %q, want = %q", got, want)
	}
	c := run.Counters
	if c.VersionsExamined != 4 || c.VersionsEligible != 2 || c.ObjectVersionsDeleted != 2 || c.BytesDeleted != 3 || c.BatchesCompleted != 2 {
		t.Errorf("counters = %+v, want = 4 examined, 2 eligible, 2 deleted, 3 bytes, 2 batches", c)
	}
	if lo, hi := now.Add(24*time.Hour), now.Add(24*time.Hour+24*time.Hour/10); run.NextRunAt.Before(lo) || !run.NextRunAt.Before(hi) {
		t.Errorf("NextRunAt = %v, want = in [%v, %v)", run.NextRunAt, lo, hi)
	}
	st, _ := e.store.Lifecycle("b")
	if st.Continuation != nil || st.ClaimUntil != nil || st.LastCompletedAt == nil || string(st.LastResult) == "" {
		t.Errorf("state = %+v, want = completed and released", st)
	}

	// Not due again until the next run.
	run, err = svc.RunLifecycle(ctx, "b", storage.LifecycleConfig{})
	if err != nil || run.Claimed || run.Outcome != storage.LifecycleNotDue {
		t.Errorf("RunLifecycle(again) = %+v, %v, want = not claimed", run, err)
	}
	due, next, err := svc.DueLifecycleBuckets(ctx, 10)
	if err != nil || len(due) != 0 || !next.Equal(st.NextRunAt.UTC()) {
		t.Errorf("DueLifecycleBuckets() = %v, %v, %v, want = [], %v", due, next, err, st.NextRunAt)
	}
}

func TestRunLifecycleYieldsAndResumes(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	for _, name := range []string{"a", "b", "c"} {
		e.upload(t, "b", name, "x", true)
		e.upload(t, "b", name, "y", true)
	}
	if err := e.svc.PutLifecycle(ctx, "b", lifecycle.Configuration{Rules: []lifecycle.Rule{{ID: "r", Status: lifecycle.StatusEnabled, NoncurrentDays: 1}}}); err != nil {
		t.Fatalf("PutLifecycle() error = %v", err)
	}
	e.store.Jobs()

	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { now = now.Add(time.Minute); return now }
	svc := e.service(core.Scope{Principal: core.Principal{Role: core.RoleService}}, storage.WithClock(clock))
	cfg := storage.LifecycleConfig{PageSize: 1, Budget: time.Minute}

	var runs int
	for {
		run, err := svc.RunLifecycle(ctx, "b", cfg)
		if err != nil {
			t.Fatalf("RunLifecycle() error = %v", err)
		}
		if !run.Claimed {
			t.Fatalf("RunLifecycle() run %d not claimed", runs)
		}
		runs++
		if !run.Again {
			if got := run.Counters.ObjectVersionsDeleted; got != 3 {
				t.Errorf("ObjectVersionsDeleted = %d, want = 3", got)
			}
			break
		}
		if runs > 10 {
			t.Fatal("RunLifecycle() never finished")
		}
	}
	if runs < 3 {
		t.Errorf("runs = %d, want >= 3", runs)
	}
	if got, want := e.rows("b"), "a@v002* b@v004* c@v006*"; got != want {
		t.Errorf("rows = %q, want = %q", got, want)
	}
}

func TestRunLifecycleIdle(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, nil)
	e.bucket(t, "b", core.VersioningEnabled)
	if err := e.svc.PutLifecycle(ctx, "b", keepOneNewer(1)); err != nil {
		t.Fatalf("PutLifecycle() error = %v", err)
	}
	if err := e.svc.DeleteLifecycle(ctx, "b"); err != nil {
		t.Fatalf("DeleteLifecycle() error = %v", err)
	}
	svc := e.service(core.Scope{Principal: core.Principal{Role: core.RoleService}})
	run, err := svc.RunLifecycle(ctx, "b", storage.LifecycleConfig{})
	if err != nil || run.Outcome != storage.LifecycleIdle || !run.NextRunAt.IsZero() {
		t.Errorf("RunLifecycle() = %+v, %v, want = claimed, unscheduled", run, err)
	}
	if st, ok := e.store.Lifecycle("b"); !ok || st.NextRunAt != nil || st.ClaimUntil != nil {
		t.Errorf("state = %+v, want = unscheduled and released", st)
	}
}
