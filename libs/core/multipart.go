package core

import "time"

// MultipartUpload is an S3 multipart upload in progress.
type MultipartUpload struct {
	ID             string
	BucketID       string
	Key            string
	Version        string
	OwnerID        string
	InProgressSize int64
	// Signature binds the upload to the caller that created it.
	Signature    string
	Metadata     *ObjectMetadata
	UserMetadata map[string]any
	CreatedAt    time.Time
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
