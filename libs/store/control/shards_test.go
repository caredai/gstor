package control_test

import (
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
