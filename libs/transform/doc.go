// Package transform holds the image-transformation rules that do not need
// an HTTP client:
//   - transformation options, their validation and limits;
//   - the imgproxy processing path built from them;
//   - the signed-URL string form of the options;
//   - the entity-tag of a transformed representation;
//   - the mapping of imgproxy errors to public messages.
//
// The rules follow Supabase Storage v1.106.5:
// src/storage/renderer/image.ts and src/http/schemas/transformations.ts.
package transform
