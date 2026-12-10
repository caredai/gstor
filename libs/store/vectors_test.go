package store_test

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

func vectorTx(t *testing.T, e *env, fn func(ctx context.Context, tx core.VectorTx) error) error {
	t.Helper()
	return e.db.Vectors(t.Context(), fn)
}

func mustVectorTx(t *testing.T, e *env, fn func(ctx context.Context, tx core.VectorTx) error) {
	t.Helper()
	if err := vectorTx(t, e, fn); err != nil {
		t.Fatal(err)
	}
}

// source: src/test/vector-pg-store.test.ts:66
func TestVectorMetadata(t *testing.T) {
	e := newEnv(t)
	cfg := vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 3, DistanceMetric: vector.Cosine, NonFilterableKeys: []string{"body"}}
	mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
		for _, name := range []string{"a_b", "a%c", "axb", "b"} {
			if err := tx.CreateVectorBucket(ctx, name); err != nil {
				return err
			}
		}
		if err := tx.CreateVectorBucket(ctx, "b"); !core.HasCode(err, core.CodeConflictException) {
			t.Errorf("duplicate bucket error = %v", err)
		}
		if err := tx.Lock(ctx, "vector:bucket:b"); err != nil {
			return err
		}
		n, err := tx.CountVectorBuckets(ctx)
		if err != nil || n != 4 {
			t.Errorf("CountVectorBuckets = %d, %v", n, err)
		}
		// source: src/test/vectors.test.ts:1017
		bs, err := tx.ListVectorBuckets(ctx, core.VectorListOptions{Prefix: "a_", Limit: 10})
		if err != nil || len(bs) != 1 || bs[0].Name != "a_b" {
			t.Errorf("ListVectorBuckets(a_) = %v, %v", bs, err)
		}
		bs, err = tx.ListVectorBuckets(ctx, core.VectorListOptions{After: "a_b", Limit: 1})
		if err != nil || len(bs) != 2 || bs[0].Name != "axb" {
			t.Errorf("ListVectorBuckets(after a_b) = %v, %v", bs, err)
		}
		created, err := tx.CreateVectorIndex(ctx, core.VectorIndex{Bucket: "b", Name: "idx", Config: cfg})
		if err != nil {
			return err
		}
		if _, err := tx.CreateVectorIndex(ctx, core.VectorIndex{Bucket: "b", Name: "idx", Config: cfg}); !core.HasCode(err, core.CodeConflictException) {
			t.Errorf("duplicate index error = %v", err)
		}
		got, err := tx.FindVectorIndex(ctx, "b", "idx")
		if err != nil || got == nil || got.ID != created.ID || !slices.Equal(got.Config.NonFilterableKeys, []string{"body"}) || got.Config.DistanceMetric != vector.Cosine {
			t.Errorf("FindVectorIndex = %+v, %v", got, err)
		}
		if n, err := tx.CountVectorIndexes(ctx, "b"); err != nil || n != 1 {
			t.Errorf("CountVectorIndexes = %d, %v", n, err)
		}
		if idx, err := tx.ListVectorIndexes(ctx, "b", core.VectorListOptions{Prefix: "i", Limit: 5}); err != nil || len(idx) != 1 {
			t.Errorf("ListVectorIndexes = %v, %v", idx, err)
		}
		if err := tx.DeleteVectorIndex(ctx, "b", "idx"); err != nil {
			return err
		}
		if got, err := tx.FindVectorIndex(ctx, "b", "idx"); err != nil || got != nil {
			t.Errorf("FindVectorIndex after delete = %v, %v", got, err)
		}
		if err := tx.DeleteVectorBucket(ctx, "b"); err != nil {
			return err
		}
		b, err := tx.FindVectorBucket(ctx, "b")
		if err != nil || b != nil {
			t.Errorf("FindVectorBucket after delete = %v, %v", b, err)
		}
		return nil
	})
}

func pg(tx core.VectorTx) core.VectorEngine { return tx.PGVector() }

