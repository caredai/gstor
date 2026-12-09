package jobs

import (
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/core/coretest"
	"github.com/caredai/gstor/libs/store"
)

func TestStatsAndReplay(t *testing.T) {
	if srv == nil {
		t.Skip("no PostgreSQL server (Docker unavailable or -short)")
	}
	ctx := t.Context()
	pool := srv.Database(t)
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := store.New(pool, "t", store.Config{})
	q, err := New(pool, Deps{Tenants: storeTenants{db}, Backend: coretest.NewBackend()}, Config{Insert: true})
	if err != nil {
		t.Fatal(err)
	}
	discardAll := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE river_job SET state = 'discarded', finalized_at = now(), attempt = max_attempts WHERE state <> 'discarded'`); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := q.Insert(ctx, core.WebhookJob{Tenant: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	wake := planned(core.LifecycleWakeJob{Tenant: "t", At: time.Unix(0, 0).UTC()}, time.Now())
	if _, err := q.Client().InsertMany(ctx, []river.InsertManyParams{wake}); err != nil {
		t.Fatal(err)
	}
	discardAll()
	// The same unique wake queued again holds the key of its dead letter.
	if _, err := q.Client().InsertMany(ctx, []river.InsertManyParams{wake}); err != nil {
		t.Fatal(err)
	}

	stats, err := q.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != len(Queues) {
		t.Fatalf("stats = %+v, want = one per queue", stats)
	}
	for _, s := range stats {
		want := QueueStats{Queue: s.Queue}
		switch s.Queue {
		case QueueWebhooks:
			want.Discarded = 3
		case QueueLifecycle:
			want.Discarded, want.Scheduled = 1, 1
		}
		if s != want {
			t.Errorf("stats = %+v, want = %+v", s, want)
		}
	}

	replayed, conflicts, err := q.Replay(ctx, QueueWebhooks, 2)
	if err != nil || replayed != 2 || conflicts != 0 {
		t.Errorf("Replay(webhooks, 2) = %d, %d, %v, want = 2, 0", replayed, conflicts, err)
	}
	var attempt int
	if err := pool.QueryRow(ctx, `SELECT max(attempt) FROM river_job WHERE state = 'available' AND queue = $1`, QueueWebhooks).Scan(&attempt); err != nil || attempt != 0 {
		t.Errorf("replayed attempt = %d, %v, want = 0", attempt, err)
	}
	replayed, conflicts, err = q.Replay(ctx, QueueLifecycle, 10)
	if err != nil || replayed != 0 || conflicts != 1 {
		t.Errorf("Replay(lifecycle) = %d, %d, %v, want = 0, 1", replayed, conflicts, err)
	}
}
