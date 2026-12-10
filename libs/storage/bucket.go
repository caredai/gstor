package storage

import (
	"context"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/listing"
	"github.com/caredai/gstor/libs/media"
)

// SizeLimit is a bucket file size limit as sent by a client: a byte count
// or a size string such as "20MB".
type SizeLimit struct {
	Bytes  *int64
	String string
}

// IsSet reports whether the limit carries a value.
func (l SizeLimit) IsSet() bool { return l.Bytes != nil || l.String != "" }

// CreateBucketRequest is a bucket to create.
type CreateBucketRequest struct {
	ID               string
	Name             string
	OwnerID          string
	Public           bool
	FileSizeLimit    SizeLimit
	AllowedMimeTypes []string
	Type             core.BucketType
	Versioning       core.VersioningStatus
}

// UpdateBucketRequest holds the fields to change; nil fields are kept.
type UpdateBucketRequest struct {
	Public *bool
	// FileSizeLimit sets the limit; ClearFileSizeLimit removes it.
	FileSizeLimit         SizeLimit
	ClearFileSizeLimit    bool
	AllowedMimeTypes      []string
	ClearAllowedMimeTypes bool
	Versioning            *core.VersioningStatus
}

func (s *Service) parseSizeLimit(l SizeLimit) (int64, error) {
	n := int64(0)
	if l.Bytes != nil {
		n = *l.Bytes
	} else {
		var err error
		if n, err = media.ParseSize(l.String); err != nil {
			return 0, core.InvalidRequest("Invalid file size format, hint: use 20GB / 20MB / 30KB / 3B").Wrap(err)
		}
	}
	if n < 0 {
		return 0, core.InvalidRequest("Invalid file size format, hint: use 20GB / 20MB / 30KB / 3B")
	}
	global := s.tenant.Features.FileSizeLimit
	if global <= 0 {
		global = core.DefaultFileSizeLimit
	}
	if n > global {
		return 0, core.EntityTooLarge("", "")
	}
	return n, nil
}

func normalizeMimeTypes(types []string) ([]string, error) {
	out, err := media.NormalizeAllowedMimeTypes(types)
	if err != nil {
		return nil, core.InvalidRequest(err.Error()).Wrap(err)
	}
	return out, nil
}

func (s *Service) checkVersioning(bucketID string, typ core.BucketType) error {
	if !s.tenant.Features.ObjectVersioning {
		return core.FeatureNotEnabled(bucketID, "object versioning tenant flag")
	}
	if typ != core.BucketStandard {
		return core.VersioningRequiresStandardBucket()
	}
	return nil
}

// CreateBucket creates a STANDARD bucket. Analytics and vector buckets
// have their own services.
func (s *Service) CreateBucket(ctx context.Context, r CreateBucketRequest) (core.Bucket, error) {
	if strings.TrimSpace(r.Name) != r.Name {
		return core.Bucket{}, core.InvalidBucketName(r.Name)
	}
	if err := checkBucketName(r.Name); err != nil {
		return core.Bucket{}, err
	}
	if strings.HasSuffix(r.Name, IcebergBucketSuffix) {
		return core.Bucket{}, core.InvalidBucketName(r.Name)
	}
	if r.ID == "" {
		r.ID = r.Name
	}
	if r.Type == "" {
		r.Type = core.BucketStandard
	}
	if r.Type != core.BucketStandard {
		return core.Bucket{}, core.InvalidRequest("Only Standard buckets can be created here")
	}
	if r.Versioning == "" {
		r.Versioning = core.VersioningDisabled
	}
	if r.Versioning == core.VersioningSuspended {
		return core.Bucket{}, core.InvalidParameter("versioning_status", "Cannot suspend versioning on a bucket that has never had it enabled")
	}
	if r.Versioning != core.VersioningDisabled {
		if err := s.checkVersioning(r.ID, r.Type); err != nil {
			return core.Bucket{}, err
		}
	}
	b := core.Bucket{
		ID: r.ID, Name: r.Name, OwnerID: r.OwnerID, Public: r.Public,
		Type: r.Type, Versioning: r.Versioning,
	}
	if r.FileSizeLimit.IsSet() {
		n, err := s.parseSizeLimit(r.FileSizeLimit)
		if err != nil {
			return core.Bucket{}, err
		}
		b.FileSizeLimit = &n
	}
	if len(r.AllowedMimeTypes) > 0 {
		types, err := normalizeMimeTypes(r.AllowedMimeTypes)
		if err != nil {
			return core.Bucket{}, err
		}
		b.AllowedMimeTypes = types
	}
	var out core.Bucket
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		out, err = tx.CreateBucket(ctx, b)
		return err
	})
	return out, err
}

