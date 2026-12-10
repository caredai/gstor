package core

import (
	"context"
	"iter"
	"time"

	"github.com/caredai/gstor/libs/lifecycle"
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
	//
	// Both retry fn on serialization failures, so fn must not have effects
	// outside the transaction.
	Service(ctx context.Context, fn func(ctx context.Context, tx Tx) error) error
	// TenantID returns the tenant the store belongs to.
	TenantID() string
	// ScanVersions yields, as the service role, the versions of a bucket
	// that hold bytes, that is all rows but delete markers, in the byte
	// order of name + "/" + version: the order of their backend keys. It
	// reads one snapshot on a connection of its own, so the consumer may use
	// the store meanwhile.
	ScanVersions(ctx context.Context, bucketID string) iter.Seq2[VersionKey, error]
}

// VersionKey is an object version as a scan of its bytes sees it.
type VersionKey struct {
	Name      string
	Version   string
	Size      int64
	CreatedAt time.Time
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

// ObjectKey names a key for LockObjects.
type ObjectKey struct {
	BucketID string
	Name     string
}

// DeleteOptions tune DeleteCurrent.
type DeleteOptions struct {
	// Status is the bucket's versioning status, read under LockShare.
	Status VersioningStatus
	// OwnerID owns the delete markers the call writes.
	OwnerID string
}

// DeletedRow is what DeleteCurrent did to one key: Object is the row it
// removed or, in a versioned bucket, the delete marker it wrote.
type DeletedRow struct {
	Object Object
	// Replaced is the null version a marker replaced in place (SUSPENDED).
	Replaced *ReplacedRow
}

// Marker reports whether the call wrote a delete marker.
func (d DeletedRow) Marker() bool { return d.Object.IsDeleteMarker && d.Object.Current() }

// Tx is a transaction on a tenant's metadata. Methods that find nothing
// return a *Error with the matching code (NoSuchBucket, NoSuchUpload) unless
// they document otherwise. Every method runs with the role of the Tx: the
// service role for the Tx of Store.Service, the caller's for the Tx of
// Store.Caller and the caller side of Probe.
type Tx interface {
	// Probe runs fn inside a savepoint that is always rolled back. caller
	// runs as the request's principal, so that row-level security decides
	// whether its writes are allowed; service runs as the service role, to
	// set up rows the probe needs. Probe returns fn's error.
	Probe(ctx context.Context, fn func(ctx context.Context, caller, service Tx) error) error

	// Enqueue inserts jobs that run once the transaction commits.
	Enqueue(ctx context.Context, jobs ...Job) error

	// Buckets.

	CreateBucket(ctx context.Context, b Bucket) (Bucket, error)
	FindBucket(ctx context.Context, id string, lock Lock) (Bucket, error)
	// FindBuckets returns the buckets of ids that exist, locked in id order.
	FindBuckets(ctx context.Context, ids []string, lock Lock) ([]Bucket, error)
	ListBuckets(ctx context.Context, opts BucketListOptions) ([]Bucket, error)
	// BucketSizes sums the stored sizes of the rows the filters select,
	// per bucket with any such row.
	BucketSizes(ctx context.Context, noncurrent, deleteMarkers listing.FilterMode) ([]BucketSize, error)
	// UpdateBucket returns the bucket before and after the update.
	UpdateBucket(ctx context.Context, id string, u BucketUpdate) (before, after Bucket, err error)
	// DeleteBucket deletes the bucket and reports whether it existed.
	DeleteBucket(ctx context.Context, id string) (bool, error)
	// CountObjects counts every row in the bucket, up to limit.
	CountObjects(ctx context.Context, bucketID string, limit int) (int, error)

	// Lifecycle configuration.

	FindLifecycle(ctx context.Context, bucketID string) (BucketLifecycle, error)
	// PutLifecycle stores the configuration under a new generation.
	PutLifecycle(ctx context.Context, bucketID string, c lifecycle.Configuration) (BucketLifecycle, error)
	DeleteLifecycle(ctx context.Context, bucketID string) (BucketLifecycle, error)

	// Lifecycle execution, as the service role.

	// ClaimLifecycle claims a bucket's lifecycle state for claimID until
	// until, when its run is due at now and no unexpired claim holds it. It
	// returns nil when the bucket is not due or is claimed.
	ClaimLifecycle(ctx context.Context, bucketID, claimID string, now, until time.Time) (*LifecycleState, error)
	// UpdateLifecycle changes the state claimID holds and reports false
	// when the claim was lost: taken over, or the bucket deleted.
	UpdateLifecycle(ctx context.Context, bucketID, claimID string, u LifecycleUpdate) (bool, error)
	// EvaluateLifecycle examines one page of a bucket's noncurrent
	// versions in archive order and returns those the rules expire.
	EvaluateLifecycle(ctx context.Context, bucketID string, q LifecycleQuery) (lifecycle.Page, error)
	// DeleteNoncurrent hard-deletes the noncurrent rows of ids, without
	// promotion, and returns them.
	DeleteNoncurrent(ctx context.Context, bucketID string, ids []string) ([]Object, error)
	// DueLifecycle returns up to limit buckets whose run is due at now, and
	// when the next run after now falls due: zero when none is scheduled.
	DueLifecycle(ctx context.Context, now time.Time, limit int) (due []string, next time.Time, err error)

	// Objects.

	// LockObjects takes the transaction-scoped advisory locks of keys in a
	// deterministic order, waiting at most timeout in all; it fails with
	// LockTimeout.
	LockObjects(ctx context.Context, keys []ObjectKey, timeout time.Duration) error
	// FindObject returns nil, nil when the row does not exist.
	FindObject(ctx context.Context, bucketID, name string, opts FindObjectOptions) (*Object, error)
	// FindCurrent returns the current rows of the names that have one,
	// delete markers included, locked with lock.
	FindCurrent(ctx context.Context, bucketID string, names []string, lock Lock) ([]Object, error)
	// FindVersions returns the rows of the given name/version pairs that
	// exist, locked with lock.
	FindVersions(ctx context.Context, bucketID string, targets []ObjectTarget, lock Lock) ([]Object, error)
	// InsertObject inserts a new current row and fails with
	// KeyAlreadyExists when the key has one. Probes use it to check INSERT
	// policies. The probe rows of InsertObject and UpsertCurrent are
	// versioned, so that only the current row conflicts with them, never an
	// archived null version.
	InsertObject(ctx context.Context, w ObjectWrite) (Object, error)
	// UpsertCurrent writes the key's current row with INSERT ... ON
	// CONFLICT DO UPDATE, so that probes check INSERT and UPDATE policies.
	UpsertCurrent(ctx context.Context, w ObjectWrite) (Object, error)
	// WriteObject performs the versioned write of docs/domain.md §4.
	WriteObject(ctx context.Context, w ObjectWrite, status VersioningStatus) (Written, error)
	// RenameObject rewrites a row in place: the unversioned move.
	RenameObject(ctx context.Context, bucketID, name, version string, w ObjectWrite) (Object, error)
	// DeleteCurrent deletes keys without a version, as docs/domain.md §4
	// describes for opts.Status. Keys the role may not delete, and keys
	// without a current row in an unversioned bucket, are skipped.
	DeleteCurrent(ctx context.Context, bucketID string, names []string, opts DeleteOptions) ([]DeletedRow, error)
	// DeleteVersions hard-deletes exact rows and, unless skipPromotion,
	// promotes the newest remaining version of each key whose current row
	// it removed. Rows the role may not delete are skipped.
	DeleteVersions(ctx context.Context, bucketID string, targets []ObjectTarget, skipPromotion bool) (deleted, promoted []Object, err error)
	// UpdateObjectOwner sets the owner of the current row.
	UpdateObjectOwner(ctx context.Context, bucketID, name, ownerID string) (Object, error)
	// ListObjects returns up to q.Limit+1 rows for listing.Finish.
	ListObjects(ctx context.Context, bucketID string, q listing.Query) ([]Object, error)
	// SearchObjects returns one page of a search listing.
	SearchObjects(ctx context.Context, bucketID string, q SearchQuery) ([]Object, error)
	// HasObjectsBefore reports whether the bucket has a row created before t.
	HasObjectsBefore(ctx context.Context, bucketID string, before time.Time) (bool, error)
	// DeleteObjectsBefore hard-deletes up to limit rows of the bucket
	// created before t, oldest first, without promoting versions, and
	// returns them. Rows another transaction has locked are skipped.
	DeleteObjectsBefore(ctx context.Context, bucketID string, before time.Time, limit int) ([]Object, error)

	// Multipart uploads.

	CreateMultipartUpload(ctx context.Context, u MultipartUpload) (MultipartUpload, error)
	FindMultipartUpload(ctx context.Context, bucketID, key, id string, lock Lock) (MultipartUpload, error)
	// AddMultipartProgress adds n bytes to the upload's in-progress size and
	// returns the new total.
	AddMultipartProgress(ctx context.Context, id string, n int64) (int64, error)
	DeleteMultipartUpload(ctx context.Context, id string) error
	// PutPart inserts or replaces a part.
	PutPart(ctx context.Context, p Part) (Part, error)
	// ListParts returns up to limit parts numbered above after.
	ListParts(ctx context.Context, uploadID string, after, limit int) ([]Part, error)
	// ListMultipartUploads returns up to opts.Limit+1 uploads in key, then
	// ID order.
	ListMultipartUploads(ctx context.Context, bucketID string, opts MultipartListOptions) ([]MultipartUpload, error)
}