// source: src/test/pgvector-adapter.test.ts:1827
func TestPGVectorLifecycle(t *testing.T) {
	e := newEnv(t)
	at := core.PhysicalIndex{Bucket: "pgvector__b", Index: "tenant-idx"}
	cfg := vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 2, DistanceMetric: vector.Cosine}
	mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
		if err := pg(tx).CreateIndex(ctx, at, cfg); err != nil {
			return err
		}
		// source: src/test/vectors-pgvector.test.ts:107
		if err := pg(tx).CreateIndex(ctx, at, cfg); !core.HasCode(err, core.CodeConflictException) {
			t.Errorf("second CreateIndex error = %v", err)
		}
		md := func(s string) map[string]any {
			var m map[string]any
			if err := json.Unmarshal([]byte(s), &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
		return pg(tx).PutVectors(ctx, at, []vector.Vector{
			{Key: "a", Data: []float32{1, 0}, Metadata: md(`{"genre":"doc","year":2020,"tags":["x","y"]}`)},
			{Key: "b", Data: []float32{0, 1}, Metadata: md(`{"genre":"film","year":1999}`)},
			{Key: "c", Data: []float32{1, 1}, Metadata: md(`{"genre":"doc","year":"2020"}`)},
		})
	})
	query := func(filter string, topK int) []string {
		t.Helper()
		var keys []string
		mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
			q := core.VectorQuery{Vector: []float32{1, 0.1}, TopK: topK, Metric: vector.Cosine, ReturnDistance: true, ReturnMetadata: true}
			if filter != "" {
				f, err := vector.ParseFilter([]byte(filter))
				if err != nil {
					return err
				}
				q.Filter = &f
			}
			res, err := pg(tx).QueryVectors(ctx, at, q)
			if err != nil {
				return err
			}
			for _, m := range res.Vectors {
				if m.Distance == "" || m.Metadata == nil {
					t.Errorf("match %s without distance or metadata", m.Key)
				}
				keys = append(keys, m.Key)
			}
			return nil
		})
		return keys
	}
	tests := []struct {
		filter string
		topK   int
		want   []string
	}{
		{"", 3, []string{"a", "c", "b"}},
		{"", 1, []string{"a"}},
		{`{"genre":"doc"}`, 3, []string{"a", "c"}},
		// source: src/test/pgvector-adapter.test.ts:2013
		{`{"year":2020}`, 3, []string{"a"}},
		{`{"year":{"$gte":2000}}`, 3, []string{"a"}},
		{`{"tags":"y"}`, 3, []string{"a"}},
		{`{"tags":{"$nin":["y"]}}`, 3, nil},
		{`{"tags":{"$exists":false}}`, 3, []string{"c", "b"}},
		{`{"$or":[{"genre":"film"},{"year":"2020"}]}`, 3, []string{"c", "b"}},
		{`{"genre":{"$in":["film","x"]}}`, 3, []string{"b"}},
	}
	for _, tt := range tests {
		if got := query(tt.filter, tt.topK); !slices.Equal(got, tt.want) {
			t.Errorf("query(%s, %d) = %v, want = %v", tt.filter, tt.topK, got, tt.want)
		}
	}
	mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
		got, err := pg(tx).GetVectors(ctx, at, []string{"b", "a", "zz"}, true, true)
		if err != nil {
			return err
		}
		if len(got) != 2 || got[0].Key != "a" || !slices.Equal(got[0].Data, []float32{1, 0}) || got[0].Metadata["year"] != json.Number("2020") {
			t.Errorf("GetVectors = %+v", got)
		}
		got, err = pg(tx).GetVectors(ctx, at, []string{"a"}, false, false)
		if err != nil || len(got) != 1 || got[0].Data != nil || got[0].Metadata != nil {
			t.Errorf("GetVectors without data = %+v, %v", got, err)
		}
		// source: src/test/vectors-pgvector.test.ts:300
		page, err := pg(tx).ListVectors(ctx, at, core.VectorListQuery{Limit: 2})
		if err != nil || len(page.Vectors) != 2 || page.NextToken != "b" {
			t.Errorf("ListVectors = %+v, %v", page, err)
		}
		page, err = pg(tx).ListVectors(ctx, at, core.VectorListQuery{Limit: 2, After: page.NextToken})
		if err != nil || len(page.Vectors) != 1 || page.Vectors[0].Key != "c" || page.NextToken != "" {
			t.Errorf("ListVectors page 2 = %+v, %v", page, err)
		}
		// source: src/test/vectors-pgvector.test.ts:340
		var all []string
		for i := range 3 {
			n, idx := 3, i
			page, err := pg(tx).ListVectors(ctx, at, core.VectorListQuery{Limit: 10, SegmentCount: &n, SegmentIndex: &idx})
			if err != nil {
				return err
			}
			for _, v := range page.Vectors {
				all = append(all, v.Key)
			}
		}
		slices.Sort(all)
		if !slices.Equal(all, []string{"a", "b", "c"}) {
			t.Errorf("segments cover %v", all)
		}
		if err := pg(tx).DeleteVectors(ctx, at, []string{"a", "zz"}); err != nil {
			return err
		}
		// Dimension mismatch is the caller's error.
		err = pg(tx).PutVectors(ctx, at, []vector.Vector{{Key: "d", Data: []float32{1, 2, 3}}})
		if !core.HasCode(err, core.CodeInvalidParameter) {
			t.Errorf("PutVectors with 3 dimensions error = %v", err)
		}
		got, err = pg(tx).GetVectors(ctx, at, []string{"a", "b"}, false, false)
		if err != nil || len(got) != 1 {
			t.Errorf("GetVectors after delete = %+v, %v", got, err)
		}
		// source: src/test/pgvector-adapter.test.ts:2286
		if err := pg(tx).DeleteIndex(ctx, at); err != nil {
			return err
		}
		if err := pg(tx).DeleteIndex(ctx, at); err != nil {
			t.Errorf("second DeleteIndex = %v", err)
		}
		// source: src/test/pgvector-adapter.test.ts:2274
		_, err = pg(tx).GetVectors(ctx, at, []string{"a"}, false, false)
		if !core.HasCode(err, core.CodeNotFoundException) {
			t.Errorf("GetVectors of a dropped index error = %v", err)
		}
		return nil
	})
}

