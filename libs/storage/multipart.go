package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/listing"
	"github.com/caredai/gstor/libs/media"
)

// MaxPartNumber is the highest S3 part number.
const MaxPartNumber = 10_000

// CreateMultipartRequest starts a multipart upload.
type CreateMultipartRequest struct {
	BucketID        string
	Key             string
	OwnerID         string
	ContentType     string
	CacheControl    string
	ContentEncoding string
	UserMetadata    map[string]any
}

// CreateMultipart starts an S3 multipart upload of a new version of a key.
func (s *Service) CreateMultipart(ctx context.Context, r CreateMultipartRequest) (core.MultipartUpload, error) {
	if err := checkBucketName(r.BucketID); err != nil {
		return core.MultipartUpload{}, err
	}
	if err := checkKey(r.Key); err != nil {
		return core.MultipartUpload{}, err
	}
	if r.ContentEncoding != "" {
		enc, err := media.NormalizeContentEncoding(r.ContentEncoding)
		if err != nil {
			return core.MultipartUpload{}, core.InvalidParameter("contentEncoding", "").Wrap(err)
		}
		r.ContentEncoding = enc
	}
	md := core.ObjectMetadata{Mimetype: r.ContentType, CacheControl: r.CacheControl, ContentEncoding: r.ContentEncoding}
	w := core.ObjectWrite{BucketID: r.BucketID, Name: r.Key, OwnerID: r.OwnerID, Metadata: md, UserMetadata: r.UserMetadata}
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, r.BucketID, core.LockNone)
		if err != nil {
			return err
		}
		if r.ContentType != "" && len(b.AllowedMimeTypes) > 0 {
			if err := media.CheckMimeType(r.ContentType, b.AllowedMimeTypes); err != nil {
				return core.InvalidMimeType(r.ContentType).Wrap(err)
			}
		}
		return s.canWrite(ctx, tx, w, true)
	})
	if err != nil {
		return core.MultipartUpload{}, err
	}
	version := s.newID()
	id, err := s.backend.CreateMultipart(ctx, s.loc(r.BucketID, r.Key, version), core.PutOptions{
		ContentType: r.ContentType, CacheControl: r.CacheControl, ContentEncoding: r.ContentEncoding, Size: -1,
	})
	if err != nil {
		return core.MultipartUpload{}, fmt.Errorf("create backend multipart upload: %w", err)
	}
	if id == "" {
		return core.MultipartUpload{}, core.InvalidUploadID("")
	}
	var u core.MultipartUpload
	err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		u, err = tx.CreateMultipartUpload(ctx, core.MultipartUpload{
			ID: id, BucketID: r.BucketID, Key: r.Key, Version: version, OwnerID: r.OwnerID,
			Metadata: &md, UserMetadata: r.UserMetadata,
		})
		return err
	})
	return u, err
}

// findUpload returns an upload and checks that the caller may still write
// its key.
func (s *Service) findUpload(ctx context.Context, bucketID, key, uploadID, ownerID string) (core.MultipartUpload, core.Bucket, error) {
	if uploadID == "" {
		return core.MultipartUpload{}, core.Bucket{}, core.InvalidUploadID("")
	}
	var u core.MultipartUpload
	var b core.Bucket
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		if u, err = tx.FindMultipartUpload(ctx, bucketID, key, uploadID, core.LockNone); err != nil {
			return err
		}
		if b, err = tx.FindBucket(ctx, bucketID, core.LockNone); err != nil {
			return err
		}
		w := core.ObjectWrite{BucketID: bucketID, Name: key, OwnerID: ownerID, UserMetadata: u.UserMetadata}
		if u.Metadata != nil {
			w.Metadata = *u.Metadata
		}
		return s.canWrite(ctx, tx, w, true)
	})
	return u, b, err
}

// reserve adds n bytes to an upload's progress, refusing to pass limit.
func (s *Service) reserve(ctx context.Context, uploadID string, n, limit int64) error {
	return s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		total, err := tx.AddMultipartProgress(ctx, uploadID, n)
		if err != nil {
			return err
		}
		if total > limit {
			return core.EntityTooLarge("", "")
		}
		return nil
	})
}

