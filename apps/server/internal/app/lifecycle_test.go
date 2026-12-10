package app_test

// Ports of src/test/noncurrent-lifecycle-executor.test.ts: noncurrent
// version expiration runs against real version-aware writes.

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/storage"
)

// lifecycleService returns a service-role storage service whose clock is
// clock.
func (f *s3fix) lifecycleService(t *testing.T, clock func() time.Time) *storage.Service {
	t.Helper()
	env := f.app.Env()
	tn, err := env.Tenants.Tenant(t.Context(), f.tenant)
	if err != nil {
		t.Fatal(err)
	}
	return storage.New(tn.Service(), env.Backend, tn.Tenant, env.Storage, storage.WithClock(clock))
}

// lifecycleBucket creates an enabled bucket expiring history after a day.
func (f *s3fix) lifecycleBucket(t *testing.T, rule lifecycle.Rule) string {
	t.Helper()
	b := f.versionedBucket(t, "lc")
	rule.ID, rule.Status = "expire-history", lifecycle.StatusEnabled
	if err := f.storage(t).PutLifecycle(t.Context(), b, lifecycle.Configuration{Rules: []lifecycle.Rule{rule}}); err != nil {
		t.Fatal(err)
	}
	return b
}

// deleteJobs returns the queued object_delete jobs of bucket as
// name@version.
func (f *s3fix) deleteJobs(t *testing.T, bucket string) []string {
	t.Helper()
	rows, err := f.db.Query(t.Context(), `SELECT payload FROM storage.job_outbox WHERE kind = $1 AND payload->>'BucketID' = $2 ORDER BY id`,
		string(core.JobObjectDelete), bucket)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var j core.ObjectDeleteJob
		if err := rows.Scan(&j); err != nil {
			t.Fatal(err)
		}
		out = append(out, j.Name+"@"+j.Version)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *s3fix) lifecycleState(t *testing.T, bucket string) (cont, result map[string]any) {
	t.Helper()
	var c, r []byte
	if err := f.db.QueryRow(t.Context(), `SELECT continuation, last_result FROM storage.bucket_lifecycle_states WHERE bucket_id = $1`,
		bucket).Scan(&c, &r); err != nil {
		t.Fatal(err)
	}
	if c != nil {
		_ = json.Unmarshal(c, &cont)
	}
	if r != nil {
		_ = json.Unmarshal(r, &result)
	}
	return cont, result
}

func later() func() time.Time {
	at := time.Now().UTC().Add(72 * time.Hour)
	return func() time.Time { return at }
}

