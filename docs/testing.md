# gstor Testing

> English | [简体中文](testing.zh-CN.md)

> Related: [Architecture](architecture.md) · [Domain Model](domain.md) · [Feature Parity](parity.md) · [Development](development.md) · [Roadmap](roadmap.md) · [AGENTS.md](../AGENTS.md)

---

## 1. Test Layers

| Layer | Scope | Dependencies | Runs |
| :--- | :--- | :--- | :--- |
| Unit | Pure libraries, domain services with fakes | none | always |
| Store | SQL schema, RLS policies, queries, versioned writes, listing functions | PostgreSQL container | skipped with `-short` or without Docker |
| Backend | S3 and file backends | RustFS container, temp directories | skipped with `-short` or without Docker |
| Server | HTTP, S3, TUS and Connect handlers end to end | PostgreSQL, RustFS, imgproxy containers | skipped with `-short` or without Docker |
| Protocol conformance | The AWS SDK for Go v2 with default options and its transfer manager, and a TUS 1.0 client, against a server whose backend is RustFS (`TestConformance*` in `apps/server/internal/app`) | PostgreSQL, RustFS containers | skipped with `-short` or without Docker |

- Unit tests are table-driven and hermetic.
- Time is passed in as `now`; no test sleeps to wait for a clock.

