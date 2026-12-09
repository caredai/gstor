// Package lifecycle implements bucket lifecycle configuration for versioned
// buckets: validation and normalization of the management API and S3 shapes,
// deterministic rule IDs, compilation of rules into evaluation cutoffs, and the
// pure bookkeeping of a lifecycle run (delete batches and continuations).
//
// The only supported action is NoncurrentVersionExpiration with an empty
// (whole-bucket) filter, as in Supabase Storage v1.106.5. Database access and
// backend deletion live in other packages.
package lifecycle