// GetBucket returns a bucket the caller can see.
func (s *Service) GetBucket(ctx context.Context, id string) (core.Bucket, error) {
	var b core.Bucket
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		b, err = tx.FindBucket(ctx, id, core.LockNone)
		return err
	})
	return b, err
}

// ListBuckets returns the buckets the caller can see.
func (s *Service) ListBuckets(ctx context.Context, opts core.BucketListOptions) ([]core.Bucket, error) {
	var out []core.Bucket
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		out, err = tx.ListBuckets(ctx, opts)
		return err
	})
	return out, err
}

// BucketSizes sums the stored sizes of the rows the caller can see that the
// filters select, per bucket; an empty mode means listing.Include.
func (s *Service) BucketSizes(ctx context.Context, noncurrent, deleteMarkers listing.FilterMode) ([]core.BucketSize, error) {
	for name, m := range map[string]*listing.FilterMode{
		"noncurrent_versions": &noncurrent, "delete_markers": &deleteMarkers,
	} {
		if *m == "" {
			*m = listing.Include
		}
		if !m.Valid() {
			return nil, core.InvalidParameter(name, "unknown filter mode "+string(*m))
		}
	}
	var out []core.BucketSize
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		out, err = tx.BucketSizes(ctx, noncurrent, deleteMarkers)
		return err
	})
	return out, err
}

// UpdateBucket changes a bucket. A bucket turning private has its CDN cache
// purged; versioning turning on wakes the lifecycle scheduler.
func (s *Service) UpdateBucket(ctx context.Context, id string, r UpdateBucketRequest) (core.Bucket, error) {
	if err := checkBucketName(id); err != nil {
		return core.Bucket{}, err
	}
	u := core.BucketUpdate{
		Public:                r.Public,
		ClearFileSizeLimit:    r.ClearFileSizeLimit,
		ClearAllowedMimeTypes: r.ClearAllowedMimeTypes,
		Versioning:            r.Versioning,
	}
	if r.FileSizeLimit.IsSet() {
		n, err := s.parseSizeLimit(r.FileSizeLimit)
		if err != nil {
			return core.Bucket{}, err
		}
		u.FileSizeLimit = &n
	}
	if r.AllowedMimeTypes != nil {
		types, err := normalizeMimeTypes(r.AllowedMimeTypes)
		if err != nil {
			return core.Bucket{}, err
		}
		if len(types) == 0 {
			u.ClearAllowedMimeTypes = true
		} else {
			u.AllowedMimeTypes = types
		}
	}
	if u.Empty() {
		return core.Bucket{}, core.NoContentProvided()
	}
	var after core.Bucket
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		if r.Versioning != nil && *r.Versioning != core.VersioningDisabled {
			b, err := tx.FindBucket(ctx, id, core.LockNone)
			if err != nil {
				return err
			}
			if err := s.checkVersioning(id, b.Type); err != nil {
				return err
			}
		}
		before, a, err := tx.UpdateBucket(ctx, id, u)
		if err != nil {
			return err
		}
		after = a
		var jobs []core.Job
		if before.Public && !after.Public {
			jobs = append(jobs, core.PurgeCacheJob{Tenant: s.tenant.ID, BucketID: id})
		}
		if after.Versioning == core.VersioningEnabled && before.Versioning != core.VersioningEnabled {
			jobs = append(jobs, core.LifecycleWakeJob{Tenant: s.tenant.ID})
		}
		if len(jobs) == 0 {
			return nil
		}
		return tx.Enqueue(ctx, jobs...)
	})
	return after, err
}

