package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// memIceberg is an in-memory IcebergDB. A transaction works on a copy
// that replaces the state on success; failInsert fails table inserts.
type memIceberg struct {
	mu         sync.Mutex
	st         icebergState
	locks      []string
	jobs       []core.Job
	nextID     int
	failInsert error
}

type icebergState struct {
	buckets    map[string]core.AnalyticsBucket
	namespaces map[string]core.IcebergNamespace
	tables     map[string]core.IcebergTable
}

func (s icebergState) clone() icebergState {
	return icebergState{maps.Clone(s.buckets), maps.Clone(s.namespaces), maps.Clone(s.tables)}
}

func newMemIceberg() *memIceberg {
	return &memIceberg{st: icebergState{map[string]core.AnalyticsBucket{}, map[string]core.IcebergNamespace{}, map[string]core.IcebergTable{}}}
}

type memIcebergTx struct {
	m    *memIceberg
	st   icebergState
	jobs []core.Job
}

func (m *memIceberg) Iceberg(ctx context.Context, fn func(context.Context, core.IcebergTx) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	tx := &memIcebergTx{m: m, st: m.st.clone()}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	m.st = tx.st
	m.jobs = append(m.jobs, tx.jobs...)
	return nil
}

func (m *memIceberg) id() string {
	m.nextID++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", m.nextID)
}

func (t *memIcebergTx) Lock(_ context.Context, key string) error {
	t.m.locks = append(t.m.locks, key)
	return nil
}

func (t *memIcebergTx) Enqueue(_ context.Context, jobs ...core.Job) error {
	t.jobs = append(t.jobs, jobs...)
	return nil
}

