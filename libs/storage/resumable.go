package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/media"
	"github.com/caredai/gstor/libs/naming"
)

// Resumable upload part sizes.
const (
	// DefaultResumablePartSize is the backend part size of resumable
	// uploads.
	DefaultResumablePartSize = 50 << 20
	// MinResumablePartSize is the smallest part size backends accept.
	MinResumablePartSize = 5 << 20
)

// Resumable upload errors that the TUS protocol answers in its own terms.
var (
	// ErrResumableOffset reports a write at an offset other than the
	// upload's.
	ErrResumableOffset = errors.New("upload offset conflict")
	// ErrResumableSize reports a write past the upload's length.
	ErrResumableSize = errors.New("upload length exceeded")
)

// ResumableRequest starts a resumable upload.
type ResumableRequest struct {
	BucketID string
	Name     string
	OwnerID  string
	// Length is the total size of the upload.
	Length int64
	// Upsert allows the upload to replace a live object.
	Upsert          bool
	ContentType     string
	CacheControl    string
	ContentEncoding string
	UserMetadata    map[string]any
	// Metadata is the client's encoded upload metadata, kept to be
	// returned as is.
	Metadata string
}

// ResumableUpload is the state of a resumable upload. Its bytes go to a
// backend multipart upload in parts of the configured size; the bytes of
// an incomplete part wait in a tail object until the next write. The
// state is kept beside the version's bytes.
type ResumableUpload struct {
	BucketID        string          `json:"bucket_id"`
	Name            string          `json:"name"`
	Version         string          `json:"version"`
	Length          int64           `json:"length"`
	Offset          int64           `json:"offset"`
	Upsert          bool            `json:"upsert,omitempty"`
	ContentType     string          `json:"content_type"`
	CacheControl    string          `json:"cache_control"`
	ContentEncoding string          `json:"content_encoding,omitempty"`
	UserMetadata    map[string]any  `json:"user_metadata,omitempty"`
	Metadata        string          `json:"metadata,omitempty"`
	CreatedAt       time.Time       `json:"created_at"`
	MultipartID     string          `json:"multipart_id,omitempty"`
	Parts           []resumablePart `json:"parts,omitempty"`
	// Tail is the length of the bytes waiting in the tail object.
	Tail int64 `json:"tail,omitempty"`

	// Object is the committed object once the upload is complete.
	Object *core.Object `json:"-"`
}

type resumablePart struct {
	Number int    `json:"number"`
	Size   int64  `json:"size"`
	ETag   string `json:"etag"`
}

// Done reports whether every byte has arrived.
func (u *ResumableUpload) Done() bool { return u.Offset == u.Length }

// The backend keys of a resumable upload in flight: its version with these
// suffixes.
const (
	resumableInfoSuffix = ".info"
	resumablePartSuffix = ".part"
)

func (s *Service) resumableInfo(bucketID, name, version string) naming.Location {
	return s.loc(bucketID, name, version+resumableInfoSuffix)
}

func (s *Service) resumableTail(bucketID, name, version string) naming.Location {
	return s.loc(bucketID, name, version+resumablePartSuffix)
}

func (s *Service) partSize() int64 {
	if s.cfg.ResumablePartSize <= 0 {
		return DefaultResumablePartSize
	}
	return max(s.cfg.ResumablePartSize, MinResumablePartSize)
}

// draft is the write a resumable upload performs for owner.
func (u *ResumableUpload) draft(owner string) core.ObjectWrite {
	return core.ObjectWrite{
		BucketID: u.BucketID, Name: u.Name, OwnerID: owner, UserMetadata: u.UserMetadata,
		Metadata: core.ObjectMetadata{Mimetype: u.ContentType, CacheControl: u.CacheControl, ContentEncoding: u.ContentEncoding, Size: u.Length},
	}
}

