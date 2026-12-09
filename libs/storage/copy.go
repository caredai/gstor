package storage

import (
	"context"
	"fmt"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/media"
)

// CopyRequest copies an object version to a key.
type CopyRequest struct {
	BucketID     string
	Name         string
	Version      string
	DestBucketID string
	DestName     string
	OwnerID      string
	Upsert       bool
	Conditions   delivery.Preconditions
	UploadType   core.UploadType
	// CopyMetadata keeps the source's metadata and user metadata. Without
	// it, the fields below replace them.
	CopyMetadata bool
	// PreserveUnset keeps source fields the request does not set when
	// CopyMetadata is false.
	PreserveUnset   bool
	ContentType     *string
	CacheControl    *string
	ContentEncoding *string
	UserMetadata    map[string]any
}

// Copied is a committed copy.
type Copied struct {
	Object core.Object
}

func (r CopyRequest) destination(src core.Object) (core.ObjectMetadata, map[string]any, error) {
	md := core.ObjectMetadata{}
	if src.Metadata != nil {
		md = *src.Metadata
	}
	if r.CopyMetadata {
		return md, src.UserMetadata, nil
	}
	if !r.PreserveUnset {
		md.CacheControl, md.ContentEncoding, md.Mimetype = "", "", ""
	}
	if r.CacheControl != nil {
		md.CacheControl = *r.CacheControl
	}
	if r.ContentType != nil {
		md.Mimetype = *r.ContentType
	}
	if r.ContentEncoding != nil {
		enc, err := media.NormalizeContentEncoding(*r.ContentEncoding)
		if err != nil {
			return md, nil, core.InvalidParameter("contentEncoding", "").Wrap(err)
		}
		md.ContentEncoding = enc
	}
	return md, r.UserMetadata, nil
}

// copyBytes copies the source bytes to a new version. The source row was
// read without a lock, so its bytes can vanish under a concurrent delete or
// overwrite: the row is resolved again and the copy retried once.
func (s *Service) copyBytes(ctx context.Context, src core.Object, resolve func() (*core.Object, error), copyFn func(core.Object) (core.ObjectMetadata, error)) (core.Object, core.ObjectMetadata, error) {
	md, err := copyFn(src)
	if err == nil || !missingSource(err) {
		return src, md, err
	}
	cur, rerr := resolve()
	if rerr != nil {
		return src, md, rerr
	}
	if cur == nil || cur.Version == src.Version {
		return src, md, core.NoSuchKey(src.Name).Wrap(err)
	}
	md, err = copyFn(*cur)
	if err != nil && missingSource(err) {
		return *cur, md, core.NoSuchKey(src.Name).Wrap(err)
	}
	return *cur, md, err
}

// Copy copies an object version to another key, possibly in another
// bucket, as a new version there.
func (s *Service) Copy(ctx context.Context, r CopyRequest) (Copied, error) {
	if err := checkKey(r.DestName); err != nil {
		return Copied{}, err
	}
	if r.UploadType == "" {
		r.UploadType = core.UploadStandard
	}
	src, err := s.FindObject(ctx, r.BucketID, r.Name, r.Version)
	if err != nil {
		return Copied{}, err
	}
	md, um, err := r.destination(src)
	if err != nil {
		return Copied{}, err
	}
	w := core.ObjectWrite{BucketID: r.DestBucketID, Name: r.DestName, OwnerID: r.OwnerID, Metadata: md, UserMetadata: um}
	if err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return s.canWrite(ctx, tx, w, r.Upsert)
	}); err != nil {
		return Copied{}, err
	}

	version := s.newID()
	dst := s.loc(r.DestBucketID, r.DestName, version)
	resolve := func() (*core.Object, error) {
		o, err := s.FindObject(ctx, r.BucketID, r.Name, r.Version)
		if core.HasCode(err, core.CodeNoSuchKey) {
			return nil, nil
		}
		return &o, err
	}
	_, stored, err := s.copyBytes(ctx, src, resolve, func(src core.Object) (core.ObjectMetadata, error) {
		var err error
		if md, um, err = r.destination(src); err != nil {
			return core.ObjectMetadata{}, err
		}
		opts := core.CopyOptions{Conditions: r.Conditions}
		if !r.CopyMetadata {
			opts.Metadata = &core.PutOptions{ContentType: md.Mimetype, CacheControl: md.CacheControl, ContentEncoding: md.ContentEncoding, Size: md.Size}
		}
		return s.backend.Copy(ctx, s.loc(src.BucketID, src.Name, src.Version), dst, opts)
	})
	if err != nil {
		s.cleanupUncommitted(ctx, r.DestBucketID, r.DestName, version)
		if core.HasCode(err, core.CodeNoSuchKey) || core.HasCode(err, core.CodePreconditionFailed) {
			return Copied{}, err
		}
		return Copied{}, fmt.Errorf("copy object bytes: %w", err)
	}
	md.ETag, md.LastModified, md.Size, md.ContentLength, md.HTTPStatusCode = stored.ETag, stored.LastModified, stored.Size, stored.ContentLength, stored.HTTPStatusCode
	w.Version, w.Metadata, w.UserMetadata = version, md, um
	up, err := s.commitWrite(ctx, w, r.Upsert, r.UploadType, core.EventObjectCreatedCopy, core.EventObjectCreatedCopy)
	if err != nil {
		s.cleanupUncommitted(ctx, r.DestBucketID, r.DestName, version)
		return Copied{}, err
	}
	return Copied{Object: up.Object}, nil
}