func (t *memIcebergTx) live() []core.AnalyticsBucket {
	var out []core.AnalyticsBucket
	for _, b := range t.st.buckets {
		if b.DeletedAt == nil {
			out = append(out, b)
		}
	}
	slices.SortFunc(out, func(a, b core.AnalyticsBucket) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func (t *memIcebergTx) CountAnalyticsBuckets(context.Context) (int, error) { return len(t.live()), nil }

func (t *memIcebergTx) CreateAnalyticsBucket(ctx context.Context, name string) (core.AnalyticsBucket, error) {
	if b, _ := t.FindAnalyticsBucket(ctx, name); b != nil {
		return core.AnalyticsBucket{}, core.ResourceAlreadyExists()
	}
	b := core.AnalyticsBucket{ID: t.m.id(), Name: name, Format: IcebergFormat, CreatedAt: time.Unix(1700000000, 0)}
	t.st.buckets[b.ID] = b
	return b, nil
}

func (t *memIcebergTx) FindAnalyticsBucket(_ context.Context, name string) (*core.AnalyticsBucket, error) {
	for _, b := range t.live() {
		if b.Name == name {
			return &b, nil
		}
	}
	return nil, nil
}

func (t *memIcebergTx) FindAnalyticsBucketByID(_ context.Context, id string) (*core.AnalyticsBucket, error) {
	if b, ok := t.st.buckets[id]; ok {
		return &b, nil
	}
	return nil, nil
}

func (t *memIcebergTx) ListAnalyticsBuckets(context.Context, core.AnalyticsListOptions) ([]core.AnalyticsBucket, error) {
	return t.live(), nil
}

func (t *memIcebergTx) MarkAnalyticsBucketDeleted(_ context.Context, id string) (bool, error) {
	b, ok := t.st.buckets[id]
	if !ok || b.DeletedAt != nil {
		return false, nil
	}
	now := time.Unix(1700000001, 0)
	b.DeletedAt = &now
	t.st.buckets[id] = b
	return true, nil
}

func (t *memIcebergTx) DeleteAnalyticsBucket(_ context.Context, id string) error {
	delete(t.st.buckets, id)
	maps.DeleteFunc(t.st.namespaces, func(_ string, ns core.IcebergNamespace) bool { return ns.CatalogID == id })
	maps.DeleteFunc(t.st.tables, func(_ string, tb core.IcebergTable) bool { return tb.CatalogID == id })
	return nil
}

func (t *memIcebergTx) CountNamespaces(_ context.Context, catalogID string) (int, error) {
	n := 0
	for _, ns := range t.st.namespaces {
		if ns.CatalogID == catalogID {
			n++
		}
	}
	return n, nil
}

func (t *memIcebergTx) UpsertNamespace(ctx context.Context, catalogID, name string, props map[string]string) (core.IcebergNamespace, error) {
	cur, _ := t.FindNamespace(ctx, catalogID, name)
	if cur == nil {
		cur = &core.IcebergNamespace{ID: t.m.id(), CatalogID: catalogID, Name: name, Properties: map[string]string{}}
	}
	ns := *cur
	ns.Properties = maps.Clone(ns.Properties)
	maps.Copy(ns.Properties, props)
	t.st.namespaces[ns.ID] = ns
	return ns, nil
}

func (t *memIcebergTx) FindNamespace(_ context.Context, catalogID, name string) (*core.IcebergNamespace, error) {
	for _, ns := range t.st.namespaces {
		if ns.CatalogID == catalogID && ns.Name == name {
			return &ns, nil
		}
	}
	return nil, nil
}

func (t *memIcebergTx) ListNamespaces(_ context.Context, catalogID, after string, limit int) ([]core.IcebergNamespace, error) {
	var out []core.IcebergNamespace
	for _, ns := range t.st.namespaces {
		if ns.CatalogID == catalogID && ns.Name > after {
			out = append(out, ns)
		}
	}
	slices.SortFunc(out, func(a, b core.IcebergNamespace) int { return strings.Compare(a.Name, b.Name) })
	return out[:min(limit, len(out))], nil
}

func (t *memIcebergTx) DeleteNamespace(ctx context.Context, ns core.IcebergNamespace) error {
	if n, _ := t.CountTables(ctx, ns.ID); n > 0 {
		return core.IcebergResourceNotEmpty("namespace", ns.Name)
	}
	delete(t.st.namespaces, ns.ID)
	return nil
}

func (t *memIcebergTx) CountTables(_ context.Context, namespaceID string) (int, error) {
	n := 0
	for _, tb := range t.st.tables {
		if tb.NamespaceID == namespaceID {
			n++
		}
	}
	return n, nil
}

func (t *memIcebergTx) CreateTable(ctx context.Context, tb core.IcebergTable) (core.IcebergTable, error) {
	if t.m.failInsert != nil {
		return core.IcebergTable{}, t.m.failInsert
	}
	if cur, _ := t.FindTable(ctx, tb.NamespaceID, tb.Name); cur != nil {
		return core.IcebergTable{}, core.IcebergTableExists(tb.Name)
	}
	tb.ID = t.m.id()
	t.st.tables[tb.ID] = tb
	return tb, nil
}

func (t *memIcebergTx) FindTable(_ context.Context, namespaceID, name string) (*core.IcebergTable, error) {
	for _, tb := range t.st.tables {
		if tb.NamespaceID == namespaceID && tb.Name == name {
			return &tb, nil
		}
	}
	return nil, nil
}

func (t *memIcebergTx) FindTableByLocation(_ context.Context, location string) (*core.IcebergTable, error) {
	for _, tb := range t.st.tables {
		if tb.Location == location {
			return &tb, nil
		}
	}
	return nil, nil
}

func (t *memIcebergTx) ListTables(_ context.Context, namespaceID, after string, limit int) ([]core.IcebergTable, error) {
	var out []core.IcebergTable
	for _, tb := range t.st.tables {
		if tb.NamespaceID == namespaceID && tb.Name > after {
			out = append(out, tb)
		}
	}
	slices.SortFunc(out, func(a, b core.IcebergTable) int { return strings.Compare(a.Name, b.Name) })
	return out[:min(limit, len(out))], nil
}

func (t *memIcebergTx) DeleteTable(_ context.Context, id string) error {
	delete(t.st.tables, id)
	return nil
}

// fakeCatalog is an upstream catalog: warehouse → namespace → tables. A
// call listed in fail fails with its error.
type fakeCatalog struct {
	mu    sync.Mutex
	wh    map[string]map[string]map[string]bool
	calls []string
	fail  map[string]error
}

func newFakeCatalog(warehouses ...string) *fakeCatalog {
	c := &fakeCatalog{wh: map[string]map[string]map[string]bool{}, fail: map[string]error{}}
	for _, w := range warehouses {
		c.wh[w] = map[string]map[string]bool{}
	}
	return c
}

func (c *fakeCatalog) call(op string, args ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := op + " " + strings.Join(args, "/")
	c.calls = append(c.calls, s)
	if err, ok := c.fail[op]; ok {
		return err
	}
	return nil
}

func upstream404(typ string) error {
	return &core.Error{Code: core.Code(typ), Status: 404, Message: "not found"}
}

func (c *fakeCatalog) ns(warehouse, namespace string) (map[string]bool, error) {
	w, ok := c.wh[warehouse]
	if !ok {
		return nil, upstream404("NoSuchWarehouseException")
	}
	n, ok := w[namespace]
	if !ok {
		return nil, upstream404(string(core.CodeNoSuchNamespace))
	}
	return n, nil
}

func (c *fakeCatalog) ListNamespaces(_ context.Context, warehouse, _ string, _ int) ([]string, string, error) {
	if err := c.call("ListNamespaces", warehouse); err != nil {
		return nil, "", err
	}
	w, ok := c.wh[warehouse]
	if !ok {
		return nil, "", upstream404("NoSuchWarehouseException")
	}
	return slices.Sorted(maps.Keys(w)), "", nil
}

func (c *fakeCatalog) CreateNamespace(_ context.Context, warehouse, namespace string) error {
	if err := c.call("CreateNamespace", warehouse, namespace); err != nil {
		return err
	}
	if _, ok := c.wh[warehouse][namespace]; ok {
		return &core.Error{Code: core.CodeIcebergAlreadyExists, Status: 409, Message: "Namespace already exists"}
	}
	c.wh[warehouse][namespace] = map[string]bool{}
	return nil
}

func (c *fakeCatalog) DropNamespace(_ context.Context, warehouse, namespace string) error {
	if err := c.call("DropNamespace", warehouse, namespace); err != nil {
		return err
	}
	if _, err := c.ns(warehouse, namespace); err != nil {
		return err
	}
	delete(c.wh[warehouse], namespace)
	return nil
}

func (c *fakeCatalog) ListTables(_ context.Context, warehouse, namespace, _ string, _ int) ([]string, string, error) {
	if err := c.call("ListTables", warehouse, namespace); err != nil {
		return nil, "", err
	}
	n, err := c.ns(warehouse, namespace)
	if err != nil {
		return nil, "", err
	}
	return slices.Sorted(maps.Keys(n)), "", nil
}

func (c *fakeCatalog) CreateTable(_ context.Context, warehouse, namespace string, body json.RawMessage) (json.RawMessage, error) {
	var r struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(body, &r)
	if err := c.call("CreateTable", warehouse, namespace, r.Name); err != nil {
		return nil, err
	}
	n, err := c.ns(warehouse, namespace)
	if err != nil {
		return nil, err
	}
	n[r.Name] = true
	return json.RawMessage(fmt.Sprintf(`{"metadata":{"location":"s3://%s--table-s3/%s","table-uuid":"u-%s","snapshot-id":9223372036854775807}}`,
		warehouse, r.Name, r.Name)), nil
}

func (c *fakeCatalog) table(warehouse, namespace, table string) error {
	n, err := c.ns(warehouse, namespace)
	if err != nil {
		return err
	}
	if !n[table] {
		return upstream404(string(core.CodeNoSuchTable))
	}
	return nil
}

func (c *fakeCatalog) LoadTable(_ context.Context, warehouse, namespace, table, snapshots string) (json.RawMessage, error) {
	if err := c.call("LoadTable", warehouse, namespace, table, snapshots); err != nil {
		return nil, err
	}
	if err := c.table(warehouse, namespace, table); err != nil {
		return nil, err
	}
	return json.RawMessage(`{"metadata":{}}`), nil
}

func (c *fakeCatalog) TableExists(_ context.Context, warehouse, namespace, table string) error {
	if err := c.call("TableExists", warehouse, namespace, table); err != nil {
		return err
	}
	return c.table(warehouse, namespace, table)
}

func (c *fakeCatalog) UpdateTable(_ context.Context, warehouse, namespace, table string, body json.RawMessage) (json.RawMessage, error) {
	if err := c.call("UpdateTable", warehouse, namespace, table); err != nil {
		return nil, err
	}
	return body, c.table(warehouse, namespace, table)
}

func (c *fakeCatalog) DropTable(_ context.Context, warehouse, namespace, table string, purge bool) error {
	if err := c.call("DropTable", warehouse, namespace, table, fmt.Sprint(purge)); err != nil {
		return err
	}
	if err := c.table(warehouse, namespace, table); err != nil {
		return err
	}
	delete(c.wh[warehouse][namespace], table)
	return nil
}

// fakeSharder records reservations on one shard.
type fakeSharder struct {
	mu        sync.Mutex
	key       string
	next      int
	pending   map[string]core.ShardResource
	confirmed map[string]core.ShardResource
	calls     []string
}

func newFakeSharder(key string) *fakeSharder {
	return &fakeSharder{key: key, pending: map[string]core.ShardResource{}, confirmed: map[string]core.ShardResource{}}
}

func (f *fakeSharder) Reserve(_ context.Context, r core.ShardResource) (core.Reservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.next++
	id := fmt.Sprint("r", f.next)
	f.pending[id] = r
	f.calls = append(f.calls, "reserve "+r.ID())
	return core.Reservation{ID: id, Shard: core.Shard{ID: 7, Key: f.key}, Slot: f.next}, nil
}

func (f *fakeSharder) Confirm(_ context.Context, id string, r core.ShardResource) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pending, id)
	f.confirmed[r.ID()] = r
	f.calls = append(f.calls, "confirm "+r.ID())
	return nil
}

