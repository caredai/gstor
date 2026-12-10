package storage

import (
	"context"
	"slices"
	"strconv"
	"time"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/naming"
)

// MaxDeleteBatch is the most keys one delete transaction handles.
const MaxDeleteBatch = 1000

// DeleteTarget is a key to delete: its current version when Version is
// empty, else that exact version.
type DeleteTarget = core.ObjectTarget

// Deleted is one deleted key: the row removed, or the delete marker
// written.
type Deleted struct {
	Object core.Object
	// Marker is true when a delete marker was written.
	Marker bool
}

// Delete deletes one key or version. A missing key fails with NoSuchKey,
// except in a versioned bucket, where it gets a delete marker as S3 does.
func (s *Service) Delete(ctx context.Context, bucketID string, target DeleteTarget, ownerID string) (Deleted, error) {
	res, err := s.deleteBatch(ctx, bucketID, []DeleteTarget{target}, ownerID, true)
	if err != nil {
		return Deleted{}, err
	}
	return res[0], nil
}

// DeleteMany deletes keys and versions, skipping those that are missing or
// that the caller may not delete. It returns what it deleted. With
// Config.HardLimits, more keys than the tenant's DeleteObjectsLimit are
// refused.
func (s *Service) DeleteMany(ctx context.Context, bucketID string, targets []DeleteTarget, ownerID string) ([]Deleted, error) {
	limit := s.tenant.Features.DeleteObjectsLimit
	if limit <= 0 {
		limit = core.DefaultDeleteObjectsLimit
	}
	if s.cfg.HardLimits && len(targets) > limit {
		return nil, core.InvalidRequest("At most " + strconv.Itoa(limit) + " objects can be deleted per request.")
	}
	var out []Deleted
	for batch := range slices.Chunk(targets, MaxDeleteBatch) {
		res, err := s.deleteBatch(ctx, bucketID, batch, ownerID, false)
		if err != nil {
			return out, err
		}
		out = append(out, res...)
	}
	return out, nil
}

