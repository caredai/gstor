// Package store implements the tenant metadata store of package core on
// PostgreSQL with pgx.
//
// The schema in schema/ is the single source of truth: Migrate applies it
// as migration 1 (pre-release, the schema changes in place) under a session
// advisory lock. The storage schema holds buckets, object versions, S3
// multipart uploads, the transactional job outbox, the SQL path helpers
// for RLS policies, and the listing functions.
//
// Every transaction first sets the request's scope as transaction-local
// settings: the role, the JWT claims, the HTTP request and the operation.
// A Tx switches between the caller's role and service_role per statement,
// so that a probe (core.Tx.Probe) can check the caller's row-level security
// policies inside a savepoint before the service role writes. Writes made
// as the caller never use RETURNING: the row is read back as the service
// role, so that a policy that allows a write without allowing a read does
// not fail it.
package store