// DeleteBucket deletes an empty bucket and purges its CDN cache.
func (s *Service) DeleteBucket(ctx context.Context, id string) error {
	return s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var n int
		err := tx.Probe(ctx, func(ctx context.Context, _, service core.Tx) error {
			if _, err := service.FindBucket(ctx, id, core.LockUpdate); err != nil {
				return err
			}
			var err error
			n, err = service.CountObjects(ctx, id, 1)
			return err
		})
		if err != nil {
			return err
		}
		if n > 0 {
			return core.BucketNotEmpty(id)
		}
		ok, err := tx.DeleteBucket(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			return core.NoSuchBucket(id)
		}
		return tx.Enqueue(ctx, core.PurgeCacheJob{Tenant: s.tenant.ID, BucketID: id})
	})
}

// EmptyBucket queues the deletion of every object created before now. It
// refuses buckets with more than Config.EmptyBucketMax objects.
func (s *Service) EmptyBucket(ctx context.Context, id string) error {
	before := s.now().UTC()
	return s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.FindBucket(ctx, id, core.LockNone); err != nil {
			return err
		}
		n, err := tx.CountObjects(ctx, id, s.cfg.EmptyBucketMax+1)
		if err != nil {
			return err
		}
		if n > s.cfg.EmptyBucketMax {
			return core.UnableToEmptyBucket(id)
		}
		any, err := tx.HasObjectsBefore(ctx, id, before)
		if err != nil || !any {
			return err
		}
		return tx.Enqueue(ctx, core.ObjectDeleteAllBeforeJob{Tenant: s.tenant.ID, BucketID: id, Before: before})
	})
}

func (s *Service) checkLifecycle(bucketID string) error {
	if !s.tenant.Features.LifecycleAPIAvailable {
		return core.FeatureNotEnabled(bucketID, "object lifecycles")
	}
	return nil
}

// GetLifecycle returns a bucket's lifecycle configuration.
func (s *Service) GetLifecycle(ctx context.Context, bucketID string) (*lifecycle.Configuration, error) {
	if err := s.checkLifecycle(bucketID); err != nil {
		return nil, err
	}
	var l core.BucketLifecycle
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		l, err = tx.FindLifecycle(ctx, bucketID)
		return err
	})
	if err != nil {
		return nil, err
	}
	if l.Type != core.BucketStandard {
		return nil, core.LifecycleRequiresStandardBucket()
	}
	if l.Configuration == nil {
		return nil, core.NoSuchLifecycleConfiguration(bucketID)
	}
	return l.Configuration, nil
}

// PutLifecycle replaces a bucket's lifecycle configuration and wakes the
// lifecycle scheduler.
func (s *Service) PutLifecycle(ctx context.Context, bucketID string, c lifecycle.Configuration) error {
	if err := s.checkLifecycle(bucketID); err != nil {
		return err
	}
	return s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		l, err := tx.FindLifecycle(ctx, bucketID)
		if err != nil {
			return err
		}
		if l.Type != core.BucketStandard {
			return core.LifecycleRequiresStandardBucket()
		}
		if _, err := tx.PutLifecycle(ctx, bucketID, c); err != nil {
			return err
		}
		return tx.Enqueue(ctx, core.LifecycleWakeJob{Tenant: s.tenant.ID})
	})
}

// DeleteLifecycle removes a bucket's lifecycle configuration.
func (s *Service) DeleteLifecycle(ctx context.Context, bucketID string) error {
	if err := s.checkLifecycle(bucketID); err != nil {
		return err
	}
	return s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		l, err := tx.FindLifecycle(ctx, bucketID)
		if err != nil {
			return err
		}
		if l.Type != core.BucketStandard {
			return core.LifecycleRequiresStandardBucket()
		}
		if _, err := tx.DeleteLifecycle(ctx, bucketID); err != nil {
			return err
		}
		return tx.Enqueue(ctx, core.LifecycleWakeJob{Tenant: s.tenant.ID})
	})
}