// release gives back bytes reserved for a part that failed.
func (s *Service) release(ctx context.Context, uploadID string, n int64) {
	ctx = context.WithoutCancel(ctx)
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.AddMultipartProgress(ctx, uploadID, -n)
		return err
	})
	if err != nil {
		s.cfg.Logger.ErrorContext(ctx, "release multipart upload progress", "tenant", s.tenant.ID, "upload", uploadID, "error", err)
	}
}

func checkPartNumber(n int) error {
	if n < 1 || n > MaxPartNumber {
		return core.InvalidArgument(fmt.Sprintf("Part number must be an integer between 1 and %d, inclusive", MaxPartNumber))
	}
	return nil
}

// UploadPart stores one part of a multipart upload and returns its
// entity-tag. size must be the exact body length.
func (s *Service) UploadPart(ctx context.Context, bucketID, key, uploadID, ownerID string, part int, body io.Reader, size int64) (string, error) {
	if size < 0 {
		return "", core.MissingContentLength()
	}
	if err := checkPartNumber(part); err != nil {
		return "", err
	}
	u, b, err := s.findUpload(ctx, bucketID, key, uploadID, ownerID)
	if err != nil {
		return "", err
	}
	if err := s.reserve(ctx, uploadID, size, s.objectSizeLimit(b.FileSizeLimit)); err != nil {
		return "", err
	}
	eTag, err := s.backend.UploadPart(ctx, s.loc(bucketID, key, u.Version), uploadID, part, &exactReader{r: body, n: size}, size)
	if err == nil {
		err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			_, err := tx.PutPart(ctx, core.Part{UploadID: uploadID, BucketID: bucketID, Key: key, Version: u.Version, PartNumber: part, Size: size, ETag: eTag, OwnerID: ownerID})
			return err
		})
	}
	if err != nil {
		s.release(ctx, uploadID, size)
		if errors.Is(err, errTooLarge) || errors.Is(err, io.ErrUnexpectedEOF) {
			return "", core.InvalidRequest("The part body does not match its Content-Length").Wrap(err)
		}
		return "", fmt.Errorf("upload part: %w", err)
	}
	return eTag, nil
}

// exactReader fails when the body is longer or shorter than n.
type exactReader struct {
	r io.Reader
	n int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	e.n -= int64(n)
	switch {
	case e.n < 0:
		return n, errTooLarge
	case errors.Is(err, io.EOF) && e.n > 0:
		return n, io.ErrUnexpectedEOF
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF is returned as is.
}

// CopyPartRequest copies a range of an object into a part.
type CopyPartRequest struct {
	BucketID string
	Key      string
	UploadID string
	OwnerID  string
	Part     int
	// SourceBucketID and SourceName name the current version to copy.
	SourceBucketID string
	SourceName     string
	// Range is the S3 x-amz-copy-source-range header, if any.
	Range string
}

// UploadPartCopy fills a part from an existing object.
func (s *Service) UploadPartCopy(ctx context.Context, r CopyPartRequest) (string, time.Time, error) {
	if err := checkPartNumber(r.Part); err != nil {
		return "", time.Time{}, err
	}
	src, err := s.FindObject(ctx, r.SourceBucketID, r.SourceName, "")
	if err != nil {
		return "", time.Time{}, err
	}
	size := src.Size()
	var rg *delivery.ByteRange
	if r.Range != "" {
		parsed, err := delivery.ParseCopySourceRange(r.Range, size)
		if err != nil {
			return "", time.Time{}, core.InvalidRange().Wrap(err)
		}
		rg, size = &parsed, parsed.Length()
	}
	u, b, err := s.findUpload(ctx, r.BucketID, r.Key, r.UploadID, r.OwnerID)
	if err != nil {
		return "", time.Time{}, err
	}
	if err := s.reserve(ctx, r.UploadID, size, s.objectSizeLimit(b.FileSizeLimit)); err != nil {
		return "", time.Time{}, err
	}
	eTag, lastModified, err := s.backend.UploadPartCopy(ctx, s.loc(r.BucketID, r.Key, u.Version), r.UploadID, r.Part, s.loc(src.BucketID, src.Name, src.Version), rg)
	if err == nil {
		err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			_, err := tx.PutPart(ctx, core.Part{UploadID: r.UploadID, BucketID: r.BucketID, Key: r.Key, Version: u.Version, PartNumber: r.Part, Size: size, ETag: eTag, OwnerID: r.OwnerID})
			return err
		})
	}
	if err != nil {
		s.release(ctx, r.UploadID, size)
		if missingSource(err) {
			return "", time.Time{}, core.NoSuchKey(r.SourceName).Wrap(err)
		}
		return "", time.Time{}, fmt.Errorf("copy part: %w", err)
	}
	return eTag, lastModified, nil
}

