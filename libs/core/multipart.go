package core

import "time"

// MultipartUpload is an S3 multipart upload in progress.
type MultipartUpload struct {
	ID       string
	BucketID string
	Key      string
	Version  string
	OwnerID  string
	// InProgressSize is the sum of the parts' sizes, checked against the
	// file size limit as parts arrive.
	InProgressSize int64
	Metadata       *ObjectMetadata
	UserMetadata   map[string]any
	CreatedAt      time.Time
}

// Part is one uploaded part of a multipart upload.
type Part struct {
	UploadID   string
	BucketID   string
	Key        string
	Version    string
	PartNumber int
	Size       int64
	ETag       string
	OwnerID    string
	CreatedAt  time.Time
}

// MultipartListOptions page ListMultipartUploads.
type MultipartListOptions struct {
	Prefix         string
	Delimiter      string
	KeyMarker      string
	UploadIDMarker string
	Limit          int
}
