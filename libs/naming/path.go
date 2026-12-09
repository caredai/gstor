package naming

import (
	"errors"
	"fmt"
	"strings"
)

// FolderName returns every '/'-separated segment of name except the last,
// like the SQL function storage.foldername. It returns an empty, non-nil
// slice when name has no '/'.
func FolderName(name string) []string {
	parts := strings.Split(name, "/")
	return parts[:len(parts)-1]
}

// FileName returns the last '/'-separated segment of name, like the SQL
// function storage.filename.
func FileName(name string) string {
	return name[strings.LastIndexByte(name, '/')+1:]
}

// Extension returns the text after the last '.' of the last segment of name,
// or the whole segment when it has no '.', like the SQL function
// storage.extension.
func Extension(name string) string {
	file := FileName(name)
	return file[strings.LastIndexByte(file, '.')+1:]
}

// ErrInvalidBackendKey is returned, wrapped, by ParseBackendKey.
var ErrInvalidBackendKey = errors.New("invalid backend key")

// Location identifies the stored bytes of one object version.
type Location struct {
	Tenant  string
	Bucket  string
	Key     string
	Version string
}

// BackendKey returns the backend key <tenant>/<bucket>/<key>/<version>.
// The version segment is omitted when Version is empty.
func (l Location) BackendKey() string {
	var b strings.Builder
	b.Grow(len(l.Tenant) + len(l.Bucket) + len(l.Key) + len(l.Version) + 3)
	b.WriteString(l.Tenant)
	b.WriteByte('/')
	b.WriteString(l.Bucket)
	b.WriteByte('/')
	b.WriteString(l.Key)
	if l.Version != "" {
		b.WriteByte('/')
		b.WriteString(l.Version)
	}
	return b.String()
}

// Prefix returns the backend prefix of every object in the bucket:
// <tenant>/<bucket>/.
func (l Location) Prefix() string {
	return l.Tenant + "/" + l.Bucket + "/"
}

// Backup returns the location the bytes of l are backed up to before an
// orphan scan deletes them: the backend key __internal/<backend key>,
// outside every tenant, since tenant IDs never start with '_'.
func (l Location) Backup() Location {
	return Location{Tenant: BackupTenant, Bucket: l.Tenant, Key: l.Bucket + "/" + l.Key, Version: l.Version}
}

// BackupTenant is the first segment of every backup key.
const BackupTenant = "__internal"

// ParseBackendKey splits a backend key of a versioned object back into its
// location. Tenant and bucket names contain no '/', and the version is the
// last segment, so the split is unambiguous.
func ParseBackendKey(s string) (Location, error) {
	tenant, rest, ok := strings.Cut(s, "/")
	if !ok || tenant == "" {
		return Location{}, fmt.Errorf("%w: %q", ErrInvalidBackendKey, s)
	}
	bucket, rest, ok := strings.Cut(rest, "/")
	if !ok || bucket == "" {
		return Location{}, fmt.Errorf("%w: %q", ErrInvalidBackendKey, s)
	}
	i := strings.LastIndexByte(rest, '/')
	if i <= 0 || i == len(rest)-1 {
		return Location{}, fmt.Errorf("%w: %q", ErrInvalidBackendKey, s)
	}
	return Location{Tenant: tenant, Bucket: bucket, Key: rest[:i], Version: rest[i+1:]}, nil
}
