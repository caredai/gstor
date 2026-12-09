package storage

import (
	"context"

	"github.com/caredai/gstor/libs/core"
)

// FixedShard places every resource on one shard: a deployment with a single
// engine bucket or warehouse. Reservations are implicit.
type FixedShard struct {
	Key string
}

var _ core.Sharder = FixedShard{}

func (f FixedShard) shard() core.Shard { return core.Shard{ID: 1, Key: f.Key} }

// Reserve returns the shard.
func (f FixedShard) Reserve(context.Context, core.ShardResource) (core.Reservation, error) {
	return core.Reservation{Shard: f.shard()}, nil
}

// Confirm does nothing.
func (FixedShard) Confirm(context.Context, string, core.ShardResource) error { return nil }

// Cancel does nothing.
func (FixedShard) Cancel(context.Context, string) error { return nil }

// Free does nothing.
func (FixedShard) Free(context.Context, int64, core.ShardResource) error { return nil }

// Find returns the shard.
func (f FixedShard) Find(context.Context, core.ShardResource) (*core.Shard, error) {
	s := f.shard()
	return &s, nil
}

// BucketShard places each logical bucket on a shard of its own, keyed by
// Prefix and the bucket name: the layout of pgvector, whose tables are
// named after the shard key. Reservations are implicit.
type BucketShard struct {
	Prefix string
}

var _ core.Sharder = BucketShard{}

// PGVectorShardPrefix is the shard key prefix of pgvector indexes.
const PGVectorShardPrefix = "pgvector__"

func (b BucketShard) shard(r core.ShardResource) core.Shard {
	return core.Shard{ID: 1, Key: b.Prefix + r.Bucket}
}

// Reserve returns the bucket's shard.
func (b BucketShard) Reserve(_ context.Context, r core.ShardResource) (core.Reservation, error) {
	return core.Reservation{Shard: b.shard(r)}, nil
}

// Confirm does nothing.
func (BucketShard) Confirm(context.Context, string, core.ShardResource) error { return nil }

// Cancel does nothing.
func (BucketShard) Cancel(context.Context, string) error { return nil }

// Free does nothing.
func (BucketShard) Free(context.Context, int64, core.ShardResource) error { return nil }

// Find returns the bucket's shard.
func (b BucketShard) Find(_ context.Context, r core.ShardResource) (*core.Shard, error) {
	s := b.shard(r)
	return &s, nil
}
