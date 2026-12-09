package core

import (
	"context"
	"io"
	"time"

	"github.com/caredai/gstor/libs/delivery"
	"github.com/caredai/gstor/libs/naming"
)

// PutOptions are the headers stored with written bytes.
type PutOptions struct {
	ContentType     string
	CacheControl    string
	ContentEncoding string
	// Size is the body length, or -1 when unknown.
	Size int64
}

// GetOptions select the bytes and conditions of a read.
type GetOptions struct {
	Range         *delivery.ByteRange
	Preconditions delivery.Preconditions
}

// ObjectReader is an object body with its metadata. Status is 200, 206
// with ContentRange set, or 304 with a nil Body.
type ObjectReader struct {
	Body         io.ReadCloser
	Metadata     ObjectMetadata
	Status       int
	ContentRange string
}

// CopyOptions tune a backend copy.
type CopyOptions struct {
	// Metadata replaces the stored headers when set; otherwise they are
	// copied from the source.
	Metadata *PutOptions
	// Conditions are the S3 copy-source conditions.
	Conditions delivery.Preconditions
}

// CompletedPart is one part of a multipart completion.
type CompletedPart struct {
	PartNumber int
	ETag       string
}

// DeleteResult is the outcome of deleting one key.
type DeleteResult struct {
	Location naming.Location
	// Err is nil when the bytes are gone, including when they were absent.
	Err error
}

// Backend stores object bytes. Every key is a naming.Location; the backend
// never sees bucket rows or versioning rules.
type Backend interface {
	Get(ctx context.Context, loc naming.Location, opts GetOptions) (*ObjectReader, error)
	Head(ctx context.Context, loc naming.Location) (ObjectMetadata, error)
	Put(ctx context.Context, loc naming.Location, body io.Reader, opts PutOptions) (ObjectMetadata, error)
	Copy(ctx context.Context, src, dst naming.Location, opts CopyOptions) (ObjectMetadata, error)
	// Delete removes the given versions and reports each outcome.
	Delete(ctx context.Context, locs ...naming.Location) ([]DeleteResult, error)
	// DeletePrefix removes every key that starts with prefix.
	DeletePrefix(ctx context.Context, prefix string) error

	CreateMultipart(ctx context.Context, loc naming.Location, opts PutOptions) (uploadID string, err error)
	UploadPart(ctx context.Context, loc naming.Location, uploadID string, part int, body io.Reader, size int64) (eTag string, err error)
	UploadPartCopy(ctx context.Context, dst naming.Location, uploadID string, part int, src naming.Location, r *delivery.ByteRange) (eTag string, lastModified time.Time, err error)
	CompleteMultipart(ctx context.Context, loc naming.Location, uploadID string, parts []CompletedPart) (ObjectMetadata, error)
	AbortMultipart(ctx context.Context, loc naming.Location, uploadID string) error

	// PresignGet returns a URL that reads the version for ttl, for imgproxy.
	PresignGet(ctx context.Context, loc naming.Location, ttl time.Duration) (string, error)
}
