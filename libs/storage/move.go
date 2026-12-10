package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// MoveRequest moves an object version to another key.
type MoveRequest struct {
	BucketID     string
	Name         string
	Version      string
	DestBucketID string
	DestName     string
	OwnerID      string
	UploadType   core.UploadType
}

type moveStatuses struct{ src, dst core.VersioningStatus }

func (m moveStatuses) versioned() bool { return m.src.Versioned() || m.dst.Versioned() }

func readStatuses(ctx context.Context, tx core.Tx, src, dst string, lock core.Lock) (moveStatuses, error) {
	buckets, err := tx.FindBuckets(ctx, []string{src, dst}, lock)
	if err != nil {
		return moveStatuses{}, err
	}
	st := moveStatuses{src: core.VersioningDisabled, dst: core.VersioningDisabled}
	found := map[string]bool{}
	for _, b := range buckets {
		found[b.ID] = true
		if b.ID == src {
			st.src = b.Versioning
		}
		if b.ID == dst {
			st.dst = b.Versioning
		}
	}
	if !found[src] {
		return st, core.NoSuchBucket(src)
	}
	if !found[dst] {
		return st, core.NoSuchBucket(dst)
	}
	return st, nil
}

// authorizeMove runs the caller's policy checks a move needs. An
// unversioned move is the in-place UPDATE it performs; a versioned move is
// the DELETE of the source row plus the write at the destination.
func (s *Service) authorizeMove(ctx context.Context, caller, service core.Tx, src core.Object, w core.ObjectWrite, versioned bool) error {
	if !versioned {
		_, err := caller.RenameObject(ctx, src.BucketID, src.Name, src.Version, w)
		return err
	}
	deleted, _, err := caller.DeleteVersions(ctx, src.BucketID, []core.ObjectTarget{{Name: src.Name, Version: src.Version}}, true)
	if err != nil {
		return err
	}
	if len(deleted) == 0 {
		still, err := service.FindObject(ctx, src.BucketID, src.Name, core.FindObjectOptions{Version: src.Version})
		if err != nil {
			return err
		}
		if still == nil {
			return core.NoSuchKey(src.Name)
		}
		// The service role bypasses policies: when it cannot delete the
		// row either, a trigger skipped the delete. The probe rolls back.
		gone, _, err := service.DeleteVersions(ctx, src.BucketID, []core.ObjectTarget{{Name: src.Name, Version: src.Version}}, true)
		if err != nil {
			return err
		}
		if len(gone) == 0 {
			return core.ObjectWriteRejected()
		}
		return core.AccessDenied("")
	}
	_, err = caller.UpsertCurrent(ctx, w)
	return err
}