## 2. Porting Upstream Tests
- Upstream tests live in `src/test/*.test.ts` and next to sources as `*.test.ts`.
- When a case is ported:
  - its comment or `testdata` entry records the source, e.g. `// source: src/test/s3-protocol.test.ts:1450`;
  - the expectations are kept, unless the behavior is redesigned ([parity §3](parity.md#3-redesigned-behavior)) or an upstream bug is not reproduced ([parity §4](parity.md#4-upstream-bugs-not-reproduced)); the test then says so.
- Cases that test legacy behavior ([parity §2](parity.md#2-dropped-legacy-behavior)) are not ported.
- Reference vectors from public specifications are preferred where they exist. `libs/sigv4` uses the AWS SigV4 examples (GET, presigned URL, streaming upload).

### 2.1 Ported Suites

| Upstream suite | gstor tests |
| :--- | :--- |
| `s3-protocol.test.ts`, `s3-object-versioning.test.ts` | `apps/server/internal/app/s3proto_test.go`, `libs/s3xml`, `libs/sigv4` |
| `s3-backend-encoding.test.ts` | `libs/backend/backend_test.go` |
| `object.test.ts` | `apps/server/internal/app/objects_test.go`, `objects_rest_test.go`, `libs/storage`, `libs/store/search_test.go`, `libs/media` |
| `object-list-v2.test.ts` | `libs/listing/listing_test.go` |
| `object-versioning-writes.test.ts`, `-copies`, `-moves` | `apps/server/internal/app/versioning_test.go`, `libs/store/versioning_test.go` |
| `object-versioning-rls.test.ts` | `apps/server/internal/app/versioning_rls_test.go` |
| `object-versioning-bucket-status.test.ts` | `libs/storage/storage_test.go`, `libs/store/buckets_test.go` |
| `object-write-denied-by-trigger.test.ts` | `apps/server/internal/app/trigger_test.go` |
| `object-delete-commit.test.ts` | `apps/server/internal/app/delete_commit_test.go` |
| `rls.test.ts` | `apps/server/internal/app/rls_test.go` |
| `jwt-role.test.ts` | `apps/server/internal/app/jwt_role_test.go` |
| `database-protection.test.ts`, `search-filters.test.ts` | `libs/store/store_test.go`, `buckets_test.go`, `iceberg_test.go` |
| `bucket.test.ts` | `apps/server/internal/app/buckets_test.go` |
| `bucket-lifecycle.test.ts`, `bucket-lifecycle-rest.test.ts`, `bucket-lifecycle-configuration.test.ts` | `apps/server/internal/app/lifecycle_rest_test.go` |
| `noncurrent-lifecycle-executor.test.ts` | `apps/server/internal/app/lifecycle_test.go` |
| `uploader.test.ts` (streamed size limits) | `apps/server/internal/app/uploads_test.go` |
| `tus.test.ts`, `tus-timeout.test.ts` | `apps/server/internal/app/tus_cases_test.go`, `libs/storage/resumable_test.go` |
| `render-routes.test.ts` | `apps/server/internal/app/render_cases_test.go` |
| `webhooks.test.ts` | `apps/server/internal/app/webhooks_test.go` |
| `cdn.test.ts`, `x-forwarded-host.test.ts`, `admin-orphan-objects.test.ts`, `well-known-jwks.test.ts` | `apps/server/internal/app/app_test.go` |
| `scanner.test.ts` | `libs/storage/orphans_test.go` |
| `tenant.test.ts`, `tenant-s3-credentials.test.ts` | `apps/server/internal/app/tenant_admin_test.go`, `libs/store/control` |
| `tenant-jwks.test.ts` | `apps/server/internal/app/app_test.go`, `libs/store/control/control_test.go` |
| `sharding.test.ts` | `libs/store/control/shards_test.go` |
| `iceberg.test.ts`, `iceberg-s3.test.ts` | `apps/server/internal/app/iceberg_test.go`, `libs/storage/iceberg_test.go`, `libs/store/iceberg_test.go` |
| `iceberg-reclaim-shard-slots.test.ts` | `libs/store/control/shards_test.go`, `libs/storage/iceberg_test.go` |
| `vectors.test.ts`, `vectors-pgvector.test.ts`, `vector-pg-store.test.ts`, `pgvector-adapter.test.ts` | `apps/server/internal/app/vectors_test.go`, `libs/store/vectors_test.go` |

Not ported, because gstor has no equivalent:
- `object-versioning-writes.test.ts:1858`, replaying the completion of a committed resumable upload: gstor removes the resumable state at commit.
- `object-versioning-copies.test.ts:113` and `:150`: they mock backend failures and timings around a separate job send; gstor queues jobs in the write's transaction.
- The upstream schema tests, the lifecycle tenant store, control plane and migration-upgrade suites, `tenant-jwks-pg-store.test.ts`, and the `uploader.test.ts` stream-plumbing cases: they test upstream's own tables, dispatch queue and request internals. gstor's schema and management API are its own design ([parity §3](parity.md#3-redesigned-behavior)).
- Upstream's bucket status trigger messages: gstor reports the same transitions with its own messages.
- `bucket-lifecycle.test.ts` and `bucket-lifecycle-configuration.test.ts` cases on armed continuations, `ResourceReferenced` on bucket deletion, SQL-path control-plane triggers, constraint names and role-membership probes: they test upstream's lifecycle tables and triggers. gstor keeps the state in `storage.bucket_lifecycle_states`, whose scheduling and constraints have their own tests.
- `tenant.test.ts` cases on `POST` and `PATCH`, `ADMIN_RETURN_TENANT_SENSITIVE_DATA`, cache TTLs and capabilities: gstor's admin API replaces a tenant with `PUT`, never returns secrets, and invalidates its cache on change notifications instead of a TTL.
- The namespace-lock timing cases of `iceberg-reclaim-shard-slots.test.ts`, and the `s3-error-code.test.ts` case on a non-S3 driver: Iceberg warehouses always use the S3 backend in gstor; a backend without part listing answers `NotSupported` as upstream does.
- The `s3-backend-encoding.test.ts` stream-error cases and the `jwt-role.test.ts` RLS probe of a connection: gstor enforces size limits above the backend, and its role switch is covered through the API.

## 3. Test Infrastructure

### 3.1 libs/dockertest
- `libs/dockertest` starts containers on the local Docker engine:
  - `pgvector/pgvector` (PostgreSQL with pgvector) for the store and server tests;
  - `rustfs/rustfs` as the S3-compatible backend;
  - `ghcr.io/imgproxy/imgproxy` for render tests.
- Containers are labeled `io.gstor.dockertest` and named `gstor-*`.
- Containers outlive a test run for `GSTOR_TEST_CONTAINER_LIFETIME` (so repeated runs are fast), and are reaped afterwards.

### 3.2 libs/store/pgtest
- `pgtest` gives each test a fresh database, cloned from a migrated template.
- Tests can open RLS-scoped transactions as `anon`, `authenticated` or `service_role`, with chosen claims.

### 3.3 libs/backend/s3test
- `s3test` runs one RustFS server per test binary and hands each test a fresh bucket with the backend configuration that uses it.
- The server tests start it beside PostgreSQL for the conformance suite.

## 4. Commands

```bash
pnpm nx run-many -t test                  # everything; containers when Docker is available
cd libs/sigv4 && go test ./...            # one module
go test -short ./...                      # skip container tests
go test -run TestStreaming -v ./...       # one test
```

## 5. Benchmarks
- `libs/sigv4`: header verification and aws-chunked decoding, signed and unsigned.
- `libs/backend`: `BenchmarkFilePut` measures durable writes to the file backend; set `GSTOR_BENCH_DIR` to measure a particular file system.
- `apps/server/internal/app`: `BenchmarkObjects` measures uploads and downloads of 1 KiB, 1 MiB and 16 MiB through the object routes, and S3 HEAD and listing, end to end on PostgreSQL and the file backend.

```bash
cd libs/sigv4 && go test -run '^$' -bench .
cd apps/server && go test -run '^$' -bench BenchmarkObjects -cpuprofile cpu.out ./internal/app
```
- Signed aws-chunked decoding is bound by SHA-256 (about 2 GB/s on an Apple M-series core); MD5 bounds uploads to the file backend, and the file backend's fsync dominates small uploads. The headers live in an extended attribute, so a Put syncs one file: a 1 KiB Put takes about 1.3 ms on Linux ext4 (2.3 ms with a sidecar file) and 7.5 ms on macOS, where every sync flushes the drive cache (15 ms with a sidecar file).
