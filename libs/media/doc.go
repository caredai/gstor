// Package media holds the upload rules that concern an object's content and
// headers:
//   - size limits and the size strings used to configure them;
//   - media-type allow-lists;
//   - Content-Encoding normalization;
//   - X-Robots-Tag validation;
//   - user metadata decoding.
//
// The rules follow Supabase Storage v1.106.5: src/storage/limits.ts,
// src/storage/validators/* and src/storage/uploader.ts.
package media