// deleteBatch deletes targets in one transaction. Locks are taken in the
// order every writer uses: the keys' advisory locks, the bucket's share
// lock, then the rows. strict makes a single delete fail on a missing or
// forbidden key.
func (s *Service) deleteBatch(ctx context.Context, bucketID string, targets []DeleteTarget, ownerID string, strict bool) ([]Deleted, error) {
	var out []Deleted
	err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		out = nil
		var plain []string
		var versions []core.ObjectTarget
		keys := make([]core.ObjectKey, 0, len(targets))
		for _, t := range targets {
			if t.Version == "" {
				if !slices.Contains(plain, t.Name) {
					plain = append(plain, t.Name)
				}
			} else {
				versions = append(versions, t)
			}
			keys = append(keys, core.ObjectKey{BucketID: bucketID, Name: t.Name})
		}
		versionOnly, err := s.lockForDelete(ctx, tx, bucketID, targets, strict, keys)
		if err != nil {
			return err
		}
		status, err := versioning(ctx, tx, bucketID)
		if err != nil {
			return err
		}
		current, err := tx.FindCurrent(ctx, bucketID, plain, core.LockUpdate)
		if err != nil {
			return err
		}
		rows, err := tx.FindVersions(ctx, bucketID, versions, core.LockUpdate)
		if err != nil {
			return err
		}
		if versionOnly && len(rows) == 1 && rows[0].Current() {
			// The version became current while its lock was taken.
			return core.ResourceLocked()
		}
		prior := map[string]core.Object{}
		var existing, missing []string
		for _, o := range current {
			prior[o.Name] = o
		}
		for _, name := range plain {
			if _, ok := prior[name]; ok {
				existing = append(existing, name)
			} else if naming.ValidKey(name) {
				missing = append(missing, name)
			}
		}
		if strict {
			if len(versions) == 1 && len(rows) == 0 || len(plain) == 1 && len(existing) == 0 && !status.Versioned() {
				return core.NoSuchKey(targets[0].Name)
			}
		}

		// Probe the caller's DELETE policies on the rows each target
		// removes or hides. A marker for a missing key is written by the
		// service role inside the probe, and the caller must be allowed to
		// delete it.
		allowed := map[string]bool{}
		var allowedVersions []core.ObjectTarget
		err = tx.Probe(ctx, func(ctx context.Context, caller, service core.Tx) error {
			var probe []core.ObjectTarget
			for _, name := range existing {
				probe = append(probe, core.ObjectTarget{Name: name, Version: prior[name].Version})
			}
			if status.Versioned() && len(missing) > 0 {
				markers, err := service.DeleteCurrent(ctx, bucketID, missing, core.DeleteOptions{Status: status, OwnerID: ownerID})
				if err != nil {
					return err
				}
				for _, m := range markers {
					probe = append(probe, core.ObjectTarget{Name: m.Object.Name, Version: m.Object.Version})
				}
			}
			deleted, _, err := caller.DeleteVersions(ctx, bucketID, probe, true)
			if err != nil {
				return err
			}
			for _, d := range deleted {
				allowed[d.Name] = true
			}
			deleted, _, err = caller.DeleteVersions(ctx, bucketID, targetsOf(rows), true)
			if err != nil {
				return err
			}
			allowedVersions = targetsOf(deleted)
			return nil
		})
		if err != nil {
			return err
		}
		var names []string
		for _, name := range plain {
			if allowed[name] {
				names = append(names, name)
			}
		}
		if strict && len(names)+len(allowedVersions) == 0 {
			if len(existing) == 0 && len(rows) == 0 {
				return core.NoSuchKey(targets[0].Name)
			}
			return core.AccessDenied("")
		}

		at := s.now()
		var jobs []core.Job
		removed, err := tx.DeleteCurrent(ctx, bucketID, names, core.DeleteOptions{Status: status, OwnerID: ownerID})
		if err != nil {
			return err
		}
		for _, d := range removed {
			if d.Marker() {
				// A marker keeps every versioned row; it frees only the null
				// version it replaced in place. The event reports the row the
				// marker hides.
				freed := d.Replaced.FreedBy(d.Object.Version)
				event := d.Object
				if p, ok := prior[d.Object.Name]; ok {
					event = p
				}
				job := s.webhook(core.EventObjectRemoved, bucketID, event, at)
				job.BytesChanged, job.ObjectsChanged, job.Replaced = -freed.Size(), -freed.Objects(), freed
				jobs = append(jobs, job)
				if freed != nil {
					jobs = append(jobs, s.deleteJob(bucketID, d.Object.Name, freed.Version))
				}
				out = append(out, Deleted{Object: d.Object, Marker: true})
				continue
			}
			jobs = append(jobs, s.removedJobs(bucketID, d.Object, at)...)
			out = append(out, Deleted{Object: d.Object})
		}
		deleted, promoted, err := tx.DeleteVersions(ctx, bucketID, allowedVersions, false)
		if err != nil {
			return err
		}
		for _, o := range deleted {
			jobs = append(jobs, s.removedJobs(bucketID, o, at)...)
			out = append(out, Deleted{Object: o})
		}
		for _, o := range promoted {
			jobs = append(jobs, s.webhook(core.EventObjectPromoted, bucketID, o, at.Add(1)))
		}
		if len(jobs) == 0 {
			return nil
		}
		return tx.Enqueue(ctx, jobs...)
	})
	return out, err
}

// lockForDelete takes the advisory locks of a delete. A single delete of a
// noncurrent version locks only that version, since nothing the current
// row depends on changes and other writes to the key go on; it reports
// whether it did. The scope is decided from an unlocked read, which the
// caller verifies once the row is locked.
func (s *Service) lockForDelete(ctx context.Context, tx core.Tx, bucketID string, targets []DeleteTarget, strict bool, keys []core.ObjectKey) (bool, error) {
	if strict && len(targets) == 1 && targets[0].Version != "" {
		t := targets[0]
		peek, err := tx.FindVersions(ctx, bucketID, []core.ObjectTarget{t}, core.LockNone)
		if err != nil {
			return false, err
		}
		if len(peek) == 0 {
			return false, core.NoSuchKey(t.Name)
		}
		if !peek[0].Current() {
			// Bucket IDs hold no slash, so no object key hashes the same.
			key := core.ObjectKey{BucketID: "/version", Name: bucketID + "/" + t.Version + "/" + t.Name}
			return true, tx.LockObjects(ctx, []core.ObjectKey{key}, s.cfg.LockTimeout)
		}
	}
	return false, tx.LockObjects(ctx, keys, s.cfg.LockTimeout)
}

// removedJobs reports a hard-deleted row and queues its bytes.
func (s *Service) removedJobs(bucketID string, o core.Object, at time.Time) []core.Job {
	job := s.webhook(core.EventObjectRemoved, bucketID, o, at)
	if o.IsDeleteMarker {
		return []core.Job{job}
	}
	job.BytesChanged, job.ObjectsChanged = -o.Size(), -1
	return []core.Job{job, s.deleteJob(bucketID, o.Name, o.Version)}
}

func targetsOf(rows []core.Object) []core.ObjectTarget {
	out := make([]core.ObjectTarget, 0, len(rows))
	for _, o := range rows {
		out = append(out, core.ObjectTarget{Name: o.Name, Version: o.Version})
	}
	return out
}