// CreateResumable starts a resumable upload after checking the bucket's
// limits and the caller's policies. An empty upload is committed at once.
func (s *Service) CreateResumable(ctx context.Context, r ResumableRequest) (*ResumableUpload, error) {
	if err := checkBucketName(r.BucketID); err != nil {
		return nil, err
	}
	if err := checkKey(r.Name); err != nil {
		return nil, err
	}
	if r.Length < 0 {
		return nil, core.InvalidParameter("Upload-Length", "")
	}
	if r.ContentType == "" {
		r.ContentType = "application/octet-stream"
	}
	if r.CacheControl == "" {
		r.CacheControl = "no-cache"
	}
	if r.ContentEncoding != "" {
		enc, err := media.NormalizeContentEncoding(r.ContentEncoding)
		if err != nil {
			return nil, core.InvalidParameter("contentEncoding", "").Wrap(err)
		}
		r.ContentEncoding = enc
	}
	u := &ResumableUpload{
		BucketID: r.BucketID, Name: r.Name, Version: s.newID(), Length: r.Length, Upsert: r.Upsert,
		ContentType: r.ContentType, CacheControl: r.CacheControl, ContentEncoding: r.ContentEncoding,
		UserMetadata: r.UserMetadata, Metadata: r.Metadata, CreatedAt: s.now().UTC(),
	}
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		b, err := tx.FindBucket(ctx, r.BucketID, core.LockNone)
		if err != nil {
			return err
		}
		if r.Length > s.objectSizeLimit(b.FileSizeLimit) {
			return core.EntityTooLarge("", "")
		}
		if len(b.AllowedMimeTypes) > 0 {
			if err := media.CheckMimeType(r.ContentType, b.AllowedMimeTypes); err != nil {
				return core.InvalidMimeType(r.ContentType).Wrap(err)
			}
		}
		return s.canWrite(ctx, tx, u.draft(r.OwnerID), r.Upsert)
	})
	if err != nil {
		return nil, err
	}
	loc := s.loc(u.BucketID, u.Name, u.Version)
	if r.Length == 0 {
		md, err := s.backend.Put(ctx, loc, bytes.NewReader(nil), core.PutOptions{ContentType: u.ContentType, CacheControl: u.CacheControl, ContentEncoding: u.ContentEncoding})
		if err != nil {
			return nil, fmt.Errorf("store object bytes: %w", err)
		}
		err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			return s.commitResumable(ctx, tx, u, r.OwnerID, md)
		})
		if err != nil {
			s.cleanupUncommitted(ctx, u.BucketID, u.Name, u.Version)
			return nil, err
		}
		return u, nil
	}
	if u.MultipartID, err = s.backend.CreateMultipart(ctx, loc, core.PutOptions{
		ContentType: u.ContentType, CacheControl: u.CacheControl, ContentEncoding: u.ContentEncoding, Size: r.Length,
	}); err != nil {
		return nil, fmt.Errorf("create backend multipart upload: %w", err)
	}
	if err := s.saveResumable(ctx, u); err != nil {
		_ = s.backend.AbortMultipart(context.WithoutCancel(ctx), loc, u.MultipartID)
		return nil, err
	}
	return u, nil
}

func (s *Service) saveResumable(ctx context.Context, u *ResumableUpload) error {
	data, err := json.Marshal(u)
	if err != nil {
		return fmt.Errorf("encode upload state: %w", err)
	}
	_, err = s.backend.Put(ctx, s.resumableInfo(u.BucketID, u.Name, u.Version), bytes.NewReader(data), core.PutOptions{
		ContentType: "application/json", Size: int64(len(data)),
	})
	if err != nil {
		return fmt.Errorf("store upload state: %w", err)
	}
	return nil
}

func (s *Service) loadResumable(ctx context.Context, bucketID, name, version string) (*ResumableUpload, error) {
	r, err := s.backend.Get(ctx, s.resumableInfo(bucketID, name, version), core.GetOptions{})
	if err != nil {
		if core.HasCode(err, core.CodeNoSuchKey) {
			return nil, core.NoSuchUpload(version).Wrap(err)
		}
		return nil, fmt.Errorf("read upload state: %w", err)
	}
	defer func() { _ = r.Body.Close() }()
	var u ResumableUpload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&u); err != nil {
		return nil, fmt.Errorf("decode upload state: %w", err)
	}
	if u.BucketID != bucketID || u.Name != name || u.Version != version {
		return nil, core.NoSuchUpload(version)
	}
	return &u, nil
}