func TestLifecycleExecution(t *testing.T) {
	f := newS3Fix(t)
	ctx := context.Background()

	// source: src/test/noncurrent-lifecycle-executor.test.ts:653
	// source: src/test/noncurrent-lifecycle-executor.test.ts:791
	t.Run("expires history of uploads and keeps the replacement", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		const name = "history/writer.txt"
		f.put(t, b, name, "previous")
		f.put(t, b, name, "replacement")
		rows := f.vrows(t, b, name)
		if len(rows) != 2 {
			t.Fatalf("rows = %+v, want two", rows)
		}
		archived := rows[0].Version
		if rows[0].Current {
			archived = rows[1].Version
		}
		f.deleteJobs(t, b) // none yet
		run, err := f.lifecycleService(t, later()).RunLifecycle(ctx, b, storage.LifecycleConfig{})
		if err != nil || run.Outcome != storage.LifecycleCompleted {
			t.Fatalf("RunLifecycle() = %+v, %v, want = completed", run, err)
		}
		if rows := f.vrows(t, b, name); len(rows) != 1 || !rows[0].Current || rows[0].Version == archived {
			t.Errorf("rows = %+v, want only the current version", rows)
		}
		if got, want := strings.Join(f.deleteJobs(t, b), " "), name+"@"+archived; got != want {
			t.Errorf("delete jobs = %q, want = %q", got, want)
		}
		if got := f.read(t, b, name); got != "replacement" {
			t.Errorf("body = %q, want = replacement", got)
		}
	})

	// source: src/test/noncurrent-lifecycle-executor.test.ts:148
	t.Run("keeps the newest noncurrent version, one delete per batch", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1, NewerNoncurrentVersions: 1})
		if _, err := f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, archived_at, is_versioned, is_delete_marker)
			SELECT $1, 'evaluated/' || lpad(n::text, 3, '0'), gen_random_uuid()::text, at, true, true
			FROM generate_series(1, 101) AS n, unnest(ARRAY['2000-01-01'::timestamptz, '2000-01-02'::timestamptz]) AS at`, b); err != nil {
			t.Fatal(err)
		}
		run, err := f.lifecycleService(t, later()).RunLifecycle(ctx, b, storage.LifecycleConfig{PageSize: 480, BatchSize: 1})
		if err != nil || run.Outcome != storage.LifecycleCompleted {
			t.Fatalf("RunLifecycle() = %+v, %v, want = completed", run, err)
		}
		want := lifecycle.Counters{VersionsExamined: 202, VersionsEligible: 101, DeleteMarkersDeleted: 101, BatchesCompleted: 101}
		if run.Counters != want {
			t.Errorf("counters = %+v, want = %+v", run.Counters, want)
		}
		var kept int
		if err := f.db.QueryRow(t.Context(), `SELECT count(*) FROM storage.objects WHERE bucket_id = $1 AND archived_at = '2000-01-02'`, b).Scan(&kept); err != nil || kept != 101 {
			t.Errorf("kept = %d, %v, want = 101", kept, err)
		}
		if jobs := f.deleteJobs(t, b); len(jobs) != 0 {
			t.Errorf("delete jobs = %v, want none for markers", jobs)
		}
	})

	// source: src/test/noncurrent-lifecycle-executor.test.ts:980
	t.Run("expires an archived delete marker without a backend deletion", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		if _, err := f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, is_versioned, is_delete_marker, archived_at)
			VALUES ($1, 'history/marker.txt', gen_random_uuid()::text, true, true, now())`, b); err != nil {
			t.Fatal(err)
		}
		run, err := f.lifecycleService(t, later()).RunLifecycle(ctx, b, storage.LifecycleConfig{})
		if err != nil || run.Outcome != storage.LifecycleCompleted {
			t.Fatalf("RunLifecycle() = %+v, %v, want = completed", run, err)
		}
		if c := run.Counters; c.DeleteMarkersDeleted != 1 || c.ObjectVersionsDeleted != 0 {
			t.Errorf("counters = %+v, want one marker", c)
		}
		if cont, result := f.lifecycleState(t, b); cont != nil || result == nil {
			t.Errorf("state = %v, %v, want no continuation and a result", cont, result)
		}
		if rows := f.vrows(t, b, "history/marker.txt"); len(rows) != 0 || len(f.deleteJobs(t, b)) != 0 {
			t.Errorf("rows = %+v, want none and no delete jobs", rows)
		}
	})

	// source: src/test/noncurrent-lifecycle-executor.test.ts:186
	t.Run("resumes within one key without rounding the cursor", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		const name = "buffer/microseconds"
		for i := 1; i <= 3; i++ {
			if _, err := f.db.Exec(t.Context(), `INSERT INTO storage.objects (bucket_id, name, version, archived_at, is_versioned)
				VALUES ($1, $2, gen_random_uuid()::text, $3, true)`, b, name, "2000-01-01T00:00:00.00000"+string(rune('0'+i))+"Z"); err != nil {
				t.Fatal(err)
			}
		}
		at := time.Now().UTC().Add(72 * time.Hour)
		svc := f.lifecycleService(t, func() time.Time { at = at.Add(time.Minute); return at })
		cfg := storage.LifecycleConfig{PageSize: 1, BatchSize: 1, Budget: time.Minute}
		run, err := svc.RunLifecycle(ctx, b, cfg)
		if err != nil || run.Outcome != storage.LifecycleYielded {
			t.Fatalf("RunLifecycle() = %+v, %v, want = yielded", run, err)
		}
		cont, _ := f.lifecycleState(t, b)
		cursor, _ := cont["cursor"].(map[string]any)
		if cursor["name"] != name || cursor["archived_at"] != "2000-01-01T00:00:00.000001Z" {
			t.Errorf("cursor = %v, want = %s at 00:00:00.000001", cursor, name)
		}
		var counters lifecycle.Counters
		for range 5 {
			if run, err = svc.RunLifecycle(ctx, b, cfg); err != nil {
				t.Fatal(err)
			}
			if run.Outcome == storage.LifecycleCompleted {
				counters = run.Counters
				break
			}
		}
		if counters.VersionsExamined != 3 || counters.ObjectVersionsDeleted != 3 {
			t.Errorf("counters = %+v, want 3 examined and deleted", counters)
		}
		if rows := f.vrows(t, b, name); len(rows) != 0 {
			t.Errorf("rows = %+v, want none", rows)
		}
	})

	// The upstream executor fails a run whose continuation does not decode
	// (executor:693); gstor discards it and starts the run over, which is
	// safe because evaluation is idempotent.
	t.Run("starts over from a continuation that does not decode", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		f.put(t, b, "k", "a")
		f.put(t, b, "k", "b")
		if _, err := f.db.Exec(t.Context(), `UPDATE storage.bucket_lifecycle_states SET continuation = '{"continuation_version": 999}' WHERE bucket_id = $1`, b); err != nil {
			t.Fatal(err)
		}
		run, err := f.lifecycleService(t, later()).RunLifecycle(ctx, b, storage.LifecycleConfig{})
		if err != nil || run.Outcome != storage.LifecycleCompleted || run.Counters.ObjectVersionsDeleted != 1 {
			t.Errorf("RunLifecycle() = %+v, %v, want = completed with one deletion", run, err)
		}
	})

	// source: src/test/noncurrent-lifecycle-executor.test.ts:1633
	t.Run("a policy write during a batch fences the run", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		for _, k := range []string{"a", "b"} {
			f.put(t, b, k, "1")
			f.put(t, b, k, "2")
		}
		admin := f.storage(t)
		at := time.Now().UTC().Add(72 * time.Hour)
		var calls atomic.Int32
		svc := f.lifecycleService(t, func() time.Time {
			// The second reading is the first batch's progress write.
			if calls.Add(1) == 2 {
				cfg := lifecycle.Configuration{Rules: []lifecycle.Rule{{ID: "keep", Status: lifecycle.StatusEnabled, NoncurrentDays: 30}}}
				if err := admin.PutLifecycle(context.Background(), b, cfg); err != nil {
					t.Error(err)
				}
			}
			return at
		})
		run, err := svc.RunLifecycle(ctx, b, storage.LifecycleConfig{BatchSize: 1})
		if err != nil || run.Outcome != storage.LifecycleLost {
			t.Fatalf("RunLifecycle() = %+v, %v, want = lost", run, err)
		}
		for _, k := range []string{"a", "b"} {
			if rows := f.vrows(t, b, k); len(rows) != 2 {
				t.Errorf("%s rows = %+v, want both versions kept", k, rows)
			}
		}
		run, err = svc.RunLifecycle(ctx, b, storage.LifecycleConfig{BatchSize: 1})
		if err != nil || run.Outcome != storage.LifecycleCompleted || run.Counters.VersionsEligible != 0 {
			t.Errorf("RunLifecycle(new generation) = %+v, %v, want = completed, nothing eligible", run, err)
		}
		if jobs := f.deleteJobs(t, b); len(jobs) != 0 {
			t.Errorf("delete jobs = %v, want none", jobs)
		}
	})

	t.Run("a removed policy unschedules the bucket", func(t *testing.T) {
		b := f.lifecycleBucket(t, lifecycle.Rule{NoncurrentDays: 1})
		if err := f.storage(t).DeleteLifecycle(t.Context(), b); err != nil {
			t.Fatal(err)
		}
		var next *time.Time
		if err := f.db.QueryRow(t.Context(), `SELECT next_run_at FROM storage.bucket_lifecycle_states WHERE bucket_id = $1`, b).Scan(&next); err != nil || next != nil {
			t.Errorf("next_run_at = %v, %v, want = none", next, err)
		}
	})
}
