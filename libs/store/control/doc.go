// Package control is the control database of a multi-tenant deployment:
// the tenant registry, per-tenant S3 credentials and URL-signing keys, a
// cache of them that change notifications invalidate, and the pools of the
// tenant databases.
//
// Secrets are encrypted with AES-GCM under the configured key before they
// reach the database. Each ciphertext is bound to its tenant and column, so
// a value copied to another row or column does not decrypt.
package control
