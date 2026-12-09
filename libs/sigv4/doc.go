// Package sigv4 verifies AWS Signature Version 4 requests as the S3
// protocol of gstor receives them.
//
// It parses the three places a client puts a signature: the Authorization
// header ([ParseAuthorization]), the query string of a presigned URL
// ([ParseQuery]) and the fields of a browser POST upload with a signed
// policy ([ParseForm]). A [Verifier] holds the server's credentials (one
// access key, one or more secrets for rotation) and recomputes the
// signature of a [Request]; [ChunkReader] decodes an aws-chunked body and
// verifies the signature of every chunk against the seed signature.
//
// The package performs no I/O beyond reading the body it is given, and
// takes the current time as an argument, so that every check is
// deterministic in tests.
package sigv4