// GetResumable returns a resumable upload the caller may still write.
func (s *Service) GetResumable(ctx context.Context, bucketID, name, version, ownerID string) (*ResumableUpload, error) {
	u, err := s.loadResumable(ctx, bucketID, name, version)
	if err != nil {
		return nil, err
	}
	err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return s.canWrite(ctx, tx, u.draft(ownerID), u.Upsert)
	})
	return u, err
}

// lockResumable runs fn holding the upload's advisory lock, which
// serializes writes and termination.
func (s *Service) lockResumable(ctx context.Context, bucketID, version string, fn func(ctx context.Context, tx core.Tx) error) error {
	return s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		// Object locks start with a bucket ID, never with "/", so the lock
		// is the upload's own.
		if err := tx.LockObjects(ctx, []core.ObjectKey{{BucketID: "/resumable", Name: bucketID + "/" + version}}, s.cfg.LockTimeout); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

// WriteResumable appends body at offset, which must be the upload's
// offset, and commits the object once every byte has arrived. Bytes past
// the upload's length are ignored. Bytes received before body fails are
// kept.
func (s *Service) WriteResumable(ctx context.Context, bucketID, name, version, ownerID string, offset int64, body io.Reader) (*ResumableUpload, error) {
	var u *ResumableUpload
	completed := false
	err := s.lockResumable(ctx, bucketID, version, func(ctx context.Context, tx core.Tx) error {
		var err error
		if u, err = s.loadResumable(ctx, bucketID, name, version); err != nil {
			return err
		}
		if err := s.canWrite(ctx, tx, u.draft(ownerID), u.Upsert); err != nil {
			return err
		}
		if offset != u.Offset {
			return ErrResumableOffset
		}
		if err := s.appendResumable(ctx, u, io.LimitReader(body, u.Length-u.Offset)); err != nil {
			return err
		}
		if !u.Done() {
			return nil
		}
		parts := make([]core.CompletedPart, len(u.Parts))
		for i, p := range u.Parts {
			parts[i] = core.CompletedPart{PartNumber: p.Number, ETag: p.ETag}
		}
		md, err := s.backend.CompleteMultipart(ctx, s.loc(u.BucketID, u.Name, u.Version), u.MultipartID, parts)
		if err != nil {
			return fmt.Errorf("complete backend multipart upload: %w", err)
		}
		completed = true
		return s.commitResumable(ctx, tx, u, ownerID, md)
	})
	if err != nil && completed {
		u.Object = nil
		s.cleanupUncommitted(ctx, bucketID, name, version)
	}
	return u, err
}

// appendResumable streams body into backend parts, keeping an incomplete
// part as the tail, and saves the state, even when body fails.
func (s *Service) appendResumable(ctx context.Context, u *ResumableUpload, body io.Reader) (err error) {
	spool, err := os.CreateTemp("", "gstor-resumable-*")
	if err != nil {
		return fmt.Errorf("create spool file: %w", err)
	}
	defer func() {
		_ = spool.Close()
		_ = os.Remove(spool.Name())
	}()
	tailLoc := s.resumableTail(u.BucketID, u.Name, u.Version)
	var size int64
	if u.Tail > 0 {
		r, err := s.backend.Get(ctx, tailLoc, core.GetOptions{})
		if err != nil {
			return fmt.Errorf("read upload tail: %w", err)
		}
		size, err = io.Copy(spool, r.Body)
		_ = r.Body.Close()
		if err != nil || size != u.Tail {
			return fmt.Errorf("read upload tail: %d of %d bytes: %w", size, u.Tail, err)
		}
	}
	// Whatever happens below, the state records what reached the backend.
	keep := context.WithoutCancel(ctx)
	hadTail := u.Tail > 0
	defer func() {
		u.Tail = size
		if size > 0 && !u.Done() {
			if _, serr := spool.Seek(0, io.SeekStart); serr != nil {
				err = errors.Join(err, serr)
				return
			}
			if _, perr := s.backend.Put(keep, tailLoc, io.LimitReader(spool, size), core.PutOptions{Size: size}); perr != nil {
				err = errors.Join(err, fmt.Errorf("store upload tail: %w", perr))
				return
			}
		} else if hadTail {
			_, _ = s.backend.Delete(keep, tailLoc)
		}
		if serr := s.saveResumable(keep, u); serr != nil {
			err = errors.Join(err, serr)
		}
	}()
	partSize := s.partSize()
	for !u.Done() {
		n, rerr := io.CopyN(spool, body, partSize-size)
		size += n
		u.Offset += n
		if size == partSize || (u.Done() && size > 0) {
			if err := s.uploadResumablePart(ctx, u, spool, size); err != nil {
				u.Offset -= size
				size = 0
				return err
			}
			size = 0
			if err := spool.Truncate(0); err != nil {
				return fmt.Errorf("reset spool file: %w", err)
			}
			if _, err := spool.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("reset spool file: %w", err)
			}
		}
		if errors.Is(rerr, io.EOF) {
			return nil
		}
		if rerr != nil {
			return rerr
		}
	}
	return nil
}