// CompleteRequest completes a multipart upload.
type CompleteRequest struct {
	BucketID string
	Key      string
	UploadID string
	OwnerID  string
	// Parts lists the parts in ascending order; empty means every uploaded
	// part.
	Parts []core.CompletedPart
	// CreateOnly is If-None-Match: *; an existing object fails the
	// completion with PreconditionFailed.
	CreateOnly bool
}

// CompleteMultipart assembles the parts and commits the new version.
func (s *Service) CompleteMultipart(ctx context.Context, r CompleteRequest) (core.Object, error) {
	if r.UploadID == "" {
		return core.Object{}, core.InvalidUploadID("")
	}
	for i := 1; i < len(r.Parts); i++ {
		if r.Parts[i].PartNumber <= r.Parts[i-1].PartNumber {
			return core.Object{}, core.InvalidPartOrder()
		}
	}
	var u core.MultipartUpload
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		if u, err = tx.FindMultipartUpload(ctx, r.BucketID, r.Key, r.UploadID, core.LockNone); err != nil {
			return err
		}
		w := core.ObjectWrite{BucketID: r.BucketID, Name: r.Key, OwnerID: r.OwnerID, UserMetadata: u.UserMetadata}
		if u.Metadata != nil {
			w.Metadata = *u.Metadata
		}
		if err := s.canWrite(ctx, tx, w, !r.CreateOnly); err != nil {
			return preconditionIf(r.CreateOnly, err)
		}
		if len(r.Parts) > 0 {
			return nil
		}
		parts, err := tx.ListParts(ctx, r.UploadID, 0, MaxPartNumber)
		for _, p := range parts {
			r.Parts = append(r.Parts, core.CompletedPart{PartNumber: p.PartNumber, ETag: p.ETag})
		}
		return err
	})
	if err != nil {
		return core.Object{}, err
	}
	loc := s.loc(r.BucketID, r.Key, u.Version)
	md, err := s.backend.CompleteMultipart(ctx, loc, r.UploadID, r.Parts)
	if err != nil {
		if core.HasCode(err, core.CodeInvalidPart) || core.HasCode(err, core.CodeNoSuchUpload) {
			return core.Object{}, err
		}
		return core.Object{}, fmt.Errorf("complete backend multipart upload: %w", err)
	}
	if u.Metadata != nil {
		md.CacheControl, md.ContentEncoding = u.Metadata.CacheControl, u.Metadata.ContentEncoding
		if u.Metadata.Mimetype != "" {
			md.Mimetype = u.Metadata.Mimetype
		}
	}
	w := core.ObjectWrite{BucketID: r.BucketID, Name: r.Key, Version: u.Version, OwnerID: r.OwnerID, Metadata: md, UserMetadata: u.UserMetadata}
	up, err := s.commitWrite(ctx, w, !r.CreateOnly, core.UploadS3, core.EventObjectCreatedPost, core.EventObjectCreatedPut)
	if err != nil {
		if r.CreateOnly && core.HasCode(err, core.CodeKeyAlreadyExists) {
			s.dropUpload(ctx, r.UploadID)
			s.cleanupUncommitted(ctx, r.BucketID, r.Key, u.Version)
			return core.Object{}, core.PreconditionFailed().Wrap(err)
		}
		return core.Object{}, err
	}
	s.dropUpload(ctx, r.UploadID)
	return up.Object, nil
}

