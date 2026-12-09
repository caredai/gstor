package storage

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/media"
	"github.com/caredai/gstor/libs/naming"
)

// UploadRequest is an object to write.
type UploadRequest struct {
	BucketID string
	Name     string
	OwnerID  string
	// Upsert allows replacing a live object.
	Upsert bool
	Body   io.Reader
	// Size is the body length, or -1 when unknown.
	Size            int64
	ContentType     string
	CacheControl    string
	ContentEncoding string
	XRobotsTag      string
	UserMetadata    map[string]any
	UploadType      core.UploadType
}

// Uploaded is a committed upload.
type Uploaded struct {
	Object core.Object
	// Created is true when the key had no live object before.
	Created bool
}

// errTooLarge marks a body that outgrew its limit while streaming.
var errTooLarge = errors.New("body exceeds the size limit")

type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n < 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > l.n+1 {
		p = p[:l.n+1]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	if l.n < 0 {
		return n, errTooLarge
	}
	return n, err //nolint:wrapcheck // io.Reader contract: io.EOF is returned as is.
}

// Upload writes an object: it checks the bucket's limits and the caller's
// policies, streams the body to the backend under a new version, and
// commits the row.
func (s *Service) Upload(ctx context.Context, r UploadRequest) (Uploaded, error) {
	if err := checkKey(r.Name); err != nil {
		return Uploaded{}, err
	}
	if r.ContentType == "" {
		r.ContentType = "application/octet-stream"
	}
	if r.CacheControl == "" {
		r.CacheControl = "no-cache"
	}
	if r.XRobotsTag != "" {
		if err := media.CheckXRobotsTag(r.XRobotsTag); err != nil {
			return Uploaded{}, core.InvalidParameter("x-robots-tag", err.Error()).Wrap(err)
		}
	}
	if r.ContentEncoding != "" {
		enc, err := media.NormalizeContentEncoding(r.ContentEncoding)
		if err != nil {
			return Uploaded{}, core.InvalidParameter("contentEncoding", "").Wrap(err)
		}
		r.ContentEncoding = enc
	}
	if r.UploadType == "" {
		r.UploadType = core.UploadStandard
	}

	var bucket core.Bucket
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		bucket, err = tx.FindBucket(ctx, r.BucketID, core.LockNone)
		return err
	})
	if err != nil {
		return Uploaded{}, err
	}
	folder := naming.IsEmptyFolderPlaceholder(r.Name)
	limit := int64(0)
	if !folder {
		limit = s.fileSizeLimit(bucket.FileSizeLimit)
		if len(bucket.AllowedMimeTypes) > 0 {
			if err := media.CheckMimeType(r.ContentType, bucket.AllowedMimeTypes); err != nil {
				return Uploaded{}, core.InvalidMimeType(r.ContentType).Wrap(err)
			}
		}
	}
	if r.Size > limit {
		return Uploaded{}, core.EntityTooLarge("", "")
	}

	draft := core.ObjectWrite{
		BucketID: r.BucketID, Name: r.Name, OwnerID: r.OwnerID, UserMetadata: r.UserMetadata,
		Metadata: core.ObjectMetadata{
			Mimetype: r.ContentType, CacheControl: r.CacheControl, ContentEncoding: r.ContentEncoding,
			XRobotsTag: r.XRobotsTag, Size: max(r.Size, 0), ContentLength: max(r.Size, 0),
		},
	}
	if err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return s.canWrite(ctx, tx, draft, r.Upsert)
	}); err != nil {
		return Uploaded{}, err
	}

	version := s.newID()
	md, err := s.backend.Put(ctx, s.loc(r.BucketID, r.Name, version), &limitedReader{r: r.Body, n: limit}, core.PutOptions{
		ContentType: r.ContentType, CacheControl: r.CacheControl, ContentEncoding: r.ContentEncoding, Size: r.Size,
	})
	if err != nil {
		s.cleanupUncommitted(ctx, r.BucketID, r.Name, version)
		if errors.Is(err, errTooLarge) {
			return Uploaded{}, core.EntityTooLarge("", "").Wrap(err)
		}
		return Uploaded{}, fmt.Errorf("store object bytes: %w", err)
	}
	md.Mimetype, md.CacheControl, md.ContentEncoding, md.XRobotsTag = r.ContentType, r.CacheControl, r.ContentEncoding, r.XRobotsTag

	w := draft
	w.Version, w.Metadata = version, md
	up, err := s.commitWrite(ctx, w, r.Upsert, r.UploadType, core.EventObjectCreatedPost, core.EventObjectCreatedPut)
	if err != nil {
		s.cleanupUncommitted(ctx, r.BucketID, r.Name, version)
		return Uploaded{}, err
	}
	return up, nil
}

