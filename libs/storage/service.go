package storage

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
	"github.com/caredai/gstor/libs/token"
)

// Defaults.
const (
	// DefaultLockTimeout bounds the wait for an object's advisory lock.
	DefaultLockTimeout = 5 * time.Second
	// DefaultEmptyBucketMax is the most objects EmptyBucket accepts.
	DefaultEmptyBucketMax = 200_000
	// IcebergBucketSuffix is reserved for Iceberg table buckets.
	IcebergBucketSuffix = "--table-s3"
)

// Config holds the deployment settings of the services.
type Config struct {
	// UploadFileSizeLimit caps every standard upload when positive, below
	// the tenant's limit.
	UploadFileSizeLimit int64
	// HardLimits caps the keys of one DeleteMany at the tenant's
	// DeleteObjectsLimit.
	HardLimits bool
	// LockTimeout bounds advisory lock waits; zero means
	// DefaultLockTimeout.
	LockTimeout time.Duration
	// EmptyBucketMax is the most objects EmptyBucket accepts; zero means
	// DefaultEmptyBucketMax.
	EmptyBucketMax int
	// ResumablePartSize is the backend part size of resumable uploads;
	// zero means DefaultResumablePartSize.
	ResumablePartSize int64
	// Logger receives failures that do not fail the request.
	Logger *slog.Logger
}

// Service runs the use cases of one request: one tenant, one scope.
type Service struct {
	store     core.Store
	backend   core.Backend
	tenant    core.Tenant
	cfg       Config
	requestID string
	now       func() time.Time
	newID     func() string
	signKey   *token.SigningKey
	verifier  *token.URLVerifier
}

// Option configures a Service.
type Option func(*Service)

// WithRequestID sets the request ID carried by jobs.
func WithRequestID(id string) Option { return func(s *Service) { s.requestID = id } }

// WithClock replaces time.Now.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithIDs replaces core.NewUUID for new object versions.
func WithIDs(newID func() string) Option { return func(s *Service) { s.newID = newID } }

// New returns the service of one request.
func New(store core.Store, backend core.Backend, tenant core.Tenant, cfg Config, opts ...Option) *Service {
	if cfg.LockTimeout <= 0 {
		cfg.LockTimeout = DefaultLockTimeout
	}
	if cfg.EmptyBucketMax <= 0 {
		cfg.EmptyBucketMax = DefaultEmptyBucketMax
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Service{store: store, backend: backend, tenant: tenant, cfg: cfg, now: time.Now, newID: core.NewUUID}
	for _, o := range opts {
		o(s)
	}
	return s
}

func (s *Service) loc(bucketID, name, version string) naming.Location {
	return naming.Location{Tenant: s.tenant.ID, Bucket: bucketID, Key: name, Version: version}
}

// objectSizeLimit returns the object size limit of a bucket: the tenant's
// limit, lowered by the bucket's.
func (s *Service) objectSizeLimit(bucketLimit *int64) int64 {
	limit := s.tenant.Features.FileSizeLimit
	if limit <= 0 {
		limit = core.DefaultFileSizeLimit
	}
	if bucketLimit != nil {
		limit = min(limit, *bucketLimit)
	}
	return limit
}

// fileSizeLimit returns the limit of a single-request upload: the object
// size limit, lowered by Config.UploadFileSizeLimit.
func (s *Service) fileSizeLimit(bucketLimit *int64) int64 {
	limit := s.objectSizeLimit(bucketLimit)
	if s.cfg.UploadFileSizeLimit > 0 {
		limit = min(limit, s.cfg.UploadFileSizeLimit)
	}
	return limit
}

func (s *Service) webhook(event core.EventType, bucketID string, o core.Object, at time.Time) core.WebhookJob {
	return core.WebhookJob{
		Event:     event,
		Tenant:    s.tenant.ID,
		BucketID:  bucketID,
		Name:      o.Name,
		Version:   o.Version,
		Metadata:  o.Metadata,
		RequestID: s.requestID,
		At:        at,
	}
}

func (s *Service) deleteJob(bucketID, name, version string) core.ObjectDeleteJob {
	return core.ObjectDeleteJob{Tenant: s.tenant.ID, BucketID: bucketID, Name: name, Version: version}
}

// versioning reads a bucket's versioning status under a share lock.
func versioning(ctx context.Context, tx core.Tx, bucketID string) (core.VersioningStatus, error) {
	b, err := tx.FindBucket(ctx, bucketID, core.LockShare)
	if err != nil {
		return "", err
	}
	return b.Versioning, nil
}

// cleanupUncommitted queues the deletion of bytes written for version unless
// a committed row references them. A failed check keeps the bytes: an
// orphaned version is recoverable, a current version without content is
// not.
func (s *Service) cleanupUncommitted(ctx context.Context, bucketID, name, version string) {
	ctx = context.WithoutCancel(ctx)
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		o, err := tx.FindObject(ctx, bucketID, name, core.FindObjectOptions{Version: version, IncludeDeleteMarkers: true})
		if err != nil || o != nil {
			return err
		}
		return tx.Enqueue(ctx, s.deleteJob(bucketID, name, version))
	})
	if err != nil {
		s.cfg.Logger.ErrorContext(ctx, "queue deletion of uncommitted object bytes",
			"tenant", s.tenant.ID, "bucket", bucketID, "name", name, "version", version, "error", err)
	}
}

func checkKey(name string) error {
	if err := naming.CheckKey(name); err != nil {
		return core.InvalidKey(name).Wrap(err)
	}
	return nil
}

func checkBucketName(name string) error {
	if err := naming.CheckBucketName(name); err != nil {
		return core.InvalidBucketName(name).Wrap(err)
	}
	return nil
}

// missingSource reports whether a backend error means the source bytes are
// gone.
func missingSource(err error) bool { return errors.Is(err, core.ErrNoSuchKey) }
