package core

import "github.com/caredai/gstor/libs/listing"

// SearchColumn is a column a search listing can be sorted by.
type SearchColumn string

// Search sort columns.
const (
	SearchByName           SearchColumn = "name"
	SearchByCreatedAt      SearchColumn = "created_at"
	SearchByUpdatedAt      SearchColumn = "updated_at"
	SearchByLastAccessedAt SearchColumn = "last_accessed_at"
)

// Valid reports whether c is a known column.
func (c SearchColumn) Valid() bool {
	switch c {
	case SearchByName, SearchByCreatedAt, SearchByUpdatedAt, SearchByLastAccessedAt:
		return true
	}
	return false
}

// SearchQuery is a resolved search listing: one level of a bucket under
// Prefix, paged by offset. The rows it returns are named relative to Prefix,
// and folders are rows with IsPrefix set; with ExactMatch, only the name
// Prefix is listed, named in full.
type SearchQuery struct {
	// Prefix is the folder to list, ending in '/' unless empty or
	// ExactMatch.
	Prefix string
	// Search restricts the listing to names under Prefix that start with
	// it, without regard to case; with ExactMatch, to a name containing it.
	Search             string
	Limit              int
	Offset             int
	SortColumn         SearchColumn
	Descending         bool
	NoncurrentVersions listing.FilterMode
	DeleteMarkers      listing.FilterMode
	ExactMatch         bool
}
