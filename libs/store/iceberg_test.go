package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/caredai/gstor/libs/core"
)

func mustIcebergTx(t *testing.T, e *env, fn func(ctx context.Context, tx core.IcebergTx) error) {
	t.Helper()
	if err := e.db.Iceberg(t.Context(), fn); err != nil {
		t.Fatal(err)
	}
}

func TestIcebergMetadata(t *testing.T) {
	e := newEnv(t)
	mustIcebergTx(t, e, func(ctx context.Context, tx core.IcebergTx) error {
		a, err := tx.CreateAnalyticsBucket(ctx, "a_1")
		if err != nil {
			return err
		}
		if a.Format != "ICEBERG" || a.DeletedAt != nil || !core.IsUUID(a.ID) {
			t.Errorf("bucket = %+v", a)
		}
		if _, err := tx.CreateAnalyticsBucket(ctx, "a_1"); !core.HasCode(err, core.CodeResourceAlreadyExists) {
			t.Errorf("duplicate bucket error = %v", err)
		}
		for _, n := range []string{"ab", "b"} {
			if _, err := tx.CreateAnalyticsBucket(ctx, n); err != nil {
				return err
			}
		}
		// source: src/test/iceberg.test.ts:109
		bs, err := tx.ListAnalyticsBuckets(ctx, core.AnalyticsListOptions{Search: "_", SortColumn: "id"})
		if err != nil || len(bs) != 1 || bs[0].Name != "a_1" {
			t.Errorf("ListAnalyticsBuckets(_) = %v, %v", bs, err)
		}
		// source: src/test/search-filters.test.ts:81
		if bs, err := tx.ListAnalyticsBuckets(ctx, core.AnalyticsListOptions{Search: "%"}); err != nil || len(bs) != 0 {
			t.Errorf("ListAnalyticsBuckets(%%) = %v, %v", bs, err)
		}
		bs, err = tx.ListAnalyticsBuckets(ctx, core.AnalyticsListOptions{Descending: true, Limit: 2, Offset: 1})
		if err != nil || len(bs) != 2 || bs[0].Name != "ab" || bs[1].Name != "a_1" {
			t.Errorf("ListAnalyticsBuckets(desc) = %v, %v", bs, err)
		}
		if _, err := tx.ListAnalyticsBuckets(ctx, core.AnalyticsListOptions{SortColumn: "x"}); err == nil {
			t.Error("bad sort column accepted")
		}

		ns, err := tx.UpsertNamespace(ctx, a.ID, "ns", map[string]string{"k": "1"})
		if err != nil {
			return err
		}
		ns2, err := tx.UpsertNamespace(ctx, a.ID, "ns", map[string]string{"j": "2"})
		if err != nil || ns2.ID != ns.ID || ns2.Properties["k"] != "1" || ns2.Properties["j"] != "2" {
			t.Errorf("merged namespace = %+v, %v", ns2, err)
		}
		if n, err := tx.CountNamespaces(ctx, a.ID); err != nil || n != 1 {
			t.Errorf("CountNamespaces = %d, %v", n, err)
		}
		tb, err := tx.CreateTable(ctx, core.IcebergTable{
			CatalogID: a.ID, NamespaceID: ns.ID, Name: "t", Location: "s3://w--table-s3/t", ShardKey: "w", ShardID: 3,
		})
		if err != nil {
			return err
		}
		if tb.RemoteTableID != "" || tb.ShardID != 3 {
			t.Errorf("table = %+v", tb)
		}
		if _, err := tx.CreateTable(ctx, core.IcebergTable{
			CatalogID: a.ID, NamespaceID: ns.ID, Name: "t", Location: "s3://w--table-s3/u", ShardKey: "w", ShardID: 3,
		}); !core.HasCode(err, core.CodeIcebergAlreadyExists) {
			t.Errorf("duplicate table error = %v", err)
		}
		if found, err := tx.FindTableByLocation(ctx, "s3://w--table-s3/t"); err != nil || found == nil || found.ID != tb.ID {
			t.Errorf("FindTableByLocation = %v, %v", found, err)
		}
		if err := tx.DeleteNamespace(ctx, ns); !core.HasCode(err, core.CodeIcebergResourceNotEmpty) {
			t.Errorf("DeleteNamespace with a table error = %v", err)
		}
		ts, err := tx.ListTables(ctx, ns.ID, "", 10)
		if err != nil || len(ts) != 1 {
			t.Errorf("ListTables = %v, %v", ts, err)
		}

		// A deleted bucket frees its name; its rows stay until it is removed.
		if ok, err := tx.MarkAnalyticsBucketDeleted(ctx, a.ID); err != nil || !ok {
			t.Errorf("MarkAnalyticsBucketDeleted = %v, %v", ok, err)
		}
		if ok, _ := tx.MarkAnalyticsBucketDeleted(ctx, a.ID); ok {
			t.Error("second MarkAnalyticsBucketDeleted reported a change")
		}
		if b, err := tx.FindAnalyticsBucket(ctx, "a_1"); err != nil || b != nil {
			t.Errorf("FindAnalyticsBucket(deleted) = %v, %v", b, err)
		}
		if b, err := tx.FindAnalyticsBucketByID(ctx, a.ID); err != nil || b == nil || b.DeletedAt == nil {
			t.Errorf("FindAnalyticsBucketByID = %v, %v", b, err)
		}
		if b, err := tx.FindAnalyticsBucketByID(ctx, "not-a-uuid"); err != nil || b != nil {
			t.Errorf("FindAnalyticsBucketByID(bad) = %v, %v", b, err)
		}
		if n, err := tx.CountAnalyticsBuckets(ctx); err != nil || n != 2 {
			t.Errorf("CountAnalyticsBuckets = %d, %v", n, err)
		}
		if _, err := tx.CreateAnalyticsBucket(ctx, "a_1"); err != nil {
			t.Errorf("recreate: %v", err)
		}
		if err := tx.DeleteAnalyticsBucket(ctx, a.ID); err != nil {
			return err
		}
		if found, err := tx.FindTableByLocation(ctx, "s3://w--table-s3/t"); err != nil || found != nil {
			t.Errorf("table after bucket removal = %v, %v", found, err)
		}
		return tx.Enqueue(ctx, core.IcebergCatalogDeleteJob{Tenant: "t", CatalogID: a.ID})
	})
}

