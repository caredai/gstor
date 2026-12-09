package storage

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/vector"
)

// Vector quota defaults of a single-tenant server.
const (
	DefaultVectorMaxBuckets = 10
	DefaultVectorMaxIndexes = 20
)

// Lock keys of vector metadata.
const (
	vectorBucketCountLock = "vector:global:__vector_bucket_count__"
	vectorBucketLock      = "vector:bucket:"
)

// VectorConfig configures the vector service of one tenant.
type VectorConfig struct {
	Tenant string
	DB     core.VectorDB
	// Engine keeps the vectors, such as S3 Vectors. Nil keeps them in the
	// tenant database with pgvector, in the metadata's transactions.
	Engine  core.VectorEngine
	Sharder core.Sharder
	// MaxBuckets bounds the tenant's vector buckets, MaxIndexes the
	// indexes of each bucket.
	MaxBuckets int
	MaxIndexes int
	Logger     *slog.Logger
}

// Vectors runs the vector bucket use cases of one tenant.
type Vectors struct {
	cfg VectorConfig
}

// NewVectors returns the vector service.
func NewVectors(cfg VectorConfig) *Vectors {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	return &Vectors{cfg: cfg}
}

// limits returns the engine limits, the pgvector ones without an engine.
func (v *Vectors) limits() (maxDimension, maxTopK int) {
	if v.cfg.Engine == nil {
		return PGVectorMaxDimension, PGVectorMaxTopK
	}
	return v.cfg.Engine.MaxDimension(), v.cfg.Engine.MaxTopK()
}

// The limits of pgvector: HNSW indexes take halfvec up to 4000 dimensions.
const (
	PGVectorMaxDimension = 4000
	PGVectorMaxTopK      = 100
)

func (v *Vectors) resource(bucket, index string) core.ShardResource {
	return core.ShardResource{Kind: core.ShardVector, Tenant: v.cfg.Tenant, Bucket: bucket, Name: index}
}

func (v *Vectors) physical(shard core.Shard, index string) core.PhysicalIndex {
	return core.PhysicalIndex{Bucket: shard.Key, Index: v.cfg.Tenant + "-" + index}
}

func bucketNotFound(name string) error { return core.NotFound("vector bucket", name) }
func indexNotFound(name string) error  { return core.NotFound("vector index", name) }

// CreateBucket creates a vector bucket. Vector buckets are logical: the
// engine is not involved.
func (v *Vectors) CreateBucket(ctx context.Context, name string) error {
	if err := vector.ValidateBucketName(name); err != nil {
		return core.VectorError(err)
	}
	return v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		if err := tx.Lock(ctx, vectorBucketCountLock); err != nil {
			return err
		}
		n, err := tx.CountVectorBuckets(ctx)
		if err != nil {
			return err
		}
		if n >= v.cfg.MaxBuckets {
			b, err := tx.FindVectorBucket(ctx, name)
			if err != nil {
				return err
			}
			if b != nil {
				return core.Conflict("vector bucket", name)
			}
			return core.VectorMaxBucketsExceeded(v.cfg.MaxBuckets)
		}
		return tx.CreateVectorBucket(ctx, name)
	})
}

// GetBucket returns a vector bucket.
func (v *Vectors) GetBucket(ctx context.Context, name string) (core.VectorBucket, error) {
	if err := vector.ValidateBucketName(name); err != nil {
		return core.VectorBucket{}, core.VectorError(err)
	}
	var b *core.VectorBucket
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		var err error
		b, err = tx.FindVectorBucket(ctx, name)
		return err
	})
	if err != nil {
		return core.VectorBucket{}, err
	}
	if b == nil {
		return core.VectorBucket{}, bucketNotFound(name)
	}
	return *b, nil
}

// pageLimit bounds a page of buckets or indexes.
func pageLimit(n int) int {
	if n <= 0 || n > vector.MaxListBuckets {
		return vector.MaxListBuckets
	}
	return n
}

