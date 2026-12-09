package storage

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

// memVectors is an in-memory VectorDB. A transaction works on a copy that
// replaces the state on success.
type memVectors struct {
	mu      sync.Mutex
	buckets map[string]time.Time
	indexes map[string]core.VectorIndex // bucket/name
	locks   []string
	nextID  int
	pg      *fakeEngine
}

func newMemVectors() *memVectors {
	return &memVectors{buckets: map[string]time.Time{}, indexes: map[string]core.VectorIndex{}, pg: newFakeEngine()}
}

type memTx struct {
	m       *memVectors
	buckets map[string]time.Time
	indexes map[string]core.VectorIndex
}

func (m *memVectors) Vectors(ctx context.Context, fn func(context.Context, core.VectorTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tx := &memTx{m: m, buckets: clone(m.buckets), indexes: clone(m.indexes)}
	pg := m.pg.snapshot()
	if err := fn(ctx, tx); err != nil {
		m.pg.restore(pg)
		return err
	}
	m.buckets, m.indexes = tx.buckets, tx.indexes
	return nil
}

func clone[K comparable, V any](m map[K]V) map[K]V {
	c := make(map[K]V, len(m))
	for k, v := range m {
		c[k] = v
	}
	return c
}

func (t *memTx) Lock(_ context.Context, key string) error {
	t.m.locks = append(t.m.locks, key)
	return nil
}

func (t *memTx) CountVectorBuckets(context.Context) (int, error) { return len(t.buckets), nil }

func (t *memTx) CreateVectorBucket(_ context.Context, name string) error {
	if _, ok := t.buckets[name]; ok {
		return core.Conflict("vector bucket", name)
	}
	t.buckets[name] = time.Unix(1700000000, 0)
	return nil
}

func (t *memTx) FindVectorBucket(_ context.Context, name string) (*core.VectorBucket, error) {
	at, ok := t.buckets[name]
	if !ok {
		return nil, nil
	}
	return &core.VectorBucket{Name: name, CreatedAt: at}, nil
}

func (t *memTx) ListVectorBuckets(_ context.Context, opts core.VectorListOptions) ([]core.VectorBucket, error) {
	var out []core.VectorBucket
	for _, n := range slices.Sorted(func(yield func(string) bool) {
		for k := range t.buckets {
			if !yield(k) {
				return
			}
		}
	}) {
		if strings.HasPrefix(n, opts.Prefix) && n > opts.After && len(out) <= opts.Limit {
			out = append(out, core.VectorBucket{Name: n, CreatedAt: t.buckets[n]})
		}
	}
	return out, nil
}

func (t *memTx) DeleteVectorBucket(_ context.Context, name string) error {
	delete(t.buckets, name)
	return nil
}

func (t *memTx) CountVectorIndexes(_ context.Context, bucket string) (int, error) {
	n := 0
	for _, idx := range t.indexes {
		if idx.Bucket == bucket {
			n++
		}
	}
	return n, nil
}

func (t *memTx) CreateVectorIndex(_ context.Context, idx core.VectorIndex) (core.VectorIndex, error) {
	k := idx.Bucket + "/" + idx.Name
	if _, ok := t.indexes[k]; ok {
		return core.VectorIndex{}, core.Conflict("vector index", idx.Name)
	}
	t.m.nextID++
	idx.ID = string(rune('0' + t.m.nextID))
	t.indexes[k] = idx
	return idx, nil
}

func (t *memTx) FindVectorIndex(_ context.Context, bucket, name string) (*core.VectorIndex, error) {
	idx, ok := t.indexes[bucket+"/"+name]
	if !ok {
		return nil, nil
	}
	return &idx, nil
}

func (t *memTx) ListVectorIndexes(_ context.Context, bucket string, opts core.VectorListOptions) ([]core.VectorIndex, error) {
	var out []core.VectorIndex
	for _, idx := range t.indexes {
		if idx.Bucket == bucket && strings.HasPrefix(idx.Name, opts.Prefix) && idx.Name > opts.After {
			out = append(out, idx)
		}
	}
	slices.SortFunc(out, func(a, b core.VectorIndex) int { return strings.Compare(a.Name, b.Name) })
	return out[:min(len(out), opts.Limit+1)], nil
}

func (t *memTx) DeleteVectorIndex(_ context.Context, bucket, name string) error {
	delete(t.indexes, bucket+"/"+name)
	return nil
}

func (t *memTx) PGVector() core.VectorEngine { return t.m.pg }

// fakeEngine records engine calls and keeps a set of indexes.
type fakeEngine struct {
	indexes   map[core.PhysicalIndex]bool
	calls     []string
	createErr error
	deleteErr error
	query     core.VectorQuery
}

func newFakeEngine() *fakeEngine { return &fakeEngine{indexes: map[core.PhysicalIndex]bool{}} }

func (e *fakeEngine) snapshot() map[core.PhysicalIndex]bool { return clone(e.indexes) }
func (e *fakeEngine) restore(s map[core.PhysicalIndex]bool) { e.indexes = s }
func (e *fakeEngine) MaxDimension() int                     { return vector.MaxDimension }
func (e *fakeEngine) MaxTopK() int                          { return vector.MaxQueryTopK }
func (e *fakeEngine) record(op string, at core.PhysicalIndex) {
	e.calls = append(e.calls, op+" "+at.Bucket+"/"+at.Index)
}

func (e *fakeEngine) exists(at core.PhysicalIndex, kind string) error {
	if !e.indexes[at] {
		return core.NotFound(kind, at.Index)
	}
	return nil
}

func (e *fakeEngine) CreateIndex(_ context.Context, at core.PhysicalIndex, _ vector.IndexConfig) error {
	e.record("create", at)
	if e.createErr != nil {
		return e.createErr
	}
	if e.indexes[at] {
		return core.Conflict("vector-index", at.Index)
	}
	e.indexes[at] = true
	return nil
}

func (e *fakeEngine) DeleteIndex(_ context.Context, at core.PhysicalIndex) error {
	e.record("delete", at)
	if e.deleteErr != nil {
		return e.deleteErr
	}
	if err := e.exists(at, "vector-index"); err != nil {
		return err
	}
	delete(e.indexes, at)
	return nil
}

func (e *fakeEngine) PutVectors(_ context.Context, at core.PhysicalIndex, _ []vector.Vector) error {
	e.record("put", at)
	return e.exists(at, "vector")
}

func (e *fakeEngine) GetVectors(_ context.Context, at core.PhysicalIndex, _ []string, _, _ bool) ([]vector.Vector, error) {
	e.record("get", at)
	return nil, e.exists(at, "vector")
}

func (e *fakeEngine) ListVectors(_ context.Context, at core.PhysicalIndex, _ core.VectorListQuery) (core.VectorPage, error) {
	e.record("list", at)
	return core.VectorPage{}, e.exists(at, "vector")
}

func (e *fakeEngine) QueryVectors(_ context.Context, at core.PhysicalIndex, q core.VectorQuery) (core.VectorQueryResult, error) {
	e.record("query", at)
	e.query = q
	return core.VectorQueryResult{DistanceMetric: q.Metric}, e.exists(at, "vector-index")
}

func (e *fakeEngine) DeleteVectors(_ context.Context, at core.PhysicalIndex, _ []string) error {
	e.record("deleteVectors", at)
	return e.exists(at, "vector")
}

// recordingShard is a FixedShard that records its calls and can fail
// Confirm.
type recordingShard struct {
	FixedShard
	calls      []string
	confirmErr error
	missing    bool
}

func (r *recordingShard) Reserve(ctx context.Context, res core.ShardResource) (core.Reservation, error) {
	r.calls = append(r.calls, "reserve "+res.ID())
	out, err := r.FixedShard.Reserve(ctx, res)
	out.ID = "r1"
	return out, err
}

func (r *recordingShard) Confirm(_ context.Context, id string, res core.ShardResource) error {
	r.calls = append(r.calls, "confirm "+id)
	return r.confirmErr
}

func (r *recordingShard) Cancel(_ context.Context, id string) error {
	r.calls = append(r.calls, "cancel "+id)
	return nil
}

func (r *recordingShard) Free(_ context.Context, _ int64, res core.ShardResource) error {
	r.calls = append(r.calls, "free "+res.ID())
	return nil
}

func (r *recordingShard) Find(ctx context.Context, res core.ShardResource) (*core.Shard, error) {
	if r.missing {
		return nil, nil
	}
	return r.FixedShard.Find(ctx, res)
}

type vectorFixture struct {
	db     *memVectors
	engine *fakeEngine
	shard  *recordingShard
	svc    *Vectors
}

func newVectorFixture(t *testing.T, external bool) *vectorFixture {
	t.Helper()
	f := &vectorFixture{db: newMemVectors(), shard: &recordingShard{FixedShard: FixedShard{Key: "phys"}}}
	cfg := VectorConfig{Tenant: "t1", DB: f.db, Sharder: f.shard, MaxBuckets: 2, MaxIndexes: 1}
	f.engine = f.db.pg
	if external {
		f.engine = newFakeEngine()
		cfg.Engine = f.engine
	}
	f.svc = NewVectors(cfg)
	if err := f.svc.CreateBucket(t.Context(), "bkt"); err != nil {
		t.Fatal(err)
	}
	return f
}

func newIndex(name string) core.VectorIndex {
	return core.VectorIndex{Bucket: "bkt", Name: name, Config: vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 2, DistanceMetric: vector.Cosine, NonFilterableKeys: []string{"body"}}}
}

