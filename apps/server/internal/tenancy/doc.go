// Package tenancy resolves the tenant of a request: its feature switches,
// its database, the verifiers of its JWTs and signed URLs and its
// URL-signing key. A single-tenant deployment takes them from
// configuration; a multi-tenant one from the control database, keyed by
// the forwarded host (architecture §10).
package tenancy
