package store

import (
	"context"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

var _ core.VectorDB = (*DB)(nil)

// Vectors runs fn in a transaction as the service role.
func (d *DB) Vectors(ctx context.Context, fn func(context.Context, core.VectorTx) error) error {
	s := &scoped{db: d, scope: core.Scope{Principal: core.Principal{Role: core.RoleService}}}
	return s.run(ctx, core.RoleService, func(ctx context.Context, tx core.Tx) error {
		return fn(ctx, &vectorTx{v: tx.(*view), ext: d.vecExt})
	})
}

// vectorTx is a core.VectorTx on a service view.
type vectorTx struct {
	v   *view
	ext *vectorExtension
}

func (t *vectorTx) Lock(ctx context.Context, key string) error {
	_, err := t.v.exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key)
	return err
}

func (t *vectorTx) count(ctx context.Context, sql string, args ...any) (int, error) {
	rows, err := collect[struct{ N int }](ctx, t.v, sql, args...)
	if err != nil {
		return 0, err
	}
	return rows[0].N, nil
}

func (t *vectorTx) CountVectorBuckets(ctx context.Context) (int, error) {
	return t.count(ctx, `SELECT count(*) AS n FROM storage.buckets_vectors`)
}

func (t *vectorTx) CreateVectorBucket(ctx context.Context, name string) error {
	return t.v.attempt(ctx, func(v *view) error {
		_, err := v.exec(ctx, `INSERT INTO storage.buckets_vectors (id) VALUES ($1)`, name)
		if constraint(err, codeUniqueViolation) != "" {
			return core.Conflict("vector bucket", name)
		}
		return err
	})
}

type vectorBucketRow struct {
	ID        string    `db:"id"`
	CreatedAt time.Time `db:"created_at"`
}

func (r vectorBucketRow) bucket() core.VectorBucket {
	return core.VectorBucket{Name: r.ID, CreatedAt: r.CreatedAt.UTC()}
}

func (t *vectorTx) FindVectorBucket(ctx context.Context, name string) (*core.VectorBucket, error) {
	r, err := one[vectorBucketRow](ctx, t.v, `SELECT id, created_at FROM storage.buckets_vectors WHERE id = $1`, name)
	if err != nil || r == nil {
		return nil, err
	}
	b := r.bucket()
	return &b, nil
}

// likePrefix returns the LIKE pattern of names that begin with prefix.
func likePrefix(prefix string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix) + "%"
}

func (t *vectorTx) ListVectorBuckets(ctx context.Context, opts core.VectorListOptions) ([]core.VectorBucket, error) {
	rows, err := collect[vectorBucketRow](ctx, t.v, `SELECT id, created_at FROM storage.buckets_vectors
		WHERE id COLLATE "C" LIKE $1 AND id COLLATE "C" > $2
		ORDER BY id COLLATE "C" LIMIT $3`, likePrefix(opts.Prefix), opts.After, opts.Limit+1)
	if err != nil {
		return nil, err
	}
	out := make([]core.VectorBucket, len(rows))
	for i, r := range rows {
		out[i] = r.bucket()
	}
	return out, nil
}

func (t *vectorTx) DeleteVectorBucket(ctx context.Context, name string) error {
	_, err := t.v.exec(ctx, `DELETE FROM storage.buckets_vectors WHERE id = $1`, name)
	return err
}

func (t *vectorTx) CountVectorIndexes(ctx context.Context, bucket string) (int, error) {
	return t.count(ctx, `SELECT count(*) AS n FROM storage.vector_indexes WHERE bucket_id = $1`, bucket)
}

type vectorIndexRow struct {
	ID            string    `db:"id"`
	BucketID      string    `db:"bucket_id"`
	Name          string    `db:"name"`
	DataType      string    `db:"data_type"`
	Dimension     int       `db:"dimension"`
	Metric        string    `db:"distance_metric"`
	NonFilterable []string  `db:"non_filterable_metadata_keys"`
	CreatedAt     time.Time `db:"created_at"`
}

func (r vectorIndexRow) index() core.VectorIndex {
	return core.VectorIndex{
		ID: r.ID, Bucket: r.BucketID, Name: r.Name, CreatedAt: r.CreatedAt.UTC(),
		Config: vector.IndexConfig{
			DataType: vector.DataType(r.DataType), Dimension: r.Dimension,
			DistanceMetric: vector.DistanceMetric(r.Metric), NonFilterableKeys: r.NonFilterable,
		},
	}
}

const vectorIndexColumns = `id::text, bucket_id, name, data_type, dimension, distance_metric,
	non_filterable_metadata_keys, created_at`

func (t *vectorTx) CreateVectorIndex(ctx context.Context, idx core.VectorIndex) (core.VectorIndex, error) {
	var out core.VectorIndex
	err := t.v.attempt(ctx, func(v *view) error {
		c := idx.Config
		r, err := one[vectorIndexRow](ctx, v, `INSERT INTO storage.vector_indexes
			(bucket_id, name, data_type, dimension, distance_metric, non_filterable_metadata_keys)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING `+vectorIndexColumns,
			idx.Bucket, idx.Name, string(c.DataType), c.Dimension, string(c.DistanceMetric), c.NonFilterableKeys)
		if constraint(err, codeUniqueViolation) != "" {
			return core.Conflict("vector index", idx.Name)
		}
		if err != nil {
			return err
		}
		if r == nil {
			return core.DatabaseError("insert of vector index " + idx.Name + " returned no row")
		}
		out = r.index()
		return nil
	})
	return out, err
}

func (t *vectorTx) FindVectorIndex(ctx context.Context, bucket, name string) (*core.VectorIndex, error) {
	r, err := one[vectorIndexRow](ctx, t.v, `SELECT `+vectorIndexColumns+`
		FROM storage.vector_indexes WHERE bucket_id = $1 AND name = $2`, bucket, name)
	if err != nil || r == nil {
		return nil, err
	}
	idx := r.index()
	return &idx, nil
}

func (t *vectorTx) ListVectorIndexes(ctx context.Context, bucket string, opts core.VectorListOptions) ([]core.VectorIndex, error) {
	rows, err := collect[vectorIndexRow](ctx, t.v, `SELECT `+vectorIndexColumns+`
		FROM storage.vector_indexes
		WHERE bucket_id = $1 AND name LIKE $2 AND name > $3
		ORDER BY name LIMIT $4`, bucket, likePrefix(opts.Prefix), opts.After, opts.Limit+1)
	if err != nil {
		return nil, err
	}
	out := make([]core.VectorIndex, len(rows))
	for i, r := range rows {
		out[i] = r.index()
	}
	return out, nil
}

func (t *vectorTx) DeleteVectorIndex(ctx context.Context, bucket, name string) error {
	_, err := t.v.exec(ctx, `DELETE FROM storage.vector_indexes WHERE bucket_id = $1 AND name = $2`, bucket, name)
	return err
}

func (t *vectorTx) PGVector() core.VectorEngine { return pgvector{v: t.v, ext: t.ext} }