func wantCode(t *testing.T, name string, err error, code core.Code) {
	t.Helper()
	if got := core.CodeOf(err); err == nil || got != code {
		t.Errorf("%s: error = %v, want = %s", name, err, code)
	}
}

// source: src/storage/protocols/vector/vector-store.test.ts:285
func TestVectorBucketQuota(t *testing.T) {
	ctx := t.Context()
	f := newVectorFixture(t, true)
	if err := f.svc.CreateBucket(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "existing at capacity", f.svc.CreateBucket(ctx, "two"), core.CodeConflictException)
	wantCode(t, "new at capacity", f.svc.CreateBucket(ctx, "three"), core.CodeVectorMaxBucketsExceeded)
	wantCode(t, "invalid name", f.svc.CreateBucket(ctx, "A"), core.CodeInvalidParameter)
	if err := f.svc.CreateIndex(ctx, newIndex("idx")); err != nil {
		t.Fatal(err)
	}
	wantCode(t, "delete non-empty", f.svc.DeleteBucket(ctx, "bkt"), core.CodeVectorBucketNotEmpty)
	wantCode(t, "delete missing", f.svc.DeleteBucket(ctx, "nope"), core.CodeNotFoundException)
	if err := f.svc.DeleteBucket(ctx, "two"); err != nil {
		t.Fatal(err)
	}
	// source: src/storage/protocols/vector/vector-store.test.ts:408
	if got := f.db.locks[len(f.db.locks)-2:]; !slices.Equal(got, []string{"vector:bucket:two", vectorBucketCountLock}) {
		t.Errorf("delete locks = %v", got)
	}
	bs, next, err := f.svc.ListBuckets(ctx, core.VectorListOptions{Limit: 1})
	if err != nil || len(bs) != 1 || bs[0].Name != "bkt" || next != "" {
		t.Errorf("ListBuckets = %v, %q, %v", bs, next, err)
	}
}

