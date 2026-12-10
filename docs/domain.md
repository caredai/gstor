# gstor Domain Model

> English | [简体中文](domain.zh-CN.md)

> Related: [Architecture](architecture.md) · [Feature Parity](parity.md) · [Development](development.md) · [Testing](testing.md) · [Roadmap](roadmap.md) · [AGENTS.md](../AGENTS.md)

This document defines gstor's entities, their states and the rules that govern them. Upstream references are to Supabase Storage v1.106.5. Only its current behavior is described; superseded columns and tables are listed in [parity §2](parity.md#2-dropped-legacy-behavior).

---

## 1. Tenant
A tenant is an isolated storage namespace with its own PostgreSQL database.

| Field | Meaning |
| :--- | :--- |
| `id` | Tenant reference; the first segment of every backend key |
| `database_url`, `database_pool_url`, `max_connections` | Connection to the tenant database (encrypted) |
| `jwt_secret`, `jwks` | Keys that verify user JWTs (encrypted) |
| `anon_key`, `service_key` | Pre-issued JWTs for the anon and service roles (encrypted) |
| `file_size_limit` | Upper bound on any upload in the tenant (default 50 MiB) |
| `features` | `image_transformation{enabled, max_resolution}`, `s3_protocol`, `purge_cache`, `object_versioning`, `iceberg_catalog{enabled, max_catalogs, max_namespaces, max_tables}`, `vector_buckets{enabled, max_buckets, max_indexes}` |
| `delete_objects_limit` | Maximum keys in one delete-many request (default 1000) |
| `disable_events` | Event types to suppress, optionally scoped to a bucket or object |
| `migrations_version`, `migrations_status` | Schema state of the tenant database (`COMPLETED`, `FAILED`, `FAILED_STALE`) |

Single-tenant deployments have one implicit tenant built from configuration, with every feature enabled.

Each tenant also has:
- **S3 credentials**: an access key, an encrypted secret key, a description and the JWT claims the credential acts with. A tenant can have at most 50.
- **URL-signing keys**: HS512 or ES256, each active, standby or retired. A tenant has at most one active key, which signs, and at most one standby key, which is published and verifies but signs nothing until it is promoted; retired keys verify the URLs they signed. Rolling makes a new key active at once; promoting the standby key retires the active one.

## 2. Bucket

| Field | Meaning |
| :--- | :--- |
| `id`, `name` | Equal for standard buckets; the bucket's name |
| `owner_id` | `sub` of the JWT that created it |
| `public` | Objects can be read without authentication |
| `file_size_limit` | Per-bucket upload limit in bytes, at most the tenant limit |
| `allowed_mime_types` | Allow-list; entries may be wildcards such as `image/*` |
| `type` | `STANDARD`, `ANALYTICS` or `VECTOR` |
| `versioning_status` | `DISABLED`, `ENABLED` or `SUSPENDED` (§4) |
| `lifecycle_configuration`, `lifecycle_configuration_generation` | Rules (§5) and the UUID of the current version of those rules |
| `created_at`, `updated_at` | |

Rules:
- Bucket names follow §6.1.
- Names ending in the Iceberg suffix (`--table-s3`) are reserved.
- A bucket can be deleted only when it is empty.
- *Empty bucket* deletes up to a configured maximum of objects (default 200,000) asynchronously.

## 3. Object

| Field | Meaning |
| :--- | :--- |
| `id` | Row identifier |
| `bucket_id`, `name` | Location; `name` is the full key |
| `version` | UUID; also the last segment of the backend key |
| `owner_id` | `sub` of the uploader |
| `metadata` | System metadata: `size`, `mimetype`, `eTag`, `cacheControl`, `lastModified`, `contentLength`, `httpStatusCode` |
| `user_metadata` | Arbitrary JSON from the uploader |
| `archived_at` | `NULL` for the current version; when it became noncurrent otherwise |
| `is_delete_marker` | Row is an S3 delete marker |
| `is_versioned` | `false` for the *null version* |
| `created_at`, `updated_at`, `last_accessed_at` | |

Rules:
- A key has at most one current row (`archived_at IS NULL`) and at most one null-version row.
- `.emptyFolderPlaceholder` objects represent empty folders created by clients. They are listed like any object.
- Uploads check two limits before any byte is stored:
  - **Size limit**: the smaller of the bucket limit and the tenant limit, or the global limit.
  - **MIME type**: must be in the bucket's allow-list, when one is set.

### 3.1 Multipart Uploads
- An S3 multipart upload records:
  - its bucket, key and version;
  - the owner;
  - the user and system metadata;
  - the bytes received so far (`in_progress_size`), checked against the size limit at each part.
- Each part records its number, size and ETag.
- Completing an upload creates the object through the normal versioned write.

## 4. Versioning
Versioning is enabled per tenant (feature `object_versioning`). It applies only to `STANDARD` buckets.

```text
DISABLED ──► ENABLED ◄──► SUSPENDED
```

A bucket never returns to `DISABLED`; the database enforces this. Writes and deletes behave as follows:

