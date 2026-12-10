package store

import (
	"context"

	"github.com/caredai/gstor/libs/core"
)

func (v *view) CreateMultipartUpload(ctx context.Context, u core.MultipartUpload) (core.MultipartUpload, error) {
	md, err := encodeMetadata(u.Metadata)
	if err != nil {
		return core.MultipartUpload{}, err
	}
	umd, err := encodeUserMetadata(u.UserMetadata)
	if err != nil {
		return core.MultipartUpload{}, err
	}
	var r *uploadRow
	err = v.attempt(ctx, func(v *view) error {
		var err error
		r, err = one[uploadRow](ctx, v, `INSERT INTO storage.s3_multipart_uploads
			(id, bucket_id, key, version, owner_id, metadata, user_metadata)
			VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+uploadColumns,
			u.ID, u.BucketID, u.Key, u.Version, nullable(u.OwnerID), md, umd)
		return err
	})
	if err != nil {
		if constraint(err, codeForeignKeyViolation) != "" {
			return core.MultipartUpload{}, core.NoSuchBucket(u.BucketID).Wrap(err)
		}
		return core.MultipartUpload{}, mapError(err)
	}
	return r.upload()
}

func (v *view) FindMultipartUpload(ctx context.Context, bucketID, key, id string, lock core.Lock) (core.MultipartUpload, error) {
	r, err := one[uploadRow](ctx, v, `SELECT `+uploadColumns+` FROM storage.s3_multipart_uploads
		WHERE id = $1 AND bucket_id = $2 AND key = $3`+lockClause(lock), id, bucketID, key)
	if err != nil {
		return core.MultipartUpload{}, mapError(err)
	}
	if r == nil {
		return core.MultipartUpload{}, core.NoSuchUpload(id)
	}
	return r.upload()
}

func (v *view) AddMultipartProgress(ctx context.Context, id string, n int64) (int64, error) {
	r, err := one[struct {
		Size int64 `db:"in_progress_size"`
	}](ctx, v, `UPDATE storage.s3_multipart_uploads SET in_progress_size = in_progress_size + $2
		WHERE id = $1 RETURNING in_progress_size`, id, n)
	if err != nil {
		return 0, mapError(err)
	}
	if r == nil {
		return 0, core.NoSuchUpload(id)
	}
	return r.Size, nil
}

func (v *view) DeleteMultipartUpload(ctx context.Context, id string) error {
	_, err := v.exec(ctx, `DELETE FROM storage.s3_multipart_uploads WHERE id = $1`, id)
	return mapError(err)
}

func (v *view) PutPart(ctx context.Context, p core.Part) (core.Part, error) {
	var r *partRow
	err := v.attempt(ctx, func(v *view) error {
		var err error
		r, err = one[partRow](ctx, v, `INSERT INTO storage.s3_multipart_uploads_parts
		(upload_id, part_number, bucket_id, key, version, size, etag, owner_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (upload_id, part_number) DO UPDATE SET
			size = excluded.size, etag = excluded.etag, owner_id = excluded.owner_id,
			created_at = now()
		RETURNING `+partColumns,
			p.UploadID, p.PartNumber, p.BucketID, p.Key, p.Version, p.Size, p.ETag, nullable(p.OwnerID))
		return err
	})
	if err != nil {
		if constraint(err, codeForeignKeyViolation) != "" {
			return core.Part{}, core.NoSuchUpload(p.UploadID).Wrap(err)
		}
		return core.Part{}, mapError(err)
	}
	return r.part(), nil
}

func (v *view) ListParts(ctx context.Context, uploadID string, after, limit int) ([]core.Part, error) {
	rows, err := collect[partRow](ctx, v, `SELECT `+partColumns+` FROM storage.s3_multipart_uploads_parts
		WHERE upload_id = $1 AND part_number > $2 ORDER BY part_number LIMIT $3`, uploadID, after, limit)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.Part, len(rows))
	for i, r := range rows {
		out[i] = r.part()
	}
	return out, nil
}

func (v *view) ListMultipartUploads(ctx context.Context, bucketID string, opts core.MultipartListOptions) ([]core.MultipartUpload, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 1000
	}
	// Keys fold at the delimiter into their common prefix, which stands for
	// them in the order and against the key marker, and lists once, through
	// its earliest upload. A key marker alone skips every upload of its key;
	// with an upload ID marker the uploads of that key started after it follow,
	// all of them when the marker upload is gone.
	rows, err := collect[uploadRow](ctx, v, `WITH candidates AS (
			SELECT `+uploadColumns+`,
				CASE WHEN $3 <> '' AND strpos(substr(key, length($2) + 1), $3) > 0
					THEN left(key, length($2) + strpos(substr(key, length($2) + 1), $3) + length($3) - 1)
					ELSE key END AS result_key,
				$3 <> '' AND strpos(substr(key, length($2) + 1), $3) > 0 AS is_prefix
			FROM storage.s3_multipart_uploads
			WHERE bucket_id = $1 AND starts_with(key, $2)
		), filtered AS (
			SELECT * FROM candidates c
			WHERE $4 = '' OR c.result_key > $4
			   OR (c.result_key = $4 AND NOT c.is_prefix AND $5 <> ''
			       AND COALESCE((c.created_at, c.id COLLATE "C") > (
			           SELECT m.created_at, m.id COLLATE "C" FROM storage.s3_multipart_uploads m
			           WHERE m.bucket_id = $1 AND m.key = $4 AND m.id = $5), TRUE))
		), ranked AS (
			SELECT *, row_number() OVER (PARTITION BY result_key ORDER BY created_at, id COLLATE "C") AS rank
			FROM filtered
		)
		SELECT `+uploadColumns+` FROM ranked WHERE NOT is_prefix OR rank = 1
		ORDER BY result_key, created_at, id COLLATE "C" LIMIT $6 + 1`,
		bucketID, opts.Prefix, opts.Delimiter, opts.KeyMarker, opts.UploadIDMarker, limit)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.MultipartUpload, 0, len(rows))
	for _, r := range rows {
		u, err := r.upload()
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, nil
}