// source: src/storage/protocols/vector/vector-store.test.ts:628
func TestVectorIndexQuota(t *testing.T) {
	ctx := t.Context()
	for _, external := range []bool{false, true} {
		f := newVectorFixture(t, external)
		if err := f.svc.CreateIndex(ctx, newIndex("idx")); err != nil {
			t.Fatal(err)
		}
		wantCode(t, "existing at capacity", f.svc.CreateIndex(ctx, newIndex("idx")), core.CodeConflictException)
		wantCode(t, "new at capacity", f.svc.CreateIndex(ctx, newIndex("other")), core.CodeVectorMaxIndexesExceeded)
		missing := newIndex("idx")
		missing.Bucket = "nope"
		wantCode(t, "missing bucket", f.svc.CreateIndex(ctx, missing), core.CodeNotFoundException)
		// source: src/storage/protocols/vector/vector-store.test.ts:498
		big := newIndex("big")
		big.Config.Dimension = 4096
		err := f.svc.CreateIndex(ctx, big)
		if external != (core.CodeOf(err) != core.CodeInvalidParameter) {
			t.Errorf("external %v: dimension 4096 error = %v", external, err)
		}
		if !f.engine.indexes[core.PhysicalIndex{Bucket: "phys", Index: "t1-idx"}] {
			t.Errorf("external %v: engine indexes = %v", external, f.engine.indexes)
		}
	}
}

