package core

import (
	"time"

	"github.com/caredai/gstor/libs/listing"
)

// ObjectMetadata is the system metadata of an object version, as the backend
// reports it after a write. It is stored as JSON in the metadata column, with
// the keys RLS policies and clients see.
type ObjectMetadata struct {
	ETag            string     `json:"eTag"`
	Size            int64      `json:"size"`
	Mimetype        string     `json:"mimetype"`
	CacheControl    string     `json:"cacheControl"`
	LastModified    *time.Time `json:"lastModified,omitempty"`
	ContentLength   int64      `json:"contentLength"`
	HTTPStatusCode  int        `json:"httpStatusCode"`
	ContentEncoding string     `json:"contentEncoding,omitempty"`
	XRobotsTag      string     `json:"xRobotsTag,omitempty"`
}

// Object is one row of the objects table: the current version of a key or,
// in a versioned bucket, a noncurrent version or a delete marker.
type Object struct {
	ID             string
	BucketID       string
	Name           string
	Version        string
	OwnerID        string
	Metadata       *ObjectMetadata
	UserMetadata   map[string]any
	ArchivedAt     *time.Time
	IsDeleteMarker bool
	IsVersioned    bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
	LastAccessedAt time.Time
	// IsPrefix marks a common prefix that a listing sorted by time folded
	// several rows into: Name is the prefix, ending in the delimiter, and the
	// timestamps are the earliest creation time under it.
	IsPrefix bool
}

// Current reports whether the row is the current version of its key.
func (o Object) Current() bool { return o.ArchivedAt == nil }

// Size returns the stored size, or 0 for a delete marker.
func (o Object) Size() int64 {
	if o.Metadata == nil {
		return 0
	}
	return o.Metadata.Size
}

// ListRow returns the fields listing.Finish needs.
func (o Object) ListRow() listing.Row {
	return listing.Row{
		Name:       o.Name,
		Folder:     o.IsPrefix,
		Version:    o.Version,
		CreatedAt:  o.CreatedAt,
		UpdatedAt:  o.UpdatedAt,
		ArchivedAt: o.ArchivedAt,
	}
}

// ObjectWrite is the content of a versioned write.
type ObjectWrite struct {
	BucketID     string
	Name         string
	Version      string
	OwnerID      string
	Metadata     ObjectMetadata
	UserMetadata map[string]any
}

// ReplacedRow is a row a write or delete replaced in place: the current row
// of an unversioned bucket, or the null version of a suspended one. Its
// bytes are unreferenced once the change commits.
type ReplacedRow struct {
	ID             string
	Version        string
	IsDeleteMarker bool
	Metadata       *ObjectMetadata
}

// FreedBy returns the row whose bytes a write of version freed: the row it
// replaced, unless that was a delete marker or the same version replayed.
func (r *ReplacedRow) FreedBy(version string) *ReplacedRow {
	if r == nil || r.IsDeleteMarker || r.Version == version {
		return nil
	}
	return r
}

// Size returns the replaced row's stored size; 0 for nil.
func (r *ReplacedRow) Size() int64 {
	if r == nil || r.Metadata == nil {
		return 0
	}
	return r.Metadata.Size
}

// Objects returns 1 for a row holding bytes, 0 for nil or a delete marker.
func (r *ReplacedRow) Objects() int64 {
	if r == nil || r.IsDeleteMarker {
		return 0
	}
	return 1
}

// Written is the result of a versioned write.
type Written struct {
	Object Object
	// Replaced is set when the write replaced a row in place.
	Replaced *ReplacedRow
	// Archived is set when the previous current row became noncurrent.
	Archived bool
}

// ObjectTarget names a row by key and, optionally, version.
type ObjectTarget struct {
	Name    string
	Version string
}
