# gstor Roadmap

> English | [简体中文](roadmap.zh-CN.md)

> Related: [Architecture](architecture.md) · [Domain Model](domain.md) · [Feature Parity](parity.md) · [Development](development.md) · [Testing](testing.md) · [AGENTS.md](../AGENTS.md)

---

gstor is built bottom-up. A phase is complete when every item it covers is `done` in [parity.md](parity.md) and CI is green.

| Phase | Scope | Status |
| :--- | :--- | :--- |
| 0. Foundations | Monorepo, Nx plugin, mise, CI, lint rules, `libs/dockertest`, documents | done |
| 1. Pure libraries | `sigv4`, `naming`, `media`, `delivery`, `listing`, `lifecycle`, `transform`, `tusproto`, `s3xml`, `token` | done |
| 2. Domain core | `core` entities, errors and interfaces; `storage` services against fakes | logic done |
| 3. Infrastructure | `store` (schema, RLS scope, versioned writes, listing, tenant registry, migrations), `backend` (S3, file), `jobs`, `webhooks`, `proto` | done |
| 4. Server | Management API, object data plane, render, S3, TUS, admin API, multi-tenancy, lifecycle scheduler, telemetry | in progress |
| 5. Analytics and vectors | Iceberg REST catalog proxy, sharding, vector buckets (S3 Vectors, pgvector) | planned |
| 6. Beyond parity | Conformance suites against AWS SDKs, performance work, deployment artifacts | planned |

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

The services are tested against the in-memory fakes of `libs/core/coretest`. Their parity rows are `logic done` and become `done` when the server exposes them.

| Library | Status |
| :--- | :--- |
| core | done |
| storage: buckets, lifecycle configuration | logic done |
| storage: upload, download, info, copy, move, delete, listing | logic done |
| storage: S3 multipart uploads | logic done |
| storage: signed URLs and signed upload URLs | logic done |

## Phase 3 status

Integration tests run against PostgreSQL and RustFS containers.

| Library | Status |
| :--- | :--- |
| store: schema, RLS scope, probes, versioned writes, listing, multipart, job outbox, migrations | logic done |
| store: tenant registry, connection pools, control database | logic done |
| backend: S3, file | logic done |
| jobs: River workers, outbox relay | logic done |
| webhooks | logic done |
| proto | logic done |

## Phase 4 status

`apps/server` is tested end to end against PostgreSQL, over the Connect, REST, object, S3 and TUS routes.

| Area | Status |
| :--- | :--- |
| Configuration, `gstor serve`, `gstor worker`, `gstor migrate` | done |
| Single-tenant and multi-tenant wiring, migration strategies, outbox relay | done |
| Management API (buckets, objects, lifecycle configuration) over Connect and REST | done |
| Object data plane: upload, download, HEAD, public and signed URLs, signed upload | done |
| Admin API: tenants, S3 credentials, signing keys, migrations, pprof | done |
| S3 protocol, tested with the AWS SDK for Go | done |
| TUS, with signed uploads | done |
| Render and rate limiting | planned |
| CDN purge routes | done |
| Lifecycle scheduler and executor | planned |
| Telemetry: metrics and tracing | planned |