func TestVectorIndexCreateCleanup(t *testing.T) {
	ctx := t.Context()
	at := core.PhysicalIndex{Bucket: "phys", Index: "t1-idx"}
	tests := []struct {
		name       string
		external   bool
		setup      func(f *vectorFixture)
		wantErr    bool
		wantRow    bool
		wantEngine bool
		wantShard  []string
	}{
		// source: src/storage/protocols/vector/vector-store.test.ts:779
		{
			"engine fails in tx", false, func(f *vectorFixture) { f.engine.createErr = errors.New("boom") }, true, false, false,
			[]string{"reserve vector::bkt::idx", "cancel r1"},
		},
		{
			"engine fails after commit", true, func(f *vectorFixture) { f.engine.createErr = errors.New("boom") }, true, false, false,
			[]string{"reserve vector::bkt::idx", "free vector::bkt::idx", "cancel r1"},
		},
		// source: src/storage/protocols/vector/vector-store.test.ts:835
		{
			"confirm fails", true, func(f *vectorFixture) { f.shard.confirmErr = errors.New("expired") }, true, false, false,
			[]string{"reserve vector::bkt::idx", "confirm r1", "free vector::bkt::idx", "cancel r1"},
		},
		// source: src/storage/protocols/vector/vector-store.test.ts:1052
		{
			"adopt existing", true, func(f *vectorFixture) { f.engine.indexes[at] = true }, false, true, true,
			[]string{"reserve vector::bkt::idx", "confirm r1"},
		},
		// source: src/storage/protocols/vector/vector-store.test.ts:1105
		{"adopt then confirm fails", true, func(f *vectorFixture) {
			f.engine.indexes[at] = true
			f.shard.confirmErr = errors.New("expired")
		}, true, false, true, []string{"reserve vector::bkt::idx", "confirm r1", "free vector::bkt::idx", "cancel r1"}},
		{
			"adopt in tx", false, func(f *vectorFixture) { f.engine.indexes[at] = true }, false, true, true,
			[]string{"reserve vector::bkt::idx", "confirm r1"},
		},
	}
	for _, tt := range tests {
		f := newVectorFixture(t, tt.external)
		tt.setup(f)
		err := f.svc.CreateIndex(ctx, newIndex("idx"))
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: error = %v", tt.name, err)
		}
		if _, ok := f.db.indexes["bkt/idx"]; ok != tt.wantRow {
			t.Errorf("%s: row = %v, want = %v", tt.name, ok, tt.wantRow)
		}
		if got := f.engine.indexes[at]; got != tt.wantEngine {
			t.Errorf("%s: engine index = %v, want = %v", tt.name, got, tt.wantEngine)
		}
		if !slices.Equal(f.shard.calls, tt.wantShard) {
			t.Errorf("%s: shard calls = %v, want = %v", tt.name, f.shard.calls, tt.wantShard)
		}
	}
}

// source: src/storage/protocols/vector/vector-store.test.ts:897
func TestVectorIndexCleanupRecreated(t *testing.T) {
	ctx := t.Context()
	f := newVectorFixture(t, true)
	created, err := (&memTx{m: f.db, buckets: f.db.buckets, indexes: f.db.indexes}).CreateVectorIndex(ctx, newIndex("idx"))
	if err != nil {
		t.Fatal(err)
	}
	stale := created
	stale.ID = "old"
	if err := f.svc.cleanupIndex(ctx, stale, core.Reservation{ID: "r1", Shard: core.Shard{ID: 1, Key: "phys"}}, true); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.db.indexes["bkt/idx"]; !ok {
		t.Error("cleanup deleted a recreated index")
	}
	if !slices.Equal(f.shard.calls, []string{"cancel r1"}) || len(f.engine.calls) != 0 {
		t.Errorf("calls = %v, %v", f.shard.calls, f.engine.calls)
	}
}

