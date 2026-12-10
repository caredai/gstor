# gstor 领域模型

> [English](domain.md) | 简体中文

> 相关：[架构](architecture.zh-CN.md) · [功能对齐](parity.zh-CN.md) · [开发](development.zh-CN.md) · [测试](testing.zh-CN.md) · [路线图](roadmap.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

本文定义 gstor 的实体、它们的状态以及约束它们的规则。上游引用指 Supabase Storage v1.106.5，且只描述其当前行为；已被取代的列和表列于[功能对齐 §2](parity.zh-CN.md#2-舍弃的遗留行为)。

---

## 1. 租户
租户是一个隔离的存储命名空间，拥有自己的 PostgreSQL 数据库。

| 字段 | 含义 |
| :--- | :--- |
| `id` | 租户标识；每个后端键的第一段 |
| `database_url`、`database_pool_url`、`max_connections` | 到租户数据库的连接（加密） |
| `jwt_secret`、`jwks` | 校验用户 JWT 的密钥（加密） |
| `anon_key`、`service_key` | 为 anon 和 service 角色预先签发的 JWT（加密） |
| `file_size_limit` | 租户内任何上传的上限（默认 50 MiB） |
| `features` | `image_transformation{enabled, max_resolution}`、`s3_protocol`、`purge_cache`、`object_versioning`、`iceberg_catalog{enabled, max_catalogs, max_namespaces, max_tables}`、`vector_buckets{enabled, max_buckets, max_indexes}` |
| `delete_objects_limit` | 一次批量删除请求最多包含的键数（默认 1000） |
| `disable_events` | 要屏蔽的事件类型，可限定到某个存储桶或对象 |
| `migrations_version`、`migrations_status` | 租户数据库的模式状态（`COMPLETED`、`FAILED`、`FAILED_STALE`） |

单租户部署有一个由配置构建的隐式租户，所有功能都启用。

每个租户还拥有：
- **S3 凭证**：访问密钥、加密的秘密密钥、描述，以及该凭证代表的 JWT 声明。每个租户最多 50 个。
- **URL 签名密钥**：HS512 或 ES256，状态为活动、备用或退役。每个租户最多一个活动密钥，负责签名；最多一个备用密钥，已公开并可验证，但在提升前不签名；退役密钥验证它签过的 URL。轮换让新密钥立即成为活动密钥；提升备用密钥会让活动密钥退役。

## 2. 存储桶

| 字段 | 含义 |
| :--- | :--- |
| `id`、`name` | 标准存储桶中二者相等；存储桶名称 |
| `owner_id` | 创建它的 JWT 的 `sub` |
| `public` | 无需认证即可读取对象 |
| `file_size_limit` | 存储桶级上传限制（字节），不超过租户限制 |
| `allowed_mime_types` | 允许列表，可包含 `image/*` 这样的通配符 |
| `type` | `STANDARD`、`ANALYTICS` 或 `VECTOR` |
| `versioning_status` | `DISABLED`、`ENABLED` 或 `SUSPENDED`（见 §4） |
| `lifecycle_configuration`、`lifecycle_configuration_generation` | 规则（见 §5）以及当前规则版本的 UUID |
| `created_at`、`updated_at` | |

规则：
- 存储桶名称遵循 §6.1。
- 以 Iceberg 后缀（`--table-s3`）结尾的名称被保留。
- 只有空的存储桶才能删除。
- *清空存储桶* 以异步方式删除对象，数量有可配置的上限（默认 200,000）。

## 3. 对象

| 字段 | 含义 |
| :--- | :--- |
| `id` | 行标识 |
| `bucket_id`、`name` | 位置；`name` 是完整的键 |
| `version` | UUID；也是后端键的最后一段 |
| `owner_id` | 上传者的 `sub` |
| `metadata` | 系统元数据：`size`、`mimetype`、`eTag`、`cacheControl`、`lastModified`、`contentLength`、`httpStatusCode` |
| `user_metadata` | 上传者提供的任意 JSON |
| `archived_at` | 当前版本为 `NULL`；否则为它变成非当前版本的时间 |
| `is_delete_marker` | 该行是 S3 删除标记 |
| `is_versioned` | *null 版本* 为 `false` |
| `created_at`、`updated_at`、`last_accessed_at` | |

规则：
- 一个键最多有一行当前版本（`archived_at IS NULL`），最多有一行 null 版本。
- `.emptyFolderPlaceholder` 对象代表客户端创建的空文件夹，列举时与普通对象一样对待。
- 上传在存储任何字节之前检查两项限制：
  - **大小限制**：存储桶限制与租户限制中较小的一个，没有时用全局限制。
  - **MIME 类型**：存储桶设置了允许列表时，必须在列表之内。

### 3.1 分片上传
- 一次 S3 分片上传记录：
  - 它的存储桶、键和版本；
  - 所有者；
  - 用户元数据与系统元数据；
  - 已接收的字节数（`in_progress_size`），每上传一个分片都对照大小限制检查。
- 每个分片记录其编号、大小和 ETag。
- 完成上传时，通过常规的版本化写入创建对象。

## 4. 版本控制
版本控制按租户启用（功能 `object_versioning`），只适用于 `STANDARD` 存储桶。

```text
DISABLED ──► ENABLED ◄──► SUSPENDED
```

存储桶永远不会回到 `DISABLED`，这一点由数据库强制保证。写入与删除的行为如下：

| 存储桶状态 | 写入（上传、复制、移动的目标） | 不带版本的删除 | 删除某个版本 |
| :--- | :--- | :--- | :--- |
| `DISABLED` | 原地覆盖当前行；旧字节稍后删除 | 硬删除 | — |
| `ENABLED` | 归档当前行（`archived_at = clock_timestamp()`），插入新的带版本当前行 | 插入删除标记作为当前行 | 硬删除该行；若它是当前版本，则提升剩余最新的版本 |
| `SUSPENDED` | 若当前行带版本则归档它；替换 null 版本，使之成为当前版本 | 插入删除标记 | 与 `ENABLED` 相同 |

- 提升会发出 `ObjectPromoted:Delete` 或 `ObjectPromoted:Move` 事件。
- 归档时间戳使用 `clock_timestamp()`，因此键的历史按获取锁的顺序排列。
- 列举时可独立过滤非当前版本和删除标记，模式有 `exclude`、`include` 和 `only`。
- 列举游标锁定签发时所用的过滤条件。

## 5. 生命周期规则
gstor 支持的生命周期规则与上游完全一致：**NoncurrentVersionExpiration**。

```text
LifecycleConfiguration { rules: 1..1000 × Rule }
Rule {
  id?:     string (≤ 255)
  status:  Enabled | Disabled
  filter:  {}                         // 必须为空
  noncurrent_version_expiration {
    noncurrent_days:            1 .. 2^31-1
    newer_noncurrent_versions?: 1 .. 100
  }
}
```

- 配置中出现 `Expiration`、`Transition`、`NoncurrentVersionTransition`、`AbortIncompleteMultipartUpload`、顶层 `Prefix` 或非空过滤器时，整个配置被拒绝。
- S3 XML 和 JSON 都归一化为这一模型。
- 每次写入配置都会分配一个新的代际 UUID。
- **资格判定**：
  - 截止时间是运行快照当日之前 `noncurrent_days` 天的 UTC 零点。
  - 非当前版本或删除标记的 `archived_at` 早于截止时间即符合资格；若设置了 `newer_noncurrent_versions`，还要求该键至少存在这么多个更新的非当前版本。
  - 多条规则同时适用时，被其他规则支配的规则会被剔除。
- **存储桶生命周期状态**：下次运行时间、认领（ID 与租约）、续传状态（运行 ID、代际、快照、游标、计数器）、上次完成时间与结果、失败次数、上次错误。
- 一次运行以下列方式之一结束：
  - **完成**：下次运行在一个间隔之后到期；
  - 达到时间预算时**让出**：几秒后继续；
  - 租户缺少生命周期特性时**暂停**；
  - 存储桶没有启用的规则或未开启版本控制时**空闲**：在其规则或版本控制改变之前不再调度；
  - **失败**：保留进度，按 5 分钟到 6 小时的退避重试；
  - 认领被其他运行**夺走**，或存储桶尚未到期。
- 生命周期删除不发送 Webhook，也不清除 CDN。

## 6. 命名与路径规则

### 6.1 校验
- **对象键**：至少一个字符，每个字符都属于 `A-Z a-z 0-9 _ / ! . * ' ( ) 空格 & $ = @ ; : + , ? -`。
- **存储桶名称**：1–100 个字符，取自同一字符集但不含 `/`。
- 上游对键使用同一字符集，以保证它们在 S3 后端上安全。gstor 沿用这一字符集。

### 6.2 SQL 路径辅助函数
这些 SQL 函数供 RLS 策略使用，声明为 `IMMUTABLE` 以便内联：
- `storage.foldername(name) → text[]`：除最后一段外的所有 `/` 分段。
- `storage.filename(name) → text`：最后一段。
- `storage.extension(name) → text`：最后一段中最后一个 `.` 之后的文本；若没有 `.`，则为整个最后一段。

### 6.3 后端键布局
`<tenant>/<bucket>/<key>/<version>`。

## 7. 操作
- 每个请求都有一个操作 ID，RLS 可通过 `storage.operation()` 获取。例如：
  - `storage.object.upload`
  - `storage.object.get_authenticated`
  - `storage.object.list`
  - `storage.bucket.put_lifecycle`
  - `storage.s3.upload`
  - `storage.tus.upload.create`
- 完整列表位于 `libs/core`，并同步于[功能对齐 §1.13](parity.zh-CN.md#113-操作)。

## 8. 错误
- gstor 错误包含稳定的错误码、HTTP 状态和消息。
- 上游已有的错误码沿用上游名称：`NoSuchBucket`、`NoSuchKey`、`InvalidKey`、`InvalidBucketName`、`EntityTooLarge`、`InvalidMimeType`、`KeyAlreadyExists`、`BucketAlreadyExists`、`BucketNotEmpty`、`AccessDenied`、`InvalidJWT`、`InvalidSignature`、`SignatureDoesNotMatch`、`RequestTimeTooSkewed`、`InvalidRange`、`PreconditionFailed`、`SlowDown`、`NotSupported`、`MissingContentLength`、`DatabaseTimeout`、`LockTimeout` 等。
- S3 接口把它们渲染为 S3 XML 错误。
- 管理 API 返回对应的 Connect 错误码和 HTTP 状态。gstor 从不把逻辑状态藏在 `400` 里。
- PostgreSQL 错误的映射：

  | SQLSTATE | 错误 |
  | :--- | :--- |
  | `42501` | `AccessDenied`（RLS） |
  | `23505` | `KeyAlreadyExists` / `BucketAlreadyExists` |
  | `57014` | `DatabaseTimeout` |
  | `55P03` | `LockTimeout` |
  | `PST01` | 生命周期列只允许服务角色写入 |
