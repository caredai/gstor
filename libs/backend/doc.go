// Package backend implements core.Backend on an S3-compatible object store
// (package-level S3) and on a local directory (File).
//
// Both lay keys out as naming.Location.BackendKey,
// <tenant>/<bucket>/<key>/<version>, and stream bodies: the S3 backend
// sends a body of known size up to 5 GiB in one PutObject and anything else
// as a multipart upload with bounded part buffers; the file backend writes
// to a temporary file and renames it into place.
package backend
