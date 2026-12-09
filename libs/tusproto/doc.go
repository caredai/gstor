// Package tusproto holds the parts of the TUS 1.0.0 resumable upload
// protocol that do not need a store: header names and values, the protocol
// errors, the Upload-Metadata codec, and the upload IDs that name an upload
// in URLs and in the backend.
//
// The rules follow Supabase Storage v1.106.5 (src/http/routes/tus/,
// src/storage/protocols/tus/upload-id.ts) and the @tus/server 2.4.7 and
// @tus/utils packages it builds on.
package tusproto
