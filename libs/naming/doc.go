// Package naming validates bucket names and object keys, implements the path
// helpers that RLS policies use (FolderName, FileName, Extension), and lays
// out the keys under which object bytes are stored in a backend.
//
// The accepted character set is the one Supabase Storage v1.106.5 enforces
// (src/storage/limits.ts): ASCII letters, digits and _/!-.*'() &$=@;:+,?,
// which are safe in S3 object keys. Bucket names use the same set without '/'
// and are at most 100 characters long.
package naming
