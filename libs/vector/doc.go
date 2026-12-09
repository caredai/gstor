// Package vector implements the pure rules of vector buckets, after the
// AWS S3 Vectors API that Supabase Storage v1.106.5 mirrors: the limits,
// the validation of names, keys and metadata, and the metadata filter of
// QueryVectors with its translation to PostgreSQL.
//
// Storage of vectors, their metadata and the sharding of physical indexes
// live in other packages.
package vector
