package store

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/caredai/gstor/libs/core"
)

func (v *view) LockObjects(ctx context.Context, keys []core.ObjectKey, timeout time.Duration) error {
	if len(keys) == 0 {
		return nil
	}
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b core.ObjectKey) int {
		return cmp.Or(cmp.Compare(a.BucketID, b.BucketID), cmp.Compare(a.Name, b.Name))
	})
	sorted = slices.Compact(sorted)
	ids := make([]string, len(sorted))
	for i, k := range sorted {
		ids[i] = k.BucketID + "/" + k.Name
	}
	ms := "0"
	if timeout > 0 {
		ms = strconv.FormatInt(max(timeout.Milliseconds(), 1), 10)
	}
	if err := v.c.as(ctx, v.role); err != nil {
		return err
	}
	var prev string
	if err := v.c.q.QueryRow(ctx, `SELECT current_setting('lock_timeout')`).Scan(&prev); err != nil {
		return mapError(fmt.Errorf("read lock timeout: %w", err))
	}
	if _, err := v.exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, ms); err != nil {
		return mapError(err)
	}
	// unnest yields the keys in order, so the locks are taken in key order.
	if _, err := v.exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended(k, 0))
		FROM unnest($1::text[]) AS k`, ids); err != nil {
		return mapError(err)
	}
	_, err := v.exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, prev)
	return mapError(err)
}

func (v *view) FindObject(ctx context.Context, bucketID, name string, opts core.FindObjectOptions) (*core.Object, error) {
	sql := `SELECT ` + objectColumns + ` FROM storage.objects WHERE bucket_id = $1 AND name = $2`
	args := []any{bucketID, name}
	if opts.Version != "" {
		sql += ` AND version = $3`
		args = append(args, opts.Version)
	} else {
		sql += ` AND archived_at IS NULL`
	}
	r, err := one[objectRow](ctx, v, sql+lockClause(opts.Lock), args...)
	if err != nil {
		return nil, mapError(err)
	}
	if r == nil || r.IsDeleteMarker && !opts.IncludeDeleteMarkers {
		return nil, nil
	}
	o, err := r.object()
	return &o, err
}

func (v *view) FindCurrent(ctx context.Context, bucketID string, names []string, lock core.Lock) ([]core.Object, error) {
	rows, err := collect[objectRow](ctx, v, `SELECT `+objectColumns+` FROM storage.objects
		WHERE bucket_id = $1 AND name = ANY($2::text[]) AND archived_at IS NULL
		ORDER BY name`+lockClause(lock), bucketID, names)
	if err != nil {
		return nil, mapError(err)
	}
	return objects(rows)
}

func targetArrays(targets []core.ObjectTarget) (names, versions []string) {
	names, versions = make([]string, len(targets)), make([]string, len(targets))
	for i, t := range targets {
		names[i], versions[i] = t.Name, t.Version
	}
	return names, versions
}

func (v *view) FindVersions(ctx context.Context, bucketID string, targets []core.ObjectTarget, lock core.Lock) ([]core.Object, error) {
	names, versions := targetArrays(targets)
	clause := lockClause(lock)
	if clause != "" {
		clause += " OF o"
	}
	rows, err := collect[objectRow](ctx, v, `SELECT o.id, o.bucket_id, o.name, o.version, o.owner_id, o.metadata,
		o.user_metadata, o.archived_at, o.is_delete_marker, o.is_versioned, o.created_at, o.updated_at,
		o.last_accessed_at
		FROM storage.objects o
		JOIN (SELECT DISTINCT n, ver FROM unnest($2::text[], $3::text[]) AS t(n, ver)) t
			ON o.name = t.n AND o.version = t.ver
		WHERE o.bucket_id = $1
		ORDER BY o.name, o.version`+clause, bucketID, names, versions)
	if err != nil {
		return nil, mapError(err)
	}
	return objects(rows)
}

// writeArgs encodes the columns of a write.
func writeArgs(w core.ObjectWrite) (md, umd []byte, err error) {
	if md, err = encodeMetadata(&w.Metadata); err != nil {
		return nil, nil, err
	}
	umd, err = encodeUserMetadata(w.UserMetadata)
	return md, umd, err
}

// checkWritten reports a write that a trigger skipped, reverted or
// redirected: r, the row the write left, is missing or not where the write
// put it.
func checkWritten(r *objectRow, bucketID, name, version string) error {
	if r == nil || r.BucketID != bucketID || r.Name != name || r.Version != version {
		return core.ObjectWriteRejected()
	}
	return nil
}

// findWritten reads the row id that a write of w left, as the service
// role, and checks that it is where the write put it.
func (v *view) findWritten(ctx context.Context, id string, w core.ObjectWrite) (core.Object, error) {
	r, err := one[objectRow](ctx, v.asService(), `SELECT `+objectColumns+` FROM storage.objects WHERE id = $1`, id)
	if err != nil {
		return core.Object{}, mapError(err)
	}
	if err := checkWritten(r, w.BucketID, w.Name, w.Version); err != nil {
		return core.Object{}, err
	}
	return r.object()
}

func (v *view) InsertObject(ctx context.Context, w core.ObjectWrite) (core.Object, error) {
	md, umd, err := writeArgs(w)
	if err != nil {
		return core.Object{}, err
	}
	id := core.NewUUID()
	var inserted bool
	err = v.attempt(ctx, func(v *view) error {
		tag, err := v.exec(ctx, `INSERT INTO storage.objects
			(id, bucket_id, name, version, owner_id, metadata, user_metadata, is_versioned)
			VALUES ($1, $2, $3, $4, $5, $6, $7, true)`,
			id, w.BucketID, w.Name, w.Version, nullable(w.OwnerID), md, umd)
		inserted = tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		return core.Object{}, writeError(err, w)
	}
	if !inserted {
		return core.Object{}, core.ObjectWriteRejected()
	}
	// The caller may not read the row back, so the service role does.
	return v.findWritten(ctx, id, w)
}

// writeError maps the errors of writing w.
func writeError(err error, w core.ObjectWrite) error {
	switch constraint(err, codeUniqueViolation) {
	case "objects_current", "objects_version", "objects_null_version":
		return core.KeyAlreadyExists(w.Name).Wrap(err)
	}
	if constraint(err, codeForeignKeyViolation) != "" {
		return core.NoSuchBucket(w.BucketID).Wrap(err)
	}
	return mapError(err)
}

func (v *view) UpsertCurrent(ctx context.Context, w core.ObjectWrite) (core.Object, error) {
	md, umd, err := writeArgs(w)
	if err != nil {
		return core.Object{}, err
	}
	var written bool
	err = v.attempt(ctx, func(v *view) error {
		tag, err := v.exec(ctx, `INSERT INTO storage.objects
		(id, bucket_id, name, version, owner_id, metadata, user_metadata, is_versioned)
		VALUES ($1, $2, $3, $4, $5, $6, $7, true)
		ON CONFLICT (bucket_id, name) WHERE archived_at IS NULL DO UPDATE SET
			version = excluded.version,
			owner_id = excluded.owner_id,
			metadata = excluded.metadata,
			user_metadata = excluded.user_metadata,
			is_delete_marker = false,
			updated_at = now(),
			last_accessed_at = now()`,
			core.NewUUID(), w.BucketID, w.Name, w.Version, nullable(w.OwnerID), md, umd)
		written = tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		return core.Object{}, writeError(err, w)
	}
	if !written {
		return core.Object{}, core.ObjectWriteRejected()
	}
	// A reverted or redirected write leaves no row at w's version.
	o, err := v.asService().FindObject(ctx, w.BucketID, w.Name, core.FindObjectOptions{Version: w.Version})
	if err != nil {
		return core.Object{}, err
	}
	if o == nil {
		return core.Object{}, core.ObjectWriteRejected()
	}
	return *o, nil
}

// currentRow reads and locks the current row of a key, or nil.
func (v *view) currentRow(ctx context.Context, bucketID, name string) (*objectRow, error) {
	r, err := one[objectRow](ctx, v, `SELECT `+objectColumns+` FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL FOR UPDATE`, bucketID, name)
	return r, mapError(err)
}

// nullVersionRow reads and locks the null version of a key, or nil.
func (v *view) nullVersionRow(ctx context.Context, bucketID, name string) (*objectRow, error) {
	r, err := one[objectRow](ctx, v, `SELECT `+objectColumns+` FROM storage.objects
		WHERE bucket_id = $1 AND name = $2 AND NOT is_versioned FOR UPDATE`, bucketID, name)
	return r, mapError(err)
}

// archive makes the current row cur noncurrent.
func (v *view) archive(ctx context.Context, cur *objectRow) error {
	r, err := one[objectRow](ctx, v, `UPDATE storage.objects SET archived_at = clock_timestamp() WHERE id = $1
		RETURNING `+objectColumns, cur.ID)
	if err != nil {
		return mapError(err)
	}
	if err := checkWritten(r, cur.BucketID, cur.Name, cur.Version); err != nil {
		return err
	}
	if r.ArchivedAt == nil {
		return core.ObjectWriteRejected()
	}
	return nil
}

// deleteRow deletes the row id.
func (v *view) deleteRow(ctx context.Context, id string) error {
	tag, err := v.exec(ctx, `DELETE FROM storage.objects WHERE id = $1`, id)
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() == 0 {
		return core.ObjectWriteRejected()
	}
	return nil
}

// insertRow inserts a current row and returns it.
func (v *view) insertRow(ctx context.Context, w core.ObjectWrite, versioned, marker bool) (core.Object, error) {
	md, umd, err := writeArgs(w)
	if err != nil {
		return core.Object{}, err
	}
	if marker {
		md = nil
	}
	var r *objectRow
	err = v.attempt(ctx, func(v *view) error {
		var err error
		r, err = one[objectRow](ctx, v, `INSERT INTO storage.objects
			(id, bucket_id, name, version, owner_id, metadata, user_metadata, is_versioned, is_delete_marker)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING `+objectColumns,
			core.NewUUID(), w.BucketID, w.Name, w.Version, nullable(w.OwnerID), md, umd, versioned, marker)
		return err
	})
	if err != nil {
		return core.Object{}, writeError(err, w)
	}
	if err := checkWritten(r, w.BucketID, w.Name, w.Version); err != nil {
		return core.Object{}, err
	}
	return r.object()
}

func (v *view) WriteObject(ctx context.Context, w core.ObjectWrite, status core.VersioningStatus) (core.Written, error) {
	var res core.Written
	cur, err := v.currentRow(ctx, w.BucketID, w.Name)
	if err != nil {
		return res, err
	}
	switch status {
	case core.VersioningEnabled, core.VersioningSuspended:
		if cur != nil && (status == core.VersioningEnabled || cur.IsVersioned) {
			if err := v.archive(ctx, cur); err != nil {
				return res, err
			}
			res.Archived = true
		}
		if status == core.VersioningSuspended {
			null, err := v.nullVersionRow(ctx, w.BucketID, w.Name)
			if err != nil {
				return res, err
			}
			if null != nil {
				if res.Replaced, err = null.replaced(); err != nil {
					return res, err
				}
				if err := v.deleteRow(ctx, null.ID); err != nil {
					return res, err
				}
			}
		}
		res.Object, err = v.insertRow(ctx, w, status == core.VersioningEnabled, false)
		return res, err
	default:
		if cur == nil {
			res.Object, err = v.insertRow(ctx, w, false, false)
			return res, err
		}
		if res.Replaced, err = cur.replaced(); err != nil {
			return res, err
		}
		md, umd, err := writeArgs(w)
		if err != nil {
			return res, err
		}
		var r *objectRow
		err = v.attempt(ctx, func(v *view) error {
			var err error
			r, err = one[objectRow](ctx, v, `UPDATE storage.objects SET
			version = $2, owner_id = $3, metadata = $4, user_metadata = $5, is_versioned = false,
			is_delete_marker = false, updated_at = now(), last_accessed_at = now()
			WHERE id = $1 RETURNING `+objectColumns,
				cur.ID, w.Version, nullable(w.OwnerID), md, umd)
			return err
		})
		if err != nil {
			return res, writeError(err, w)
		}
		if err := checkWritten(r, w.BucketID, w.Name, w.Version); err != nil {
			return res, err
		}
		res.Object, err = r.object()
		return res, err
	}
}

func (v *view) RenameObject(ctx context.Context, bucketID, name, version string, w core.ObjectWrite) (core.Object, error) {
	md, umd, err := writeArgs(w)
	if err != nil {
		return core.Object{}, err
	}
	// target counts the rows the role may update: SELECT ... FOR UPDATE
	// applies the update policies too. A row the role may update that the
	// UPDATE left alone was skipped by a trigger.
	type result struct {
		Selected int  `db:"selected"`
		Updated  bool `db:"updated"`
	}
	var res result
	err = v.attempt(ctx, func(v *view) error {
		r, err := one[result](ctx, v, `WITH target AS (
			SELECT 1 FROM storage.objects WHERE bucket_id = $1 AND name = $2 AND version = $3 FOR UPDATE
		), updated AS (
			UPDATE storage.objects SET
			bucket_id = $4, name = $5, version = $6, owner_id = $7, metadata = $8, user_metadata = $9,
			updated_at = now()
			WHERE bucket_id = $1 AND name = $2 AND version = $3
			RETURNING 1
		)
		SELECT (SELECT count(*)::int FROM target) AS selected, EXISTS (SELECT FROM updated) AS updated`,
			bucketID, name, version, w.BucketID, w.Name, w.Version, nullable(w.OwnerID), md, umd)
		if r != nil {
			res = *r
		}
		return err
	})
	if err != nil {
		return core.Object{}, writeError(err, w)
	}
	switch {
	case res.Selected == 0:
		return core.Object{}, core.NoSuchKey(name)
	case !res.Updated:
		return core.Object{}, core.ObjectWriteRejected()
	}
	// A reverted or redirected rename leaves no row at w's key and version.
	o, err := v.asService().FindObject(ctx, w.BucketID, w.Name, core.FindObjectOptions{Version: w.Version, IncludeDeleteMarkers: true})
	if err != nil {
		return core.Object{}, err
	}
	if o == nil {
		return core.Object{}, core.ObjectWriteRejected()
	}
	return *o, nil
}

func (v *view) DeleteCurrent(ctx context.Context, bucketID string, names []string, opts core.DeleteOptions) ([]core.DeletedRow, error) {
	if !opts.Status.Versioned() {
		rows, err := collect[objectRow](ctx, v, `DELETE FROM storage.objects
			WHERE bucket_id = $1 AND name = ANY($2::text[]) AND archived_at IS NULL
			RETURNING `+objectColumns, bucketID, names)
		if err != nil {
			return nil, mapError(err)
		}
		objs, err := objects(rows)
		if err != nil {
			return nil, err
		}
		slices.SortFunc(objs, func(a, b core.Object) int { return cmp.Compare(a.Name, b.Name) })
		out := make([]core.DeletedRow, len(objs))
		for i, o := range objs {
			out[i] = core.DeletedRow{Object: o}
		}
		return out, nil
	}

	// Which current rows the role may delete: a DELETE rolled back.
	allowed := map[string]bool{}
	if !v.service() {
		err := v.savepoint(ctx, func(c *conn) error {
			deleted, err := collect[struct {
				Name string `db:"name"`
			}](ctx, &view{c: c, role: v.role}, `DELETE FROM storage.objects
				WHERE bucket_id = $1 AND name = ANY($2::text[]) AND archived_at IS NULL
				RETURNING name`, bucketID, names)
			for _, d := range deleted {
				allowed[d.Name] = true
			}
			return mapError(err)
		})
		if err != nil {
			return nil, err
		}
	}

	svc := v.asService()
	var out []core.DeletedRow
	for _, name := range slices.Compact(slices.Sorted(slices.Values(names))) {
		cur, err := svc.currentRow(ctx, bucketID, name)
		if err != nil {
			return nil, err
		}
		if cur != nil && !v.service() && !allowed[name] {
			continue
		}
		if cur != nil && (opts.Status == core.VersioningEnabled || cur.IsVersioned) {
			if err := svc.archive(ctx, cur); err != nil {
				return nil, err
			}
		}
		var d core.DeletedRow
		if opts.Status == core.VersioningSuspended {
			null, err := svc.nullVersionRow(ctx, bucketID, name)
			if err != nil {
				return nil, err
			}
			if null != nil {
				if d.Replaced, err = null.replaced(); err != nil {
					return nil, err
				}
				if err := svc.deleteRow(ctx, null.ID); err != nil {
					return nil, err
				}
			}
		}
		marker := core.ObjectWrite{BucketID: bucketID, Name: name, Version: core.NewUUID(), OwnerID: opts.OwnerID}
		if d.Object, err = svc.insertRow(ctx, marker, opts.Status == core.VersioningEnabled, true); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, nil
}

func (v *view) DeleteVersions(ctx context.Context, bucketID string, targets []core.ObjectTarget, skipPromotion bool) ([]core.Object, []core.Object, error) {
	names, versions := targetArrays(targets)
	rows, err := collect[objectRow](ctx, v, `DELETE FROM storage.objects o
		USING (SELECT DISTINCT n, ver FROM unnest($2::text[], $3::text[]) AS t(n, ver)) t
		WHERE o.bucket_id = $1 AND o.name = t.n AND o.version = t.ver
		RETURNING o.id, o.bucket_id, o.name, o.version, o.owner_id, o.metadata, o.user_metadata,
			o.archived_at, o.is_delete_marker, o.is_versioned, o.created_at, o.updated_at,
			o.last_accessed_at`, bucketID, names, versions)
	if err != nil {
		return nil, nil, mapError(err)
	}
	deleted, err := objects(rows)
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(deleted, func(a, b core.Object) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Version, b.Version))
	})
	if skipPromotion {
		return deleted, nil, nil
	}
	var promoted []core.Object
	svc := v.asService()
	for _, d := range deleted {
		if !d.Current() {
			continue
		}
		next, err := one[objectRow](ctx, svc, `SELECT `+objectColumns+` FROM storage.objects
			WHERE bucket_id = $1 AND name = $2 AND archived_at IS NOT NULL
			ORDER BY archived_at DESC, created_at DESC LIMIT 1 FOR UPDATE`, bucketID, d.Name)
		if err != nil {
			return nil, nil, mapError(err)
		}
		if next == nil {
			continue
		}
		r, err := one[objectRow](ctx, svc, `UPDATE storage.objects SET archived_at = NULL
			WHERE id = $1 RETURNING `+objectColumns, next.ID)
		if err != nil {
			return nil, nil, mapError(err)
		}
		if err := checkWritten(r, next.BucketID, next.Name, next.Version); err != nil {
			return nil, nil, err
		}
		if r.ArchivedAt != nil {
			return nil, nil, core.ObjectWriteRejected()
		}
		o, err := r.object()
		if err != nil {
			return nil, nil, err
		}
		promoted = append(promoted, o)
	}
	return deleted, promoted, nil
}

func (v *view) UpdateObjectOwner(ctx context.Context, bucketID, name, ownerID string) (core.Object, error) {
	tag, err := v.exec(ctx, `UPDATE storage.objects SET owner_id = $3, updated_at = now()
		WHERE bucket_id = $1 AND name = $2 AND archived_at IS NULL`, bucketID, name, nullable(ownerID))
	if err != nil {
		return core.Object{}, mapError(err)
	}
	if tag.RowsAffected() == 0 {
		return core.Object{}, core.NoSuchKey(name)
	}
	o, err := v.asService().FindObject(ctx, bucketID, name, core.FindObjectOptions{IncludeDeleteMarkers: true})
	if err != nil {
		return core.Object{}, err
	}
	if o == nil {
		return core.Object{}, core.NoSuchKey(name)
	}
	return *o, nil
}

func (v *view) HasObjectsBefore(ctx context.Context, bucketID string, before time.Time) (bool, error) {
	var ok bool
	err := v.c.as(ctx, v.role)
	if err == nil {
		err = v.c.q.QueryRow(ctx, `SELECT EXISTS (
			SELECT FROM storage.objects WHERE bucket_id = $1 AND created_at < $2)`, bucketID, before).Scan(&ok)
	}
	if err != nil {
		return false, mapError(fmt.Errorf("find objects before: %w", err))
	}
	return ok, nil
}

func (v *view) DeleteObjectsBefore(ctx context.Context, bucketID string, before time.Time, limit int) ([]core.Object, error) {
	rows, err := collect[objectRow](ctx, v, `DELETE FROM storage.objects WHERE id IN (
			SELECT id FROM storage.objects WHERE bucket_id = $1 AND created_at < $2
			ORDER BY created_at, id LIMIT $3 FOR UPDATE SKIP LOCKED)
		RETURNING `+objectColumns, bucketID, before, limit)
	if err != nil {
		return nil, mapError(fmt.Errorf("delete objects before: %w", err))
	}
	out, err := objects(rows)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b core.Object) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}
