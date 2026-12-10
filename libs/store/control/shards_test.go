package control_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/store/control"
)

func newShards(t *testing.T) *control.Shards {
	t.Helper()
	_, pool := newRegistry(t)
	return control.NewShards(pool)
}

func res(tenant, name string) core.ShardResource {
	return core.ShardResource{Kind: core.ShardVector, Tenant: tenant, Bucket: "b", Name: name}
}

func stats(t *testing.T, s *control.Shards) map[string]control.ShardStats {
	t.Helper()
	st, err := s.Stats(t.Context(), core.ShardVector)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]control.ShardStats{}
	for _, x := range st {
		out[x.Key] = x
	}
	return out
}

// source: src/test/sharding.test.ts:246
func TestShardReservation(t *testing.T) {
	ctx := t.Context()
	s := newShards(t)
	// source: src/test/sharding.test.ts:842
	if _, err := s.Reserve(ctx, res("t1", "a")); !core.HasCode(err, core.CodeNoAvailableShard) {
		t.Fatalf("Reserve without shards error = %v", err)
	}
	if err := s.Seed(ctx, core.ShardVector, []string{"s1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, core.ShardVector, []string{"s1"}); err != nil {
		t.Fatalf("second Seed: %v", err)
	}
	r, err := s.Reserve(ctx, res("t1", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Key != "s1" || r.Slot != 0 || r.ID == "" {
		t.Errorf("Reserve = %+v", r)
	}
	again, err := s.Reserve(ctx, res("t1", "a"))
	if err != nil || again != r {
		t.Errorf("second Reserve = %+v, %v, want = %+v", again, err, r)
	}
	// Pending resources are not found.
	if sh, err := s.Find(ctx, res("t1", "a")); err != nil || sh != nil {
		t.Errorf("Find pending = %v, %v", sh, err)
	}
	if err := s.Confirm(ctx, r.ID, res("t1", "a")); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm(ctx, r.ID, res("t1", "a")); err != nil {
		t.Errorf("second Confirm = %v", err)
	}
	if sh, err := s.Find(ctx, res("t1", "a")); err != nil || sh == nil || sh.Key != "s1" {
		t.Errorf("Find = %v, %v", sh, err)
	}
	// Another tenant's resource of the same name is another resource.
	if sh, err := s.Find(ctx, res("t2", "a")); err != nil || sh != nil {
		t.Errorf("Find of another tenant = %v, %v", sh, err)
	}
	// source: src/test/sharding.test.ts:340
	if err := s.Cancel(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if sh, _ := s.Find(ctx, res("t1", "a")); sh == nil {
		t.Error("Cancel released a confirmed reservation")
	}
	b, err := s.Reserve(ctx, res("t1", "b"))
	if err != nil || b.Slot != 1 {
		t.Fatalf("Reserve b = %+v, %v", b, err)
	}
	if err := s.Cancel(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm(ctx, b.ID, res("t1", "b")); err == nil {
		t.Error("Confirm of a cancelled reservation succeeded")
	}
	// source: src/test/sharding.test.ts:473
	c, err := s.Reserve(ctx, res("t1", "c"))
	if err != nil || c.Slot != 1 {
		t.Errorf("Reserve after cancel = %+v, %v, want slot 1 reused", c, err)
	}
	if err := s.Free(ctx, r.Shard.ID, res("t1", "a")); err != nil {
		t.Fatal(err)
	}
	if sh, _ := s.Find(ctx, res("t1", "a")); sh != nil {
		t.Error("Find after Free found the resource")
	}
	d, err := s.Reserve(ctx, res("t1", "d"))
	if err != nil || d.Slot != 0 {
		t.Errorf("Reserve after Free = %+v, %v, want slot 0 reused", d, err)
	}
	st := stats(t, s)["s1"]
	if st.Used != 0 || st.Free != control.DefaultShardCapacity-2 {
		t.Errorf("stats = %+v", st)
	}
}

// source: src/test/sharding.test.ts:566
func TestShardLeaseExpiry(t *testing.T) {
	ctx := t.Context()
	s := newShards(t).WithLease(time.Millisecond)
	if err := s.Seed(ctx, core.ShardVector, []string{"s1"}); err != nil {
		t.Fatal(err)
	}
	r, err := s.Reserve(ctx, res("t1", "a"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := s.Confirm(ctx, r.ID, res("t1", "a")); err == nil {
		t.Error("Confirm past the lease succeeded")
	}
	// An expired reservation is not returned again: a new one is made.
	again, err := s.Reserve(ctx, res("t1", "a"))
	if err != nil || again.ID == r.ID {
		t.Errorf("Reserve after expiry = %+v, %v", again, err)
	}
}

// source: src/test/sharding.test.ts:646
func TestShardFillFirst(t *testing.T) {
	ctx := t.Context()
	_, pool := newRegistry(t)
	s := control.NewShards(pool)
	if err := s.Seed(ctx, core.ShardVector, []string{"s1", "s2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE control.shards SET capacity = 2`); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, n := range []string{"a", "b", "c", "d"} {
		r, err := s.Reserve(ctx, res("t1", n))
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, r.Key)
	}
	if want := []string{"s1", "s1", "s2", "s2"}; keys[0] != keys[1] || keys[2] != keys[3] || keys[0] == keys[2] {
		t.Errorf("placements = %v, want = %v or the reverse", keys, want)
	}
	if _, err := s.Reserve(ctx, res("t1", "e")); !core.HasCode(err, core.CodeNoAvailableShard) {
		t.Errorf("Reserve past capacity error = %v", err)
	}
	// source: src/test/sharding.test.ts:857
	if err := s.SetStatus(ctx, core.ShardVector, "s2", "disabled"); err != nil {
		t.Fatal(err)
	}
	if err := s.Seed(ctx, core.ShardIcebergTable, []string{"w1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reserve(ctx, res("t1", "f")); !core.HasCode(err, core.CodeNoAvailableShard) {
		t.Errorf("Reserve with another kind's shard error = %v", err)
	}
}

// source: src/test/sharding.test.ts:692
func TestShardConcurrentReserve(t *testing.T) {
	ctx := t.Context()
	s := newShards(t)
	if err := s.Seed(ctx, core.ShardVector, []string{"s1"}); err != nil {
		t.Fatal(err)
	}
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		slots = map[int]string{}
	)
	for i := range 10 {
		wg.Go(func() {
			name := string(rune('a' + i))
			r, err := s.Reserve(ctx, res("t1", name))
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if other, ok := slots[r.Slot]; ok {
				t.Errorf("slot %d given to %s and %s", r.Slot, other, name)
			}
			slots[r.Slot] = name
		})
	}
	wg.Wait()
	if len(slots) != 10 {
		t.Errorf("slots = %v", slots)
	}
}

// source: src/test/sharding.test.ts:900
func TestShardAllocations(t *testing.T) {
	ctx := t.Context()
	s := newShards(t)
	kind := core.ShardIcebergTable
	if err := s.Seed(ctx, kind, []string{"w1"}); err != nil {
		t.Fatal(err)
	}
	ir := func(tenant, name string) core.ShardResource {
		return core.ShardResource{Kind: kind, Tenant: tenant, Bucket: "c", Name: name}
	}
	var ids []string
	for _, r := range []core.ShardResource{ir("t1", "a"), ir("t2", "b")} {
		rv, err := s.Reserve(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Confirm(ctx, rv.ID, r); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rv.ID)
	}
	// Pending reservations are not allocations.
	if _, err := s.Reserve(ctx, ir("t1", "pending")); err != nil {
		t.Fatal(err)
	}
	all, err := s.Allocations(ctx, kind, "", 0, "", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("Allocations = %v, %v", all, err)
	}
	if all[0].Shard.Key != "w1" || all[0].ResourceID == "" || all[0].Tenant == "" {
		t.Errorf("allocation = %+v", all[0])
	}
	t1, _ := s.Allocations(ctx, kind, "t1", 0, "", 10)
	if len(t1) != 1 || t1[0].ResourceID != ir("t1", "a").ID() {
		t.Errorf("Allocations(t1) = %v", t1)
	}
	rest, _ := s.Allocations(ctx, kind, "", 0, all[0].ReservationID, 10)
	if len(rest) != 1 || rest[0].ReservationID != all[1].ReservationID {
		t.Errorf("Allocations(after) = %v", rest)
	}
	if none, _ := s.Allocations(ctx, kind, "", all[0].Shard.ID+1, "", 10); len(none) != 0 {
		t.Errorf("Allocations(other shard) = %v", none)
	}

	// A kept slot stays, a freed one goes, and a gone one is not found.
	keep := func(context.Context, core.ShardAllocation) (bool, error) { return false, nil }
	free := func(context.Context, core.ShardAllocation) (bool, error) { return true, nil }
	if found, err := s.Reclaim(ctx, kind, ids[0], keep); err != nil || !found {
		t.Errorf("Reclaim(keep) = %v, %v", found, err)
	}
	if found, err := s.Reclaim(ctx, kind, ids[0], free); err != nil || !found {
		t.Errorf("Reclaim(free) = %v, %v", found, err)
	}
	if sh, _ := s.Find(ctx, ir("t1", "a")); sh != nil {
		t.Error("reclaimed resource still found")
	}
	if found, err := s.Reclaim(ctx, kind, ids[0], free); err != nil || found {
		t.Errorf("Reclaim(gone) = %v, %v", found, err)
	}
	boom := errors.New("boom")
	if _, err := s.Reclaim(ctx, kind, ids[1], func(context.Context, core.ShardAllocation) (bool, error) { return true, boom }); !errors.Is(err, boom) {
		t.Errorf("Reclaim(error) = %v", err)
	}
	if sh, _ := s.Find(ctx, ir("t2", "b")); sh == nil {
		t.Error("failed check freed the slot")
	}
}

// source: src/test/iceberg-reclaim-shard-slots.test.ts:169, :304, :342
func TestShardReclaim(t *testing.T) {
	ctx := t.Context()
	_, pool := newRegistry(t)
	s := control.NewShards(pool)
	kind := core.ShardIcebergTable
	if err := s.Seed(ctx, kind, []string{"w1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE control.shards SET capacity = 1`); err != nil {
		t.Fatal(err)
	}
	a := core.ShardResource{Kind: kind, Tenant: "t1", Bucket: "c", Name: "a"}
	rv, err := s.Reserve(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Confirm(ctx, rv.ID, a); err != nil {
		t.Fatal(err)
	}
	b := core.ShardResource{Kind: kind, Tenant: "t1", Bucket: "c", Name: "b"}
	if _, err := s.Reserve(ctx, b); !core.HasCode(err, core.CodeNoAvailableShard) {
		t.Fatalf("Reserve of a full shard error = %v", err)
	}
	free := func(context.Context, core.ShardAllocation) (bool, error) { return true, nil }

	// A slot that changed hands since its reservation is not freed.
	for _, column := range []string{"resource_id", "tenant_id"} {
		if _, err := pool.Exec(ctx, `UPDATE control.shard_slots SET `+column+` = `+column+` || '-x' WHERE resource_id = $1 OR resource_id = $1 || '-x'`, a.ID()); err != nil {
			t.Fatal(err)
		}
		if found, err := s.Reclaim(ctx, kind, rv.ID, free); err != nil || found {
			t.Errorf("Reclaim of a slot whose %s changed = %v, %v, want = false", column, found, err)
		}
		if _, err := pool.Exec(ctx, `UPDATE control.shard_slots SET `+column+` = left(`+column+`, -2) WHERE `+column+` LIKE '%-x'`); err != nil {
			t.Fatal(err)
		}
	}

	// A locked allocation is skipped, and reclaimed once the lock goes.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM control.shard_reservations WHERE id = $1 FOR UPDATE`, rv.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Reclaim(ctx, kind, rv.ID, free); !errors.Is(err, core.ErrLockTimeout) {
		t.Errorf("Reclaim of a locked allocation error = %v, want = a lock timeout", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if found, err := s.Reclaim(ctx, kind, rv.ID, free); err != nil || !found {
		t.Fatalf("Reclaim after the lock went = %v, %v", found, err)
	}

	// The freed capacity is reused.
	if sh, _ := s.Find(ctx, a); sh != nil {
		t.Error("reclaimed resource still found")
	}
	if got, err := s.Reserve(ctx, b); err != nil || got.Key != "w1" {
		t.Errorf("Reserve after the reclaim = %+v, %v", got, err)
	}
}
