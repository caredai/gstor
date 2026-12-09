// Package vectors serves the vector bucket API: POST /vector/<Operation>
// with a JSON body, in the style of Amazon S3 Vectors. Only the service
// role may call it, by a JWT or by an S3 credential signing for the
// s3vectors service.
package vectors
