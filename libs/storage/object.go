package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

// FindObject returns an object the caller can see: the current version, or
// the given one. Delete markers read as missing.
func (s *Service) FindObject(ctx context.Context, bucketID, name, version string) (core.Object, error) {
	if err := checkKey(name); err != nil {
		return core.Object{}, err
	}
	var o *core.Object
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		o, err = tx.FindObject(ctx, bucketID, name, core.FindObjectOptions{Version: version})
		return err
	})
	if err != nil {
		return core.Object{}, err
	}
	if o == nil {
		return core.Object{}, core.NoSuchKey(name)
	}
	return *o, nil
}

// FindPublicObject returns the current version of an object in a public
// bucket, without row-level security.
func (s *Service) FindPublicObject(ctx context.Context, bucketID, name, version string) (core.Object, error) {
	if err := checkKey(name); err != nil {
		return core.Object{}, err
	}
	var o *core.Object
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, bucketID, core.LockNone)
		if err != nil {
			return err
		}
		if !b.Public {
			return core.NoSuchBucket(bucketID)
		}
		o, err = tx.FindObject(ctx, bucketID, name, core.FindObjectOptions{Version: version})
		return err
	})
	if err != nil {
		return core.Object{}, err
	}
	if o == nil {
		return core.Object{}, core.NoSuchKey(name)
	}
	return *o, nil
}

// Open reads the bytes of an object version found by FindObject or
// FindPublicObject.
func (s *Service) Open(ctx context.Context, o core.Object, opts core.GetOptions) (*core.ObjectReader, error) {
	return s.backend.Get(ctx, s.loc(o.BucketID, o.Name, o.Version), opts)
}

// SourceURL returns a URL that reads an object version for ttl, for an
// image renderer to fetch. The caller must have authorized the read.
func (s *Service) SourceURL(ctx context.Context, o core.Object, ttl time.Duration) (string, error) {
	u, err := s.backend.PresignGet(ctx, s.loc(o.BucketID, o.Name, o.Version), ttl)
	if err != nil {
		return "", fmt.Errorf("presign the render source: %w", err)
	}
	return u, nil
}

// List returns one page of a bucket's objects the caller can see.
func (s *Service) List(ctx context.Context, bucketID string, r listing.Request) (listing.Page[core.Object], error) {
	q, err := listing.Resolve(r)
	if err != nil {
		return listing.Page[core.Object]{}, core.InvalidParameter("", err.Error()).Wrap(err)
	}
	var rows []core.Object
	// The bucket's own policies do not hide its objects, as upstream
	// looks the bucket up as the superuser.
	if err := s.serviceBucket(ctx, bucketID); err != nil {
		return listing.Page[core.Object]{}, err
	}
	err = s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		rows, err = tx.ListObjects(ctx, bucketID, q)
		return err
	})
	if err != nil {
		return listing.Page[core.Object]{}, err
	}
	return listing.Finish(q, rows, core.Object.ListRow), nil
}

// UpdateOwner sets the owner of an object's current version.
func (s *Service) UpdateOwner(ctx context.Context, bucketID, name, ownerID string) (core.Object, error) {
	var o core.Object
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		o, err = tx.UpdateObjectOwner(ctx, bucketID, name, ownerID)
		return err
	})
	return o, err
}