// source: src/test/pgvector-adapter.test.ts:2078
func TestPGVectorEuclidean(t *testing.T) {
	e := newEnv(t)
	at := core.PhysicalIndex{Bucket: "pgvector__b", Index: "tenant-l2"}
	mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
		if err := pg(tx).CreateIndex(ctx, at, vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 2, DistanceMetric: vector.Euclidean}); err != nil {
			return err
		}
		if err := pg(tx).PutVectors(ctx, at, []vector.Vector{
			{Key: "far", Data: []float32{10, 10}}, {Key: "near", Data: []float32{2, 2}}, {Key: "same-direction", Data: []float32{100, 100}},
		}); err != nil {
			return err
		}
		res, err := pg(tx).QueryVectors(ctx, at, core.VectorQuery{Vector: []float32{1, 1}, TopK: 3, Metric: vector.Euclidean, ReturnDistance: true})
		if err != nil {
			return err
		}
		var keys []string
		for _, m := range res.Vectors {
			keys = append(keys, m.Key)
		}
		if !slices.Equal(keys, []string{"near", "far", "same-direction"}) || res.Vectors[0].Distance != json.Number("1.4142135623730951") {
			t.Errorf("QueryVectors = %+v", res)
		}
		if res.Vectors[0].Metadata != nil {
			t.Errorf("metadata returned unasked: %v", res.Vectors[0].Metadata)
		}
		return nil
	})
}

// The vector extension may live outside the search path, as Supabase
// installs it in the extensions schema.
func TestPGVectorExtensionSchema(t *testing.T) {
	e := newEnv(t)
	if _, err := e.pool.Exec(t.Context(), `CREATE SCHEMA extensions;
		GRANT USAGE ON SCHEMA extensions TO service_role;
		ALTER EXTENSION vector SET SCHEMA extensions`); err != nil {
		t.Fatal(err)
	}
	for _, m := range []vector.DistanceMetric{vector.Cosine, vector.Euclidean} {
		at := core.PhysicalIndex{Bucket: "pgvector__b", Index: "ext-" + string(m)}
		mustVectorTx(t, e, func(ctx context.Context, tx core.VectorTx) error {
			if err := pg(tx).CreateIndex(ctx, at, vector.IndexConfig{DataType: vector.DataTypeFloat32, Dimension: 2, DistanceMetric: m}); err != nil {
				return err
			}
			if err := pg(tx).PutVectors(ctx, at, []vector.Vector{{Key: "a", Data: []float32{1, 0}}, {Key: "b", Data: []float32{0, 1}}}); err != nil {
				return err
			}
			res, err := pg(tx).QueryVectors(ctx, at, core.VectorQuery{Vector: []float32{1, 0.1}, TopK: 1, Metric: m})
			if err != nil {
				return err
			}
			if len(res.Vectors) != 1 || res.Vectors[0].Key != "a" {
				t.Errorf("%s: QueryVectors = %+v, want = a", m, res)
			}
			return nil
		})
	}
}
