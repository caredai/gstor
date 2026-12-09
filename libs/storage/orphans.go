package storage

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/caredai/gstor/libs/core"
)

// OrphanKind says which half of an object version is missing.
type OrphanKind string

// Orphan kinds.
const (
	// OrphanRow is a row whose bytes are missing.
	OrphanRow OrphanKind = "row"
	// OrphanBytes is bytes no row references.
	OrphanBytes OrphanKind = "bytes"
)

// Orphan is an object version with a row and no bytes, or bytes and no row.
type Orphan struct {
	Kind    OrphanKind
	Name    string
	Version string
	Size    int64
}

// orphanBatch is how many orphans a scan passes on at a time.
const orphanBatch = 1000

// ScanOrphans compares the rows of a bucket with its backend keys and
// passes the orphans to fn, in batches: rows created before before whose
// bytes are missing, and bytes last modified before before that no row
// references. Delete markers have no bytes. Keys of resumable uploads in
// flight are not orphans. before keeps writes in flight out: their bytes
// land before their row.
func (s *Service) ScanOrphans(ctx context.Context, bucketID string, before time.Time, fn func([]Orphan) error) error {
	if err := s.serviceBucket(ctx, bucketID); err != nil {
		return err
	}
	return s.scanOrphans(ctx, bucketID, before, fn)
}

// DeleteOrphansRequest says which orphans DeleteOrphans deletes.
type DeleteOrphansRequest struct {
	Before time.Time
	// Rows deletes the rows whose bytes are missing, promoting the newest
	// remaining version where a current row goes.
	Rows bool
	// Bytes queues, for the bytes no row references, a job that backs them
	// up to naming.Location.Backup and then deletes them.
	Bytes bool
}

// DeleteOrphans deletes the orphans ScanOrphans finds, as r selects, and
// passes each batch it acted on to fn.
func (s *Service) DeleteOrphans(ctx context.Context, bucketID string, r DeleteOrphansRequest, fn func([]Orphan) error) error {
	if !r.Rows && !r.Bytes {
		return core.InvalidParameter("", "select rows, bytes or both to delete")
	}
	if err := s.serviceBucket(ctx, bucketID); err != nil {
		return err
	}
	return s.scanOrphans(ctx, bucketID, r.Before, func(batch []Orphan) error {
		var rows []core.ObjectTarget
		var jobs []core.Job
		acted := batch[:0:0]
		for _, o := range batch {
			switch {
			case o.Kind == OrphanRow && r.Rows:
				rows = append(rows, core.ObjectTarget{Name: o.Name, Version: o.Version})
			case o.Kind == OrphanBytes && r.Bytes:
				jobs = append(jobs, core.ObjectBackupJob{
					Tenant: s.tenant.ID, BucketID: bucketID, Name: o.Name, Version: o.Version, DeleteOriginal: true,
				})
			default:
				continue
			}
			acted = append(acted, o)
		}
		if len(acted) == 0 {
			return nil
		}
		err := s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
			if len(rows) > 0 {
				if _, _, err := tx.DeleteVersions(ctx, bucketID, rows, false); err != nil {
					return err
				}
			}
			return tx.Enqueue(ctx, jobs...)
		})
		if err != nil {
			return fmt.Errorf("delete orphans: %w", err)
		}
		return fn(acted)
	})
}

func (s *Service) serviceBucket(ctx context.Context, bucketID string) error {
	return s.store.Service(ctx, func(ctx context.Context, tx core.Tx) error {
		_, err := tx.FindBucket(ctx, bucketID, core.LockNone)
		return err
	})
}

// scanOrphans merges the versions, in backend key order, with the backend
// keys.
func (s *Service) scanOrphans(ctx context.Context, bucketID string, before time.Time, fn func([]Orphan) error) error {
	prefix := s.loc(bucketID, "", "").Prefix()
	rows, stopRows := iter.Pull2(s.store.ScanVersions(ctx, bucketID))
	defer stopRows()
	keys, stopKeys := iter.Pull2(s.backendKeys(ctx, prefix))
	defer stopKeys()

	var batch []Orphan
	emit := func(o Orphan) error {
		batch = append(batch, o)
		if len(batch) < orphanBatch {
			return nil
		}
		err := fn(batch)
		batch = nil
		return err
	}
	row, rowErr, rowOK := rows()
	key, keyErr, keyOK := keys()
	for rowOK || keyOK {
		if err := errors.Join(rowErr, keyErr); err != nil {
			return fmt.Errorf("scan orphans of %s: %w", bucketID, err)
		}
		c := 0
		switch {
		case !keyOK:
			c = -1
		case !rowOK:
			c = 1
		default:
			c = strings.Compare(row.Name+"/"+row.Version, key.Key)
		}
		var err error
		if c < 0 && row.CreatedAt.Before(before) {
			err = emit(Orphan{Kind: OrphanRow, Name: row.Name, Version: row.Version, Size: row.Size})
		}
		if c > 0 && key.LastModified.Before(before) {
			name, version, _ := cutLast(key.Key, "/")
			err = emit(Orphan{Kind: OrphanBytes, Name: name, Version: version, Size: key.Size})
		}
		if err != nil {
			return err
		}
		if c <= 0 {
			row, rowErr, rowOK = rows()
		}
		if c >= 0 {
			key, keyErr, keyOK = keys()
		}
	}
	if len(batch) > 0 {
		return fn(batch)
	}
	return nil
}

// backendKeys yields the backend keys under prefix, relative to it, but
// those of resumable uploads in flight.
func (s *Service) backendKeys(ctx context.Context, prefix string) iter.Seq2[core.BackendObject, error] {
	return func(yield func(core.BackendObject, error) bool) {
		for o, err := range s.backend.List(ctx, prefix) {
			if err != nil {
				yield(o, err)
				return
			}
			o.Key = strings.TrimPrefix(o.Key, prefix)
			if _, version, ok := cutLast(o.Key, "/"); !ok || isResumableArtifact(version) {
				continue
			}
			if !yield(o, nil) {
				return
			}
		}
	}
}

// isResumableArtifact reports whether a version segment names the info or
// the spooled part of a resumable upload.
func isResumableArtifact(version string) bool {
	return strings.HasSuffix(version, resumableInfoSuffix) || strings.HasSuffix(version, resumablePartSuffix)
}

// cutLast splits s around the last sep.
func cutLast(s, sep string) (before, after string, found bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+len(sep):], true
}
