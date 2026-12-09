// Package s3xml holds the XML documents of the S3 protocol: the response
// bodies gstor writes, the request bodies it reads, and the error document.
//
// Element order and optional elements follow what Supabase Storage v1.106.5
// answers (src/storage/protocols/s3/s3-handler.ts, src/http/plugins/xml.ts,
// src/http/routes/s3/error-handler.ts). Lifecycle configuration documents
// live in libs/lifecycle.
package s3xml
