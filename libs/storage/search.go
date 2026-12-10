package storage

import (
	"context"
	"strings"

	"github.com/caredai/gstor/libs/core"
	"github.com/caredai/gstor/libs/listing"
)

// Search listing limits.
const (
	// DefaultSearchLimit is the page size of a search without a limit.
	DefaultSearchLimit = 100
	// MaxSearchLimit caps the page size of a search.
	MaxSearchLimit = 1500
)

// SearchRequest is a search listing request: one level of a bucket under a
// folder, paged by offset.
type SearchRequest struct {
	// Prefix is the folder to list. A '/' is appended unless it is empty,
	// already ends in one, or ExactMatch is set.
	Prefix string
	// Search restricts the listing to names under Prefix that start with
	// it, without regard to case.
	Search string
	// Limit is the page size: DefaultSearchLimit when zero, at most
	// MaxSearchLimit.
	Limit  int
	Offset int
	// SortColumn is the column to sort by; by name when empty.
	SortColumn         core.SearchColumn
	Descending         bool
	NoncurrentVersions listing.FilterMode
	DeleteMarkers      listing.FilterMode
	// ExactMatch lists only the name Prefix.
	ExactMatch bool
}

// SearchEntry is an entry of a search listing: a folder or an object
// version.
type SearchEntry struct {
	// Name is relative to the listed folder; with ExactMatch, the full key.
	Name string
	// Object is the object version, under its full key; nil for a folder.
	Object *core.Object
}

// Search returns one page of a search listing of a bucket's objects the
// caller can see.
func (s *Service) Search(ctx context.Context, bucketID string, r SearchRequest) ([]SearchEntry, error) {
	q, err := resolveSearch(r)
	if err != nil {
		return nil, err
	}
	var rows []core.Object
	// The bucket's own policies do not hide its objects, as upstream
	// looks the bucket up as the superuser.
	if err := s.serviceBucket(ctx, bucketID); err != nil {
		return nil, err
	}
	err = s.store.Caller(ctx, func(ctx context.Context, tx core.Tx) error {
		var err error
		rows, err = tx.SearchObjects(ctx, bucketID, q)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]SearchEntry, len(rows))
	for i, o := range rows {
		out[i].Name = o.Name
		if o.IsPrefix {
			continue
		}
		if !q.ExactMatch {
			o.Name = q.Prefix + o.Name
		}
		out[i].Object = &o
	}
	return out, nil
}

func resolveSearch(r SearchRequest) (core.SearchQuery, error) {
	q := core.SearchQuery{
		Prefix: r.Prefix, Search: r.Search, Limit: r.Limit, Offset: r.Offset,
		SortColumn: r.SortColumn, Descending: r.Descending,
		NoncurrentVersions: r.NoncurrentVersions, DeleteMarkers: r.DeleteMarkers,
		ExactMatch: r.ExactMatch,
	}
	switch {
	case r.Limit < 0:
		return q, core.InvalidParameter("limit", "limit must not be negative")
	case r.Offset < 0:
		return q, core.InvalidParameter("offset", "offset must not be negative")
	}
	if q.Limit == 0 {
		q.Limit = DefaultSearchLimit
	}
	q.Limit = min(q.Limit, MaxSearchLimit)
	if q.SortColumn == "" {
		q.SortColumn = core.SearchByName
	}
	if !q.SortColumn.Valid() {
		return q, core.InvalidParameter("sort_column", "unknown sort column "+string(q.SortColumn))
	}
	for name, m := range map[string]*listing.FilterMode{
		"noncurrent_versions": &q.NoncurrentVersions, "delete_markers": &q.DeleteMarkers,
	} {
		if *m == "" {
			*m = listing.Exclude
		}
		if !m.Valid() {
			return q, core.InvalidParameter(name, "unknown filter mode "+string(*m))
		}
	}
	if !q.ExactMatch && q.Prefix != "" && !strings.HasSuffix(q.Prefix, "/") {
		q.Prefix += "/"
	}
	return q, nil
}
