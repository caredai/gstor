package tusproto

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/caredai/gstor/libs/naming"
)

// ErrInvalidUploadID reports an upload ID that cannot be decoded.
var ErrInvalidUploadID = errors.New("invalid upload id")

// ErrMissingVersion reports an upload ID without a version.
var ErrMissingVersion = fmt.Errorf("%w: version not provided", ErrInvalidUploadID)

// ErrMissingTenant reports an upload ID without a tenant.
var ErrMissingTenant = errors.New("invalid tenant id")

// UploadID names a resumable upload: the object it writes and the version it
// creates. Its string form is tenant/bucket/key/version.
type UploadID struct {
	Tenant  string
	Bucket  string
	Key     string
	Version string
}

// Validate checks every part of the ID.
func (id UploadID) Validate() error {
	if err := naming.CheckBucketName(id.Bucket); err != nil {
		return err
	}
	if err := naming.CheckKey(id.Key); err != nil {
		return err
	}
	if id.Tenant == "" {
		return ErrMissingTenant
	}
	if id.Version == "" {
		return ErrMissingVersion
	}
	return nil
}

// String returns tenant/bucket/key/version.
func (id UploadID) String() string {
	return id.Tenant + "/" + id.Bucket + "/" + id.Key + "/" + id.Version
}

// ParseUploadID decodes and validates the string form of an upload ID.
func ParseUploadID(s string) (UploadID, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 3 {
		return UploadID{}, ErrInvalidUploadID
	}
	id := UploadID{
		Tenant:  parts[0],
		Bucket:  parts[1],
		Key:     strings.Join(parts[2:len(parts)-1], "/"),
		Version: parts[len(parts)-1],
	}
	if id.Version == "" {
		return UploadID{}, ErrMissingVersion
	}
	if err := id.Validate(); err != nil {
		return UploadID{}, err
	}
	return id, nil
}

// URLID returns the ID as it appears in upload URLs: the ID without its
// tenant, which comes from the request, in unpadded base64url.
func (id UploadID) URLID() string {
	return base64.RawURLEncoding.EncodeToString([]byte(id.Bucket + "/" + id.Key + "/" + id.Version))
}

// ParseURLID decodes the last path segment of an upload URL for the
// request's tenant.
func ParseURLID(tenant, segment string) (UploadID, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(segment, "="))
	if err != nil {
		return UploadID{}, fmt.Errorf("%w: %w", ErrInvalidUploadID, err)
	}
	return ParseUploadID(tenant + "/" + string(b))
}

// SignedSuffix ends the base path of uploads authorized by a signed URL.
const SignedSuffix = "/sign"

var lastSegment = regexp.MustCompile(`([^/]+)/?$`)

// URLSegment returns the upload ID segment of a request path under the TUS
// base path, or false for the base path itself (a creation request).
func URLSegment(path, basePath string) (string, bool) {
	m := lastSegment.FindStringSubmatch(path)
	if m == nil || strings.Contains(basePath, m[1]) {
		return "", false
	}
	return m[1], true
}
