# gstor Roadmap

> English | [简体中文](roadmap.zh-CN.md)

> Related: [Architecture](architecture.md) · [Domain Model](domain.md) · [Feature Parity](parity.md) · [Development](development.md) · [Testing](testing.md) · [AGENTS.md](../AGENTS.md)

---

gstor is built bottom-up. A phase is complete when every item it covers is `done` in [parity.md](parity.md) and CI is green.

| Phase | Scope | Status |
| :--- | :--- | :--- |
| 0. Foundations | Monorepo, Nx plugin, mise, CI, lint rules, `libs/dockertest`, documents | done |
| 1. Pure libraries | `sigv4`, `naming`, `media`, `delivery`, `listing`, `lifecycle`, `transform`, `tusproto`, `s3xml`, `token` | done |
| 2. Domain core | `core` entities, errors and interfaces; `storage` services against fakes | done |
| 3. Infrastructure | `store` (schema, RLS scope, versioned writes, listing, tenant registry, migrations), `backend` (S3, file), `jobs`, `webhooks`, `proto` | done |
| 4. Server | Management API, object data plane, render, S3, TUS, admin API, multi-tenancy, lifecycle scheduler, telemetry | done |
| 5. Analytics and vectors | Iceberg REST catalog proxy, sharding, vector buckets (S3 Vectors, pgvector) | done |
| 6. Beyond parity | Conformance suites against AWS SDKs, performance work, deployment artifacts | in progress |

## Phase 1 status

| Library | Status |
| :--- | :--- |
| sigv4 | done |
| naming | done |
| media | done |
| delivery | done |
| listing | done |
| lifecycle | done |
| transform | done |
| tusproto | done |
| s3xml | done |
| token | done |

## Phase 2 status

The services are tested against the in-memory fakes of `libs/core/coretest`. The server exposes all of them, so their parity rows are `done`.

| Library | Status |
| :--- | :--- |
| core | done |
| storage: buckets, lifecycle configuration | done |
| storage: upload, download, info, copy, move, delete, listing | done |
| storage: S3 multipart uploads | done |
| storage: signed URLs and signed upload URLs | done |

## Phase 3 status

Integration tests run against PostgreSQL and RustFS containers.

| Library | Status |
| :--- | :--- |
| store: schema, RLS scope, probes, versioned writes, listing, multipart, job outbox, migrations | done |
| store: tenant registry, connection pools, control database | done |
| backend: S3, file | done |
| jobs: River workers, outbox relay | done |
| webhooks | done |
| proto | done |

## Phase 4 status

`apps/server` is tested end to end against PostgreSQL, over the Connect, REST, object, S3 and TUS routes.

| Area | Status |
| :--- | :--- |
| Configuration, `gstor serve`, `gstor worker`, `gstor migrate` | done |
| Single-tenant and multi-tenant wiring, migration strategies, outbox relay | done |
| Management API (buckets, objects, lifecycle configuration) over Connect and REST | done |
| Object data plane: upload, download, HEAD, public and signed URLs, signed upload | done |
| Admin API: tenants, S3 credentials, signing keys, migrations, pprof | done |
| Admin maintenance: queue stats, dead-letter replay, lifecycle wakes, fleet migrations | done |
| Orphan object scan, delete and backup | done |
| S3 protocol, tested with the AWS SDK for Go | done |
| TUS, with signed uploads | done |
| Render and rate limiting | done |
| CDN purge routes | done |
| Lifecycle scheduler and executor | done |
| Telemetry: metrics and tracing | done |

## Phase 5 status

| Area | Status |
| :--- | :--- |
| Vector buckets and indexes on S3 Vectors and pgvector, `/vector` routes | done |
| Analytics buckets and the Iceberg REST catalog proxy, `/iceberg` routes | done |
| Warehouse and index sharding, slot reclamation | done |
| Iceberg table data over the S3 protocol | done |

## Phase 6 status

Phase 6 has no parity rows; it stays open for further work beyond parity.

| Area | Status |
| :--- | :--- |
| Server image, Docker Compose stack, `gstor health` | done |
| Conformance on RustFS: AWS SDK for Go v2 (objects, listing, multipart, presigned URLs), TUS resumable uploads, Iceberg table data | done |
| Benchmarks of SigV4 and the object data plane ([testing §5](testing.md#5-benchmarks)) | done |
| Further performance work driven by the benchmarks | open |
