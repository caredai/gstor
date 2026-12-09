package core

import (
	"context"
	"time"

	"github.com/caredai/gstor/libs/listing"
)

// Store is one tenant's metadata store, bound to one request's Scope.
type Store interface {
	// Caller runs fn in a transaction as the request's principal, so that
	// row-level security applies.
	Caller(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	// Service runs fn in a transaction as the service role, bypassing
	// row-level security. Writes probe the caller's policies first with
	// Tx.Probe.
	Service(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	// TenantID returns the tenant the store belongs to.
	TenantID() string
}

// Lock is a row lock taken by a read.
type Lock int

// Row locks.
const (
	LockNone Lock = iota
	// LockShare takes FOR SHARE: the bucket's versioning status cannot
	// change until the transaction ends.
	LockShare
	// LockUpdate takes FOR UPDATE.
	LockUpdate
)

// FindObjectOptions select which row of a key to read.
type FindObjectOptions struct {
	// Version reads that exact version, current or not.
	Version string
	// IncludeDeleteMarkers returns a delete marker when it is the current
	// row; otherwise a current delete marker reads as missing.
	IncludeDeleteMarkers bool
	Lock                 Lock
}

// WriteOptions tune a versioned write.
type WriteOptions struct {
	// Status is the bucket's versioning status, read under LockShare
	// earlier in the transaction.
	Status VersioningStatus
}

// Tx is a transaction on a tenant's metadata. Methods that find nothing
// return a *Error with the matching code (NoSuchBucket, NoSuchKey,
// NoSuchUpload) unless they document otherwise.
type Tx interface {
	// Probe runs fn as the request's principal inside a savepoint that is
	// always rolled back, so that row-level security policies decide
	// whether the writes in fn are allowed. It returns fn's error.
	Probe(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error

	// Enqueue inserts jobs that run once the transaction commits.
	Enqueue(ctx context.Context, jobs ...Job) error

	// Buckets.

	CreateBucket(ctx context.Context, b Bucket) (Bucket, error)
	FindBucket(ctx context.Context, id string, lock Lock) (Bucket, error)
	ListBuckets(ctx context.Context, opts BucketListOptions) ([]Bucket, error)
	// UpdateBucket returns the bucket before and after the update.
	UpdateBucket(ctx context.Context, id string, u BucketUpdate) (before, after Bucket, err error)
	// DeleteBucket deletes the bucket and reports whether it existed.
	DeleteBucket(ctx context.Context, id string) (bool, error)
	// CountObjects counts every row in the bucket, up to limit.
	CountObjects(ctx context.Context, bucketID string, limit int) (int, error)

	// Lifecycle configuration.

	FindLifecycle(ctx context.Context, bucketID string) (BucketLifecycle, error)
	// PutLifecycle stores the configuration under a new generation.
	PutLifecycle(ctx context.Context, bucketID string, c BucketLifecycle) (BucketLifecycle, error)
	DeleteLifecycle(ctx context.Context, bucketID string) (BucketLifecycle, error)

	// Objects.

	// LockObject takes the transaction-scoped advisory lock of a key,
	// waiting at most timeout; it fails with LockTimeout.
	LockObject(ctx context.Context, bucketID, name string, timeout time.Duration) error
	// FindObject returns nil, nil when the row does not exist.
	FindObject(ctx context.Context, bucketID, name string, opts FindObjectOptions) (*Object, error)
	// FindObjects returns the current rows of the names that exist.
	FindObjects(ctx context.Context, bucketID string, names []string) ([]Object, error)
	// FindVersions returns the rows of the given name/version pairs.
	FindVersions(ctx context.Context, bucketID string, targets []ObjectTarget) ([]Object, error)
	// InsertObject inserts a new current row and fails with
	// KeyAlreadyExists when the key has one. Probes use it to check INSERT
	// policies.
	InsertObject(ctx context.Context, w ObjectWrite) (Object, error)
	// UpsertCurrent writes the key's current row with INSERT ... ON
	// CONFLICT DO UPDATE, so that probes check INSERT and UPDATE policies.
	// It must only run inside Probe.
	UpsertCurrent(ctx context.Context, w ObjectWrite) (Object, error)
	// WriteObject performs the versioned write of docs/domain.md §4.
	WriteObject(ctx context.Context, w ObjectWrite, opts WriteOptions) (Written, error)
	// DeleteCurrent deletes a key without a version, as §4 describes for
	// the bucket's status. ownerID owns a delete marker it creates.
	DeleteCurrent(ctx context.Context, bucketID, name, ownerID string, opts WriteOptions) (DeleteOutcome, error)
	// DeleteVersion deletes one version and promotes the newest remaining
	// version when it removed the current row.
	DeleteVersion(ctx context.Context, bucketID, name, version string) (VersionDeleteOutcome, error)
	// UpdateObject replaces the metadata of the current row.
	UpdateObject(ctx context.Context, bucketID, name string, metadata *ObjectMetadata, userMetadata map[string]any) (Object, error)
	// UpdateObjectOwner sets the owner of the current row.
	UpdateObjectOwner(ctx context.Context, bucketID, name, ownerID string) (Object, error)
	// ListObjects returns up to q.Limit+1 rows for listing.Finish.
	ListObjects(ctx context.Context, bucketID string, q listing.Query) ([]Object, error)
	// ListObjectsBefore returns up to limit current rows created before t.
	ListObjectsBefore(ctx context.Context, bucketID string, before time.Time, limit int) ([]Object, error)

	// Multipart uploads.

	CreateMultipartUpload(ctx context.Context, u MultipartUpload) (MultipartUpload, error)
	FindMultipartUpload(ctx context.Context, id string, lock Lock) (MultipartUpload, error)
	// AddMultipartProgress adds n bytes to the upload's in-progress size and
	// returns the new total.
	AddMultipartProgress(ctx context.Context, id string, n int64) (int64, error)
	DeleteMultipartUpload(ctx context.Context, id string) error
	InsertPart(ctx context.Context, p Part) (Part, error)
	// ListParts returns up to limit parts numbered above after.
	ListParts(ctx context.Context, uploadID string, after, limit int) ([]Part, error)
	ListMultipartUploads(ctx context.Context, bucketID string, opts MultipartListOptions) ([]MultipartUpload, error)
}
