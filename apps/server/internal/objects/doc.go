// Package objects implements the object data plane over plain net/http:
// uploads (raw bodies and multipart forms), downloads (authenticated,
// public and signed) and signed uploads (architecture §4.2). Object bytes
// stream between the request and the backend without being buffered.
package objects
