// Package core defines gstor's domain: the entities (buckets, objects,
// multipart uploads), the error catalog, the operation IDs, and the
// interfaces that infrastructure implements for the storage services:
// Store and Tx for tenant metadata, Backend for object bytes, and Job for
// work queued with a metadata change.
//
// core imports only the standard library and gstor's pure libraries.
// docs/domain.md describes the model.
package core