func (s *Service) uploadResumablePart(ctx context.Context, u *ResumableUpload, spool *os.File, size int64) error {
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind spool file: %w", err)
	}
	number := len(u.Parts) + 1
	eTag, err := s.backend.UploadPart(ctx, s.loc(u.BucketID, u.Name, u.Version), u.MultipartID, number, io.LimitReader(spool, size), size)
	if err != nil {
		return fmt.Errorf("upload part %d: %w", number, err)
	}
	u.Parts = append(u.Parts, resumablePart{Number: number, Size: size, ETag: eTag})
	return nil
}

// commitResumable commits the upload's object and drops its state.
func (s *Service) commitResumable(ctx context.Context, tx core.Tx, u *ResumableUpload, ownerID string, md core.ObjectMetadata) error {
	md.Mimetype, md.CacheControl, md.ContentEncoding = u.ContentType, u.CacheControl, u.ContentEncoding
	w := u.draft(ownerID)
	w.Version, w.Metadata = u.Version, md
	up, err := s.commitWriteTx(ctx, tx, w, u.Upsert, core.UploadResumable, core.EventObjectCreatedPost, core.EventObjectCreatedPut)
	// A failed commit is final: the caller drops the uncommitted bytes.
	_, _ = s.backend.Delete(context.WithoutCancel(ctx), s.resumableInfo(u.BucketID, u.Name, u.Version))
	if err != nil {
		return err
	}
	u.Object = &up.Object
	return nil
}

// DeleteResumable abandons a resumable upload and its bytes.
func (s *Service) DeleteResumable(ctx context.Context, bucketID, name, version, ownerID string) error {
	return s.lockResumable(ctx, bucketID, version, func(ctx context.Context, tx core.Tx) error {
		u, err := s.loadResumable(ctx, bucketID, name, version)
		if err != nil {
			return err
		}
		if err := s.canWrite(ctx, tx, u.draft(ownerID), u.Upsert); err != nil {
			return err
		}
		return s.dropResumable(ctx, u)
	})
}

// ExpireResumable abandons a resumable upload past its expiry, without
// checking the caller's policies.
func (s *Service) ExpireResumable(ctx context.Context, bucketID, name, version string) error {
	return s.lockResumable(ctx, bucketID, version, func(ctx context.Context, _ core.Tx) error {
		u, err := s.loadResumable(ctx, bucketID, name, version)
		if err != nil {
			return err
		}
		return s.dropResumable(ctx, u)
	})
}

func (s *Service) dropResumable(ctx context.Context, u *ResumableUpload) error {
	loc := s.loc(u.BucketID, u.Name, u.Version)
	if err := s.backend.AbortMultipart(ctx, loc, u.MultipartID); err != nil && !core.HasCode(err, core.CodeNoSuchUpload) {
		return fmt.Errorf("abort backend multipart upload: %w", err)
	}
	_, err := s.backend.Delete(ctx, s.resumableInfo(u.BucketID, u.Name, u.Version), s.resumableTail(u.BucketID, u.Name, u.Version))
	if err != nil {
		return fmt.Errorf("delete upload state: %w", err)
	}
	return nil
}