func preconditionIf(createOnly bool, err error) error {
	if createOnly && core.HasCode(err, core.CodeKeyAlreadyExists) {
		return core.PreconditionFailed().Wrap(err)
	}
	return err
}

func (s *Service) dropUpload(ctx context.Context, uploadID string) {
	ctx = context.WithoutCancel(ctx)
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return tx.DeleteMultipartUpload(ctx, uploadID)
	})
	if err != nil {
		s.cfg.Logger.ErrorContext(ctx, "remove a consumed multipart upload", "tenant", s.tenant.ID, "upload", uploadID, "error", err)
	}
}

// AbortMultipart abandons an upload and its parts.
func (s *Service) AbortMultipart(ctx context.Context, bucketID, key, uploadID, ownerID string) error {
	u, _, err := s.findUpload(ctx, bucketID, key, uploadID, ownerID)
	if err != nil {
		return err
	}
	if err := s.backend.AbortMultipart(ctx, s.loc(bucketID, key, u.Version), uploadID); err != nil && !core.HasCode(err, core.CodeNoSuchUpload) {
		return fmt.Errorf("abort backend multipart upload: %w", err)
	}
	return s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return tx.DeleteMultipartUpload(ctx, uploadID)
	})
}

// ListParts returns up to limit parts numbered above after, and whether more
// follow.
func (s *Service) ListParts(ctx context.Context, bucketID, key, uploadID string, after, limit int) ([]core.Part, bool, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	var parts []core.Part
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.FindMultipartUpload(ctx, bucketID, key, uploadID, core.LockNone); err != nil {
			return err
		}
		var err error
		parts, err = tx.ListParts(ctx, uploadID, after, limit+1)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	more := len(parts) > limit
	return parts[:min(len(parts), limit)], more, nil
}

// UploadsPage is a page of ListMultipartUploads.
type UploadsPage struct {
	Uploads        []core.MultipartUpload
	CommonPrefixes []string
	Truncated      bool
	NextKeyMarker  string
	NextUploadID   string
}

// ListMultipartUploads lists a bucket's uploads in progress, folding keys
// into common prefixes at the delimiter.
func (s *Service) ListMultipartUploads(ctx context.Context, bucketID string, opts core.MultipartListOptions) (UploadsPage, error) {
	if opts.Limit <= 0 || opts.Limit > 1000 {
		opts.Limit = 1000
	}
	var rows []core.MultipartUpload
	err := s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		if _, err := tx.FindBucket(ctx, bucketID, core.LockNone); err != nil {
			return err
		}
		var err error
		rows, err = tx.ListMultipartUploads(ctx, bucketID, opts)
		return err
	})
	if err != nil {
		return UploadsPage{}, err
	}
	var p UploadsPage
	n := 0
	for _, u := range rows {
		if prefix, ok := listing.CommonPrefix(u.Key, opts.Prefix, opts.Delimiter); ok {
			if !slices.Contains(p.CommonPrefixes, prefix) {
				if n == opts.Limit {
					p.Truncated = true
					break
				}
				p.CommonPrefixes = append(p.CommonPrefixes, prefix)
				n++
				p.NextKeyMarker, p.NextUploadID = u.Key, u.ID
			}
			continue
		}
		if n == opts.Limit {
			p.Truncated = true
			break
		}
		p.Uploads = append(p.Uploads, u)
		n++
		p.NextKeyMarker, p.NextUploadID = u.Key, u.ID
	}
	// The store returns at most Limit+1 rows; when folding consumed them
	// all, more may follow.
	if !p.Truncated && len(rows) <= opts.Limit {
		p.NextKeyMarker, p.NextUploadID = "", ""
	} else {
		p.Truncated = true
	}
	return p, nil
}