// canWrite probes whether the caller may write w: as an INSERT, or as an
// INSERT ... ON CONFLICT DO UPDATE for an upsert. A create over a delete
// marker is probed as the upsert it performs.
func (s *Service) canWrite(ctx context.Context, tx core.Tx, w core.ObjectWrite, upsert bool) error {
	err := tx.Probe(ctx, func(ctx context.Context, caller, _ core.Tx) error {
		if upsert {
			_, err := caller.UpsertCurrent(ctx, w)
			return err
		}
		_, err := caller.InsertObject(ctx, w)
		return err
	})
	if upsert || !errors.Is(err, core.ErrKeyAlreadyExists) {
		return err
	}
	cur, ferr := tx.FindObject(ctx, w.BucketID, w.Name, core.FindObjectOptions{IncludeDeleteMarkers: true})
	if ferr != nil {
		return ferr
	}
	if cur == nil || !cur.IsDeleteMarker {
		return err
	}
	return tx.Probe(ctx, func(ctx context.Context, caller, _ core.Tx) error {
		_, err := caller.UpsertCurrent(ctx, w)
		return err
	})
}

// commitWrite commits a written version: it locks the key, re-checks the
// caller's policies under the lock and writes the row, queueing the
// deletion of replaced bytes and the webhook.
func (s *Service) commitWrite(ctx context.Context, w core.ObjectWrite, upsert bool, uploadType core.UploadType, created, replaced core.EventType) (Uploaded, error) {
	var up Uploaded
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		up, err = s.commitWriteTx(ctx, tx, w, upsert, uploadType, created, replaced)
		return err
	})
	return up, err
}

// commitWriteTx is commitWrite in a service transaction.
func (s *Service) commitWriteTx(ctx context.Context, tx core.Tx, w core.ObjectWrite, upsert bool, uploadType core.UploadType, created, replaced core.EventType) (Uploaded, error) {
	var up Uploaded
	err := func() error {
		if err := tx.LockObjects(ctx, []core.ObjectKey{{BucketID: w.BucketID, Name: w.Name}}, s.cfg.LockTimeout); err != nil {
			return err
		}
		status, err := versioning(ctx, tx, w.BucketID)
		if err != nil {
			return err
		}
		if done, err := tx.FindObject(ctx, w.BucketID, w.Name, core.FindObjectOptions{Version: w.Version}); err != nil {
			return err
		} else if done != nil {
			// A replayed completion: the first run committed.
			up = Uploaded{Object: *done}
			return nil
		}
		cur, err := tx.FindObject(ctx, w.BucketID, w.Name, core.FindObjectOptions{IncludeDeleteMarkers: true, Lock: core.LockUpdate})
		if err != nil {
			return err
		}
		live := cur != nil && !cur.IsDeleteMarker
		if live && !upsert {
			return core.KeyAlreadyExists(w.Name)
		}
		if err := s.canWrite(ctx, tx, w, upsert); err != nil {
			return err
		}
		written, err := tx.WriteObject(ctx, w, status)
		if err != nil {
			return err
		}
		up = Uploaded{Object: written.Object, Created: !live}
		freed := written.Replaced.FreedBy(w.Version)
		event := created
		if upsert && live {
			event = replaced
		}
		job := s.webhook(event, w.BucketID, written.Object, s.now())
		job.UploadType = uploadType
		job.BytesChanged = w.Metadata.Size - freed.Size()
		job.ObjectsChanged = 1 - freed.Objects()
		job.Replaced = freed
		jobs := []core.Job{job}
		if freed != nil {
			jobs = append(jobs, s.deleteJob(w.BucketID, w.Name, freed.Version))
		}
		return tx.Enqueue(ctx, jobs...)
	}()
	return up, err
}
