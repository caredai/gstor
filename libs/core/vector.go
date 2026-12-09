package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/caredai/gstor/libs/vector"
)

// Vector error codes, after AWS S3 Vectors.
const (
	CodeConflictException        Code = "ConflictException"
	CodeNotFoundException        Code = "NotFoundException"
	CodeVectorBucketNotEmpty     Code = "VectorBucketNotEmpty"
	CodeVectorMaxBucketsExceeded Code = "S3VectorMaxBucketsExceeded"
	CodeVectorMaxIndexesExceeded Code = "S3VectorMaxIndexesExceeded"
	CodeNoAvailableShard         Code = "NoAvailableShard"
)

// Conflict reports that resource name already exists.
func Conflict(resource, name string) *Error {
	return newErr(CodeConflictException, http.StatusConflict, resource+" \""+name+"\" already exists").WithResource(name)
}

// NotFound reports that resource name does not exist.
func NotFound(resource, name string) *Error {
	return newErr(CodeNotFoundException, http.StatusNotFound, resource+" \""+name+"\" not found").WithResource(name)
}

// VectorBucketNotEmpty reports a vector bucket that still has indexes.
func VectorBucketNotEmpty(name string) *Error {
	return newErr(CodeVectorBucketNotEmpty, http.StatusBadRequest, "Vector Bucket \""+name+"\" not empty").WithResource(name)
}

// VectorMaxBucketsExceeded reports the vector bucket quota.
func VectorMaxBucketsExceeded(limit int) *Error {
	return newErr(CodeVectorMaxBucketsExceeded, http.StatusBadRequest, "Maximum number of buckets exceeded. Max allowed is "+strconv.Itoa(limit)+". Contact support to increase your limit.")
}

// VectorMaxIndexesExceeded reports the index quota of a vector bucket.
func VectorMaxIndexesExceeded(limit int) *Error {
	return newErr(CodeVectorMaxIndexesExceeded, http.StatusBadRequest, "Maximum number of indexes exceeded. Max allowed is "+strconv.Itoa(limit)+". Contact support to increase your limit.")
}

// NoAvailableShard reports that no shard can host a resource.
func NoAvailableShard() *Error {
	return newErr(CodeNoAvailableShard, http.StatusInternalServerError, "No available shards are available to host the resource. Please try again later.")
}

// VectorAccessDenied reports that the vector service refused the server's
// credentials.
func VectorAccessDenied() *Error {
	return newErr(CodeAccessDenied, http.StatusForbidden, "Access denied to S3 Vector service. Please check your permissions.")
}

// VectorError converts a validation error of package vector.
func VectorError(err error) error {
	if e, ok := errors.AsType[*vector.Error](err); ok {
		if e.Missing {
			return MissingParameter(e.Param)
		}
		return InvalidParameter(e.Param, e.Message)
	}
	return err
}

// VectorBucket is a vector bucket: a named group of indexes.
type VectorBucket struct {
	Name      string
	CreatedAt time.Time
}

// VectorIndex is an index of a vector bucket.
type VectorIndex struct {
	// ID tells apart an index from one of the same name created later.
	ID        string
	Bucket    string
	Name      string
	Config    vector.IndexConfig
	CreatedAt time.Time
}

// VectorListOptions select a page of vector buckets or indexes, in name
// order.
type VectorListOptions struct {
	Prefix string
	// After is the name the page starts after.
	After string
	Limit int
}

// VectorTx is a transaction on a tenant's vector metadata, as the service
// role. Methods that find nothing return nil, nil.
type VectorTx interface {
	// Lock takes a transaction-scoped advisory lock on key.
	Lock(ctx context.Context, key string) error

	CountVectorBuckets(ctx context.Context) (int, error)
	// CreateVectorBucket fails with Conflict when the bucket exists.
	CreateVectorBucket(ctx context.Context, name string) error
	FindVectorBucket(ctx context.Context, name string) (*VectorBucket, error)
	// ListVectorBuckets returns up to opts.Limit+1 buckets.
	ListVectorBuckets(ctx context.Context, opts VectorListOptions) ([]VectorBucket, error)
	DeleteVectorBucket(ctx context.Context, name string) error

	CountVectorIndexes(ctx context.Context, bucket string) (int, error)
	// CreateVectorIndex fails with Conflict when the index exists.
	CreateVectorIndex(ctx context.Context, idx VectorIndex) (VectorIndex, error)
	FindVectorIndex(ctx context.Context, bucket, name string) (*VectorIndex, error)
	// ListVectorIndexes returns up to opts.Limit+1 indexes.
	ListVectorIndexes(ctx context.Context, bucket string, opts VectorListOptions) ([]VectorIndex, error)
	DeleteVectorIndex(ctx context.Context, bucket, name string) error

	// PGVector returns the vector engine that keeps vectors in this
	// database, joined to this transaction.
	PGVector() VectorEngine
}