// ListBuckets returns a page of vector buckets and the token of the next.
func (v *Vectors) ListBuckets(ctx context.Context, opts core.VectorListOptions) ([]core.VectorBucket, string, error) {
	opts.Limit = pageLimit(opts.Limit)
	var bs []core.VectorBucket
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		var err error
		bs, err = tx.ListVectorBuckets(ctx, opts)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if len(bs) > opts.Limit {
		bs = bs[:opts.Limit]
		return bs, bs[len(bs)-1].Name, nil
	}
	return bs, "", nil
}

// DeleteBucket deletes an empty vector bucket.
func (v *Vectors) DeleteBucket(ctx context.Context, name string) error {
	if err := vector.ValidateBucketName(name); err != nil {
		return core.VectorError(err)
	}
	return v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		if err := tx.Lock(ctx, vectorBucketLock+name); err != nil {
			return err
		}
		if err := tx.Lock(ctx, vectorBucketCountLock); err != nil {
			return err
		}
		b, err := tx.FindVectorBucket(ctx, name)
		if err != nil {
			return err
		}
		if b == nil {
			return bucketNotFound(name)
		}
		idx, err := tx.ListVectorIndexes(ctx, name, core.VectorListOptions{Limit: 1})
		if err != nil {
			return err
		}
		if len(idx) > 0 {
			return core.VectorBucketNotEmpty(name)
		}
		return tx.DeleteVectorBucket(ctx, name)
	})
}

// lockBucket locks a bucket and checks that it exists.
func lockBucket(ctx context.Context, tx core.VectorTx, name string) error {
	if err := tx.Lock(ctx, vectorBucketLock+name); err != nil {
		return err
	}
	b, err := tx.FindVectorBucket(ctx, name)
	if err != nil {
		return err
	}
	if b == nil {
		return bucketNotFound(name)
	}
	return nil
}

// insertIndex checks the quota and inserts the index's row.
func (v *Vectors) insertIndex(ctx context.Context, tx core.VectorTx, idx core.VectorIndex) (core.VectorIndex, error) {
	if err := lockBucket(ctx, tx, idx.Bucket); err != nil {
		return core.VectorIndex{}, err
	}
	n, err := tx.CountVectorIndexes(ctx, idx.Bucket)
	if err != nil {
		return core.VectorIndex{}, err
	}
	if n >= v.cfg.MaxIndexes {
		cur, err := tx.FindVectorIndex(ctx, idx.Bucket, idx.Name)
		if err != nil {
			return core.VectorIndex{}, err
		}
		if cur != nil {
			return core.VectorIndex{}, core.Conflict("vector index", idx.Name)
		}
		return core.VectorIndex{}, core.VectorMaxIndexesExceeded(v.cfg.MaxIndexes)
	}
	return tx.CreateVectorIndex(ctx, idx)
}

// CreateIndex creates an index: its row, its shard slot and the engine's
// index. An index the engine already has is adopted.
func (v *Vectors) CreateIndex(ctx context.Context, idx core.VectorIndex) error {
	if err := vector.ValidateBucketName(idx.Bucket); err != nil {
		return core.VectorError(err)
	}
	if err := vector.ValidateIndexName(idx.Name); err != nil {
		return core.VectorError(err)
	}
	maxDim, _ := v.limits()
	if err := idx.Config.Validate(maxDim); err != nil {
		return core.VectorError(err)
	}
	if v.cfg.Engine == nil {
		return v.createIndexInTx(ctx, idx)
	}
	return v.createIndex(ctx, idx)
}

// createIndexInTx creates the index in one transaction, the engine's
// included: a failure leaves nothing behind but the reservation.
func (v *Vectors) createIndexInTx(ctx context.Context, idx core.VectorIndex) error {
	res := v.resource(idx.Bucket, idx.Name)
	var reservation *core.Reservation
	confirmed := false
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		if _, err := v.insertIndex(ctx, tx, idx); err != nil {
			return err
		}
		r, err := v.cfg.Sharder.Reserve(ctx, res)
		if err != nil {
			return err
		}
		reservation = &r
		err = tx.PGVector().CreateIndex(ctx, v.physical(r.Shard, idx.Name), idx.Config)
		if err != nil && !core.HasCode(err, core.CodeConflictException) {
			return err
		}
		if err := v.cfg.Sharder.Confirm(ctx, r.ID, res); err != nil {
			return err
		}
		confirmed = true
		return nil
	})
	if err != nil && reservation != nil && !confirmed {
		if cerr := v.cfg.Sharder.Cancel(context.WithoutCancel(ctx), reservation.ID); cerr != nil {
			v.cfg.Logger.WarnContext(ctx, "vector: cancel reservation", "tenant", v.cfg.Tenant, "index", idx.Name, "error", cerr)
		}
	}
	return err
}

