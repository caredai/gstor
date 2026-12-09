package store

import (
	"context"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

func (v *view) ListObjects(ctx context.Context, bucketID string, q listing.Query) ([]core.Object, error) {
	noncurrent, markers := string(q.NoncurrentVersions), string(q.DeleteMarkers)
	if noncurrent == "" {
		noncurrent = string(listing.Exclude)
	}
	if markers == "" {
		markers = string(listing.Exclude)
	}
	desc := q.SortOrder == listing.Descending
	var afterVersion string
	var afterArchivedAt *string
	if q.MultiRow() && q.AfterVersion != "" && q.AfterArchivedAt != "" {
		afterVersion, afterArchivedAt = q.AfterVersion, &q.AfterArchivedAt
	}
	var rows []listRow
	var err error
	switch q.SortColumn {
	case listing.SortByCreatedAt, listing.SortByUpdatedAt:
		var after *string
		if q.SortColumnAfter != "" {
			after = &q.SortColumnAfter
		}
		// A folded prefix has no id.
		rows, err = collect[listRow](ctx, v, `SELECT is_prefix, coalesce(id::text, '') AS id, bucket_id,
			name, version, owner_id, metadata, user_metadata, archived_at, is_delete_marker,
			is_versioned, created_at, updated_at, last_accessed_at
			FROM storage.list_objects_by_time(
			$1, $2, $3, $4, $5, $6, $7, $8::timestamptz, $9, $10, $11)`,
			bucketID, q.Prefix, q.Delimiter, q.Limit, string(q.SortColumn), desc, q.StartAfter, after,
			afterVersion, noncurrent, markers)
	default:
		rows, err = collect[listRow](ctx, v, `SELECT false AS is_prefix, `+objectColumns+`
			FROM storage.list_objects($1, $2, $3, $4, $5, $6, $7, $8, $9::timestamptz, $10, $11)`,
			bucketID, q.Prefix, q.Delimiter, q.Limit, q.StartAfter, desc, noncurrent, markers,
			afterArchivedAt, afterVersion, q.ExactMatch)
	}
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.Object, 0, len(rows))
	for _, r := range rows {
		o, err := r.object()
		if err != nil {
			return nil, err
		}
		o.IsPrefix = r.IsPrefix
		out = append(out, o)
	}
	return out, nil
}

func (v *view) SearchObjects(ctx context.Context, bucketID string, q core.SearchQuery) ([]core.Object, error) {
	noncurrent, markers := string(q.NoncurrentVersions), string(q.DeleteMarkers)
	if noncurrent == "" {
		noncurrent = string(listing.Exclude)
	}
	if markers == "" {
		markers = string(listing.Exclude)
	}
	// A folder has no id.
	rows, err := collect[listRow](ctx, v, `SELECT is_prefix, coalesce(id::text, '') AS id, bucket_id,
		name, version, owner_id, metadata, user_metadata, archived_at, is_delete_marker,
		is_versioned, created_at, updated_at, last_accessed_at
		FROM storage.search_objects($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		bucketID, q.Prefix, q.Search, q.Limit, q.Offset, string(q.SortColumn), q.Descending,
		noncurrent, markers, q.ExactMatch)
	if err != nil {
		return nil, mapError(err)
	}
	out := make([]core.Object, 0, len(rows))
	for _, r := range rows {
		o, err := r.object()
		if err != nil {
			return nil, err
		}
		o.IsPrefix = r.IsPrefix
		out = append(out, o)
	}
	return out, nil
}