| Bucket status | Write (upload, copy, move target) | Delete without version | Delete of a version |
| :--- | :--- | :--- | :--- |
| `DISABLED` | Overwrite the current row in place; the old bytes are deleted later | Hard delete | — |
| `ENABLED` | Archive the current row (`archived_at = clock_timestamp()`), insert a new versioned current row | Insert a delete marker as the current row | Hard delete that row; if it was current, promote the newest remaining version |
| `SUSPENDED` | Archive the current row if it is versioned; replace the null version, which becomes current | Insert a delete marker | As `ENABLED` |

- Promotion emits `ObjectPromoted:Delete` or `ObjectPromoted:Move`.
- Archive timestamps use `clock_timestamp()`, so a key's history is ordered by lock acquisition.
- Listing filters noncurrent versions and delete markers independently, with modes `exclude`, `include` and `only`.
- A list cursor locks the filters it was issued with.

## 5. Lifecycle Rules
gstor supports exactly the lifecycle rule upstream supports: **NoncurrentVersionExpiration**.

```text
LifecycleConfiguration { rules: 1..1000 × Rule }
Rule {
  id?:     string (≤ 255)
  status:  Enabled | Disabled
  filter:  {}                         // must be empty
  noncurrent_version_expiration {
    noncurrent_days:            1 .. 2^31-1
    newer_noncurrent_versions?: 1 .. 100
  }
}
```

- The configuration is rejected when it contains `Expiration`, `Transition`, `NoncurrentVersionTransition`, `AbortIncompleteMultipartUpload`, a top-level `Prefix` or a non-empty filter.
- S3 XML and JSON both normalize to this model.
- Every write of a configuration assigns a new generation UUID.
- **Eligibility**:
  - The cutoff is midnight UTC, `noncurrent_days` days before the run's snapshot day.
  - A noncurrent version or delete marker is eligible when `archived_at` is before the cutoff, and, when `newer_noncurrent_versions` is set, when at least that many newer noncurrent versions of the key exist.
  - When several rules apply, rules dominated by another rule are pruned.
- **Bucket lifecycle state**: next run time, claim (ID and lease), continuation (run ID, generation, snapshot, cursor, counters), last completion and result, failure count, last error.
- A run ends in one of these ways:
  - **completed**: the next run is due one interval later;
  - **yielded** at its time budget: it resumes a few seconds later;
  - **paused** while the tenant lacks the lifecycle feature;
  - **idle** when the bucket has no enabled rules or no versioning: the bucket is unscheduled until its rules or versioning change;
  - **failed**: it retries with backoff from 5 minutes to 6 hours, keeping its progress;
  - **lost** its claim to another run, or found the bucket not due.
- Lifecycle deletions send no webhooks and no CDN purges.

## 6. Naming and Path Rules

### 6.1 Validation
- **Object keys**: at least one character, every character in `A-Z a-z 0-9 _ / ! . * ' ( ) space & $ = @ ; : + , ? -`.
- **Bucket names**: 1–100 characters from the same set without `/`.
- Upstream applies the same character set to keys, to keep them safe for S3 backends. gstor keeps that set.

### 6.2 SQL Path Helpers
These are SQL functions available to RLS policies, implemented `IMMUTABLE` so that they inline:
- `storage.foldername(name) → text[]`: every `/` segment except the last.
- `storage.filename(name) → text`: the last segment.
- `storage.extension(name) → text`: the text after the last `.` of the last segment, or the whole segment if it has no `.`.

### 6.3 Backend Key Layout
`<tenant>/<bucket>/<key>/<version>`.

## 7. Operations
- Every request has an operation ID, available to RLS as `storage.operation()`. Examples:
  - `storage.object.upload`
  - `storage.object.get_authenticated`
  - `storage.object.list`
  - `storage.bucket.put_lifecycle`
  - `storage.s3.upload`
  - `storage.tus.upload.create`
- The complete list lives in `libs/core` and is mirrored in [parity §1.13](parity.md#113-operations).

## 8. Errors
- gstor errors have a stable code, an HTTP status and a message.
- Codes follow upstream names where they exist: `NoSuchBucket`, `NoSuchKey`, `InvalidKey`, `InvalidBucketName`, `EntityTooLarge`, `InvalidMimeType`, `KeyAlreadyExists`, `BucketAlreadyExists`, `BucketNotEmpty`, `AccessDenied`, `InvalidJWT`, `InvalidSignature`, `SignatureDoesNotMatch`, `RequestTimeTooSkewed`, `InvalidRange`, `PreconditionFailed`, `SlowDown`, `NotSupported`, `MissingContentLength`, `DatabaseTimeout`, `LockTimeout`, and others.
- The S3 surface renders them as S3 XML errors.
- The management API returns the matching Connect code and HTTP status. gstor never reports a logical status inside a `400`.
- PostgreSQL errors are mapped:

  | SQLSTATE | Error |
  | :--- | :--- |
  | `42501` | `AccessDenied` (RLS) |
  | `23505` | `KeyAlreadyExists` / `BucketAlreadyExists` |
  | `57014` | `DatabaseTimeout` |
  | `55P03` | `LockTimeout` |
  | `PST01` | lifecycle columns writable by the service role only |
