package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
)

func TestLifecycleExecution(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	versions := map[string][]string{}
	for _, name := range []string{"k", "k", "k", "k", "j", "j"} {
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			w := write("b", name, "")
			versions[name] = append(versions[name], w.Version)
			_, err := tx.WriteObject(ctx, w, core.VersioningEnabled)
			return err
		})
	}
	day := func(d int) time.Time { return time.Date(2026, 1, d, 12, 0, 0, 0, time.UTC) }
	for v, at := range map[string]time.Time{
		versions["k"][0]: day(1), versions["k"][1]: day(2), versions["k"][2]: day(3), versions["j"][0]: day(1),
	} {
		if _, err := e.pool.Exec(t.Context(), `UPDATE storage.objects SET archived_at = $2 WHERE version = $1`, v, at); err != nil {
			t.Fatalf("set archived_at: %v", err)
		}
	}

	now := time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)
	svc := e.db.Scoped(service)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		due, _, err := tx.DueLifecycle(ctx, now, 10)
		if err != nil || len(due) != 0 {
			t.Errorf("DueLifecycle() before rules = %v, %v, want = none", due, err)
		}
		_, err = tx.PutLifecycle(ctx, "b", lifecycle.Configuration{Rules: []lifecycle.Rule{{
			ID: "r", Status: lifecycle.StatusEnabled, NoncurrentDays: 1, NewerNoncurrentVersions: 1,
		}}})
		return err
	})

	claim := core.NewUUID()
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		due, _, err := tx.DueLifecycle(ctx, now, 10)
		if err != nil || len(due) != 1 || due[0] != "b" {
			t.Errorf("DueLifecycle() = %v, %v, want = [b]", due, err)
		}
		st, err := tx.ClaimLifecycle(ctx, "b", claim, now, now.Add(time.Minute))
		if err != nil || st == nil || st.Continuation != nil {
			t.Fatalf("ClaimLifecycle() = %+v, %v, want = a fresh state", st, err)
		}
		st, err = tx.ClaimLifecycle(ctx, "b", core.NewUUID(), now, now.Add(time.Minute))
		if err != nil || st != nil {
			t.Errorf("ClaimLifecycle(claimed) = %+v, %v, want = nil", st, err)
		}
		return nil
	})

	rules, err := lifecycle.Compile(lifecycle.Configuration{Rules: []lifecycle.Rule{{
		Status: lifecycle.StatusEnabled, NoncurrentDays: 1, NewerNoncurrentVersions: 1,
	}}}, now)
	if err != nil {
		t.Fatal(err)
	}
	var eligible []string
	var cursor *lifecycle.Cursor
	var pages []int
	for range 5 {
		var p lifecycle.Page
		e.must(t, func(ctx context.Context, tx core.Tx) error {
			var err error
			p, err = tx.EvaluateLifecycle(ctx, "b", core.LifecycleQuery{SnapshotAt: now, After: cursor, Rules: rules, PageSize: 2})
			return err
		})
		pages = append(pages, p.RawRowsExamined)
		for _, c := range p.Candidates {
			eligible = append(eligible, c.ID)
			if c.Name != "k" {
				t.Errorf("candidate %s@%s, want only k", c.Name, c.Version)
			}
		}
		if p.Exhausted {
			break
		}
		cursor = p.PageEnd
	}
	if len(pages) != 3 || pages[0] != 2 || pages[1] != 2 || pages[2] != 0 || len(eligible) != 2 {
		t.Fatalf("pages = %v, eligible = %v, want = [2 2 0] and two eligible", pages, eligible)
	}

	e.must(t, func(ctx context.Context, tx core.Tx) error {
		deleted, err := tx.DeleteNoncurrent(ctx, "b", eligible)
		if err != nil || len(deleted) != 2 || deleted[0].Name != "k" {
			t.Errorf("DeleteNoncurrent() = %v, %v, want = two k versions", deleted, err)
		}
		next := now.Add(24 * time.Hour)
		ok, err := tx.UpdateLifecycle(ctx, "b", core.NewUUID(), core.LifecycleUpdate{NextRunAt: &next})
		if err != nil || ok {
			t.Errorf("UpdateLifecycle(other claim) = %t, %v, want = false", ok, err)
		}
		ok, err = tx.UpdateLifecycle(ctx, "b", claim, core.LifecycleUpdate{NextRunAt: &next, CompletedAt: &now, Result: []byte(`{"n":2}`)})
		if err != nil || !ok {
			t.Errorf("UpdateLifecycle() = %t, %v, want = true", ok, err)
		}
		due, at, err := tx.DueLifecycle(ctx, now, 10)
		if err != nil || len(due) != 0 || !at.Equal(next) {
			t.Errorf("DueLifecycle() = %v, %v, %v, want = none, next at %v", due, at, err, next)
		}
		return nil
	})
	if err := svc.Service(t.Context(), func(ctx context.Context, tx core.Tx) error {
		o, err := tx.FindObject(ctx, "b", "k", core.FindObjectOptions{Version: versions["k"][2]})
		if err == nil && o == nil {
			t.Error("kept version not found")
		}
		return err
	}); err != nil {
		t.Errorf("kept version: %v", err)
	}

	var n int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM storage.bucket_lifecycle_states`).Scan(&n); err != nil || n != 1 {
		t.Errorf("states = %d, %v, want = 1", n, err)
	}
}