// createIndex commits the row and the reservation, then creates the
// engine's index and confirms the slot; a failure is cleaned up.
func (v *Vectors) createIndex(ctx context.Context, idx core.VectorIndex) error {
	res := v.resource(idx.Bucket, idx.Name)
	var (
		created     core.VectorIndex
		reservation core.Reservation
	)
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		var err error
		if created, err = v.insertIndex(ctx, tx, idx); err != nil {
			return err
		}
		reservation, err = v.cfg.Sharder.Reserve(ctx, res)
		return err
	})
	if err != nil {
		return err
	}
	at := v.physical(reservation.Shard, idx.Name)
	adopted := false
	err = v.cfg.Engine.CreateIndex(ctx, at, idx.Config)
	if core.HasCode(err, core.CodeConflictException) {
		adopted, err = true, nil
	}
	if err == nil {
		if err = v.cfg.Sharder.Confirm(ctx, reservation.ID, res); err == nil {
			return nil
		}
	}
	if cerr := v.cleanupIndex(context.WithoutCancel(ctx), created, reservation, !adopted); cerr != nil {
		v.cfg.Logger.WarnContext(ctx, "vector: clean up failed index creation", "tenant", v.cfg.Tenant, "index", idx.Name, "error", cerr)
	}
	return err
}

// cleanupIndex undoes a committed index creation: its row unless the index
// was recreated meanwhile, the engine's index when this creation made it,
// then the slot, so that the slot is not reused while the engine's index
// exists.
func (v *Vectors) cleanupIndex(ctx context.Context, created core.VectorIndex, r core.Reservation, physical bool) error {
	res := v.resource(created.Bucket, created.Name)
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		if err := tx.Lock(ctx, vectorBucketLock+created.Bucket); err != nil {
			return err
		}
		cur, err := tx.FindVectorIndex(ctx, created.Bucket, created.Name)
		if err != nil {
			return err
		}
		if cur != nil && cur.ID != created.ID {
			// Deleted and created again meanwhile: the index is not ours.
			return nil
		}
		if cur != nil {
			if err := tx.DeleteVectorIndex(ctx, created.Bucket, created.Name); err != nil {
				return err
			}
		}
		if physical {
			if err := v.cfg.Engine.DeleteIndex(ctx, v.physical(r.Shard, created.Name)); err != nil && !core.HasCode(err, core.CodeNotFoundException) {
				return err
			}
		}
		return v.cfg.Sharder.Free(ctx, r.Shard.ID, res)
	})
	return errors.Join(err, v.cfg.Sharder.Cancel(ctx, r.ID))
}

// GetIndex returns an index.
func (v *Vectors) GetIndex(ctx context.Context, bucket, name string) (core.VectorIndex, error) {
	if err := validateIndexRef(bucket, name); err != nil {
		return core.VectorIndex{}, err
	}
	var idx *core.VectorIndex
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		var err error
		idx, err = tx.FindVectorIndex(ctx, bucket, name)
		return err
	})
	if err != nil {
		return core.VectorIndex{}, err
	}
	if idx == nil {
		return core.VectorIndex{}, indexNotFound(name)
	}
	return *idx, nil
}

func validateIndexRef(bucket, index string) error {
	if err := vector.ValidateBucketName(bucket); err != nil {
		return core.VectorError(err)
	}
	return core.VectorError(vector.ValidateIndexName(index))
}

