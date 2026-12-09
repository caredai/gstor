package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/lifecycle"
	"github.com/caredai/gstor/libs/listing"
)

func (v *view) CreateBucket(ctx context.Context, b core.Bucket) (core.Bucket, error) {
	if b.ID == "" {
		b.ID = b.Name
	}
	if b.Type == "" {
		b.Type = core.BucketStandard
	}
	if b.Versioning == "" {
		b.Versioning = core.VersioningDisabled
	}
	err := v.attempt(ctx, func(v *view) error {
		_, err := v.exec(ctx, `INSERT INTO storage.buckets
		(id, name, owner_id, public, file_size_limit, allowed_mime_types, type, versioning_status)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			b.ID, b.Name, nullable(b.OwnerID), b.Public, b.FileSizeLimit, b.AllowedMimeTypes, string(b.Type), string(b.Versioning))
		return err
	})
	if err != nil {
		if constraint(err, codeUniqueViolation) != "" {
			return core.Bucket{}, core.BucketAlreadyExists(b.ID).Wrap(err)
		}
		return core.Bucket{}, mapError(err)
	}
	return v.asService().FindBucket(ctx, b.ID, core.LockNone)
}

func (v *view) FindBucket(ctx context.Context, id string, lock core.Lock) (core.Bucket, error) {
	r, err := one[bucketRow](ctx, v, `SELECT `+bucketColumns+` FROM storage.buckets WHERE id = $1`+lockClause(lock), id)
	if err != nil {
		return core.Bucket{}, mapError(err)
	}
	if r == nil {
		return core.Bucket{}, core.NoSuchBucket(id)
	}
	return r.bucket(), nil
}

func (v *view) FindBuckets(ctx context.Context, ids []string, lock core.Lock) ([]core.Bucket, error) {
	rows, err := collect[bucketRow](ctx, v, `SELECT `+bucketColumns+` FROM storage.buckets
		WHERE id = ANY($1::text[]) ORDER BY id COLLATE "C"`+lockClause(lock), ids)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.Bucket, len(rows))
	for i, r := range rows {
		out[i] = r.bucket()
	}
	return out, nil
}

// likePattern escapes s for LIKE.
func likePattern(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func (v *view) ListBuckets(ctx context.Context, opts core.BucketListOptions) ([]core.Bucket, error) {
	types := make([]string, 0, len(opts.Types))
	for _, t := range opts.Types {
		types = append(types, string(t))
	}
	if len(types) == 0 {
		types = []string{string(core.BucketStandard)}
	}
	var where []string
	args := []any{types}
	arg := func(a any) string {
		args = append(args, a)
		return fmt.Sprintf("$%d", len(args))
	}
	where = append(where, "type = ANY($1::text[])")
	if opts.Search != "" {
		where = append(where, "name ILIKE '%' || "+arg(likePattern(opts.Search))+" || '%'")
	}
	if opts.Prefix != nil {
		where = append(where, "starts_with(name, "+arg(*opts.Prefix)+")")
	}
	if opts.StartAfter != "" {
		where = append(where, `name COLLATE "C" > `+arg(opts.StartAfter))
	}
	column := "name"
	switch opts.SortColumn {
	case "id", "created_at", "updated_at":
		column = opts.SortColumn
	}
	order := "ASC"
	if opts.Descending {
		order = "DESC"
	}
	sql := `SELECT ` + bucketColumns + ` FROM storage.buckets WHERE ` + strings.Join(where, " AND ") +
		` ORDER BY ` + column + ` COLLATE "C" ` + order
	if column == "created_at" || column == "updated_at" {
		sql = `SELECT ` + bucketColumns + ` FROM storage.buckets WHERE ` + strings.Join(where, " AND ") +
			` ORDER BY ` + column + ` ` + order + `, name COLLATE "C" ` + order
	}
	if opts.Limit > 0 {
		sql += " LIMIT " + arg(opts.Limit)
	}
	if opts.Offset > 0 {
		sql += " OFFSET " + arg(opts.Offset)
	}
	rows, err := collect[bucketRow](ctx, v, sql, args...)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.Bucket, len(rows))
	for i, r := range rows {
		out[i] = r.bucket()
	}
	return out, nil
}

func (v *view) UpdateBucket(ctx context.Context, id string, u core.BucketUpdate) (core.Bucket, core.Bucket, error) {
	before, err := v.FindBucket(ctx, id, core.LockUpdate)
	if err != nil {
		return core.Bucket{}, core.Bucket{}, err
	}
	if u.Versioning != nil && *u.Versioning != before.Versioning {
		if *u.Versioning == core.VersioningDisabled {
			return core.Bucket{}, core.Bucket{}, core.IllegalVersioningConfiguration("Versioning cannot be disabled once enabled")
		}
		if before.Versioning == core.VersioningDisabled && *u.Versioning == core.VersioningSuspended {
			return core.Bucket{}, core.Bucket{}, core.IllegalVersioningConfiguration("Versioning cannot be suspended before it is enabled")
		}
	}
	var versioning *string
	if u.Versioning != nil {
		s := string(*u.Versioning)
		versioning = &s
	}
	tag, err := v.exec(ctx, `UPDATE storage.buckets SET
		public = coalesce($2, public),
		file_size_limit = CASE WHEN $3 THEN NULL ELSE coalesce($4, file_size_limit) END,
		allowed_mime_types = CASE WHEN $5 THEN NULL ELSE coalesce($6, allowed_mime_types) END,
		versioning_status = coalesce($7, versioning_status),
		updated_at = now()
		WHERE id = $1`,
		id, u.Public, u.ClearFileSizeLimit, u.FileSizeLimit, u.ClearAllowedMimeTypes, u.AllowedMimeTypes, versioning)
	if err != nil {
		return core.Bucket{}, core.Bucket{}, mapError(err)
	}
	if tag.RowsAffected() == 0 {
		return core.Bucket{}, core.Bucket{}, core.NoSuchBucket(id)
	}
	after, err := v.asService().FindBucket(ctx, id, core.LockNone)
	return before, after, err
}

func (v *view) DeleteBucket(ctx context.Context, id string) (bool, error) {
	var deleted bool
	err := v.attempt(ctx, func(v *view) error {
		tag, err := v.exec(ctx, `DELETE FROM storage.buckets WHERE id = $1`, id)
		deleted = tag.RowsAffected() > 0
		return err
	})
	if err != nil {
		if constraint(err, codeForeignKeyViolation) != "" {
			return false, core.BucketNotEmpty(id).Wrap(err)
		}
		return false, mapError(err)
	}
	return deleted, nil
}

func (v *view) CountObjects(ctx context.Context, bucketID string, limit int) (int, error) {
	var n int
	err := v.c.as(ctx, v.role)
	if err == nil {
		err = v.c.q.QueryRow(ctx, `SELECT count(*) FROM (
			SELECT FROM storage.objects WHERE bucket_id = $1 LIMIT $2) AS o`, bucketID, limit).Scan(&n)
	}
	if err != nil {
		return 0, mapError(fmt.Errorf("count objects: %w", err))
	}
	return n, nil
}

type lifecycleRow struct {
	ID            string  `db:"id"`
	Type          string  `db:"type"`
	Versioning    string  `db:"versioning_status"`
	Configuration []byte  `db:"lifecycle_configuration"`
	Generation    *string `db:"lifecycle_configuration_generation"`
}

func (r lifecycleRow) lifecycle() (core.BucketLifecycle, error) {
	c, err := decodeLifecycle(r.Configuration)
	if err != nil {
		return core.BucketLifecycle{}, err
	}
	return core.BucketLifecycle{
		BucketID: r.ID, Type: core.BucketType(r.Type), Versioning: core.VersioningStatus(r.Versioning),
		Configuration: c, Generation: deref(r.Generation),
	}, nil
}

const lifecycleColumns = `id, type, versioning_status, lifecycle_configuration, lifecycle_configuration_generation`

func (v *view) FindLifecycle(ctx context.Context, bucketID string) (core.BucketLifecycle, error) {
	r, err := one[lifecycleRow](ctx, v, `SELECT `+lifecycleColumns+` FROM storage.buckets WHERE id = $1`, bucketID)
	if err != nil {
		return core.BucketLifecycle{}, mapError(err)
	}
	if r == nil {
		return core.BucketLifecycle{}, core.NoSuchBucket(bucketID)
	}
	return r.lifecycle()
}

func (v *view) PutLifecycle(ctx context.Context, bucketID string, c lifecycle.Configuration) (core.BucketLifecycle, error) {
	cur, err := v.FindLifecycle(ctx, bucketID)
	if err != nil {
		return core.BucketLifecycle{}, err
	}
	if lifecycle.Equal(cur.Configuration, c) {
		// An equivalent configuration keeps its order and generation, but the
		// caller must still be allowed to write it.
		data, err := encodeLifecycle(*cur.Configuration)
		if err != nil {
			return core.BucketLifecycle{}, err
		}
		return cur, v.writeLifecycle(ctx, bucketID, data, nullable(cur.Generation), true)
	}
	data, err := encodeLifecycle(c)
	if err != nil {
		return core.BucketLifecycle{}, err
	}
	gen := core.NewUUID()
	if err := v.writeLifecycle(ctx, bucketID, data, &gen, false); err != nil {
		return core.BucketLifecycle{}, err
	}
	return v.asService().FindLifecycle(ctx, bucketID)
}

func (v *view) DeleteLifecycle(ctx context.Context, bucketID string) (core.BucketLifecycle, error) {
	if _, err := v.FindLifecycle(ctx, bucketID); err != nil {
		return core.BucketLifecycle{}, err
	}
	if err := v.writeLifecycle(ctx, bucketID, nil, nil, false); err != nil {
		return core.BucketLifecycle{}, err
	}
	return v.asService().FindLifecycle(ctx, bucketID)
}

// writeLifecycle writes the lifecycle columns as the service role, after
// probing that the view's role may update the bucket. probeOnly skips the
// write.
func (v *view) writeLifecycle(ctx context.Context, bucketID string, data []byte, gen *string, probeOnly bool) error {
	const update = `UPDATE storage.buckets SET lifecycle_configuration = $2,
		lifecycle_configuration_generation = $3, updated_at = now() WHERE id = $1`
	if !v.service() {
		err := v.savepoint(ctx, func(c *conn) error {
			tag, err := (&view{c: c, role: v.role}).exec(ctx, update, bucketID, data, gen)
			switch {
			case probeAccepted(err):
				return nil
			case err != nil:
				return mapError(err)
			case tag.RowsAffected() == 0:
				return core.AccessDenied("Bucket lifecycle update not permitted")
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if probeOnly {
		return nil
	}
	tag, err := v.asService().exec(ctx, update, bucketID, data, gen)
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() == 0 {
		return core.NoSuchBucket(bucketID)
	}
	return nil
}

func (v *view) BucketSizes(ctx context.Context, noncurrent, deleteMarkers listing.FilterMode) ([]core.BucketSize, error) {
	type row struct {
		BucketID string `db:"bucket_id"`
		Size     int64  `db:"size"`
	}
	rows, err := collect[row](ctx, v, `SELECT bucket_id, size FROM storage.get_size_by_bucket($1, $2)`,
		string(noncurrent), string(deleteMarkers))
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.BucketSize, len(rows))
	for i, r := range rows {
		out[i] = core.BucketSize{BucketID: r.BucketID, Size: r.Size}
	}
	return out, nil
}