func TestVectorIndexDelete(t *testing.T) {
	ctx := t.Context()
	at := core.PhysicalIndex{Bucket: "phys", Index: "t1-idx"}
	for _, external := range []bool{false, true} {
		f := newVectorFixture(t, external)
		// source: src/storage/protocols/vector/vector-store.test.ts:1702
		wantCode(t, "missing", f.svc.DeleteIndex(ctx, "bkt", "idx"), core.CodeNotFoundException)
		if err := f.svc.CreateIndex(ctx, newIndex("idx")); err != nil {
			t.Fatal(err)
		}
		// source: src/storage/protocols/vector/vector-store.test.ts:2319
		f.engine.deleteErr = errors.New("boom")
		if err := f.svc.DeleteIndex(ctx, "bkt", "idx"); err == nil {
			t.Error("DeleteIndex with a failing engine succeeded")
		}
		if _, ok := f.db.indexes["bkt/idx"]; !ok {
			t.Errorf("external %v: row deleted though the engine failed", external)
		}
		// source: src/storage/protocols/vector/vector-store.test.ts:1652
		f.engine.deleteErr = nil
		delete(f.engine.indexes, at)
		if err := f.svc.DeleteIndex(ctx, "bkt", "idx"); err != nil {
			t.Errorf("external %v: DeleteIndex of a gone engine index = %v", external, err)
		}
		if _, ok := f.db.indexes["bkt/idx"]; ok {
			t.Errorf("external %v: row kept", external)
		}
		if got := f.shard.calls[len(f.shard.calls)-1]; got != "free vector::bkt::idx" {
			t.Errorf("external %v: last shard call = %q", external, got)
		}
	}
}

func TestVectorDataPlane(t *testing.T) {
	ctx := t.Context()
	for _, external := range []bool{false, true} {
		f := newVectorFixture(t, external)
		if err := f.svc.CreateIndex(ctx, newIndex("idx")); err != nil {
			t.Fatal(err)
		}
		wantCode(t, "missing index", f.svc.PutVectors(ctx, "bkt", "nope", []vector.Vector{{Key: "a", Data: []float32{1, 2}}}), core.CodeNotFoundException)
		wantCode(t, "dimension", f.svc.PutVectors(ctx, "bkt", "idx", []vector.Vector{{Key: "a", Data: []float32{1}}}), core.CodeInvalidParameter)
		if err := f.svc.PutVectors(ctx, "bkt", "idx", []vector.Vector{{Key: "a", Data: []float32{1, 2}}}); err != nil {
			t.Fatal(err)
		}
		wantCode(t, "too many keys", f.svc.DeleteVectors(ctx, "bkt", "idx", make([]string, 501)), core.CodeInvalidParameter)
		wantCode(t, "segment", func() error {
			n := 2
			_, err := f.svc.ListVectors(ctx, "bkt", "idx", core.VectorListQuery{SegmentCount: &n})
			return err
		}(), core.CodeInvalidParameter)
		// source: src/storage/protocols/vector/vector-store.test.ts:1213
		q := core.VectorQuery{Vector: []float32{1, 2}, TopK: 5, RawFilter: []byte(`{"$or":[{"genre":"x"},{"body":"y"}]}`)}
		_, err := f.svc.QueryVectors(ctx, "bkt", "idx", q)
		if err == nil || !strings.Contains(err.Error(), `Metadata key "body" is configured as non-filterable`) {
			t.Errorf("external %v: non-filterable error = %v", external, err)
		}
		q.RawFilter = []byte(`{"genre":"x"}`)
		res, err := f.svc.QueryVectors(ctx, "bkt", "idx", q)
		if err != nil || res.DistanceMetric != vector.Cosine || f.engine.query.Filter == nil {
			t.Errorf("external %v: QueryVectors = %v, %v", external, res, err)
		}
		q.TopK = 101
		_, err = f.svc.QueryVectors(ctx, "bkt", "idx", q)
		if external == (err != nil) {
			t.Errorf("external %v: topK 101 error = %v", external, err)
		}
		q.TopK, q.NextToken = 5, "tok"
		_, err = f.svc.QueryVectors(ctx, "bkt", "idx", q)
		if external == (err != nil) {
			t.Errorf("external %v: nextToken error = %v", external, err)
		}
		f.shard.missing = true
		wantCode(t, "no shard", f.svc.DeleteVectors(ctx, "bkt", "idx", []string{"a"}), core.CodeNoAvailableShard)
	}
}
