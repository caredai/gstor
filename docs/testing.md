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
| `s3-protocol.test.ts`, `s3-object-versioning.test.ts` | `apps/server/internal/app/s3proto_test.go` |
| `object-versioning-writes.test.ts`, `-copies`, `-moves` | `apps/server/internal/app/versioning_test.go`, `libs/store/versioning_test.go` |
| `object-versioning-rls.test.ts` | `apps/server/internal/app/versioning_rls_test.go` |
| `object-versioning-bucket-status.test.ts` | `libs/storage/storage_test.go`, `libs/store/buckets_test.go` |
| `noncurrent-lifecycle-executor.test.ts` | `apps/server/internal/app/lifecycle_test.go` |
| `bucket.test.ts` | `apps/server/internal/app/buckets_test.go` |
| `uploader.test.ts` (streamed size limits) | `apps/server/internal/app/uploads_test.go` |
| `well-known-jwks.test.ts` | `apps/server/internal/app/app_test.go` |

Not ported, because gstor has no equivalent:
- `object-versioning-writes.test.ts:1858`, replaying the completion of a committed resumable upload: gstor removes the resumable state at commit.
- `object-versioning-copies.test.ts:113` and `:150`: they mock backend failures and timings around a separate job send; gstor queues jobs in the write's transaction.
- The upstream schema tests, the lifecycle tenant store, control plane and migration-upgrade suites, `tenant-jwks-pg-store.test.ts`, and the `uploader.test.ts` stream-plumbing cases: they test upstream's own tables, dispatch queue and request internals. gstor's schema and management API are its own design ([parity §3](parity.md#3-redesigned-behavior)).
- Upstream's bucket status trigger messages: gstor reports the same transitions with its own messages.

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