// ListIndexes returns a page of a bucket's indexes and the token of the
// next.
func (v *Vectors) ListIndexes(ctx context.Context, bucket string, opts core.VectorListOptions) ([]core.VectorIndex, string, error) {
	if err := vector.ValidateBucketName(bucket); err != nil {
		return nil, "", core.VectorError(err)
	}
	opts.Limit = pageLimit(opts.Limit)
	var idx []core.VectorIndex
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		b, err := tx.FindVectorBucket(ctx, bucket)
		if err != nil {
			return err
		}
		if b == nil {
			return bucketNotFound(bucket)
		}
		idx, err = tx.ListVectorIndexes(ctx, bucket, opts)
		return err
	})
	if err != nil {
		return nil, "", err
	}
	if len(idx) > opts.Limit {
		idx = idx[:opts.Limit]
		return idx, idx[len(idx)-1].Name, nil
	}
	return idx, "", nil
}

// DeleteIndex deletes an index: its row, the engine's index and its slot,
// in that order inside one transaction, so that a failure leaves the row
// for a retry.
func (v *Vectors) DeleteIndex(ctx context.Context, bucket, name string) error {
	if err := validateIndexRef(bucket, name); err != nil {
		return err
	}
	res := v.resource(bucket, name)
	return v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		if err := tx.Lock(ctx, vectorBucketLock+bucket); err != nil {
			return err
		}
		idx, err := tx.FindVectorIndex(ctx, bucket, name)
		if err != nil {
			return err
		}
		if idx == nil {
			return indexNotFound(name)
		}
		shard, err := v.cfg.Sharder.Find(ctx, res)
		if err != nil {
			return err
		}
		if shard == nil {
			return core.NoAvailableShard()
		}
		if err := tx.DeleteVectorIndex(ctx, bucket, name); err != nil {
			return err
		}
		if err := v.engine(tx).DeleteIndex(ctx, v.physical(*shard, name)); err != nil && !core.HasCode(err, core.CodeNotFoundException) {
			return err
		}
		return v.cfg.Sharder.Free(ctx, shard.ID, res)
	})
}

func (v *Vectors) engine(tx core.VectorTx) core.VectorEngine {
	if v.cfg.Engine == nil {
		return tx.PGVector()
	}
	return v.cfg.Engine
}

