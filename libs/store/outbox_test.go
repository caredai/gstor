package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
)

func TestDrainOutbox(t *testing.T) {
	e := newEnv(t)
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		return tx.Enqueue(ctx, core.PurgeCacheJob{Tenant: "t", BucketID: "a"},
			core.PurgeCacheJob{Tenant: "t", BucketID: "b"}, core.LifecycleWakeJob{Tenant: "t"})
	})

	// A failing consumer keeps the entries.
	boom := errors.New("boom")
	_, err := e.db.DrainOutbox(t.Context(), 10, func(context.Context, []core.OutboxEntry) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("DrainOutbox error = %v, want = boom", err)
	}

	var got []core.OutboxEntry
	for {
		n, err := e.db.DrainOutbox(t.Context(), 2, func(_ context.Context, es []core.OutboxEntry) error {
			got = append(got, es...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if len(got) != 3 || got[0].Kind != core.JobPurgeCache || got[2].Kind != core.JobLifecycleTenantWake {
		t.Fatalf("drained = %+v", got)
	}
	if string(got[1].Payload) != `{"Name": "", "Tenant": "t", "BucketID": "b"}` {
		t.Errorf("payload = %s", got[1].Payload)
	}
}

func TestDeleteObjectsBefore(t *testing.T) {
	e := newEnv(t)
	e.bucket(t, "b", core.VersioningEnabled)
	var cut time.Time
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		for _, n := range []string{"a", "b", "c"} {
			if _, err := tx.WriteObject(ctx, write("b", n, ""), core.VersioningEnabled); err != nil {
				return err
			}
		}
		return nil
	})
	// The database's clock, not the host's: the two may differ.
	if err := e.pool.QueryRow(t.Context(), `SELECT clock_timestamp()`).Scan(&cut); err != nil {
		t.Fatal(err)
	}
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.WriteObject(ctx, write("b", "d", ""), core.VersioningEnabled)
		return err
	})
	e.must(t, func(ctx context.Context, tx core.Tx) error {
		first, err := tx.DeleteObjectsBefore(ctx, "b", cut, 2)
		if err != nil {
			return err
		}
		rest, err := tx.DeleteObjectsBefore(ctx, "b", cut, 2)
		if err != nil {
			return err
		}
		if len(first) != 2 || len(rest) != 1 {
			t.Errorf("deleted %d, then %d rows, want = 2, then 1", len(first), len(rest))
		}
		left, err := tx.CountObjects(ctx, "b", 10)
		if left != 1 {
			t.Errorf("rows left = %d, want = 1", left)
		}
		return err
	})
}
