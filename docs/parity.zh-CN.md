# gstor 功能对齐

> [English](parity.md) | 简体中文

> 相关：[架构](architecture.zh-CN.md) · [领域模型](domain.zh-CN.md) · [开发](development.zh-CN.md) · [测试](testing.zh-CN.md) · [路线图](roadmap.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

> 这是 Supabase Storage 功能及其 gstor 对应项的权威清单，共分五部分：
> - §1：基线版本的每项当前功能。
> - §2：gstor 舍弃的上游遗留与兼容行为。
> - §3：gstor 重新设计的内容。
> - §4：gstor 不复现的上游缺陷。
> - §5：gstor 新增的内容。
>
> 上游路径相对于 `~/Code/frameworks/supabase-storage`。

---

## 如何阅读本文

* **功能**：每行对应一个可独立测试的行为。
* **上游源码**：实现该功能的主要文件或目录。测试从对应的 `*.test.ts` 或 `src/test/` 文件移植（见[测试 §2](testing.zh-CN.md#2-移植上游测试)）。
* **gstor 模块**：拥有该逻辑的模块（见[架构 §3](architecture.zh-CN.md#3-仓库结构)）。
* **状态**：
  - `done`：已实现，并带有移植的测试。
  - `logic done`：库的部分已完成，服务器的组装尚待进行。
  - `in progress`：工作已开始但尚未完成。
  - `planned`：尚未开始。
* **说明**：gstor 有意不同的地方。

## 对齐基线

- 对齐目标是 Supabase Storage **v1.106.5** 版本（提交 `790c44ae`）。
- 只以该版本的*当前*行为为目标。仅为兼容旧版本、旧客户端或旧模式而存在的代码路径不在范围内，列于 §2。
- 上游发布新版本时，gstor 会集中一次、有意识地移动基线。

## 1. 功能清单

### 1.1 AWS 签名版本 4

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| Authorization 请求头解析（凭证范围、签名请求头、签名） | `src/storage/protocols/s3/signature-v4.ts` | libs/sigv4 | logic done | |
| 预签名查询串解析，`X-Amz-Expires` 取 1..604800 | 同上 | libs/sigv4 | logic done | |
| 请求时间偏差检查（15 分钟） | 同上 | libs/sigv4 | logic done | |
| 规范请求：URI、查询串（RFC 3986）、请求头、负载哈希 | 同上 | libs/sigv4 | logic done | 多值请求头逐值修剪（见 §4） |
| 主机名解析：公开主机、`Forwarded`、自定义请求头、`X-Forwarded-Host` | 同上 | libs/sigv4 | logic done | |
| 区域处理，可选强制校验；接受 `auto` / `us-east-1` | 同上 | libs/sigv4 | logic done | |
| 密钥轮换：逐个尝试所有配置的密钥 | 同上 | libs/sigv4 | logic done | |
| POST 策略表单：对策略签名、过期时间、条件（`eq`、`starts-with`、精确匹配、`content-length-range`） | `src/storage/protocols/s3/policy.ts` | libs/sigv4 | logic done | |
| 流式分块负载（`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`），链式分块签名 | `src/storage/protocols/s3/signature-v4-stream.ts` | libs/sigv4 | logic done | 每个分块在释放字节之前先校验（见 §4） |
| 无签名与带签名的尾部字段 | 同上 | libs/sigv4 | logic done | 与上游一样不校验尾部校验和 |
| 分块限制（最大分块大小、最大头部长度） | 同上 | libs/sigv4 | logic done | |

### 1.2 命名、限制与媒体类型

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 对象键校验 | `src/storage/limits.ts` | libs/naming | logic done | |
| 存储桶名称校验（≤ 100），保留的 Iceberg 后缀 | `src/storage/limits.ts` | libs/naming | logic done | |
| 路径辅助函数 `foldername`、`filename`、`extension` | `migrations/tenant/0082-inline-path-helper-functions.sql` | libs/naming、libs/store | logic done | Go 与 SQL 实现共用测试用例 |
| 后端键布局 `<tenant>/<bucket>/<key>/<version>` | `src/storage/backend/adapter.ts` | libs/naming | logic done | |
| 文件大小字符串解析（`b`、`kb`、`mb`、`gb`） | `src/storage/limits.ts` | libs/media | logic done | |
| 有效大小限制（存储桶、租户、全局） | `src/storage/limits.ts`、`src/storage/uploader.ts` | libs/media | logic done | |
| 带通配符的 MIME 允许列表，RFC 9110 媒体类型解析 | `src/storage/validators/mime-type.ts` | libs/media | logic done | |
| Content-Encoding 校验与归一化 | `src/storage/validators/content-encoding.ts` | libs/media | logic done | |
| X-Robots-Tag 校验 | `src/storage/validators/x-robots-tag.ts` | libs/media | logic done | `unavailable_after` 只接受一组固定的日期格式，而非 JavaScript `Date` 解析器能解析的所有格式 |
| 用户元数据：base64 编码的 JSON 请求头，上限 1 MiB | `src/storage/uploader.ts` | libs/media | logic done | |
| 批量删除上限（默认 1000，可按租户设置） | `src/storage/limits.ts` | libs/core | logic done | |

### 1.3 租户

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 由配置构建的单租户模式 | `src/config.ts`、`src/internal/database/tenant.ts` | apps/server | planned | |
| 从转发主机名解析多租户 | `src/http/plugins/tenant-id.ts` | apps/server | planned | |
| 带加密密钥的租户注册表 | `src/internal/database/tenant.ts` | libs/store | logic done | AES-GCM 绑定租户与列；`libs/store/control` |
| 租户功能开关与限制 | 同上 | libs/core | logic done | |
| 租户配置缓存，通过 NOTIFY 失效 | `src/internal/database/tenant.ts`、`src/internal/pubsub/` | libs/store | logic done | 监听连接重连时整体丢弃 |
| 租户级连接池，空闲淘汰 | `src/internal/database/pool.ts` | libs/store | logic done | 仅当连接设置改变时重新打开连接池 |
| 租户迁移：`on_request`、`progressive`、`full_fleet`；冻结版本 | `src/internal/database/migrations/` | libs/store、libs/jobs | planned | `on_request` 已在 `libs/store/control` 完成；`progressive` 与 `full_fleet` 待服务器实现 |
| 租户级 `disable_events` | `src/internal/queue/middleware.ts` | libs/jobs | logic done | 在 webhook 任务运行时按 `Webhook:<type>` 与 `Webhook:<type>:<bucket>/<name>` 检查 |

### 1.4 认证与授权

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| JWT 校验：HS256/384/512、RS*、ES*、EdDSA，按 `kid` 选择 JWKS | `src/internal/auth/jwt.ts` | libs/token | logic done | 拒绝 Ed448 密钥：Go 标准库不支持 Ed448 |
| 与租户绑定的共享签发方（Vercel OIDC 的主体必须是该租户） | `src/internal/auth/jwt.ts` | libs/token | logic done | 签发方前缀通过配置给出，而非硬编码 |
| 从声明取得角色，拒绝 `none`，拒绝超级用户 | `src/internal/database/pg-connection.ts` | libs/core | logic done | |
| RLS 作用域：角色、声明、请求头、方法、路径、操作 | `src/internal/database/postgres/scope.ts` | libs/store | logic done | |
| 服务角色写入之前的权限试探 | `src/storage/database/pg.ts` | libs/store | logic done | 用保存点代替抛错回滚 |
| 签名 URL 令牌（下载、上传、渲染），作用域与对象绑定 | `src/internal/auth/`、`src/storage/object.ts` | libs/token | logic done | 使用类型化的声明，而非任意签名元数据 |
| 租户级 URL 签名密钥（HS512、ES256），创建与轮换 | `src/internal/auth/jwks/` | libs/token、libs/store | logic done | 由 `libs/store/control` 同步轮换；退役密钥仍可验证 |
| S3 凭证：静态、带声明的租户级凭证、会话令牌 | `src/http/plugins/signature-v4.ts`、`src/storage/protocols/s3/credentials/` | apps/server、libs/store | planned | |
| 管理 API 密钥 | `src/http/plugins/apikey.ts` | apps/server | planned | |

### 1.5 存储桶

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 创建（公开、大小限制、MIME 类型、类型） | `src/http/routes/bucket/createBucket.ts` | libs/storage | logic done | |
| 获取、列举（搜索、排序、数量、偏移） | `getBucket.ts`、`getAllBuckets.ts` | libs/storage | logic done | |
| 更新 | `updateBucket.ts` | libs/storage | logic done | |
| 删除（必须为空） | `deleteBucket.ts` | libs/storage | logic done | |
| 清空（异步、有上限） | `emptyBucket.ts` | libs/storage、libs/jobs | logic done | |
| 按存储桶统计大小，支持版本过滤 | `get_size_by_bucket` | libs/store | planned | |

### 1.6 对象

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 上传：原始请求体与 multipart 表单，upsert | `src/http/routes/object/createObject.ts`、`updateObject.ts`、`src/storage/uploader.ts` | libs/storage | logic done | |
| 上传时附带用户元数据 | 同上 | libs/storage | logic done | |
| 下载：认证、公开、签名 | `getObject.ts`、`getPublicObject.ts`、`getSignedObject.ts` | libs/storage | logic done | |
| Range、条件请求、`?download=` | `src/http/routes/object/`、`src/storage/renderer/` | libs/delivery | logic done | |
| 下载响应头：Cache-Control 指令（s-maxage、stale-while-revalidate、stale-if-error）、X-Robots-Tag、HTML 以纯文本返回 | `src/storage/renderer/renderer.ts`、`head.ts`、`cache-control.ts` | libs/delivery | logic done | |
| 信息 / HEAD（认证与公开） | `getObjectInfo.ts` | libs/storage | logic done | |
| 复制（可覆盖元数据，可跨存储桶） | `copyObject.ts` | libs/storage | logic done | |
| 移动 | `moveObject.ts` | libs/storage | logic done | |
| 删除、批量删除 | `deleteObject.ts`、`deleteObjects.ts` | libs/storage | logic done | |
| S3 后端：5 GiB 以内用 PutObject，超出则流式分片上传；批量删除并逐键报告结果；条件读取；预签名读取 | `src/storage/backend/s3/adapter.ts` | libs/backend | logic done | 在 RustFS 上测试 |
| 文件后端：原子写入、MD5 ETag、分片、防路径穿越 | `src/storage/backend/file.ts`、`secure-path.ts` | libs/backend | logic done | 响应头存于 JSON 旁路文件而非扩展属性；路径经由 `os.Root` |
| 延迟删除后端字节 | `src/storage/events/` | libs/jobs | logic done | 若某行重新引用该版本则跳过 |
| 签名 URL 与批量签名 URL | `getSignedURL.ts`、`getSignedURLs.ts` | libs/storage | logic done | |
| 签名上传 URL 及向其上传 | `getSignedUploadURL.ts`、`uploadSignedObject.ts` | libs/storage | logic done | |

### 1.7 列举

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 按前缀、搜索、排序、数量、偏移列举 | `listObjects.ts`、`storage.search` | libs/storage、libs/store | planned | |
| 游标分页列举，带分隔符折叠 | `listObjectsV2.ts`、`storage.search_v2`、`list_objects_with_delimiter` | libs/listing、libs/store | logic done | 令牌、折叠与分页已在 libs/listing 中完成 |
| 按名称、`updated_at`、`created_at` 排序 | `search_by_timestamp` | libs/store | logic done | |
| 版本与删除标记过滤，由游标锁定 | `src/storage/object.ts` | libs/listing | logic done | |

### 1.8 版本控制

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 状态机 DISABLED → ENABLED ⇄ SUSPENDED | `migrations/tenant/0074-*`、`src/storage/storage.ts` | libs/core、libs/store | logic done | |
| 各状态下的版本化写入 | `src/storage/database/pg.ts` | libs/store | logic done | |
| 删除标记 | 同上 | libs/store | logic done | |
| 删除指定版本并提升 | 同上 | libs/store | logic done | |
| 功能闸门（租户功能、标准存储桶） | `src/storage/versioning/guards.ts` | libs/storage | logic done | |

### 1.9 生命周期

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 规则模型与校验，确定性的规则 ID | `src/storage/lifecycle/configuration.ts` | libs/lifecycle | logic done | |
| S3 XML 归一化与错误分类 | 同上 | libs/lifecycle | logic done | |
| 获取 / 设置 / 删除配置（REST 与 S3），代际 | `src/http/routes/bucket/lifecycle.ts`、S3 处理函数 | libs/storage | logic done | |
| 截止时间、规则支配、删除批次、运行续传 | `src/storage/lifecycle/` | libs/lifecycle | logic done | 资格判定查询属于 libs/store |
| 执行器：认领、续传、批次、遗弃产物 | `src/storage/lifecycle/executor.ts`、`src/storage/database/lifecycle.ts` | libs/storage、libs/store | planned | |
| 调度器与租户分派 | `src/storage/events/lifecycle-rules/` | libs/jobs | planned | |

### 1.10 S3 协议

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 路由，501 / 405 规则 | `src/http/routes/s3/` | apps/server | planned | |
| ListBuckets、CreateBucket、DeleteBucket、HeadBucket、GetBucketLocation | `src/storage/protocols/s3/s3-handler.ts` | libs/storage | planned | |
| Get / PutBucketVersioning | 同上 | libs/storage | planned | |
| Get / Put / DeleteBucketLifecycleConfiguration | 同上 | libs/storage | planned | |
| ListObjects（V1、V2）、ListObjectVersions | 同上 | libs/storage | planned | |
| GetObject、HeadObject、GetObjectAttributes、GetObjectTagging | 同上 | libs/storage | planned | 标签返回空集合 |
| PutObject、POST 对象（策略） | 同上 | libs/storage | planned | |
| CopyObject（条件、元数据指令） | 同上 | libs/storage | planned | |
| DeleteObject、DeleteObjects | 同上 | libs/storage | planned | |
| 分片：Create、UploadPart、UploadPartCopy、Complete、Abort、ListParts、ListMultipartUploads | 同上 | libs/storage | logic done | |
| XML 错误渲染 | `src/http/routes/s3/error-handler.ts` | libs/s3xml | logic done | |
| XML 响应文档、命名空间、`EncodingType=url` | `src/storage/protocols/s3/s3-handler.ts`、`src/http/plugins/xml.ts` | libs/s3xml | logic done | |
| XML 请求解析：DOCTYPE、实体、字符引用、嵌套深度、单一根元素 | `src/http/plugins/xml.ts` | libs/s3xml | logic done | |
| PutBucketVersioning 与 CompleteMultipartUpload 请求体校验 | `src/storage/protocols/s3/s3-handler.ts` | libs/s3xml | logic done | |

### 1.11 TUS

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| OPTIONS、POST（creation、creation-with-upload）、HEAD、PATCH、DELETE | `src/http/routes/tus/` | apps/server、libs/tusproto | planned | |
| 上传 ID 编码，元数据（`bucketName`、`objectName`、`contentType`、`cacheControl`、`metadata`） | 同上 | libs/tusproto | logic done | 上传 ID 只使用路径分隔符 |
| 协议头、CORS 头、协议错误 | `@tus/server` 2.4.7 | libs/tusproto | logic done | |
| 上传 URL 过期、分片大小、最大并发上传数 | `src/config.ts` | apps/server | planned | |
| 使用 PostgreSQL 咨询锁加锁 | `src/http/routes/tus/` | libs/store | planned | 没有 S3 锁（见 §3） |
| 签名 TUS 上传 | 同上 | libs/storage | planned | |

### 1.12 图片变换

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 选项：宽、高、缩放方式、质量、格式、重心与偏移 | `src/storage/renderer/image.ts`、`src/http/schemas/transformations.ts` | libs/transform | logic done | |
| 限制（最小、最大尺寸，租户最大分辨率） | 同上 | libs/transform | logic done | |
| imgproxy URL 构造、表示 ETag、Accept 协商 | 同上 | libs/transform | logic done | |
| imgproxy 错误映射为公开消息 | 同上 | libs/transform | logic done | |
| 渲染：认证、公开、签名 | `src/http/routes/render/` | apps/server | planned | |
| 渲染限流 | `src/http/plugins/rate-limiter.ts` | apps/server | planned | 进程内限流器，不用 Redis（见 §3） |

### 1.13 操作

| 分组 | 操作 ID | 状态 |
| :--- | :--- | :--- |
| 存储桶 | `storage.bucket.{create, get, list, update, delete, empty, get_lifecycle, put_lifecycle, delete_lifecycle}` | planned |
| 对象 | `storage.object.{upload, upload_update, upload_signed, get_authenticated, get_public, get_signed, info_authenticated, info_public, list, list_v2, copy, move, delete, delete_many, sign, sign_many, sign_upload_url}` | planned |
| 渲染 | `storage.render.{image_authenticated, image_public, image_sign}` | planned |
| S3 | `storage.s3.bucket.{create, delete, get, head, list, get_location, get_versioning, put_versioning, get_lifecycle, put_lifecycle, delete_lifecycle}`、`storage.s3.object.{get, info, list, copy, delete, delete_many, get_attributes, get_tagging}`、`storage.s3.upload`、`storage.s3.upload.{create_multipart, part, part_copy, complete_multipart, abort_multipart, list_multipart, list_parts}` | planned |
| TUS | `storage.tus.{options, upload.create, upload.get, upload.part, upload.delete}` | planned |
| CDN | `storage.cdn.{purge_object_cache, purge_bucket_cache, purge_tenant_cache}` | planned |
| Iceberg | `storage.iceberg.{config.get, namespace.*, table.*}` | planned（第 5 阶段） |
| 向量 | `storage.vector.{bucket.*, index.*, vectors.*}` | planned（第 5 阶段） |

### 1.14 配置
每个上游环境变量恰好对应一个 gstor 设置。上游的备用别名不会被读取（见 §2）。

| 上游分组 | 上游变量示例 | gstor 设置前缀 |
| :--- | :--- | :--- |
| 服务器 | `SERVER_PORT`、`SERVER_ADMIN_PORT`、`SERVER_KEEP_ALIVE_TIMEOUT` | `GSTOR_SERVER_*` |
| 请求 | `REQUEST_X_FORWARDED_HOST_REGEXP`、`REQUEST_ID_HEADER`、`STORAGE_PUBLIC_URL` | `GSTOR_SERVER_*` |
| 租户 | `MULTI_TENANT`、`TENANT_ID`、`AUTH_ENCRYPTION_KEY` | `GSTOR_TENANCY_*` |
| 认证 | `AUTH_JWT_SECRET`、`AUTH_JWT_ALGORITHM`、`JWT_JWKS`、`ANON_KEY`、`SERVICE_KEY`、`AUTH_URL_SIGNING_JWK_TYPE` | `GSTOR_AUTH_*` |
| 数据库 | `DATABASE_URL`、`DATABASE_MAX_CONNECTIONS`、`DATABASE_STATEMENT_TIMEOUT`、`DB_*_ROLE` | `GSTOR_DATABASE_*` |
| 控制数据库 | `DATABASE_MULTITENANT_URL` | `GSTOR_CONTROL_DATABASE_*` |
| 上传 | `UPLOAD_FILE_SIZE_LIMIT`、`UPLOAD_SIGNED_URL_EXPIRATION_TIME` | `GSTOR_UPLOAD_*` |
| TUS | `TUS_URL_PATH`、`TUS_PART_SIZE`、`TUS_URL_EXPIRY_MS`、`TUS_MAX_CONCURRENT_UPLOADS` | `GSTOR_TUS_*` |
| S3 协议 | `S3_PROTOCOL_ENABLED`、`S3_PROTOCOL_PREFIX`、`S3_PROTOCOL_ENFORCE_REGION`、`S3_PROTOCOL_ACCESS_KEY_ID` | `GSTOR_S3_*` |
| 后端 | `STORAGE_BACKEND`、`STORAGE_S3_*`、`STORAGE_FILE_BACKEND_PATH` | `GSTOR_BACKEND_*` |
| 版本控制与生命周期 | `STORAGE_VERSIONING_ENABLED`、`STORAGE_LIFECYCLE_*` | `GSTOR_LIFECYCLE_*` |
| 队列 | `PG_QUEUE_ENABLE`、`PG_QUEUE_WORKERS_ENABLE`、`PG_QUEUE_*` | `GSTOR_JOBS_*` |
| Webhook | `WEBHOOK_URL`、`WEBHOOK_API_KEY` | `GSTOR_WEBHOOK_*` |
| 图片变换 | `IMAGE_TRANSFORMATION_ENABLED`、`IMGPROXY_URL`、`IMAGE_TRANSFORMATION_LIMIT_*` | `GSTOR_TRANSFORM_*` |
| 限流 | `RATE_LIMITER_*` | `GSTOR_RATELIMIT_*` |
| CDN | `CDN_PURGE_ENDPOINT_URL`、`CDN_PURGE_ENDPOINT_KEY` | `GSTOR_CDN_*` |
| 遥测 | `LOG_LEVEL`、`OTEL_*`、`PROMETHEUS_METRICS_ENABLED` | `GSTOR_LOG_*`、标准 `OTEL_*` |
| Iceberg、向量 | `ICEBERG_*`、`VECTOR_*` | `GSTOR_ICEBERG_*`、`GSTOR_VECTOR_*`（第 5 阶段） |

### 1.15 事件、任务与 Webhook

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| Webhook 事件与负载（`$version: v1`） | `src/storage/events/webhooks/` | libs/webhooks | logic done | `oldObject.metadata` 取被移动对象的元数据；不发送 `sbReqId` |
| Webhook 投递：Bearer 密钥、超时、指数退避重试 | 同上 | libs/webhooks、libs/jobs | logic done | |
| 对象管理删除、批量删除、删除某时间之前的全部对象 | `src/storage/events/` | libs/jobs | logic done | 每个版本一个任务而非批量消息；删除某时间之前的任务在最后一个事务中重新入队自身 |
| 覆盖前备份对象 | 同上 | libs/jobs | planned | |
| 死信处理与重放 | `src/internal/queue/` | libs/jobs | planned | River 的丢弃任务加上管理端重试 |
| 队列禁用时的同步回退 | `src/internal/queue/middleware.ts` | libs/jobs | planned | |

### 1.16 CDN 清除

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 清除对象、存储桶、租户（及其变换结果） | `src/storage/cdn/cdn-cache-manager.ts`、`src/http/routes/cdn/` | libs/jobs、apps/server | planned | |

### 1.17 管理 API

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 租户增删改查 | `src/http/routes/admin/tenants.ts` | apps/server | planned | |
| JWKS 管理 | `src/http/routes/admin/jwks.ts` | apps/server | planned | |
| S3 凭证增删改查（最多 50 个） | `src/http/routes/admin/s3.ts` | apps/server | planned | |
| 孤儿对象扫描与删除 | `src/http/routes/admin/objects.ts`、`src/storage/scanner/` | libs/storage | planned | |
| 生命周期状态与控制 | `src/http/routes/admin/lifecycle.ts` | apps/server | planned | |
| 迁移：运行、重置、状态 | `src/http/routes/admin/migrations.ts` | apps/server | planned | |
| 队列检查与死信重放 | `src/http/routes/admin/queue.ts` | apps/server | planned | |
| pprof | `src/http/routes/admin/pprof.ts` | apps/server | planned | `net/http/pprof` |

### 1.18 Iceberg 目录（第 5 阶段）

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 分析存储桶 | `src/storage/protocols/iceberg/` | libs/iceberg | planned | |
| REST 目录代理（配置、命名空间、表、提交） | `src/http/routes/iceberg/` | libs/iceberg | planned | |
| 配额（目录、命名空间、表） | 同上 | libs/iceberg | planned | |
| 分片预留与槽位回收 | `src/internal/sharding/` | libs/iceberg | planned | |

### 1.19 向量存储桶（第 5 阶段）

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 向量存储桶与索引 | `src/storage/protocols/vector/` | libs/vector | planned | |
| 写入、获取、列举、删除、查询向量 | `src/http/routes/vector/` | libs/vector | planned | |
| 提供方：S3 Vectors、pgvector | `src/storage/protocols/vector/adapter/` | libs/vector | planned | |

### 1.20 可观测性

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| HTTP、数据库、缓存、上传、队列和生命周期指标 | `src/internal/monitoring/` | apps/server 及各自所属的库 | planned | 使用 OpenTelemetry 指标名 |
| 追踪 | 同上 | apps/server | planned | |
| 健康检查 | `src/http/routes/health/` | apps/server | planned | |

## 2. 舍弃的遗留行为
以下内容在 v1.106.5 中存在，仅仅是为了兼容旧版本、旧模式或旧客户端。gstor 不移植它们。

| 上游行为 | 上游保留它的原因 |
| :--- | :--- |
| 备用环境变量名（`FILE_SIZE_LIMIT`、`PGRST_JWT_SECRET`、`GLOBAL_S3_BUCKET`、`IS_MULTITENANT`、`ENABLE_QUEUE_EVENTS` 等） | 设置已改名 |
| 重放 82 个增量租户迁移，包括 `ignore` 与 `generate-sql` 指令以及哈希刷新（`DB_ALLOW_MIGRATION_REFRESH`） | 升级已有数据库 |
| `storage.prefixes` 表、`level` 列、前缀触发器及其函数 | 已被跳跃扫描列举取代 |
| `storage.objects.owner` 与 `storage.buckets.owner`（uuid） | 已被 `owner_id` 取代 |
| `storage.can_insert_object` | 已被权限试探取代 |
| `max_file_size_kb` | 已改名为 `file_size_limit` |
| `tenants.jwks` 列、`database_pool_mode` | 已被 `tenants_jwks` 取代，或已在上游移除 |
| `buckets_analytics` 的文本 ID | 上游已迁移为 UUID |
| pg-boss 模式迁移（`move-jobs-v10-to-v12`、`v12-to-v10`、`v10-to-sqs`）、`event_upgrades`、`sync-iceberg-catalog-ids` | 队列与数据升级 |
| 后端键中的 `-$v-` 版本分隔符（`TUS_USE_FILE_VERSION_SEPARATOR`） | 旧的键布局 |
| 针对旧版 supabase-py 的客户端版本检查（`isClientVersionBefore`） | 客户端兼容处理 |
| 旧的 `bucketid_objname` 索引及重名保护 | 旧的唯一约束 |
| 无作用域的签名 URL 令牌（按声明的形状判断用途） | 作用域出现之前签发的令牌 |
| URL 签名密钥的旧式 `<kind>_<id>` 密钥 ID | 旧的 kid 格式 |
| 携带 `o:asc` 的 S3 续传令牌 | 旧版本签发的令牌 |

## 3. 重新设计的行为

| 领域 | 上游 | gstor |
| :--- | :--- | :--- |
| 管理 API | Fastify JSON 路由；错误以 `400` 返回，真实状态放在响应体中 | Protobuf / Connect，经 Vanguard 提供 REST；使用真实的 HTTP 状态 |
| 对象数据平面 | Fastify 路由中元数据与字节混在一起 | 字节用普通 `net/http` 处理函数；元数据操作放在管理 API |
| 队列 | pg-boss 或 SQS | 只用 PostgreSQL 上的 River |
| 密钥加密 | `src/internal/auth/crypto.ts` 中的上游加密方式 | AES-256-GCM |
| 连接池定量 | 按发现的集群规模（ECS/EKS）划分 | 显式的单实例上限 |
| TUS 加锁 | PostgreSQL 锁或 S3 锁 | 只用 PostgreSQL 咨询锁 |
| 渲染限流 | 内存或 Redis | 进程内令牌桶 |
| 性能剖析 | 由事件循环触发采集并上传到 S3 | 管理端口上的 `net/http/pprof` |
| 日志 | pino、Logflare 传输 | `log/slog`、OpenTelemetry |
| 行 ID | `gen_random_uuid()` | UUIDv7 |
| 模式 | 82 个增量迁移 | 每个数据库一个基线 |
| 不透明内容编码协议 | 与 Supabase API 网关共用的 `sb-encoding-protocol`、`sb-content-encoding` 头 | `Gstor-Encoding-Protocol`、`Gstor-Content-Encoding` |
| S3 响应格式 | XML；Accept 头排除 XML 时为 JSON | 始终为 XML，与 S3 协议一致 |
| TUS 对象响应头 | `Supabase-Object-Id`、`Supabase-Object-Version-Id` | `Gstor-Object-Id`、`Gstor-Object-Version-Id` |
| 错误状态码 | 数据库超时使用非标准的 `544`；`FeatureNotEnabled` 与 `NotSupported` 同为 409 | `DatabaseTimeout` 返回 `504`；其余错误保持上游的代码与状态码（libs/core） |
| JWT 角色 | 任意角色字符串都传给 `SET ROLE` | 角色必须是小写 SQL 标识符；拒绝超级用户、`pg_*` 与 `none` 角色 |
| 事件与字节清理 | 提交后发送 webhook 与 `ObjectAdminDelete`；发送失败只记日志 | 作业与元数据变更在同一事务中入队（River），不会丢失，也不会为回滚的变更发送 |
| 分片上传进度 | `upload_signature` 保存加密的进度，用于检测篡改 | 分片上传表对租户角色不可写，不需要签名；进度在事务中累加并检查 |

## 4. 不复现的上游缺陷

| 上游行为 | gstor |
| :--- | :--- |
| 多值签名请求头先拼接再修剪，而不是按 AWS 规范逐值修剪（`signature-v4.ts`） | 逐值修剪 |
| 流式 SigV4 分块在校验签名之前就被传给下游（`signature-v4-stream.ts`） | 每个分块先缓冲并校验 |

## 5. 新增内容

| 新增 | 说明 |
| :--- | :--- |
| 单一静态二进制，不用 CGO | |
| 带生成客户端的强类型管理 API | Protobuf 契约位于 `libs/proto` |
