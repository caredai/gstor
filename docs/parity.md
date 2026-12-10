# gstor Feature Parity

> English | [简体中文](parity.zh-CN.md)

> Related: [Architecture](architecture.md) · [Domain Model](domain.md) · [Development](development.md) · [Testing](testing.md) · [Roadmap](roadmap.md) · [AGENTS.md](../AGENTS.md)

> This is the authoritative checklist of Supabase Storage features and their gstor counterparts. The document has five parts:
> - §1: every current feature of the baseline release.
> - §2: the upstream legacy and compatibility behavior gstor drops.
> - §3: what gstor redesigns.
> - §4: upstream bugs gstor does not reproduce.
> - §5: what gstor adds.
>
> Upstream paths are relative to `~/Code/frameworks/supabase-storage`.

---

## How to read this document

* **Feature**: one row per behavior that can be tested on its own.
* **Upstream source**: the main file or directory that implements it. Tests are ported from the matching `*.test.ts` or `src/test/` file ([Testing §2](testing.md#2-porting-upstream-tests)).
* **gstor module**: the module that owns the logic ([Architecture §3](architecture.md#3-repository-structure)).
* **Status**:
  - `done`: implemented, with ported tests.
  - `logic done`: the library part is done, and the server wiring is still to come.
  - `in progress`: the work has started but is not finished.
  - `planned`: not started.
* **Notes**: where gstor deliberately differs.

## Alignment baseline

- The parity target is Supabase Storage release **v1.106.5** (commit `790c44ae`).
- Only that release's *current* behavior is a target. Code paths that exist only to stay compatible with older releases, older clients or older schemas are out of scope, and are listed in §2.
- When upstream publishes a newer release, gstor moves the baseline in one deliberate pass.

## 1. Feature Checklist

### 1.1 AWS Signature Version 4

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Authorization header parsing (credential scope, signed headers, signature) | `src/storage/protocols/s3/signature-v4.ts` | libs/sigv4 | done | |
| Presigned query parsing, `X-Amz-Expires` 1..604800 | same | libs/sigv4 | done | |
| Request-time skew check (15 min) | same | libs/sigv4 | done | |
| Canonical request: URI, query (RFC 3986), headers, payload hash | same | libs/sigv4 | done | Multi-valued headers are trimmed per value (§4) |
| Host resolution: public host, `Forwarded`, custom header, `X-Forwarded-Host` | same | libs/sigv4 | done | |
| Region handling, optional enforcement; `auto` / `us-east-1` accepted | same | libs/sigv4 | done | |
| Secret rotation: try every configured secret | same | libs/sigv4 | done | |
| POST policy form: signature over the policy, expiration, conditions (`eq`, `starts-with`, exact, `content-length-range`) | `src/storage/protocols/s3/policy.ts` | libs/sigv4 | done | |
| Streaming chunked payload (`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`), chained chunk signatures | `src/storage/protocols/s3/signature-v4-stream.ts` | libs/sigv4 | done | Each chunk is verified before its bytes are released (§4) |
| Unsigned and signed trailers | same | libs/sigv4 | done | Trailer checksums are verified (§5) |
| Chunk limits (max chunk size, max header length) | same | libs/sigv4 | done | |

### 1.2 Naming, Limits and Media

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Object key validation | `src/storage/limits.ts` | libs/naming | done | |
| Bucket name validation (≤ 100), reserved Iceberg suffix | `src/storage/limits.ts` | libs/naming | done | |
| Path helpers `foldername`, `filename`, `extension` | `migrations/tenant/0082-inline-path-helper-functions.sql` | libs/naming, libs/store | done | Go and SQL implementations share test cases |
| Backend key layout `<tenant>/<bucket>/<key>/<version>` | `src/storage/backend/adapter.ts` | libs/naming | done | |
| File-size string parsing (`b`, `kb`, `mb`, `gb`) | `src/storage/limits.ts` | libs/media | done | |
| Effective size limit (bucket vs tenant vs global) | `src/storage/limits.ts`, `src/storage/uploader.ts` | libs/media | done | |
| MIME allow-list with wildcards, RFC 9110 media-type parsing | `src/storage/validators/mime-type.ts` | libs/media | done | |
| Content-Encoding validation and normalization | `src/storage/validators/content-encoding.ts` | libs/media | done | |
| X-Robots-Tag validation | `src/storage/validators/x-robots-tag.ts` | libs/media | done | `unavailable_after` accepts a fixed set of date layouts instead of JavaScript's `Date` parser |
| User metadata: base64 JSON header, 1 MiB cap | `src/storage/uploader.ts` | libs/media | done | |
| Delete-many limit (default 1000, per tenant) | `src/storage/limits.ts` | libs/core | done | Enforced only with `request_hard_limits_enabled`, like `REQUEST_HARD_LIMITS_ENABLED` |

### 1.3 Tenancy

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Single-tenant mode from configuration | `src/config.ts`, `src/internal/database/tenant.ts` | apps/server | done | |
| Multi-tenant resolution from the forwarded host | `src/http/plugins/tenant-id.ts` | apps/server | done | |
| Tenant registry with encrypted secrets | `src/internal/database/tenant.ts` | libs/store | done | AES-GCM bound to tenant and column; `libs/store/control` |
| Tenant feature switches and limits | same | libs/core | done | |
| Tenant config cache with NOTIFY invalidation | `src/internal/database/tenant.ts`, `src/internal/pubsub/` | libs/store | done | Dropped whole when the listener reconnects |
| Per-tenant connection pools, idle eviction | `src/internal/database/pool.ts` | libs/store | done | A pool reopens only when its connection settings change |
| Tenant migrations: `on_request`, `progressive`, `full_fleet`; freeze-at | `src/internal/database/migrations/` | libs/store, libs/jobs | done | `progressive` migrates in the background after a request finds a tenant outdated; `full_fleet` migrates every tenant at startup and on `gstor migrate`. A tenant whose recorded version is newer than the release is not migrated, and its recorded state is not overwritten |
| `disable_events` per tenant | `src/internal/queue/middleware.ts` | libs/jobs | done | Checked when the webhook job runs, against `Webhook:<type>` and `Webhook:<type>:<bucket>/<name>` |

### 1.4 Authentication and Authorization

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| JWT verification: HS256/384/512, RS*, ES*, EdDSA, JWKS by `kid` | `src/internal/auth/jwt.ts` | libs/token | done | Ed448 keys are rejected: the Go standard library has no Ed448 |
| Tenant-bound shared issuers (Vercel OIDC subject must be the tenant) | `src/internal/auth/jwt.ts` | libs/token | done | Issuer prefixes are configured, not hard-coded |
| Role from claims, `none` rejected, super-user rejection | `src/internal/database/pg-connection.ts` | libs/core | done | |
| RLS scope: role, claims, headers, method, path, operation | `src/internal/database/postgres/scope.ts` | libs/store | done | |
| Permission probe before service-role writes | `src/storage/database/pg.ts` | libs/store | done | Savepoint instead of a thrown rollback |
| Object writes a tenant trigger skips, reverts or redirects answer `AccessDenied` "Object write was rejected by a database trigger" and roll back | `src/storage/database/pg.ts` (`objectWriteRejected`, `assertStoredIdentity`) | libs/store | done | Every insert, update, archive, promotion and delete marker checks the row it left |
| Signed URL tokens (download, upload, render), scope and object binding | `src/internal/auth/`, `src/storage/object.ts` | libs/token | done | Typed claims instead of arbitrary signed metadata |
| Per-tenant URL-signing keys (HS512, ES256): roll, standby and promotion | `src/internal/auth/jwks/` | libs/token, libs/store | done | Changed synchronously by `libs/store/control`; standby and retired keys verify. Promotion takes the standby key's ID, like upstream's swap |
| Public URL-signing keys at `/.well-known/jwks.json` | `src/app.ts`, `src/internal/database/tenant.ts` | apps/server | done | Public parts of the asymmetric keys, active, standby and retired; symmetric keys are never listed |
| S3 credentials: static, per-tenant with claims, session token | `src/http/plugins/signature-v4.ts`, `src/storage/protocols/s3/credentials/` | apps/server, libs/store | done | |
| Admin API keys | `src/http/plugins/apikey.ts` | apps/server | done | |

### 1.5 Buckets

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Create (public, size limit, MIME types, type) | `src/http/routes/bucket/createBucket.ts` | libs/storage | done | |
| Get, list (with search, sort, limit, offset) | `getBucket.ts`, `getAllBuckets.ts` | libs/storage | done | |
| Update | `updateBucket.ts` | libs/storage | done | |
| Delete (must be empty) | `deleteBucket.ts` | libs/storage | done | |
| Empty (async, bounded) | `emptyBucket.ts` | libs/storage, libs/jobs | done | |
| Size by bucket with version filters | `get_size_by_bucket` | libs/store | done | `BucketService.GetBucketSizes` and `storage.get_size_by_bucket` |

### 1.6 Objects

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Upload: raw body and multipart form, upsert | `src/http/routes/object/createObject.ts`, `updateObject.ts`, `src/storage/uploader.ts` | libs/storage | done | |
| User metadata on upload | same | libs/storage | done | |
| Download: authenticated, public, signed | `getObject.ts`, `getPublicObject.ts`, `getSignedObject.ts` | libs/storage | done | |
| Range, conditional requests, `?download=` | `src/http/routes/object/`, `src/storage/renderer/` | libs/delivery | done | |
| Download headers: Cache-Control directives (s-maxage, stale-while-revalidate, stale-if-error), X-Robots-Tag, HTML served as text | `src/storage/renderer/renderer.ts`, `head.ts`, `cache-control.ts` | libs/delivery | done | |
| Info / HEAD (authenticated and public) | `getObjectInfo.ts` | libs/storage | done | |
| Copy (with metadata override, cross-bucket) | `copyObject.ts` | libs/storage | done | |
| Move | `moveObject.ts` | libs/storage | done | |
| Delete, delete-many | `deleteObject.ts`, `deleteObjects.ts` | libs/storage | done | |
| S3 backend: PutObject up to 5 GiB, streamed multipart beyond, batched deletes with per-key outcomes, conditional reads, presigned reads | `src/storage/backend/s3/adapter.ts` | libs/backend | done | Tested against RustFS |
| File backend: atomic writes, MD5 ETags, multipart parts, traversal-safe paths | `src/storage/backend/file.ts`, `secure-path.ts` | libs/backend | done | Headers as JSON in one extended attribute; paths through `os.Root` |
| Deferred deletion of backend bytes | `src/storage/events/` | libs/jobs | done | Skipped when a row references the version again |
| Signed URL and signed URLs (batch) | `getSignedURL.ts`, `getSignedURLs.ts` | libs/storage | done | |
| Signed upload URL and upload to it | `getSignedUploadURL.ts`, `uploadSignedObject.ts` | libs/storage | done | The insert policy check sees the content type, length and user metadata the request declares, as upstream's `Content-Type`, `Content-Length` and `x-metadata` |

### 1.7 Listing

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| List with prefix, search, sort, limit, offset | `listObjects.ts`, `storage.search` | libs/storage, libs/store | done | `ObjectService.SearchObjects`; entries carry the relative name and the object under its full key |
| Cursor-paginated list with delimiter folding | `listObjectsV2.ts`, `storage.search_v2`, `list_objects_with_delimiter` | libs/listing, libs/store | done | Tokens, folding and paging are done in libs/listing. Like upstream, the bucket is looked up as the service role, so bucket policies do not hide its objects; a missing bucket answers 404 |
| Sort by name, `updated_at`, `created_at` | `search_by_timestamp` | libs/store | done | |
| Version and delete-marker filters, cursor-locked | `src/storage/object.ts` | libs/listing | done | |

### 1.8 Versioning

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Status machine DISABLED → ENABLED ⇄ SUSPENDED | `migrations/tenant/0074-*`, `src/storage/storage.ts` | libs/core, libs/store | done | |
| Versioned write for each status | `src/storage/database/pg.ts` | libs/store | done | |
| Delete markers | same | libs/store | done | |
| Version-specific delete with promotion | same | libs/store | done | |
| Feature gate (tenant feature, standard buckets) | `src/storage/versioning/guards.ts` | libs/storage | done | |

### 1.9 Lifecycle

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Rule model and validation, deterministic rule IDs | `src/storage/lifecycle/configuration.ts` | libs/lifecycle | done | |
| S3 XML normalization and error categories | same | libs/lifecycle | done | |
| Get / put / delete configuration (REST and S3), generation | `src/http/routes/bucket/lifecycle.ts`, S3 handlers | libs/storage | done | The database checks that the configuration and its generation are set together, that it has 1 to 1000 rules and that the bucket is Standard; only the service role writes or inserts it |
| Cutoff, rule domination, delete batches, run continuation | `src/storage/lifecycle/` | libs/lifecycle | done | Eligibility queries belong to libs/store |
| Executor: claim, continuation, batches | `src/storage/lifecycle/executor.ts`, `src/storage/database/lifecycle.ts` | libs/storage, libs/store | done | |
| Scheduler and tenant dispatch | `src/storage/events/lifecycle-rules/` | libs/jobs | done | |

### 1.10 S3 Protocol

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Router, 501 / 405 rules | `src/http/routes/s3/` | apps/server | done | |
| ListBuckets, CreateBucket, DeleteBucket, HeadBucket, GetBucketLocation | `src/storage/protocols/s3/s3-handler.ts` | libs/storage | done | |
| Get / PutBucketVersioning | same | libs/storage | done | |
| Get / Put / DeleteBucketLifecycleConfiguration | same | libs/storage | done | |
| ListObjects (V1, V2) | same | libs/storage | done | |
| GetObject, HeadObject, GetObjectAttributes, GetObjectTagging | same | libs/storage | done | Tagging returns an empty set |
| PutObject, POST object (policy) | same | libs/storage | done | |
| CopyObject (conditions, metadata directive) | same | libs/storage | done | |
| DeleteObject, DeleteObjects | same | libs/storage | done | |
| Multipart: Create, UploadPart, UploadPartCopy, Complete, Abort, ListParts, ListMultipartUploads | same | libs/storage | done | |
| XML error rendering | `src/http/routes/s3/error-handler.ts` | libs/s3xml | done | |
| XML response documents, namespace, `EncodingType=url` | `src/storage/protocols/s3/s3-handler.ts`, `src/http/plugins/xml.ts` | libs/s3xml | done | |
| XML request parsing: DOCTYPE, entities, character references, nesting depth, single root | `src/http/plugins/xml.ts` | libs/s3xml | done | |
| PutBucketVersioning and CompleteMultipartUpload body checks | `src/storage/protocols/s3/s3-handler.ts` | libs/s3xml | done | |

### 1.11 TUS

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| OPTIONS, POST (creation, creation-with-upload), HEAD, PATCH, DELETE | `src/http/routes/tus/` | apps/server, libs/storage | done | Bytes go to a backend multipart upload; an incomplete part waits in a tail object, as `@tus/s3-store` does |
| Upload ID encoding, metadata (`bucketName`, `objectName`, `contentType`, `cacheControl`, `metadata`) | same | libs/tusproto | done | Upload IDs use the path separator only |
| Protocol headers, CORS headers, protocol errors | `@tus/server` 2.4.7 | libs/tusproto | done | |
| Upload URL expiry, part size | `src/config.ts` | apps/server | done | An expired upload is dropped when next touched. Parts of one request upload in order, so there is no concurrency setting |
| Deferred length (creation-defer-length), the bucket limit on every write | `@tus/server` 2.4.7, `src/http/routes/tus/index.ts` | apps/server, libs/storage | done | A zero limit refuses all but an empty upload |
| Body idle timeout | `src/http/routes/tus/index.ts` | apps/server | done | Counts only time spent waiting for the client, so backend backpressure does not trip it |
| Locking with PostgreSQL advisory locks | `src/http/routes/tus/` | libs/storage | done | No S3 locker (§3) |
| Signed TUS uploads | same | apps/server | done | |

### 1.12 Image Transformation

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Options: width, height, resize, quality, format, gravity and offsets | `src/storage/renderer/image.ts`, `src/http/schemas/transformations.ts` | libs/transform | done | |
| Limits (min, max size, tenant max resolution) | same | libs/transform | done | |
| imgproxy URL building, representation ETag, Accept negotiation | same | libs/transform | done | |
| imgproxy error mapping to public messages | same | libs/transform | done | |
| Render: authenticated, public, signed | `src/http/routes/render/` | apps/server | done | Errors keep imgproxy's mapped status instead of collapsing to 400. Signed URLs with transformations point at the render route |
| Render rate limiting | `src/http/plugins/rate-limiter.ts` | apps/server | done | In-process token bucket per tenant, client and path; no Redis (§3) |

### 1.13 Operations

| Group | Operation IDs | Status |
| :--- | :--- | :--- |
| Bucket | `storage.bucket.{create, get, list, update, delete, empty, get_lifecycle, put_lifecycle, delete_lifecycle}` | done |
| Object | `storage.object.{upload, upload_update, upload_signed, get_authenticated, get_public, get_signed, info_authenticated, info_public, list, list_v2, copy, move, delete, delete_many, sign, sign_many, sign_upload_url}` | done |
| Render | `storage.render.{image_authenticated, image_public, image_sign}` | done |
| S3 | `storage.s3.bucket.{create, delete, get, head, list, get_location, get_versioning, put_versioning, get_lifecycle, put_lifecycle, delete_lifecycle}`, `storage.s3.object.{get, info, list, copy, delete, delete_many, get_attributes, get_tagging}`, `storage.s3.upload`, `storage.s3.upload.{create_multipart, part, part_copy, complete_multipart, abort_multipart, list_multipart, list_parts}` | done |
| TUS | `storage.tus.{options, upload.create, upload.get, upload.part, upload.delete}` | done |
| CDN | `storage.cdn.{purge_object_cache, purge_bucket_cache, purge_tenant_cache}` | done |
| Iceberg | `storage.iceberg.{config.get, namespace.*, table.*}` | done |
| Vector | `storage.vector.{bucket.*, index.*, vectors.*}` | done |

### 1.14 Configuration
Each upstream environment variable maps to exactly one gstor setting. Upstream's fallback aliases are not read (§2).

| Upstream group | Example upstream variables | gstor setting prefix |
| :--- | :--- | :--- |
| Server | `SERVER_PORT`, `SERVER_ADMIN_PORT`, `SERVER_KEEP_ALIVE_TIMEOUT` | `GSTOR_SERVER_*` |
| Request | `REQUEST_X_FORWARDED_HOST_REGEXP`, `REQUEST_ID_HEADER`, `STORAGE_PUBLIC_URL` | `GSTOR_SERVER_*` |
| Tenancy | `MULTI_TENANT`, `TENANT_ID`, `AUTH_ENCRYPTION_KEY` | `GSTOR_TENANCY_*` |
| Auth | `AUTH_JWT_SECRET`, `AUTH_JWT_ALGORITHM`, `JWT_JWKS`, `ANON_KEY`, `SERVICE_KEY`, `AUTH_URL_SIGNING_JWK_TYPE` | `GSTOR_AUTH_*` |
| Database | `DATABASE_URL`, `DATABASE_MAX_CONNECTIONS`, `DATABASE_STATEMENT_TIMEOUT`, `DB_*_ROLE` | `GSTOR_DATABASE_*` |
| Control database | `DATABASE_MULTITENANT_URL` | `GSTOR_CONTROL_DATABASE_*` |
| Upload | `UPLOAD_FILE_SIZE_LIMIT`, `UPLOAD_SIGNED_URL_EXPIRATION_TIME` | `GSTOR_UPLOAD_*` |
| Request limits | `REQUEST_HARD_LIMITS_ENABLED` | `GSTOR_REQUEST_HARD_LIMITS_ENABLED` |
| TUS | `TUS_URL_PATH`, `TUS_PART_SIZE`, `TUS_URL_EXPIRY_MS`, `TUS_BODY_IDLE_TIMEOUT_MS`, `TUS_MAX_CONCURRENT_UPLOADS` | `GSTOR_TUS_*` |
| S3 protocol | `S3_PROTOCOL_ENABLED`, `S3_PROTOCOL_PREFIX`, `S3_PROTOCOL_ENFORCE_REGION`, `S3_PROTOCOL_ACCESS_KEY_ID` | `GSTOR_S3_*` |
| Backend | `STORAGE_BACKEND`, `STORAGE_S3_*`, `STORAGE_FILE_BACKEND_PATH` | `GSTOR_BACKEND_*` |
| Versioning and lifecycle | `STORAGE_VERSIONING_ENABLED`, `STORAGE_LIFECYCLE_*` | `GSTOR_LIFECYCLE_*` |
| Queue | `PG_QUEUE_ENABLE`, `PG_QUEUE_WORKERS_ENABLE`, `PG_QUEUE_*` | `GSTOR_JOBS_*` |
| Webhooks | `WEBHOOK_URL`, `WEBHOOK_API_KEY` | `GSTOR_WEBHOOK_*` |
| Image transformation | `IMAGE_TRANSFORMATION_ENABLED`, `IMGPROXY_URL`, `IMAGE_TRANSFORMATION_LIMIT_*` | `GSTOR_TRANSFORM_*` |
| Rate limiting | `RATE_LIMITER_*` | `GSTOR_RATELIMIT_*` |
| CDN | `CDN_PURGE_ENDPOINT_URL`, `CDN_PURGE_ENDPOINT_KEY` | `GSTOR_CDN_*` |
| Telemetry | `LOG_LEVEL`, `OTEL_*`, `PROMETHEUS_METRICS_ENABLED` | `GSTOR_LOG_*`, `GSTOR_TELEMETRY_*` |
| Iceberg, vector | `ICEBERG_*`, `VECTOR_*` | `GSTOR_ICEBERG_*`, `GSTOR_VECTOR_*` |

### 1.15 Events, Jobs and Webhooks

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Webhook events and payload (`$version: v1`) | `src/storage/events/webhooks/` | libs/webhooks | done | `oldObject.metadata` is the moved object's metadata. `reqId` is the request ID, taken from `server_request_id_header` when set, so a gateway's ID arrives there; upstream's second field `sbReqId`, the Supabase gateway's `sb-request-id`, is not sent |
| Webhook delivery: bearer key, timeout, exponential retry | same | libs/webhooks, libs/jobs | done | |
| Object admin delete, delete batch, delete all before | `src/storage/events/` | libs/jobs | done | One job per version instead of batch messages; delete-all-before re-queues itself in its last transaction |
| Back up orphan bytes before deleting them | same | libs/jobs | done | Upstream uses the backup event only for the orphan scan; the copy goes to the `__internal` tenant |
| Dead-letter handling and replay | `src/internal/queue/` | libs/jobs | done | Dead letters are River's discarded jobs; a replay resets their attempts and skips those whose unique job is queued again |
| Synchronous fallback when the queue is disabled | `src/internal/queue/middleware.ts` | libs/jobs | done | Redesigned (§3): the queue cannot be disabled, so there is no synchronous path. `jobs_enabled = false` only keeps API servers from working jobs |

### 1.16 CDN Purge

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Purge object, bucket, tenant (and their transforms) | `src/storage/cdn/cdn-cache-manager.ts`, `src/http/routes/cdn/` | libs/jobs, apps/server | done | |

### 1.17 Admin API

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Tenants CRUD | `src/http/routes/admin/tenants.ts` | apps/server | done | |
| JWKS management | `src/http/routes/admin/jwks.ts` | apps/server | done | Bearer-verification keys are the tenant's `jwks`, replaced whole by `UpdateTenant`. URL-signing keys are listed, rolled, and staged as a standby key then promoted |
| S3 credentials CRUD (max 50) | `src/http/routes/admin/s3.ts` | apps/server | done | |
| Orphan object scan and delete | `src/http/routes/admin/objects.ts`, `src/storage/scanner/` | libs/storage, apps/server | done | One merge of the version stream and the backend listing in key order instead of upstream's two passes; NDJSON with `done` and `error` events |
| Lifecycle status and control | `src/http/routes/admin/lifecycle.ts` | apps/server | done | `MaintenanceService.RunLifecycle` wakes up to 1000 tenants; also on single-tenant servers. Bucket run state is in `GetBucketLifecycle` |
| Migrations: run, reset, status | `src/http/routes/admin/migrations.ts` | apps/server | done | `MigrateTenants` queues outdated tenants on `tenant-migrations`; progress is that queue's stats. Reset is dropped (§2) |
| Queue inspection and dead-letter replay | `src/http/routes/admin/queue.ts` | apps/server | done | `GetQueueStats` and `ReplayDeadLetters`; a replay moves up to 10 000 jobs at once instead of upstream's throttled rounds, since River's per-queue workers bound the load |
| pprof | `src/http/routes/admin/pprof.ts` | apps/server | done | `net/http/pprof` |
| Iceberg shard slot reclamation | `src/http/routes/admin/iceberg.ts` | apps/server, libs/jobs | done | `MaintenanceService.ReclaimIcebergShardSlots` queues a run, a dry run unless asked; the orphan-catalog routes are dropped, since catalogs live only in the tenant database (§3) |

### 1.18 Iceberg Catalog (phase 5)

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Analytics buckets | `src/storage/protocols/iceberg/` | libs/storage, libs/store | done | `storage.Iceberg`; catalogs, namespaces and tables in the tenant database; a deleted catalog's tables are dropped upstream by an `iceberg` job |
| REST catalog proxy (config, namespaces, tables, commit) | `src/http/routes/iceberg/` | libs/backend, apps/server | done | `/iceberg/bucket` and `/iceberg/v1/{prefix}/…`, service role only; the upstream REST catalog is reached with SigV4 or a bearer token; table bodies pass through unparsed |
| Quotas (catalogs, namespaces, tables) | same | libs/storage | done | Per-tenant limits, zero taking the server's (§3) |
| Shard reservation and slot reclamation | `src/internal/sharding/` | libs/store/control, libs/storage, libs/jobs | done | Fill-first warehouse slots on a multi-tenant server, one fixed warehouse for a single tenant; reclamation runs as batches of 100 on the `iceberg` queue |
| Table data over S3 (`--table-s3` buckets) | `src/http/plugins/iceberg.ts`, `src/storage/protocols/s3/` | apps/server | done | Get, head, object attributes, put, multipart with part listing and (when enabled) delete go to the table's warehouse bucket; copy, versioning and lifecycle are refused. Needs the S3 backend |

### 1.19 Vector Buckets (phase 5)

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| Vector buckets and indexes, quotas | `src/storage/protocols/vector/` | libs/vector, libs/storage, libs/store | done | Request validation and limits in libs/vector; use cases in `storage.Vectors`; metadata in the tenant database |
| Put, get, list, delete, query vectors; metadata filters | `src/http/routes/vector/` | apps/server | done | `POST /vector/<Operation>`, service role only, by JWT or S3 credentials signing for `s3vectors`; filters translate to the upstream SQL |
| Providers: S3 Vectors, pgvector | `src/storage/protocols/vector/adapter/` | libs/backend, libs/store | done | S3 Vectors over its REST-JSON API, keeping the text of returned numbers; pgvector in the tenant database (§3) |
| Index sharding | `src/internal/sharding/` | libs/store/control | done | Fill-first slots in the control database for S3 Vectors on a multi-tenant server; one fixed shard for a single tenant |

### 1.20 Observability

| Feature | Upstream source | gstor module | Status | Notes |
| :--- | :--- | :--- | :--- | :--- |
| HTTP, database, cache, upload, queue and lifecycle metrics | `src/internal/monitoring/` | apps/server | done | OpenTelemetry semantic-convention names from otelhttp, otelpgx and otelriver, plus `gstor.lifecycle.*` and, on a multi-tenant server, `gstor.tenant_cache.*` (lookups by entry and outcome `hit`/`miss`/`shared`, load errors, invalidations, entries); uploads are measured as HTTP requests |
| Tracing | same | apps/server | done | OTLP/HTTP, W3C trace context; spans carry the request and tenant IDs |
| Health check | `src/http/routes/health/` | apps/server | done | |

## 2. Dropped Legacy Behavior
These exist in v1.106.5 only for compatibility with older releases, schemas or clients. gstor does not port them.

| Upstream behavior | Why it exists upstream |
| :--- | :--- |
| Fallback environment-variable names (`FILE_SIZE_LIMIT`, `PGRST_JWT_SECRET`, `GLOBAL_S3_BUCKET`, `IS_MULTITENANT`, `ENABLE_QUEUE_EVENTS`, …) | Renamed settings |
| Replaying 82 incremental tenant migrations, including `ignore` and `generate-sql` directives and hash refresh (`DB_ALLOW_MIGRATION_REFRESH`) | Upgrading existing databases |
| `storage.prefixes` table, the `level` column, prefix triggers and their functions | Superseded by skip-scan listing |
| `storage.objects.owner` and `storage.buckets.owner` (uuid) | Superseded by `owner_id` |
| `storage.can_insert_object` | Superseded by the permission probe |
| `max_file_size_kb` | Renamed to `file_size_limit` |
| `tenants.jwks` column, `database_pool_mode` | Superseded by `tenants_jwks` and removed upstream |
| Text IDs of `buckets_analytics` | Migrated to UUIDs upstream |
| pg-boss schema moves (`move-jobs-v10-to-v12`, `v12-to-v10`, `v10-to-sqs`), `event_upgrades`, `sync-iceberg-catalog-ids` | Queue and data upgrades |
| `-$v-` version separator in backend keys (`TUS_USE_FILE_VERSION_SEPARATOR`) | Old key layout |
| Client-version checks for old supabase-py releases (`isClientVersionBefore`) | Client workarounds |
| Legacy `bucketid_objname` index and duplicate-name guards | Old unique constraint |
| Unscoped signed URL tokens, accepted by the shape of their claims | Tokens issued before scopes existed |
| Legacy `<kind>_<id>` key IDs on URL-signing keys | Old kid format |
| S3 continuation tokens carrying `o:asc` | Tokens issued by older releases |
| The anon key as the signing secret of S3 session-token requests | Backwards compatibility with older clients |
| Resetting tenant migrations to a named migration (`/migrations/reset/fleet`) | gstor has one schema version per release; nothing to roll back to |

## 3. Redesigned Behavior

| Area | Upstream | gstor |
| :--- | :--- | :--- |
| Management API | Fastify JSON routes; errors as `400` with the real status in the body | Protobuf / Connect with REST through Vanguard; real HTTP statuses |
| Object data plane | Fastify routes mixing metadata and bytes | Plain `net/http` handlers for bytes; metadata operations on the management API |
| Queue | pg-boss or SQS | River on PostgreSQL only |
| Job delivery | Produced after the change; with the queue disabled, handled in-process (`allowSync`) | Always queued: a tenant outbox row in the change's transaction, relayed to River, so no job is lost or run for a rolled-back change |
| Secret encryption | Upstream cipher in `src/internal/auth/crypto.ts` | AES-256-GCM |
| Connection pool sizing | Divided by discovered cluster size (ECS/EKS) | Explicit per-instance limits |
| TUS locking | PostgreSQL or S3 locker | PostgreSQL advisory locks only |
| Render rate limiting | memory or Redis | In-process token bucket |
| Profiling | Event-loop-triggered capture uploaded to S3 | `net/http/pprof` on the admin port |
| Logging | pino, Logflare transport | `log/slog`, OpenTelemetry |
| Row IDs | `gen_random_uuid()` | UUIDv7 |
| Schema | 82 incremental migrations | One baseline per database |
| Opaque content-encoding protocol | `sb-encoding-protocol` and `sb-content-encoding` headers shared with the Supabase API gateway | `Gstor-Encoding-Protocol` and `Gstor-Content-Encoding` |
| S3 response format | XML, or JSON when the Accept header excludes XML | Always XML, as the S3 protocol defines |
| TUS object headers | `Supabase-Object-Id`, `Supabase-Object-Version-Id` | `Gstor-Object-Id`, `Gstor-Object-Version-Id` |
| Error statuses | Non-standard `544` for database timeouts; `FeatureNotEnabled` and `NotSupported` share 409 | `DatabaseTimeout` answers `504`; the rest of the catalog keeps upstream codes and statuses (libs/core) |
| JWT roles | Any role string is passed to `SET ROLE` | Roles must be lowercase SQL identifiers; superuser, `pg_*` and `none` roles are refused |
| Events and byte cleanup | Webhooks and `ObjectAdminDelete` sent after commit; a failed send is only logged | Jobs are enqueued in the transaction of the metadata change (River), so none is lost or sent for a change that rolled back |
| pgvector store | Multi-tenant: tables in each tenant database, written in the metadata transaction. Single-tenant: a separate `storage_vectors` database created on the server of `VECTOR_DATABASE_URL`, outside the metadata transaction, and set to OrioleDB when that server defaults to it | Tables in each tenant database, schema `storage_vectors`, created in the index's metadata transaction, in both modes; the extension may live in any schema, such as `extensions`, and its types and operators are qualified with it; no OrioleDB; `vector_provider` defaults to `pgvector` |
| Vector bucket names | Never validated | 3 to 63 characters of `[a-z0-9-]`, like the index names' rules |
| Missing vector resources | `DeleteVectorBucket` succeeds and `ListIndexes` lists nothing for an unknown bucket; messages read `resource "<name>" not found` | Both answer `404 NotFoundException`; messages name the resource: `vector bucket "<name>" not found` |
| Vector dimensions | Only the backend checks a vector's length | `PutVectors` and `QueryVectors` check it against the index, answering `400 InvalidParameter` |
| Vector errors | Fastify body with `statusCode` and `error` | gstor's JSON error body, like the other non-S3 routes |
| Shard reservations | An expired pending reservation is returned again | An expired reservation is replaced, and its slot is free |
| Iceberg catalog registry | Multi-tenant: catalogs, namespaces and tables in the control database (`iceberg_catalogs`, `iceberg_namespaces`, `iceberg_tables`, keyed by tenant), beside the shard catalog, with orphan-resource admin routes; single-tenant: in the tenant database | Always in the tenant database, so the registry and the buckets change in one transaction and leave no orphans to find. A table location is unique only within a tenant, so `CreateTable` refuses a client-chosen `location` with `400 InvalidRequest`; the catalog assigns it |
| Iceberg quotas | Server limits (`ICEBERG_MAX_*`) in single-tenant mode; the tenant's own limits in multi-tenant mode, where zero allows none | The same, except that a tenant limit of zero takes the server's |
| Iceberg listings | Offset pages | Keyset pages by name, returning `next-page-token` |
| Iceberg shard reclamation | `POST /tenants/iceberg/reclaim-shard-slots`, one synchronous scan | `ReclaimIcebergShardSlots` queues a job; each job checks 100 reservations and queues the next |
| Multipart upload progress | `upload_signature` stores the encrypted progress to detect tampering | The multipart tables are not writable by tenant roles, so no signature; progress is added and checked in a transaction |
| Lifecycle continuation that does not decode | The run fails and retries with backoff, keeping the continuation | The continuation is discarded and the run starts over, which is safe because evaluation is idempotent |
| REST calls without a body | An empty JSON body is accepted on the routes that take none, such as emptying or deleting a bucket | Every REST `POST` accepts an empty body as `{}`; an empty `PUT` or `PATCH` body is refused, since it would write zero values |

## 4. Upstream Bugs Not Reproduced

| Upstream behavior | gstor |
| :--- | :--- |
| Multi-valued signed headers are joined and then trimmed, not trimmed per value as the AWS specification requires (`signature-v4.ts`) | Trimmed per value |
| Streaming SigV4 chunks are passed downstream before their signature is checked (`signature-v4-stream.ts`) | Each chunk is buffered and verified first |

## 5. Additions

| Addition | Notes |
| :--- | :--- |
| Single static binary, no CGO | |
| Typed management API with generated clients | Protobuf contracts in `libs/proto` |
| S3 payload digests verified | `Content-MD5` and `x-amz-checksum-{crc32,crc32c,crc64nvme,sha1,sha256}`, as headers or aws-chunked trailers, are checked as the body streams, on PutObject, UploadPart, DeleteObjects, CompleteMultipartUpload and PutBucketLifecycleConfiguration. A mismatch fails the request with `BadDigest` before the write completes; a malformed `Content-MD5` is `InvalidDigest`. Upstream checks none of them. Checksums are not stored or returned |
