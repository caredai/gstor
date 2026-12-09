// Package delivery holds the HTTP rules for serving object bytes:
//   - Range and x-amz-copy-source-range parsing;
//   - HTTP-date parsing, entity-tag comparison and conditional requests;
//   - Cache-Control directive merging;
//   - the response headers of a download, including Content-Disposition.
//
// The rules follow Supabase Storage v1.106.5: src/storage/range.ts,
// src/internal/http/conditional.ts and src/storage/renderer/*.
package delivery