// Move moves an object version to another key, possibly in another bucket.
// The bytes are copied to a new version first; the rows then change in one
// transaction that re-checks everything under its locks.
func (s *Service) Move(ctx context.Context, r MoveRequest) (core.Object, error) {
	if err := checkKey(r.DestName); err != nil {
		return core.Object{}, err
	}
	if r.UploadType == "" {
		r.UploadType = core.UploadStandard
	}
	samePath := r.BucketID == r.DestBucketID && r.Name == r.DestName
	noop := samePath && r.Version == ""
	keys := []core.ObjectKey{{BucketID: r.BucketID, Name: r.Name}, {BucketID: r.DestBucketID, Name: r.DestName}}
	version := s.newID()
	draft := func(src core.Object) core.ObjectWrite {
		w := core.ObjectWrite{BucketID: r.DestBucketID, Name: r.DestName, Version: version, OwnerID: r.OwnerID, UserMetadata: src.UserMetadata}
		if src.Metadata != nil {
			w.Metadata = *src.Metadata
		}
		return w
	}

	// Authorize before copying any bytes. Nothing stays locked across the
	// copy; the commit below re-reads and re-checks everything.
	var statuses moveStatuses
	var src core.Object
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		return tx.Probe(ctx, func(ctx context.Context, caller, service core.Tx) error {
			if err := service.LockObjects(ctx, keys, s.cfg.LockTimeout); err != nil {
				return err
			}
			var err error
			if statuses, err = readStatuses(ctx, service, r.BucketID, r.DestBucketID, core.LockNone); err != nil {
				return err
			}
			o, err := caller.FindObject(ctx, r.BucketID, r.Name, core.FindObjectOptions{Version: r.Version})
			if err != nil {
				return err
			}
			if o == nil {
				return core.NoSuchKey(r.Name)
			}
			src = *o
			dst, err := service.FindObject(ctx, r.DestBucketID, r.DestName, core.FindObjectOptions{IncludeDeleteMarkers: true})
			if err != nil {
				return err
			}
			if dst != nil && !dst.IsDeleteMarker && !samePath {
				return core.KeyAlreadyExists(r.DestName)
			}
			if noop {
				return nil
			}
			return s.authorizeMove(ctx, caller, service, src, draft(src), statuses.versioned())
		})
	})
	if err != nil {
		return core.Object{}, err
	}
	if noop {
		return src, nil
	}

	dst := s.loc(r.DestBucketID, r.DestName, version)
	resolve := func() (*core.Object, error) {
		var o *core.Object
		err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			var err error
			o, err = tx.FindObject(ctx, r.BucketID, r.Name, core.FindObjectOptions{Version: r.Version})
			return err
		})
		return o, err
	}
	src, stored, err := s.copyBytes(ctx, src, resolve, func(src core.Object) (core.ObjectMetadata, error) {
		return s.backend.Copy(ctx, s.loc(src.BucketID, src.Name, src.Version), dst, core.CopyOptions{})
	})
	if err != nil {
		s.cleanupUncommitted(ctx, r.DestBucketID, r.DestName, version)
		if core.HasCode(err, core.CodeNoSuchKey) {
			return core.Object{}, err
		}
		return core.Object{}, fmt.Errorf("copy object bytes: %w", err)
	}

	var moved core.Object
	err = s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		if err := tx.LockObjects(ctx, keys, s.cfg.LockTimeout); err != nil {
			return err
		}
		locked, err := readStatuses(ctx, tx, r.BucketID, r.DestBucketID, core.LockShare)
		if err != nil {
			return err
		}
		if locked != statuses {
			return core.ResourceLocked().Wrap(fmt.Errorf("bucket versioning status changed while preparing the move"))
		}
		cur, err := tx.FindObject(ctx, r.BucketID, r.Name, core.FindObjectOptions{Version: r.Version, Lock: core.LockUpdate})
		if err != nil {
			return err
		}
		if cur == nil {
			return core.NoSuchKey(r.Name)
		}
		if cur.ID != src.ID || cur.Version != src.Version {
			return core.ResourceLocked().Wrap(fmt.Errorf("source object changed while preparing the move"))
		}
		existing, err := tx.FindObject(ctx, r.DestBucketID, r.DestName, core.FindObjectOptions{IncludeDeleteMarkers: true, Lock: core.LockUpdate})
		if err != nil {
			return err
		}
		if existing != nil && !existing.IsDeleteMarker && !samePath {
			return core.KeyAlreadyExists(r.DestName)
		}
		w := draft(*cur)
		md := w.Metadata
		md.ETag, md.LastModified, md.Size, md.ContentLength = stored.ETag, stored.LastModified, stored.Size, stored.ContentLength
		w.Metadata = md
		if err := tx.Probe(ctx, func(ctx context.Context, caller, service core.Tx) error {
			return s.authorizeMove(ctx, caller, service, *cur, w, locked.versioned())
		}); err != nil {
			return err
		}
		jobs, err := s.applyMove(ctx, tx, *cur, w, locked, r, samePath)
		if err != nil {
			return err
		}
		moved = jobs.dest
		return tx.Enqueue(ctx, jobs.jobs...)
	})
	if err != nil {
		s.cleanupUncommitted(ctx, r.DestBucketID, r.DestName, version)
		return core.Object{}, err
	}
	return moved, nil
}

