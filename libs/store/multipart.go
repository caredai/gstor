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
	rows, err := collect[uploadRow](ctx, v, `SELECT `+uploadColumns+` FROM storage.s3_multipart_uploads
		WHERE bucket_id = $1 AND starts_with(key, $2)
		  AND ($3 = '' OR key > $3 OR (key = $3 AND id COLLATE "C" > $4))
		ORDER BY key, id COLLATE "C" LIMIT $5 + 1`,
		bucketID, opts.Prefix, opts.KeyMarker, opts.UploadIDMarker, limit)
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