func (f *fakeSharder) Cancel(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pending, id)
	f.calls = append(f.calls, "cancel "+id)
	return nil
}

func (f *fakeSharder) Free(_ context.Context, shard int64, r core.ShardResource) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.confirmed, r.ID())
	f.calls = append(f.calls, fmt.Sprintf("free %d %s", shard, r.ID()))
	return nil
}

func (f *fakeSharder) Find(context.Context, core.ShardResource) (*core.Shard, error) { return nil, nil }

type icebergFixture struct {
	db      *memIceberg
	catalog *fakeCatalog
	sharder *fakeSharder
	logs    *bytes.Buffer
	svc     *Iceberg
}

func newIcebergFixture(t *testing.T) *icebergFixture {
	t.Helper()
	f := &icebergFixture{db: newMemIceberg(), catalog: newFakeCatalog("wh1"), sharder: newFakeSharder("wh1"), logs: &bytes.Buffer{}}
	f.svc = NewIceberg(IcebergConfig{
		Tenant: "tenant-a", DB: f.db, Catalog: f.catalog, Sharder: f.sharder,
		MaxCatalogs: 2, MaxNamespaces: 2, MaxTables: 2,
		Logger: slog.New(slog.NewTextHandler(f.logs, nil)),
	})
	return f
}