type moveResult struct {
	dest core.Object
	jobs []core.Job
}

func (s *Service) applyMove(ctx context.Context, tx core.Tx, src core.Object, w core.ObjectWrite, st moveStatuses, r MoveRequest, samePath bool) (moveResult, error) {
	at := s.now()
	removed := s.webhook(core.EventObjectRemovedMove, r.BucketID, src, at)
	removed.BytesChanged, removed.ObjectsChanged = -src.Size(), -1
	var res moveResult
	freeSource := true

	if !st.versioned() {
		o, err := tx.RenameObject(ctx, src.BucketID, src.Name, src.Version, w)
		if err != nil {
			return res, err
		}
		res.dest = o
	} else {
		// Copy then delete: the source removal goes first, because on a
		// same-path move it can target the row the write replaces in place,
		// and it skips promotion then, since the write takes the current
		// slot anyway.
		if r.Version == "" {
			rows, err := tx.DeleteCurrent(ctx, src.BucketID, []string{src.Name}, core.DeleteOptions{Status: st.src, OwnerID: r.OwnerID})
			if err != nil {
				return res, err
			}
			if len(rows) == 0 {
				return res, core.ObjectWriteRejected()
			}
			if d := rows[0]; d.Marker() {
				// A marker keeps the source version; it frees only the null
				// version it replaced in place.
				freeSource = false
				freed := d.Replaced.FreedBy(d.Object.Version)
				removed.BytesChanged, removed.ObjectsChanged, removed.Replaced = -freed.Size(), -freed.Objects(), freed
				if freed != nil {
					res.jobs = append(res.jobs, s.deleteJob(src.BucketID, src.Name, freed.Version))
				}
			}
		} else {
			deleted, promoted, err := tx.DeleteVersions(ctx, src.BucketID, []core.ObjectTarget{{Name: src.Name, Version: src.Version}}, samePath)
			if err != nil {
				return res, err
			}
			if len(deleted) == 0 {
				return res, core.ObjectWriteRejected()
			}
			for _, p := range promoted {
				res.jobs = append(res.jobs, s.webhook(core.EventObjectPromotedMove, src.BucketID, p, at.Add(1)))
			}
		}
		written, err := tx.WriteObject(ctx, w, st.dst)
		if err != nil {
			return res, err
		}
		res.dest = written.Object
		freed := written.Replaced.FreedBy(w.Version)
		if freed != nil {
			res.jobs = append(res.jobs, s.deleteJob(w.BucketID, w.Name, freed.Version))
		}
		created := s.createdMove(res.dest, src, r, at)
		created.BytesChanged = w.Metadata.Size - freed.Size()
		created.ObjectsChanged = 1 - freed.Objects()
		created.Replaced = freed
		res.jobs = append(res.jobs, removed, created)
		if freeSource {
			res.jobs = append(res.jobs, s.deleteJob(src.BucketID, src.Name, src.Version))
		}
		return res, nil
	}
	created := s.createdMove(res.dest, src, r, at)
	created.BytesChanged, created.ObjectsChanged = w.Metadata.Size, 1
	res.jobs = append(res.jobs, removed, created, s.deleteJob(src.BucketID, src.Name, src.Version))
	return res, nil
}

func (s *Service) createdMove(dest, src core.Object, r MoveRequest, at time.Time) core.WebhookJob {
	job := s.webhook(core.EventObjectCreatedMove, r.DestBucketID, dest, at.Add(1))
	job.UploadType = r.UploadType
	job.OldObject = &core.ObjectTarget{Name: src.Name, Version: src.Version}
	job.OldBucketID = src.BucketID
	return job
}
