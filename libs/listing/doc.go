// Package listing holds the parts of object listing that do not touch the
// database:
//   - continuation tokens, and the listing options they lock;
//   - delimiter folding into common prefixes;
//   - splitting a fetched page into folders and objects and building the
//     next token;
//   - the bucket-listing continuation token of S3 ListBuckets.
//
// The rules follow Supabase Storage v1.106.5: listObjectsV2 in
// src/storage/object.ts and src/storage/protocols/s3/s3-handler.ts.
package listing