func tableBody(name string) CreateTableRequest {
	r, err := ParseCreateTable([]byte(`{"name":"` + name + `","schema":{"type":"struct","fields":[]}}`))
	if err != nil {
		panic(err)
	}
	return r
}

func wantIcebergCode(t *testing.T, err error, code core.Code, status int) {
	t.Helper()
	ce := core.AsError(err)
	if ce == nil || ce.Code != code || ce.Status != status {
		t.Fatalf("err = %v, want = %s %d", err, code, status)
	}
}

func (f *icebergFixture) setup(t *testing.T) (core.AnalyticsBucket, core.IcebergNamespace) {
	t.Helper()
	ctx := context.Background()
	b, err := f.svc.CreateBucket(ctx, "cat")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := f.svc.CreateNamespace(ctx, "cat", "ns1", nil)
	if err != nil {
		t.Fatal(err)
	}
	return b, ns
}

func TestIcebergBuckets(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	if _, err := f.svc.CreateBucket(ctx, "bad/name"); err == nil {
		t.Fatal("err = nil, want = InvalidBucketName")
	}
	_, err := f.svc.CreateBucket(ctx, "x"+IcebergBucketSuffix)
	wantIcebergCode(t, err, core.CodeInvalidBucketName, 400)
	if _, err := f.svc.CreateBucket(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.CreateBucket(ctx, "a")
	wantIcebergCode(t, err, core.CodeResourceAlreadyExists, 409)
	if _, err := f.svc.CreateBucket(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.CreateBucket(ctx, "c")
	wantIcebergCode(t, err, core.CodeIcebergMaximumResourceLimit, 409)
	_, err = f.svc.CreateBucket(ctx, "a")
	wantIcebergCode(t, err, core.CodeResourceAlreadyExists, 409)

	// source: src/test/iceberg.test.ts:129
	if err := f.svc.DeleteBucket(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	wantIcebergCode(t, f.svc.DeleteBucket(ctx, "a"), core.CodeNoSuchBucket, 404)
	if len(f.db.jobs) != 1 {
		t.Fatalf("jobs = %v, want = one", f.db.jobs)
	}
	job := f.db.jobs[0].(core.IcebergCatalogDeleteJob)
	if b := f.db.st.buckets[job.CatalogID]; b.Name != "a" || b.DeletedAt == nil || job.Tenant != "tenant-a" {
		t.Errorf("job = %+v on %+v, want = a deleted bucket a", job, b)
	}
	// The name is free again at once.
	if _, err := f.svc.CreateBucket(ctx, "a"); err != nil {
		t.Errorf("recreate: %v", err)
	}
	bs, _ := f.svc.ListBuckets(ctx, core.AnalyticsListOptions{})
	if len(bs) != 2 {
		t.Errorf("buckets = %v, want = 2", bs)
	}
}

func TestIcebergNamespaces(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:727
	_, err := f.svc.CreateNamespace(ctx, "nope", "ns1", nil)
	wantIcebergCode(t, err, core.CodeNoSuchCatalog, 404)
	if len(f.db.locks) != 0 {
		t.Errorf("locks = %v, want = none before the catalog is found", f.db.locks)
	}
	if _, err := f.svc.CreateBucket(ctx, "cat"); err != nil {
		t.Fatal(err)
	}
	// source: src/test/iceberg.test.ts:445
	_, err = f.svc.CreateNamespace(ctx, "cat", "awsnamespace", nil)
	wantIcebergCode(t, err, core.CodeInvalidParameter, 400)
	if ce := core.AsError(err); ce.Message != `Resource name must not start with the reserved prefix "aws"` {
		t.Errorf("message = %q", ce.Message)
	}
	for _, bad := range []string{"", "Upper", "a-b", "a.b", "_a", "a_", strings.Repeat("a", 256)} {
		if _, err := f.svc.CreateNamespace(ctx, "cat", bad, nil); !core.HasCode(err, core.CodeInvalidParameter) {
			t.Errorf("%q: err = %v, want = InvalidParameter", bad, err)
		}
	}
	// source: src/test/iceberg.test.ts:366
	if _, err := f.svc.CreateNamespace(ctx, "cat", "ns1", map[string]string{"a": "1"}); err != nil {
		t.Fatal(err)
	}
	ns, err := f.svc.CreateNamespace(ctx, "cat", "ns1", map[string]string{"b": "2"})
	if err != nil {
		t.Fatal(err)
	}
	if ns.Properties["a"] != "1" || ns.Properties["b"] != "2" {
		t.Errorf("properties = %v, want = merged", ns.Properties)
	}
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:740, 771
	if _, err := f.svc.CreateNamespace(ctx, "cat", "ns2", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.CreateNamespace(ctx, "cat", "ns2", map[string]string{"c": "3"}); err != nil {
		t.Errorf("upsert at the limit: %v", err)
	}
	_, err = f.svc.CreateNamespace(ctx, "cat", "ns3", nil)
	wantIcebergCode(t, err, core.CodeIcebergMaximumResourceLimit, 409)

	page, next, err := f.svc.ListNamespaces(ctx, "cat", "", 1)
	if err != nil || len(page) != 1 || page[0].Name != "ns1" || next != "ns1" {
		t.Fatalf("page = %v %q %v, want = [ns1] ns1", page, next, err)
	}
	page, next, _ = f.svc.ListNamespaces(ctx, "cat", next, 1)
	if len(page) != 1 || page[0].Name != "ns2" || next != "" {
		t.Errorf("page = %v %q, want = [ns2] and no next", page, next)
	}
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:150
	if _, err := f.svc.Namespace(ctx, "cat", "ns1"); err != nil {
		t.Error(err)
	}
	_, err = f.svc.Namespace(ctx, "cat", "zz")
	wantIcebergCode(t, err, core.CodeNoSuchNamespace, 404)
	if len(f.catalog.calls) != 0 {
		t.Errorf("upstream calls = %v, want = none", f.catalog.calls)
	}
	// source: src/test/iceberg.test.ts:510
	if err := f.svc.DropNamespace(ctx, "cat", "ns2"); err != nil {
		t.Error(err)
	}
}

func TestIcebergTables(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	cat, ns := f.setup(t)
	remoteNS := "tenant_a_" + strings.ReplaceAll(ns.ID, "-", "_")

	// source: src/test/iceberg.test.ts:629; tenant-catalog.test.ts:329
	out, err := f.svc.CreateTable(ctx, "cat", "ns1", tableBody("t1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "9223372036854775807") {
		t.Errorf("result = %s, want = the upstream result", out)
	}
	tb := f.db.st.tables[slices.Collect(maps.Keys(f.db.st.tables))[0]]
	if tb.ShardKey != "wh1" || tb.ShardID != 7 || tb.Location != "s3://wh1--table-s3/t1" || tb.RemoteTableID != "u-t1" {
		t.Errorf("table = %+v", tb)
	}
	res := "iceberg-table::" + cat.ID + "::" + ns.ID + "/t1"
	if got, want := f.sharder.calls, []string{"reserve " + res, "confirm " + res}; !slices.Equal(got, want) {
		t.Errorf("sharder = %v, want = %v", got, want)
	}
	if got, want := f.catalog.calls[:2], []string{"CreateNamespace wh1/" + remoteNS, "CreateTable wh1/" + remoteNS + "/t1"}; !slices.Equal(got, want) {
		t.Errorf("upstream = %v, want = %v", got, want)
	}
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:632
	f.sharder.calls = nil
	_, err = f.svc.CreateTable(ctx, "cat", "ns1", tableBody("t1"))
	wantIcebergCode(t, err, core.CodeIcebergAlreadyExists, 409)
	if len(f.sharder.calls) != 0 {
		t.Errorf("sharder = %v, want = no reservation", f.sharder.calls)
	}
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:604
	_, err = f.svc.CreateTable(ctx, "cat", "zz", tableBody("t1"))
	wantIcebergCode(t, err, core.CodeNoSuchNamespace, 404)

	if _, err := f.svc.CreateTable(ctx, "cat", "ns1", tableBody("t2")); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.CreateTable(ctx, "cat", "ns1", tableBody("t3"))
	wantIcebergCode(t, err, core.CodeIcebergMaximumResourceLimit, 409)

	// source: src/test/iceberg.test.ts:743, 804, 888
	ts, _, _ := f.svc.ListTables(ctx, "cat", "ns1", "", 0)
	if len(ts) != 2 || ts[0].Name != "t1" || ts[1].Name != "t2" {
		t.Errorf("tables = %v", ts)
	}
	if err := f.svc.TableExists(ctx, "cat", "ns1", "t1"); err != nil {
		t.Error(err)
	}
	if _, err := f.svc.LoadTable(ctx, "cat", "ns1", "t1", ""); err != nil {
		t.Error(err)
	}
	if got := f.catalog.calls[len(f.catalog.calls)-1]; got != "LoadTable wh1/"+remoteNS+"/t1/all" {
		t.Errorf("load = %s, want = snapshots all", got)
	}
	// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:37, 58, 73
	wantIcebergCode(t, f.svc.TableExists(ctx, "cat", "ns1", "zz"), core.CodeNoSuchTable, 404)
	wantIcebergCode(t, f.svc.TableExists(ctx, "nope", "ns1", "t1"), core.CodeNoSuchCatalog, 404)
	wantIcebergCode(t, f.svc.TableExists(ctx, "cat", "zz", "t1"), core.CodeNoSuchNamespace, 404)

	// source: src/test/iceberg.test.ts:510
	wantIcebergCode(t, f.svc.DropNamespace(ctx, "cat", "ns1"), core.CodeIcebergResourceNotEmpty, 400)

	// source: src/test/iceberg.test.ts:844
	if err := f.svc.DropTable(ctx, "cat", "ns1", "t1", false); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.catalog.wh["wh1"][remoteNS]; !ok {
		t.Error("upstream namespace dropped while it still has t2")
	}
	if err := f.svc.DropTable(ctx, "cat", "ns1", "t2", true); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.catalog.wh["wh1"][remoteNS]; ok {
		t.Error("empty upstream namespace kept")
	}
	if len(f.sharder.confirmed) != 0 {
		t.Errorf("slots = %v, want = freed", f.sharder.confirmed)
	}
	if !slices.Contains(f.catalog.calls, "DropTable wh1/"+remoteNS+"/t2/true") {
		t.Errorf("calls = %v, want = a purge of t2", f.catalog.calls)
	}
	wantIcebergCode(t, f.svc.DropTable(ctx, "cat", "ns1", "t1", false), core.CodeNoSuchTable, 404)
}

// source: src/storage/protocols/iceberg/catalog/tenant-catalog.test.ts:450, 488, 538, 590
func TestIcebergCreateTableCompensation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		stage     bool
		dropErr   error
		wantDrop  bool
		wantLog   bool
		wantTable bool
	}{
		{"drops the upstream table", false, nil, true, false, false},
		{"absent upstream table is not logged", false, upstream404(string(core.CodeNoSuchTable)), true, false, true},
		{"failed drop is logged", false, &core.Error{Code: "InternalServerError", Status: 500}, true, true, true},
		{"wrong 404 type is logged", false, upstream404("NoSuchWarehouseException"), true, true, true},
		{"staged creation is left", true, nil, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newIcebergFixture(t)
			f.setup(t)
			f.db.failInsert = errors.New("insert failed")
			if tt.dropErr != nil {
				f.catalog.fail["DropTable"] = tt.dropErr
			}
			r := tableBody("t1")
			if tt.stage {
				r, _ = ParseCreateTable([]byte(`{"name":"t1","schema":{},"stage-create":true}`))
			}
			_, err := f.svc.CreateTable(ctx, "cat", "ns1", r)
			if err == nil || err.Error() != "insert failed" {
				t.Fatalf("err = %v, want = the insert's", err)
			}
			dropped := slices.ContainsFunc(f.catalog.calls, func(c string) bool {
				return strings.HasPrefix(c, "DropTable ") && strings.HasSuffix(c, "/t1/true")
			})
			if dropped != tt.wantDrop {
				t.Errorf("dropped = %v, want = %v", dropped, tt.wantDrop)
			}
			logged := strings.Contains(f.logs.String(), "Failed to drop remote table")
			if logged != tt.wantLog {
				t.Errorf("logged = %v, want = %v: %s", logged, tt.wantLog, f.logs)
			}
			if logged && !strings.Contains(f.logs.String(), "warehouse=wh1") {
				t.Errorf("log = %s, want = the warehouse", f.logs)
			}
			if len(f.sharder.pending) != 0 || len(f.sharder.confirmed) != 0 {
				t.Errorf("reservations = %v %v, want = released", f.sharder.pending, f.sharder.confirmed)
			}
			if len(f.db.st.tables) != 0 {
				t.Errorf("tables = %v, want = none", f.db.st.tables)
			}
		})
	}
}

func TestParseCreateTable(t *testing.T) {
	r, err := ParseCreateTable([]byte(`{"name":"t","schema":{"id":9223372036854775807},"warehouse":"w","namespace":["n"],"stage-create":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "t" || !r.StageCreate || string(r.Body) != `{"name":"t","schema":{"id":9223372036854775807},"stage-create":true}` {
		t.Errorf("request = %+v %s", r, r.Body)
	}
	if _, err := ParseCreateTable([]byte(`{"name":"t","schema":{},"location":null}`)); err != nil {
		t.Errorf("null location: err = %v, want = nil", err)
	}
	for _, bad := range []string{
		`[]`, `{"schema":{}}`, `{"name":"t"}`, `{"name":1,"schema":{}}`, `{"name":"t","schema":1}`,
		`{"name":"t","schema":{},"location":"s3://other--table-s3"}`, `{"name":"t","schema":{},"location":""}`,
	} {
		if _, err := ParseCreateTable([]byte(bad)); !core.HasCode(err, core.CodeInvalidRequest) {
			t.Errorf("%s: err = %v, want = InvalidRequest", bad, err)
		}
	}
}

// source: src/storage/events/iceberg/delete-iceberg-resources.test.ts:315, 356, 371
func TestIcebergDeleteCatalog(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	cat, ns := f.setup(t)
	remoteNS := "tenant_a_" + strings.ReplaceAll(ns.ID, "-", "_")
	for _, n := range []string{"t1", "t2"} {
		if _, err := f.svc.CreateTable(ctx, "cat", "ns1", tableBody(n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.CreateNamespace(ctx, "cat", "empty", nil); err != nil {
		t.Fatal(err)
	}
	// An upstream table without a local row.
	f.catalog.wh["wh1"][remoteNS]["orphan"] = true

	wantIcebergCode(t, f.svc.DeleteCatalog(ctx, cat.ID), core.CodeInvalidRequest, 409)
	if err := f.svc.DeleteBucket(ctx, "cat"); err != nil {
		t.Fatal(err)
	}

	// A missing warehouse keeps everything.
	delete(f.catalog.wh, "wh1")
	if err := f.svc.DeleteCatalog(ctx, cat.ID); err == nil {
		t.Fatal("err = nil, want = the warehouse's 404")
	}
	if len(f.db.st.tables) != 2 {
		t.Errorf("tables = %d, want = 2 kept", len(f.db.st.tables))
	}
	f.catalog.wh["wh1"] = map[string]map[string]bool{remoteNS: {"t1": true, "t2": true, "orphan": true}}

	if err := f.svc.DeleteCatalog(ctx, cat.ID); err != nil {
		t.Fatal(err)
	}
	if len(f.db.st.buckets) != 0 || len(f.db.st.namespaces) != 0 || len(f.db.st.tables) != 0 {
		t.Errorf("state = %+v, want = empty", f.db.st)
	}
	if len(f.catalog.wh["wh1"]) != 0 {
		t.Errorf("upstream = %v, want = empty", f.catalog.wh["wh1"])
	}
	if len(f.sharder.confirmed) != 0 {
		t.Errorf("slots = %v, want = freed", f.sharder.confirmed)
	}
	// Done already.
	if err := f.svc.DeleteCatalog(ctx, cat.ID); err != nil {
		t.Errorf("again: %v", err)
	}
}

// memAllocations is a ShardAllocations of fixed allocations.
type memAllocations struct {
	all   []core.ShardAllocation
	freed []string
	busy  map[string]bool
}

func (m *memAllocations) Allocations(_ context.Context, _, tenant string, shard int64, after string, limit int) ([]core.ShardAllocation, error) {
	var out []core.ShardAllocation
	for _, a := range m.all {
		if a.ReservationID > after && (tenant == "" || a.Tenant == tenant) && (shard == 0 || a.Shard.ID == shard) && !slices.Contains(m.freed, a.ReservationID) {
			out = append(out, a)
		}
	}
	return out[:min(limit, len(out))], nil
}

func (m *memAllocations) Reclaim(ctx context.Context, _, id string, check func(context.Context, core.ShardAllocation) (bool, error)) (bool, error) {
	if m.busy[id] {
		return false, core.LockTimeout()
	}
	for _, a := range m.all {
		if a.ReservationID == id && !slices.Contains(m.freed, id) {
			free, err := check(ctx, a)
			if free && err == nil {
				m.freed = append(m.freed, id)
			}
			return true, err
		}
	}
	return false, nil
}

// source: src/storage/protocols/iceberg/catalog/reclaim-shard-slots.test.ts:68-361
func TestReclaimIcebergSlots(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	cat, ns := f.setup(t)
	if _, err := f.svc.CreateTable(ctx, "cat", "ns1", tableBody("local")); err != nil {
		t.Fatal(err)
	}
	remoteNS := "tenant_a_" + strings.ReplaceAll(ns.ID, "-", "_")
	f.catalog.wh["wh1"][remoteNS]["upstream"] = true
	alloc := func(id, tenant, table string) core.ShardAllocation {
		return core.ShardAllocation{
			ReservationID: id, Shard: core.Shard{ID: 7, Key: "wh1"}, Tenant: tenant,
			ResourceID: "iceberg-table::" + cat.ID + "::" + ns.ID + "/" + table,
		}
	}
	shards := &memAllocations{busy: map[string]bool{"5": true}, all: []core.ShardAllocation{
		alloc("1", "tenant-a", "local"),
		alloc("2", "tenant-a", "upstream"),
		alloc("3", "tenant-a", "gone"),
		{ReservationID: "4", Shard: core.Shard{ID: 7, Key: "wh1"}, Tenant: "tenant-a", ResourceID: "iceberg-table::x::bad"},
		alloc("5", "tenant-a", "busy"),
		alloc("6", "tenant-b", "gone"),
	}}
	cfg := IcebergReclaimConfig{Shards: shards, Catalog: f.catalog, Tenant: func(_ context.Context, id string) (core.IcebergDB, error) {
		if id == "tenant-a" {
			return f.db, nil
		}
		return nil, nil
	}}
	got, err := ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	want := ReclaimResult{Scanned: 6, Reclaimable: 2, LocalTable: 1, UpstreamTable: 1, Unsupported: 1, Skipped: 1}
	if fmt.Sprint(got) != fmt.Sprint(want) || len(shards.freed) != 0 {
		t.Errorf("dry run = %+v freed %v, want = %+v", got, shards.freed, want)
	}
	got, err = ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run", Tenant: "tenant-a"})
	if err != nil {
		t.Fatal(err)
	}
	want = ReclaimResult{Scanned: 5, Reclaimed: 1, LocalTable: 1, UpstreamTable: 1, Unsupported: 1, Skipped: 1, ReclaimedIDs: []string{"3"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("run = %+v, want = %+v", got, want)
	}
	// An upstream failure that is not absence stops the run.
	f.catalog.fail["LoadTable"] = &core.Error{Code: "NotAuthorizedException", Status: 403}
	if _, err := ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run", Tenant: "tenant-b"}); err == nil {
		t.Error("err = nil, want = the upstream error")
	}
	// A missing warehouse stops the run before anything is freed.
	delete(f.catalog.fail, "LoadTable")
	delete(f.catalog.wh, "wh1")
	if _, err := ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run"}); err == nil || len(shards.freed) != 1 {
		t.Errorf("err = %v freed %v, want = an error and nothing more freed", err, shards.freed)
	}
}

// source: src/test/iceberg-reclaim-shard-slots.test.ts:234
func TestReclaimIcebergSlotsPages(t *testing.T) {
	ctx := context.Background()
	f := newIcebergFixture(t)
	f.setup(t)
	shards := &memAllocations{}
	for i := range ReclaimBatchSize + 1 {
		shards.all = append(shards.all, core.ShardAllocation{
			ReservationID: fmt.Sprintf("%04d", i), Shard: core.Shard{ID: 7, Key: "wh1"}, Tenant: "tenant-a", ResourceID: "iceberg-table::x::bad",
		})
	}
	cfg := IcebergReclaimConfig{Shards: shards, Catalog: f.catalog, Tenant: func(context.Context, string) (core.IcebergDB, error) { return nil, nil }}
	first, err := ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run"})
	if err != nil || first.Scanned != ReclaimBatchSize || first.Next != shards.all[ReclaimBatchSize-1].ReservationID {
		t.Fatalf("first batch = %+v, %v", first, err)
	}
	last, err := ReclaimIcebergSlots(ctx, cfg, core.IcebergReclaimJob{RunID: "run", After: first.Next})
	if err != nil || last.Scanned != 1 || last.Next != "" {
		t.Errorf("last batch = %+v, %v, want = 1 scanned and no next", last, err)
	}
}