// VectorDB runs transactions on a tenant's vector metadata.
type VectorDB interface {
	// Vectors runs fn in a transaction as the service role, retrying it on
	// serialization failures.
	Vectors(ctx context.Context, fn func(ctx context.Context, tx VectorTx) error) error
}

// PhysicalIndex locates an index in a vector engine.
type PhysicalIndex struct {
	// Bucket is the engine's bucket: a shard key.
	Bucket string
	// Index is "<tenant>-<index>".
	Index string
}

// VectorListQuery selects a page of ListVectors.
type VectorListQuery struct {
	Limit          int
	After          string
	SegmentCount   *int
	SegmentIndex   *int
	ReturnData     bool
	ReturnMetadata bool
}

// VectorPage is a page of ListVectors.
type VectorPage struct {
	Vectors   []vector.Vector
	NextToken string
}

// VectorQuery is a QueryVectors request.
type VectorQuery struct {
	Vector []float32
	TopK   int
	// Filter is nil without one; Raw is its JSON, for engines that take
	// it as is.
	Filter         *vector.Filter
	RawFilter      json.RawMessage
	NextToken      string
	Metric         vector.DistanceMetric
	ReturnDistance bool
	ReturnMetadata bool
}

// VectorMatch is a result of QueryVectors.
type VectorMatch struct {
	Key string
	// Distance is the JSON number of the distance, when asked for.
	Distance json.Number
	Metadata map[string]any
}

// VectorQueryResult is the result of QueryVectors.
type VectorQueryResult struct {
	Vectors        []VectorMatch
	DistanceMetric vector.DistanceMetric
	NextToken      string
}

// VectorEngine stores the vectors of indexes. Errors are NotFound for a
// missing index, Conflict for an index that exists, and InvalidParameter
// for what the engine rejects.
type VectorEngine interface {
	// MaxDimension and MaxTopK are the engine's limits.
	MaxDimension() int
	MaxTopK() int
	CreateIndex(ctx context.Context, at PhysicalIndex, cfg vector.IndexConfig) error
	// DeleteIndex fails with NotFound when the index does not exist.
	DeleteIndex(ctx context.Context, at PhysicalIndex) error
	// PutVectors inserts or replaces vectors.
	PutVectors(ctx context.Context, at PhysicalIndex, vectors []vector.Vector) error
	// GetVectors returns the vectors of keys that exist, in any order.
	GetVectors(ctx context.Context, at PhysicalIndex, keys []string, data, metadata bool) ([]vector.Vector, error)
	ListVectors(ctx context.Context, at PhysicalIndex, q VectorListQuery) (VectorPage, error)
	QueryVectors(ctx context.Context, at PhysicalIndex, q VectorQuery) (VectorQueryResult, error)
	// DeleteVectors deletes keys; unknown keys are ignored.
	DeleteVectors(ctx context.Context, at PhysicalIndex, keys []string) error
}

// Shard kinds.
const (
	ShardVector       = "vector"
	ShardIcebergTable = "iceberg-table"
)

// ShardResource is a resource placed on a shard.
type ShardResource struct {
	Kind   string
	Tenant string
	Bucket string
	Name   string
}

// ID is the resource's ID in the shard catalog: kind::bucket::name.
func (r ShardResource) ID() string { return r.Kind + "::" + r.Bucket + "::" + r.Name }

// Shard is a physical location: an engine bucket or warehouse.
type Shard struct {
	ID  int64
	Key string
}

// Reservation holds a shard slot for a resource until it is confirmed or
// its lease expires.
type Reservation struct {
	ID string
	Shard
	Slot int
}

// ShardAllocation is a confirmed reservation and the slot it holds.
type ShardAllocation struct {
	ReservationID string
	Shard         Shard
	Slot          int
	Tenant        string
	ResourceID    string
}

// Sharder places resources on shards.
type Sharder interface {
	// Reserve holds a slot for r; a pending or confirmed reservation of r
	// is returned as is. It fails with NoAvailableShard when no shard has
	// room.
	Reserve(ctx context.Context, r ShardResource) (Reservation, error)
	// Confirm assigns the reserved slot to r.
	Confirm(ctx context.Context, reservationID string, r ShardResource) error
	// Cancel releases a pending reservation.
	Cancel(ctx context.Context, reservationID string) error
	// Free releases the slot r holds on shard.
	Free(ctx context.Context, shard int64, r ShardResource) error
	// Find returns the shard of a confirmed resource, or nil.
	Find(ctx context.Context, r ShardResource) (*Shard, error)
}