// A namespace upsert does not deadlock with a table insert holding a key
// share on it.
// source: src/test/iceberg.test.ts:1284
func TestIcebergNamespaceLocks(t *testing.T) {
	e := newEnv(t)
	var cat core.AnalyticsBucket
	var ns core.IcebergNamespace
	mustIcebergTx(t, e, func(ctx context.Context, tx core.IcebergTx) error {
		var err error
		if cat, err = tx.CreateAnalyticsBucket(ctx, "c"); err != nil {
			return err
		}
		ns, err = tx.UpsertNamespace(ctx, cat.ID, "ns", nil)
		return err
	})
	inserted := make(chan struct{})
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		mustIcebergTx(t, e, func(ctx context.Context, tx core.IcebergTx) error {
			if _, err := tx.FindNamespace(ctx, cat.ID, "ns"); err != nil {
				return err
			}
			if _, err := tx.CreateTable(ctx, core.IcebergTable{
				CatalogID: cat.ID, NamespaceID: ns.ID, Name: "t", Location: "s3://x/t", ShardKey: "x", ShardID: 1,
			}); err != nil {
				return err
			}
			close(inserted)
			<-release
			return nil
		})
	})
	<-inserted
	done := make(chan error, 1)
	go func() {
		done <- e.db.Iceberg(t.Context(), func(ctx context.Context, tx core.IcebergTx) error {
			_, err := tx.UpsertNamespace(ctx, cat.ID, "ns", map[string]string{"a": "b"})
			return err
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("namespace upsert blocked behind a table insert")
	}
	close(release)
	wg.Wait()
}