// withIndex finds an index and its shard and runs fn with its engine: for
// pgvector inside the transaction, for other engines after it.
func (v *Vectors) withIndex(ctx context.Context, bucket, name string, fn func(ctx context.Context, idx core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error) error {
	var (
		idx core.VectorIndex
		at  core.PhysicalIndex
	)
	err := v.cfg.DB.Vectors(ctx, func(ctx context.Context, tx core.VectorTx) error {
		found, err := tx.FindVectorIndex(ctx, bucket, name)
		if err != nil {
			return err
		}
		if found == nil {
			return indexNotFound(name)
		}
		shard, err := v.cfg.Sharder.Find(ctx, v.resource(bucket, name))
		if err != nil {
			return err
		}
		if shard == nil {
			return core.NoAvailableShard()
		}
		idx, at = *found, v.physical(*shard, name)
		if v.cfg.Engine == nil {
			return fn(ctx, idx, at, tx.PGVector())
		}
		return nil
	})
	if err != nil || v.cfg.Engine == nil {
		return err
	}
	return fn(ctx, idx, at, v.cfg.Engine)
}

// PutVectors inserts or replaces vectors.
func (v *Vectors) PutVectors(ctx context.Context, bucket, index string, vectors []vector.Vector) error {
	if err := validateIndexRef(bucket, index); err != nil {
		return err
	}
	if len(vectors) < 1 || len(vectors) > vector.MaxPutVectors {
		return core.InvalidParameter("vectors", fmt.Sprintf("vectors must contain between 1 and %d entries", vector.MaxPutVectors))
	}
	return v.withIndex(ctx, bucket, index, func(ctx context.Context, idx core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error {
		if err := vector.ValidatePut(vectors, idx.Config); err != nil {
			return core.VectorError(err)
		}
		return e.PutVectors(ctx, at, vectors)
	})
}

// GetVectors returns the vectors of keys that exist.
func (v *Vectors) GetVectors(ctx context.Context, bucket, index string, keys []string, data, metadata bool) ([]vector.Vector, error) {
	if err := validateIndexRef(bucket, index); err != nil {
		return nil, err
	}
	if err := vector.ValidateKeys(keys, vector.MaxGetKeys); err != nil {
		return nil, core.VectorError(err)
	}
	var out []vector.Vector
	err := v.withIndex(ctx, bucket, index, func(ctx context.Context, _ core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error {
		var err error
		out, err = e.GetVectors(ctx, at, keys, data, metadata)
		return err
	})
	return out, err
}

// ListVectors returns a page of an index's vectors.
func (v *Vectors) ListVectors(ctx context.Context, bucket, index string, q core.VectorListQuery) (core.VectorPage, error) {
	if err := validateIndexRef(bucket, index); err != nil {
		return core.VectorPage{}, err
	}
	if q.Limit == 0 {
		q.Limit = vector.DefaultListResults
	}
	if q.Limit < 1 || q.Limit > vector.MaxListResults {
		return core.VectorPage{}, core.InvalidParameter("maxResults", fmt.Sprintf("maxResults must be an integer in [1, %d], got: %d", vector.MaxListResults, q.Limit))
	}
	if err := vector.ListSegment(q.SegmentCount, q.SegmentIndex); err != nil {
		return core.VectorPage{}, core.VectorError(err)
	}
	var page core.VectorPage
	err := v.withIndex(ctx, bucket, index, func(ctx context.Context, _ core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error {
		var err error
		page, err = e.ListVectors(ctx, at, q)
		return err
	})
	return page, err
}

// QueryVectors returns the nearest vectors to q.Vector that match the
// filter.
func (v *Vectors) QueryVectors(ctx context.Context, bucket, index string, q core.VectorQuery) (core.VectorQueryResult, error) {
	if err := validateIndexRef(bucket, index); err != nil {
		return core.VectorQueryResult{}, err
	}
	_, maxTopK := v.limits()
	if q.TopK < 1 || q.TopK > maxTopK {
		return core.VectorQueryResult{}, core.InvalidParameter("topK", fmt.Sprintf("topK must be an integer in [1, %d], got: %d", maxTopK, q.TopK))
	}
	if len(q.Vector) == 0 {
		return core.VectorQueryResult{}, core.MissingParameter("queryVector.float32")
	}
	if q.NextToken != "" && v.cfg.Engine == nil {
		return core.VectorQueryResult{}, core.InvalidParameter("nextToken", "QueryVectors pagination is not supported by the pgvector backend")
	}
	if len(q.NextToken) > vector.MaxQueryNextToken {
		return core.VectorQueryResult{}, core.InvalidParameter("nextToken", fmt.Sprintf("nextToken must be at most %d characters", vector.MaxQueryNextToken))
	}
	if len(q.RawFilter) > 0 {
		f, err := vector.ParseFilter(q.RawFilter)
		if err != nil {
			return core.VectorQueryResult{}, core.VectorError(err)
		}
		q.Filter = &f
	}
	var out core.VectorQueryResult
	err := v.withIndex(ctx, bucket, index, func(ctx context.Context, idx core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error {
		if len(q.Vector) != idx.Config.Dimension {
			return core.InvalidParameter("queryVector.float32", fmt.Sprintf("The query vector has %d dimensions, the index %d", len(q.Vector), idx.Config.Dimension))
		}
		if q.Filter != nil {
			for _, k := range q.Filter.Keys() {
				if slices.Contains(idx.Config.NonFilterableKeys, k) {
					return core.InvalidParameter("filter", fmt.Sprintf("Metadata key %q is configured as non-filterable", k))
				}
			}
		}
		q.Metric = idx.Config.DistanceMetric
		var err error
		out, err = e.QueryVectors(ctx, at, q)
		return err
	})
	return out, err
}

// DeleteVectors deletes vectors; unknown keys are ignored.
func (v *Vectors) DeleteVectors(ctx context.Context, bucket, index string, keys []string) error {
	if err := validateIndexRef(bucket, index); err != nil {
		return err
	}
	if err := vector.ValidateKeys(keys, vector.MaxDeleteKeys); err != nil {
		return core.VectorError(err)
	}
	return v.withIndex(ctx, bucket, index, func(ctx context.Context, _ core.VectorIndex, at core.PhysicalIndex, e core.VectorEngine) error {
		return e.DeleteVectors(ctx, at, keys)
	})
}
