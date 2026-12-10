# gstor Architecture Blueprint

> English | [简体中文](architecture.zh-CN.md)

> Related: [Domain Model](domain.md) · [Feature Parity](parity.md) · [Development](development.md) · [Testing](testing.md) · [Roadmap](roadmap.md) · [AGENTS.md](../AGENTS.md)

This document describes the system design of gstor. It follows Supabase Storage **v1.106.5** where the behavior is right, and departs where Go and a fresh schema allow a cleaner design. Every departure is recorded in [parity §3](parity.md#3-redesigned-behavior). Upstream paths are relative to `~/Code/frameworks/supabase-storage`.

---

## 1. Positioning and Principles

### 1.1 Goals
- **Every current feature of Supabase Storage v1.106.5**:
  - buckets and objects;
  - signed URLs;
  - versioning and noncurrent-version lifecycle;
  - the S3 protocol;
  - TUS resumable uploads;
  - image transformation;
  - webhooks;
  - CDN purge;
  - admin operations;
  - single- and multi-tenant deployment;
  - Iceberg catalogs and vector buckets.
- **PostgreSQL Row Level Security is the authorization model.**
  - Bucket and object rows live in the tenant's database.
  - Requests run under the caller's role and JWT claims, so the tenant's own RLS policies decide access.
- **Streaming throughout.**
  - Object bytes flow from the request body to the backend without being held in memory.
  - Downloads are proxied the same way.
- **One static binary.** No CGO and no Node runtime. Image processing is delegated to imgproxy over HTTP.

### 1.2 Non-goals
- **Upstream backward compatibility.** gstor ports how v1.106.5 works *now*. Fallback environment-variable names, superseded migrations, deprecated columns and queue-schema upgrade drains are left out ([parity §2](parity.md#2-dropped-legacy-behavior)).
- **Compatibility with the Supabase Storage HTTP API.**
  - The management API is gstor's own: Protobuf / Connect, with REST through Vanguard.
  - The S3 and TUS surfaces stay wire-compatible, because they are public protocols with many clients.
- **SQS as a queue backend.** Jobs run on River in PostgreSQL.
- **Node-specific operations machinery**: event-loop-utilization profiling and ECS/EKS cluster discovery for pool sizing. Go's runtime and explicit pool limits replace them.

### 1.3 Engineering Principles
- Build bottom-up: pure libraries first ([roadmap](roadmap.md)), then the domain core, infrastructure and finally the server.
- Port behavior with tests. Every ported case cites its upstream test.
- Keep the security-sensitive logic in small libraries with exhaustive tests: SigV4, POST policies, JWT, path validation, RLS scoping.
- Avoid hidden global state. Configuration is loaded once in `apps/server` and passed down.

### 1.4 License
gstor is licensed under Apache-2.0, the same license as Supabase Storage. NOTICE credits the upstream project and states that gstor is not affiliated with Supabase.

## 2. Technology Choices

| Concern | Choice | Notes |
| :--- | :--- | :--- |
| Language | Go 1.27, `CGO_ENABLED=0` | |
| HTTP | `net/http` with routing patterns | Plain handlers for the data plane, S3, TUS and render |
| Management API | Protobuf (edition 2023) + Connect, REST through Vanguard | Buckets, signing, lifecycle, admin |
| Database | PostgreSQL 15+ via pgx v5; hand-written SQL | RLS on every tenant table |
| Migrations | Versioned SQL generated from `libs/store/schema` | One baseline; upstream's 82 migrations are not replayed |
| Jobs | River | Webhooks, deferred deletes, lifecycle, CDN purge, tenant migrations |
| Object backends | AWS SDK for Go v2 (S3-compatible), local filesystem | |
| JWT | `golang-jwt/jwt/v5` + JWKS | HS256/384/512, RS*, ES*, EdDSA |
| Image transformation | imgproxy over HTTP | |
| Configuration | Cobra + koanf, `GSTOR_*` environment variables, optional YAML file | |
| IDs | UUIDv7 for rows that gstor creates | Object versions too |
| Telemetry | OpenTelemetry (traces, metrics), `log/slog` | Prometheus exporter in the server |
| Build | Nx with the local `tools/nx-go` plugin, mise | |

## 3. Repository Structure

### 3.1 Directory Structure

```text
apps/
  server/          wiring, configuration, HTTP and Connect handlers, workers
libs/
  sigv4/           AWS SigV4: header/query/POST-policy verification, chunked payloads   (pure)
  naming/          bucket and key validation, path helpers, backend key layout        (pure)
  media/           size-limit parsing, MIME allow-lists, content-type rules           (pure)
  delivery/        Range, conditional requests, Cache-Control, Content-Disposition    (pure)
  listing/         list cursors, prefix/delimiter folding                              (pure)
  lifecycle/       lifecycle rule model, validation, S3 XML normalization, cutoffs    (pure)
  transform/       imgproxy options, limits and URL building                          (pure)
  tusproto/        TUS headers, upload metadata, upload IDs                           (pure)
  s3xml/           S3 XML request and response types, S3 error codes                  (pure)
  token/           JWT verification, JWKS, signed-URL tokens                          (pure)
  core/            entities, errors, operations, repository and backend interfaces
  storage/         services: upload, download, copy, move, delete, versioning, lifecycle executor
  store/           PostgreSQL: schema, queries, RLS scope, tenant registry, migrations
  vector/          vector request validation, limits, metadata filters                (pure)
  backend/         object backends: s3, file; the S3 Vectors engine
  jobs/            River queues and workers
  webhooks/        webhook delivery
  proto/           Protobuf contracts and generated code
  dockertest/      test containers (tests only)
tools/
  nx-go/           Nx plugin that infers Go projects
```

`libs/vector` (pure) validates vector requests and translates metadata filters to SQL. `storage.Vectors` runs the vector bucket use cases; the pgvector engine lives in `store`, the S3 Vectors engine in `backend`, and the shard catalog in `store/control`. `storage.Iceberg` runs the analytics bucket use cases against a `core.IcebergCatalog`, which `backend` implements as a client of an Iceberg REST catalog; warehouse slots are sharded like vector indexes.

### 3.2 Dependency Direction

```text
apps/server ──► storage ──► core ──► pure libraries
     │             │
     ├──► store ───┤ (implements core interfaces)
     ├──► backend ─┘
     ├──► jobs, webhooks
     └──► proto
```

- **Pure libraries** import only the standard library and each other. They hold no I/O and no clocks except `now` passed in.
- `core` defines entities and the interfaces that `store` and `backend` implement. It imports pure libraries only.
- `storage` holds the use cases. It depends on `core` interfaces, never on `store` or `backend` directly.
- `store`, `backend`, `jobs` and `webhooks` are infrastructure. They import `core` and pure libraries.
- Only `apps/server` wires implementations together.
- `dockertest` is imported by tests, `libs/store/pgtest` and `libs/backend/s3test` only.

depguard in `.golangci.yml` enforces these rules.

## 4. API Surfaces

One server process serves several surfaces on the public port, plus an admin surface on a separate port.

| Surface | Path | Protocol | Handler |
| :--- | :--- | :--- | :--- |
| Management | `/gstor.*` (Connect) and `/v1/...` (REST via Vanguard) | Protobuf / JSON | Connect |
| Object data plane | `/v1/objects/{bucket}/{key...}` and signed/public variants | raw bytes, multipart form | `net/http` |
| Render | `/v1/render/...` | raw bytes | `net/http` |
| S3 | `/s3/...` (configurable prefix) | S3 REST + XML, SigV4 | `net/http` |
| TUS | `/upload/resumable/...` | TUS 1.0.0 | `net/http` |
| Vectors | `/vector/<Operation>` | JSON, JWT or SigV4 | `net/http` |
| Iceberg | `/iceberg/bucket`, `/iceberg/v1/{prefix}/...` | Iceberg REST catalog JSON | `net/http` |
| Admin | admin port | Connect + REST, NDJSON | Connect, `net/http` (§4.6) |
| Health and metrics | `/healthz`, `/metrics` | | `net/http` |

A REST body with a field the API does not define is rejected with 400, rather than silently dropped. Connect clients keep protobuf's usual tolerance of unknown fields.

### 4.1 Management API
- Covers buckets (create, get, list, update, delete, empty), lifecycle configuration, object metadata (info, list, search, copy, move, delete-many) and signing (signed download URLs, signed upload URLs).
- Uses AIP-style resources, and protovalidate on every request.
- Errors carry a gstor error code, the HTTP status that matches it, and details. The status is never overloaded as in upstream (`400` with the real status in the body).

### 4.2 Object Data Plane
- **Upload**:
  - `POST` creates an object; `PUT` with upsert overwrites it.
  - Accepts a raw body or a `multipart/form-data` file field, with `Cache-Control`, `Content-Type` and user metadata.
  - Size and MIME limits are checked before the first byte is written.
- **Download**: authenticated, public-bucket and signed-token variants. Supports Range, `If-None-Match`, `If-Modified-Since` and `?download=` for Content-Disposition.
- **Signed uploads**: a signed upload token authorizes one `PUT` to one key.

### 4.3 S3 Protocol
- Supports bucket and object operations, multipart uploads, ListObjects (V1, V2), ListMultipartUploads, versioning, and the lifecycle configuration.
- Unsupported operations answer `NotImplemented` (501). Unsupported methods answer 405.
- Authentication is SigV4 in any of four forms: the Authorization header, a presigned query, a POST policy form, or a streaming chunked payload (`libs/sigv4`).
- Credentials come from one of three sources:
  - the static single-tenant pair;
  - per-tenant credentials in the control database, each carrying the JWT claims it acts with;
  - a session token, where the access key is the tenant ID and the session token is a user JWT.

### 4.4 TUS
- Implements TUS 1.0.0 with the creation, creation-with-upload, creation-defer-length, termination and expiration extensions.
- The upload ID encodes the tenant, bucket, key and version.
- Uploads are stored as backend multipart uploads. A PostgreSQL advisory lock serializes PATCH requests on one upload.

### 4.5 Render
- Image transformation is enabled per tenant.
- The server authorizes the object like a download, then asks imgproxy to fetch it through a short-lived internal URL with the transformation options.
- An in-process token bucket per tenant, client address and path limits the render rate. The render routes are mounted only when an imgproxy URL is configured.

### 4.6 Admin
- The admin port requires one of the admin API keys, as an `apikey` header or a Bearer token.
- The tenant service (tenants, S3 credentials, signing keys, migrations) is Connect with REST through Vanguard, on multi-tenant servers only.
- The maintenance service serves every server:
  - `GetQueueStats` counts each queue's available, scheduled, running and retryable jobs, and its dead letters (discarded jobs);
  - `ReplayDeadLetters` makes up to 10 000 dead letters of a queue available again with their attempts reset, leaving those whose unique job is queued again;
  - `RunLifecycle` wakes the lifecycle schedule of up to 1000 tenants;
  - `MigrateTenants` queues a `TenantMigrate` job per outdated tenant (multi-tenant only).
- The orphan scan is a plain `net/http` handler, since it streams:
  - `GET /v1/tenants/{tenant}/buckets/{bucket}/orphan-objects?before=` reports orphans;
  - `DELETE` on the same path, with the body `{"rows", "bytes", "before"}`, removes them.
  - An orphan row is a version whose bytes are missing from the backend. Orphan bytes are a backend key that no version references. Only orphans older than `before` (an hour ago by default) count, so writes in flight are left alone.
  - The scan merges two streams in backend key order: the bucket's versions, read in one read-only transaction, and the backend listing. Resumable upload artifacts are skipped.
  - The answer is NDJSON: a `data` line per batch of up to 1000 orphans, `ping` lines every 10 s, then `done`, or `error` when the scan fails after the stream began.
  - Deleting orphan rows removes the versions (promoting the latest remaining one). Deleting orphan bytes enqueues an `ObjectBackup` job that copies them to the `__internal` tenant and then deletes the original.

## 5. Authorization

### 5.1 Callers
- **JWT bearer**:
  - The key is chosen by the token's `kid` from the tenant's JWKS, or else the tenant's shared secret.
  - The token's `role` claim selects the PostgreSQL role: `anon` when absent.
  - The role `none` is rejected. In multi-tenant mode, the database super user is rejected too.
- **Signed URL token**: a JWT signed with the tenant's URL-signing key (HS512 or ES256) that names the object, the operation and an expiry. No database role is assumed; access is checked against the token alone.
- **S3 credentials**: see §4.3. The claims attached to the credential or session become the request's role and claims.
- **Admin API key**: admin endpoints only, on the admin port.

### 5.2 RLS Scope
Each request that touches tenant metadata runs in a transaction. Its first statement sets these transaction-local settings:

| Setting | Value |
| :--- | :--- |
| `role` | role from the claims |
| `request.jwt.claims` | the full claims as JSON |
| `request.jwt.claim.role`, `request.jwt.claim.sub` | convenience copies |
| `request.headers`, `request.method`, `request.path` | the HTTP request |
| `storage.operation` | the operation ID, e.g. `storage.object.upload` |
| `statement_timeout` | from configuration |

Tenant policies can use the SQL helpers `storage.foldername`, `storage.filename`, `storage.extension`, `storage.operation()`, `storage.allow_only_operation` and `storage.allow_any_operation` ([domain §6](domain.md#6-naming-and-path-rules)).

### 5.3 Writes Through the Service Role
- Reads and listings run as the caller, so RLS SELECT policies filter rows.
- A write is first *probed* as the caller: it runs inside a savepoint that is always rolled back. That way RLS INSERT, UPDATE and DELETE policies decide. The real write then runs under the service role.
- Caller and service role share one transaction: the store switches `role` per statement. Writes made as the caller never use `RETURNING`; the row is read back as the service role, so a policy that allows a write without a read does not fail it.
- Bulk and internal work always uses the service scope: lifecycle runs, deferred deletes, the orphan scanner.

## 6. Storage

### 6.1 Tenant Database
The `storage` schema holds:
- `buckets`, `objects`, `s3_multipart_uploads` and `s3_multipart_uploads_parts`;
- `job_outbox`, the transactional outbox of §9;
- `bucket_lifecycle_states`, the lifecycle schedule and progress of each bucket (§8);
- the analytics bucket, Iceberg namespace and table, and vector tables.

[domain.md](domain.md) describes each table. Protective triggers stay in the database:
- No statement-level DELETE on buckets or objects outside the API scope.
- The versioning status transitions are enforced.
- Lifecycle columns can be written by the service role only.
- A bucket cannot be deleted while a lifecycle batch is in flight.

These protect the data even against direct SQL from tenant users.

### 6.2 Control Database (multi-tenant)
The control database holds:
- tenants, with encrypted secrets and feature limits;
- per-tenant S3 credentials;
- per-tenant JWKS;
- the lifecycle tenant schedule;
- the shard tables of Iceberg warehouses and vector indexes;
- the River job tables.

Changes to tenants, credentials and keys emit `NOTIFY`, and every server invalidates its caches.

### 6.3 Migrations
- Tenant and control schemas each have their own migration set, generated from `libs/store/schema` and `libs/store/control/schema`.
- A tenant database is migrated under a session advisory lock. Three strategies exist:
  - `on_request`: migrate the tenant when it is first used;
  - `progressive`: enqueue tenants as they are seen;
  - `full_fleet`: also sweep every tenant in the background.
- The tenant row records the migration version and status.
- The admin `MigrateTenants` call queues the outdated tenants on `tenant-migrations` instead, so that the workers of every instance share them.

### 6.4 Listing
- Listing derives common prefixes on the fly, using a skip-scan over `(bucket_id, name COLLATE "C")`. There is no prefixes table.
- The same SQL function serves the management list, S3 ListObjects (V1 and V2).
- The search listing (`objects:search`) lists one folder, paged by offset, matching names without regard to case through an index on `(bucket_id, lower(name) COLLATE "C")`. It folds the whole folder for each page, so it suits small folders; large ones use the cursor-paginated list.

## 7. Backends
```go
type Backend interface {
    Get(ctx, key, version string, r *Range) (*Reader, error)
    Put(ctx, key, version string, body io.Reader, meta PutMeta) (ObjectInfo, error)
    Head(ctx, key, version string) (ObjectInfo, error)
    Copy(ctx, src, dst Location, cond Conditions) (ObjectInfo, error)
    Delete(ctx, keys ...Location) error
    // multipart: Create, UploadPart, UploadPartCopy, Complete, Abort
    // presign for internal imgproxy fetches
}
```
- Backend keys are laid out as `<tenant>/<bucket>/<key>/<version>`.
- The S3 backend uses multipart uploads for streamed bodies, with a configurable part size and concurrency.
- The file backend stores an object's headers as JSON in the `user.gstor.meta` extended attribute of its file, so the bytes and the headers become durable with one sync. It writes atomically and rejects paths that escape its root. Its directory must be on a file system with user extended attributes (ext4, XFS, btrfs, ZFS, APFS); the server checks this at startup.

## 8. Versioning and Lifecycle
- Versioning follows S3 semantics on top of the `objects` table ([domain §4](domain.md#4-versioning)).
- **Lifecycle execution**:
  - A trigger makes a bucket due whenever its rules or its versioning status change.
  - A run claims the bucket's state row with a lease. It walks the noncurrent versions in archive order, in bounded pages, as of its snapshot time.
  - Each delete batch removes its rows, queues `ObjectDelete` jobs for their bytes through the outbox, and saves the continuation, all in one transaction. A crashed run therefore loses nothing: its claim expires and the next run resumes from the saved cursor.
  - A run that hits its time budget yields and is resumed by a new job a few seconds later. A run whose rules changed starts over.
- Scheduling runs on the `lifecycle` queue:
  - `LifecycleTenantWake` starts a `LifecycleBucketRun` for each due bucket of a tenant, and schedules a wake for the tenant's next due bucket. Lifecycle changes enqueue a wake through the outbox.
  - A completed bucket run schedules the wake of its next run.
  - A periodic `LifecycleScan` wakes every tenant (`lifecycle_scan_interval`, an hour by default), so a lost wake delays a run by one scan at most.

## 9. Jobs and Events

| Queue | Job | Purpose |
| :--- | :--- | :--- |
| `webhooks` | `Webhook` | POST object events to the configured URL with exponential retry |
| `object-delete` | `ObjectDelete`, `ObjectDeleteAllBefore`, `ObjectBackup` | delete backend bytes after metadata changes; back up orphan bytes to `__internal/<tenant>/<bucket>/<key>/<version>` before deleting them (§4.6) |
| `lifecycle` | `LifecycleScan`, `LifecycleTenantWake`, `LifecycleBucketRun` | §8 |
| `cdn-purge` | `PurgeCdnCache` | call the CDN purge endpoint |
| `tenant-migrations` | `TenantMigrate` | migrate a tenant database (§6.3, §4.6) |
| `jwks` | `CreateSigningKey`, `RollSigningKey` | URL-signing key management |
| `iceberg` | `IcebergCatalogDelete`, `IcebergReclaimShardSlots` | drop a deleted analytics bucket's tables upstream; reclaim warehouse slots whose tables are gone, 100 reservations per job |

- Jobs that must follow a metadata change are inserted in the same transaction as the change, into the tenant's `storage.job_outbox`. A relay moves outbox rows to River in the control database and deletes them, so a job exists if and only if its change committed, even though the two databases differ. Delivery is at least once: a relay transaction that fails after the insert into River hands its rows out again, so every worker is idempotent.
- A tenant can disable selected event types (`disable_events`), which suppresses the matching webhooks.
- **Webhook events**: `ObjectCreated:Put`, `ObjectCreated:Post`, `ObjectCreated:Copy`, `ObjectCreated:Move`, `ObjectRemoved:Delete`, `ObjectRemoved:Move`, `ObjectPromoted:Delete` and `ObjectPromoted:Move`.

## 10. Tenancy
- **Single-tenant**: one tenant database. The secrets, the S3 credentials and the feature switches come from configuration.
- **Multi-tenant**:
  - The tenant is resolved from the forwarded host with a configured regular expression.
  - The tenant's configuration is loaded from the control database, decrypted with the encryption key and cached.
  - Each tenant gets its own pgx pool, sized from the tenant's limit. Idle pools are closed.
- Features gated per tenant: image transformation, S3 protocol, CDN purge, object versioning, Iceberg catalog, vector buckets.

## 11. Deployment and Configuration

### 11.1 Roles
`gstor serve` runs the API, and the workers unless they are disabled. `gstor worker` runs the workers only. `gstor migrate` applies schema migrations. `gstor health` asks the local server's `/healthz`, for container health checks.

### 11.2 Configuration
- Configuration is read from `GSTOR_*` environment variables and an optional YAML file. Each setting has one name; there are no fallback aliases.
- Groups: server, tenancy, database, auth, upload, TUS, S3 protocol, backend, image transformation, rate limiting, CDN, lifecycle, queue, webhooks, vectors, Iceberg, telemetry.
- [parity §1.14](parity.md#114-configuration) maps upstream variables to gstor settings.

### 11.3 Artifacts
- `apps/server/Dockerfile` builds a static binary (`CGO_ENABLED=0`) into a distroless, non-root image for `linux/amd64` and `linux/arm64`. Build it from the repository root; CI builds it on every change.
- `deploy/compose/compose.yaml` runs a single-tenant server with PostgreSQL (pgvector), RustFS as the S3 backend and imgproxy. A one-shot `migrate` service migrates the database before `serve` starts. Its secrets are examples.

## 12. Security and Observability
- The secrets stored in the control database are encrypted with AES-GCM under the configured key: tenant JWT secrets, service keys, database URLs, S3 secret keys and JWKs.
- Every request gets a request ID that is propagated into logs, traces and webhook payloads.
- Metrics cover HTTP requests, database queries and pools, queue jobs and lifecycle outcomes. They are served for Prometheus at `/metrics` on the admin port, without the admin API key. Tenant IDs are never metric attributes.
- Traces are exported over OTLP/HTTP when `telemetry_otlp_endpoint` is set, sampled by `telemetry_trace_sample_ratio` and following W3C trace context. Request spans carry the request ID and the tenant ID.
- `net/http/pprof` is served on the admin port.
