package core

import (
	"time"

	"github.com/caredai/gstor/libs/lifecycle"
)

// BucketType is the kind of a bucket.
type BucketType string

// Bucket types.
const (
	BucketStandard  BucketType = "STANDARD"
	BucketAnalytics BucketType = "ANALYTICS"
	BucketVector    BucketType = "VECTOR"
)

// VersioningStatus is a bucket's versioning state. A bucket never returns
// to VersioningDisabled.
type VersioningStatus string

// Versioning statuses.
const (
	VersioningDisabled  VersioningStatus = "DISABLED"
	VersioningEnabled   VersioningStatus = "ENABLED"
	VersioningSuspended VersioningStatus = "SUSPENDED"
)

// Versioned reports whether writes keep previous versions.
func (s VersioningStatus) Versioned() bool { return s == VersioningEnabled || s == VersioningSuspended }

// Bucket is a bucket row.
type Bucket struct {
	ID               string
	Name             string
	OwnerID          string
	Public           bool
	FileSizeLimit    *int64
	AllowedMimeTypes []string
	Type             BucketType
	Versioning       VersioningStatus
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// BucketUpdate holds the bucket fields to change; nil fields are kept.
// ClearFileSizeLimit and ClearAllowedMimeTypes set the field to null.
type BucketUpdate struct {
	Public                *bool
	FileSizeLimit         *int64
	ClearFileSizeLimit    bool
	AllowedMimeTypes      []string
	ClearAllowedMimeTypes bool
	Versioning            *VersioningStatus
}

// Empty reports whether the update changes nothing.
func (u BucketUpdate) Empty() bool {
	return u.Public == nil && u.FileSizeLimit == nil && !u.ClearFileSizeLimit &&
		u.AllowedMimeTypes == nil && !u.ClearAllowedMimeTypes && u.Versioning == nil
}

// BucketLifecycle is a bucket's lifecycle configuration and its generation,
// the UUID of the current version of the rules.
type BucketLifecycle struct {
	BucketID      string
	Type          BucketType
	Versioning    VersioningStatus
	Configuration *lifecycle.Configuration
	Generation    string
}

// BucketListOptions select and page buckets.
type BucketListOptions struct {
	// Search matches bucket names containing the text, case-insensitively.
	Search string
	// Prefix matches bucket names starting with the text.
	Prefix *string
	// StartAfter skips names up to and including it, in name order.
	StartAfter string
	// SortColumn is one of id, name, created_at, updated_at; default name.
	SortColumn string
	// Descending sorts in descending order.
	Descending bool
	// Limit and Offset page the result; a zero Limit means no limit.
	Limit  int
	Offset int
	// Types restricts the bucket types; empty means STANDARD only.
	Types []BucketType
}

// BucketSize is the stored size of a bucket's rows.
type BucketSize struct {
	BucketID string
	Size     int64
}
