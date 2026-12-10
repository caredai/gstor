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
| Authorization 请求头解析（凭证范围、签名请求头、签名） | `src/storage/protocols/s3/signature-v4.ts` | libs/sigv4 | done | |
| 预签名查询串解析，`X-Amz-Expires` 取 1..604800 | 同上 | libs/sigv4 | done | |
| 请求时间偏差检查（15 分钟） | 同上 | libs/sigv4 | done | |
| 规范请求：URI、查询串（RFC 3986）、请求头、负载哈希 | 同上 | libs/sigv4 | done | 多值请求头逐值修剪（见 §4） |
| 主机名解析：公开主机、`Forwarded`、自定义请求头、`X-Forwarded-Host` | 同上 | libs/sigv4 | done | |
| 区域处理，可选强制校验；接受 `auto` / `us-east-1` | 同上 | libs/sigv4 | done | |
| 密钥轮换：逐个尝试所有配置的密钥 | 同上 | libs/sigv4 | done | |
| POST 策略表单：对策略签名、过期时间、条件（`eq`、`starts-with`、精确匹配、`content-length-range`） | `src/storage/protocols/s3/policy.ts` | libs/sigv4 | done | |
| 流式分块负载（`STREAMING-AWS4-HMAC-SHA256-PAYLOAD`），链式分块签名 | `src/storage/protocols/s3/signature-v4-stream.ts` | libs/sigv4 | done | 每个分块在释放字节之前先校验（见 §4） |
| 无签名与带签名的尾部字段 | 同上 | libs/sigv4 | done | 校验尾部校验和（§5） |
| 分块限制（最大分块大小、最大头部长度） | 同上 | libs/sigv4 | done | |

### 1.2 命名、限制与媒体类型

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 对象键校验 | `src/storage/limits.ts` | libs/naming | done | |
| 存储桶名称校验（≤ 100），保留的 Iceberg 后缀 | `src/storage/limits.ts` | libs/naming | done | |
| 路径辅助函数 `foldername`、`filename`、`extension` | `migrations/tenant/0082-inline-path-helper-functions.sql` | libs/naming、libs/store | done | Go 与 SQL 实现共用测试用例 |
| 后端键布局 `<tenant>/<bucket>/<key>/<version>` | `src/storage/backend/adapter.ts` | libs/naming | done | |
| 文件大小字符串解析（`b`、`kb`、`mb`、`gb`） | `src/storage/limits.ts` | libs/media | done | |
| 有效大小限制（存储桶、租户、全局） | `src/storage/limits.ts`、`src/storage/uploader.ts` | libs/media | done | |
| 带通配符的 MIME 允许列表，RFC 9110 媒体类型解析 | `src/storage/validators/mime-type.ts` | libs/media | done | |
| Content-Encoding 校验与归一化 | `src/storage/validators/content-encoding.ts` | libs/media | done | |
| X-Robots-Tag 校验 | `src/storage/validators/x-robots-tag.ts` | libs/media | done | `unavailable_after` 只接受一组固定的日期格式，而非 JavaScript `Date` 解析器能解析的所有格式 |
| 用户元数据：base64 编码的 JSON 请求头，上限 1 MiB | `src/storage/uploader.ts` | libs/media | done | |
| 批量删除上限（默认 1000，可按租户设置） | `src/storage/limits.ts` | libs/core | done | 仅在启用 `request_hard_limits_enabled` 时执行，与 `REQUEST_HARD_LIMITS_ENABLED` 相同 |

### 1.3 租户

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 由配置构建的单租户模式 | `src/config.ts`、`src/internal/database/tenant.ts` | apps/server | done | |
| 从转发主机名解析多租户 | `src/http/plugins/tenant-id.ts` | apps/server | done | |
| 带加密密钥的租户注册表 | `src/internal/database/tenant.ts` | libs/store | done | AES-GCM 绑定租户与列；`libs/store/control` |
| 租户功能开关与限制 | 同上 | libs/core | done | |
| 租户配置缓存，通过 NOTIFY 失效 | `src/internal/database/tenant.ts`、`src/internal/pubsub/` | libs/store | done | 监听连接重连时整体丢弃 |
| 租户级连接池，空闲淘汰 | `src/internal/database/pool.ts` | libs/store | done | 仅当连接设置改变时重新打开连接池 |
| 租户迁移：`on_request`、`progressive`、`full_fleet`；冻结版本 | `src/internal/database/migrations/` | libs/store、libs/jobs | done | `progressive` 在请求发现租户版本落后后于后台迁移；`full_fleet` 在启动时与执行 `gstor migrate` 时迁移所有租户。记录版本比当前发行版新的租户不会被迁移，其记录状态也不会被覆盖 |
| 租户级 `disable_events` | `src/internal/queue/middleware.ts` | libs/jobs | done | 在 webhook 任务运行时按 `Webhook:<type>` 与 `Webhook:<type>:<bucket>/<name>` 检查 |

### 1.4 认证与授权

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| JWT 校验：HS256/384/512、RS*、ES*、EdDSA，按 `kid` 选择 JWKS | `src/internal/auth/jwt.ts` | libs/token | done | 拒绝 Ed448 密钥：Go 标准库不支持 Ed448 |
| 与租户绑定的共享签发方（Vercel OIDC 的主体必须是该租户） | `src/internal/auth/jwt.ts` | libs/token | done | 签发方前缀通过配置给出，而非硬编码 |
| 从声明取得角色，拒绝 `none`，拒绝超级用户 | `src/internal/database/pg-connection.ts` | libs/core | done | |
| RLS 作用域：角色、声明、请求头、方法、路径、操作 | `src/internal/database/postgres/scope.ts` | libs/store | done | |
| 服务角色写入之前的权限试探 | `src/storage/database/pg.ts` | libs/store | done | 用保存点代替抛错回滚 |
| 被租户触发器跳过、还原或改写的对象写入返回 `AccessDenied` "Object write was rejected by a database trigger" 并回滚 | `src/storage/database/pg.ts`（`objectWriteRejected`、`assertStoredIdentity`） | libs/store | done | 每次插入、更新、归档、提升和删除标记都检查写入后的行 |
| 签名 URL 令牌（下载、上传、渲染），作用域与对象绑定 | `src/internal/auth/`、`src/storage/object.ts` | libs/token | done | 使用类型化的声明，而非任意签名元数据 |
| 租户级 URL 签名密钥（HS512、ES256）：轮换、备用与提升 | `src/internal/auth/jwks/` | libs/token、libs/store | done | 由 `libs/store/control` 同步变更；备用与退役密钥都可验证。提升时指定备用密钥的 ID，与上游的交换相同 |
| 在 `/.well-known/jwks.json` 公开 URL 签名密钥 | `src/app.ts`、`src/internal/database/tenant.ts` | apps/server | done | 公开非对称密钥（活动、备用与退役）的公钥部分；对称密钥从不列出 |
| S3 凭证：静态、带声明的租户级凭证、会话令牌 | `src/http/plugins/signature-v4.ts`、`src/storage/protocols/s3/credentials/` | apps/server、libs/store | done | |
| 管理 API 密钥 | `src/http/plugins/apikey.ts` | apps/server | done | |

### 1.5 存储桶

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 创建（公开、大小限制、MIME 类型、类型） | `src/http/routes/bucket/createBucket.ts` | libs/storage | done | |
| 获取、列举（搜索、排序、数量、偏移） | `getBucket.ts`、`getAllBuckets.ts` | libs/storage | done | |
| 更新 | `updateBucket.ts` | libs/storage | done | |
| 删除（必须为空） | `deleteBucket.ts` | libs/storage | done | |
| 清空（异步、有上限） | `emptyBucket.ts` | libs/storage、libs/jobs | done | |
| 按存储桶统计大小，支持版本过滤 | `get_size_by_bucket` | libs/store | done | `BucketService.GetBucketSizes` 与 `storage.get_size_by_bucket` |

### 1.6 对象

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 上传：原始请求体与 multipart 表单，upsert | `src/http/routes/object/createObject.ts`、`updateObject.ts`、`src/storage/uploader.ts` | libs/storage | done | |
| 上传时附带用户元数据 | 同上 | libs/storage | done | |
| 下载：认证、公开、签名 | `getObject.ts`、`getPublicObject.ts`、`getSignedObject.ts` | libs/storage | done | |
| Range、条件请求、`?download=` | `src/http/routes/object/`、`src/storage/renderer/` | libs/delivery | done | |
| 下载响应头：Cache-Control 指令（s-maxage、stale-while-revalidate、stale-if-error）、X-Robots-Tag、HTML 以纯文本返回 | `src/storage/renderer/renderer.ts`、`head.ts`、`cache-control.ts` | libs/delivery | done | |
| 信息 / HEAD（认证与公开） | `getObjectInfo.ts` | libs/storage | done | |
| 复制（可覆盖元数据，可跨存储桶） | `copyObject.ts` | libs/storage | done | |
| 移动 | `moveObject.ts` | libs/storage | done | |
| 删除、批量删除 | `deleteObject.ts`、`deleteObjects.ts` | libs/storage | done | |
| S3 后端：5 GiB 以内用 PutObject，超出则流式分片上传；批量删除并逐键报告结果；条件读取；预签名读取 | `src/storage/backend/s3/adapter.ts` | libs/backend | done | 在 RustFS 上测试 |
| 文件后端：原子写入、MD5 ETag、分片、防路径穿越 | `src/storage/backend/file.ts`、`secure-path.ts` | libs/backend | done | 响应头以 JSON 存于单个扩展属性；路径经由 `os.Root` |
| 延迟删除后端字节 | `src/storage/events/` | libs/jobs | done | 若某行重新引用该版本则跳过 |
| 签名 URL 与批量签名 URL | `getSignedURL.ts`、`getSignedURLs.ts` | libs/storage | done | |
| 签名上传 URL 及向其上传 | `getSignedUploadURL.ts`、`uploadSignedObject.ts` | libs/storage | done | INSERT 策略检查使用请求声明的内容类型、长度和用户元数据，对应上游的 `Content-Type`、`Content-Length` 和 `x-metadata` |

### 1.7 列举

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 按前缀、搜索、排序、数量、偏移列举 | `listObjects.ts`、`storage.search` | libs/storage、libs/store | done | `ObjectService.SearchObjects`；条目带相对名称，以及完整键下的对象 |
| 游标分页列举，带分隔符折叠 | `listObjectsV2.ts`、`storage.search_v2`、`list_objects_with_delimiter` | libs/listing、libs/store | done | 令牌、折叠与分页已在 libs/listing 中完成。与上游一样，桶以服务角色查找，桶的策略不会隐藏其中的对象；桶不存在时返回 404 |
| 按名称、`updated_at`、`created_at` 排序 | `search_by_timestamp` | libs/store | done | |
| 版本与删除标记过滤，由游标锁定 | `src/storage/object.ts` | libs/listing | done | |

### 1.8 版本控制

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 状态机 DISABLED → ENABLED ⇄ SUSPENDED | `migrations/tenant/0074-*`、`src/storage/storage.ts` | libs/core、libs/store | done | |
| 各状态下的版本化写入 | `src/storage/database/pg.ts` | libs/store | done | |
| 删除标记 | 同上 | libs/store | done | |
| 删除指定版本并提升 | 同上 | libs/store | done | |
| 功能闸门（租户功能、标准存储桶） | `src/storage/versioning/guards.ts` | libs/storage | done | |

### 1.9 生命周期

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 规则模型与校验，确定性的规则 ID | `src/storage/lifecycle/configuration.ts` | libs/lifecycle | done | |
| S3 XML 归一化与错误分类 | 同上 | libs/lifecycle | done | |
| 获取 / 设置 / 删除配置（REST 与 S3），代际 | `src/http/routes/bucket/lifecycle.ts`、S3 处理函数 | libs/storage | done | 数据库检查配置与代际同时设置、规则数为 1 到 1000、桶为标准桶；只有服务角色能写入或插入配置 |
| 截止时间、规则支配、删除批次、运行续传 | `src/storage/lifecycle/` | libs/lifecycle | done | 资格判定查询属于 libs/store |
| 执行器：认领、续传、批次 | `src/storage/lifecycle/executor.ts`、`src/storage/database/lifecycle.ts` | libs/storage、libs/store | done | |
| 调度器与租户分派 | `src/storage/events/lifecycle-rules/` | libs/jobs | done | |

### 1.10 S3 协议

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 路由，501 / 405 规则 | `src/http/routes/s3/` | apps/server | done | |
| ListBuckets、CreateBucket、DeleteBucket、HeadBucket、GetBucketLocation | `src/storage/protocols/s3/s3-handler.ts` | libs/storage | done | |
| Get / PutBucketVersioning | 同上 | libs/storage | done | |
| Get / Put / DeleteBucketLifecycleConfiguration | 同上 | libs/storage | done | |
| ListObjects（V1、V2） | 同上 | libs/storage | done | |
| GetObject、HeadObject、GetObjectAttributes、GetObjectTagging | 同上 | libs/storage | done | 标签返回空集合 |
| PutObject、POST 对象（策略） | 同上 | libs/storage | done | |
| CopyObject（条件、元数据指令） | 同上 | libs/storage | done | |
| DeleteObject、DeleteObjects | 同上 | libs/storage | done | |
| 分片：Create、UploadPart、UploadPartCopy、Complete、Abort、ListParts、ListMultipartUploads | 同上 | libs/storage | done | |
| XML 错误渲染 | `src/http/routes/s3/error-handler.ts` | libs/s3xml | done | |
| XML 响应文档、命名空间、`EncodingType=url` | `src/storage/protocols/s3/s3-handler.ts`、`src/http/plugins/xml.ts` | libs/s3xml | done | |
| XML 请求解析：DOCTYPE、实体、字符引用、嵌套深度、单一根元素 | `src/http/plugins/xml.ts` | libs/s3xml | done | |
| PutBucketVersioning 与 CompleteMultipartUpload 请求体校验 | `src/storage/protocols/s3/s3-handler.ts` | libs/s3xml | done | |

### 1.11 TUS

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| OPTIONS、POST（creation、creation-with-upload）、HEAD、PATCH、DELETE | `src/http/routes/tus/` | apps/server、libs/storage | done | 字节写入后端分片上传；不完整的分片暂存在尾部对象中，与 `@tus/s3-store` 相同 |
| 上传 ID 编码，元数据（`bucketName`、`objectName`、`contentType`、`cacheControl`、`metadata`） | 同上 | libs/tusproto | done | 上传 ID 只使用路径分隔符 |
| 协议头、CORS 头、协议错误 | `@tus/server` 2.4.7 | libs/tusproto | done | |
| 上传 URL 过期、分片大小 | `src/config.ts` | apps/server | done | 过期的上传在下次访问时被丢弃。一个请求内的分片按顺序上传，因此没有并发设置 |
| 延迟长度（creation-defer-length），每次写入都检查存储桶上限 | `@tus/server` 2.4.7、`src/http/routes/tus/index.ts` | apps/server、libs/storage | done | 上限为零时只接受空上传 |
| 请求体空闲超时 | `src/http/routes/tus/index.ts` | apps/server | done | 只计算等待客户端的时间，因此后端背压不会触发超时 |
| 使用 PostgreSQL 咨询锁加锁 | `src/http/routes/tus/` | libs/storage | done | 没有 S3 锁（见 §3） |
| 签名 TUS 上传 | 同上 | apps/server | done | |

### 1.12 图片变换

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 选项：宽、高、缩放方式、质量、格式、重心与偏移 | `src/storage/renderer/image.ts`、`src/http/schemas/transformations.ts` | libs/transform | done | |
| 限制（最小、最大尺寸，租户最大分辨率） | 同上 | libs/transform | done | |
| imgproxy URL 构造、表示 ETag、Accept 协商 | 同上 | libs/transform | done | |
| imgproxy 错误映射为公开消息 | 同上 | libs/transform | done | |
| 渲染：认证、公开、签名 | `src/http/routes/render/` | apps/server | done | 错误保留 imgproxy 映射后的状态码，而不是一律折叠为 400。带变换的签名 URL 指向渲染路由 |
| 渲染限流 | `src/http/plugins/rate-limiter.ts` | apps/server | done | 按租户、客户端与路径的进程内令牌桶，不用 Redis（见 §3） |

### 1.13 操作

| 分组 | 操作 ID | 状态 |
| :--- | :--- | :--- |
| 存储桶 | `storage.bucket.{create, get, list, update, delete, empty, get_lifecycle, put_lifecycle, delete_lifecycle}` | done |
| 对象 | `storage.object.{upload, upload_update, upload_signed, get_authenticated, get_public, get_signed, info_authenticated, info_public, list, list_v2, copy, move, delete, delete_many, sign, sign_many, sign_upload_url}` | done |
| 渲染 | `storage.render.{image_authenticated, image_public, image_sign}` | done |
| S3 | `storage.s3.bucket.{create, delete, get, head, list, get_location, get_versioning, put_versioning, get_lifecycle, put_lifecycle, delete_lifecycle}`、`storage.s3.object.{get, info, list, copy, delete, delete_many, get_attributes, get_tagging}`、`storage.s3.upload`、`storage.s3.upload.{create_multipart, part, part_copy, complete_multipart, abort_multipart, list_multipart, list_parts}` | done |
| TUS | `storage.tus.{options, upload.create, upload.get, upload.part, upload.delete}` | done |
| CDN | `storage.cdn.{purge_object_cache, purge_bucket_cache, purge_tenant_cache}` | done |
| Iceberg | `storage.iceberg.{config.get, namespace.*, table.*}` | done |
| 向量 | `storage.vector.{bucket.*, index.*, vectors.*}` | done |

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
| 请求上限 | `REQUEST_HARD_LIMITS_ENABLED` | `GSTOR_REQUEST_HARD_LIMITS_ENABLED` |
| TUS | `TUS_URL_PATH`、`TUS_PART_SIZE`、`TUS_URL_EXPIRY_MS`、`TUS_BODY_IDLE_TIMEOUT_MS`、`TUS_MAX_CONCURRENT_UPLOADS` | `GSTOR_TUS_*` |
| S3 协议 | `S3_PROTOCOL_ENABLED`、`S3_PROTOCOL_PREFIX`、`S3_PROTOCOL_ENFORCE_REGION`、`S3_PROTOCOL_ACCESS_KEY_ID` | `GSTOR_S3_*` |
| 后端 | `STORAGE_BACKEND`、`STORAGE_S3_*`、`STORAGE_FILE_BACKEND_PATH` | `GSTOR_BACKEND_*` |
| 版本控制与生命周期 | `STORAGE_VERSIONING_ENABLED`、`STORAGE_LIFECYCLE_*` | `GSTOR_LIFECYCLE_*` |
| 队列 | `PG_QUEUE_ENABLE`、`PG_QUEUE_WORKERS_ENABLE`、`PG_QUEUE_*` | `GSTOR_JOBS_*` |
| Webhook | `WEBHOOK_URL`、`WEBHOOK_API_KEY` | `GSTOR_WEBHOOK_*` |
| 图片变换 | `IMAGE_TRANSFORMATION_ENABLED`、`IMGPROXY_URL`、`IMAGE_TRANSFORMATION_LIMIT_*` | `GSTOR_TRANSFORM_*` |
| 限流 | `RATE_LIMITER_*` | `GSTOR_RATELIMIT_*` |
| CDN | `CDN_PURGE_ENDPOINT_URL`、`CDN_PURGE_ENDPOINT_KEY` | `GSTOR_CDN_*` |
| 遥测 | `LOG_LEVEL`、`OTEL_*`、`PROMETHEUS_METRICS_ENABLED` | `GSTOR_LOG_*`、`GSTOR_TELEMETRY_*` |
| Iceberg、向量 | `ICEBERG_*`、`VECTOR_*` | `GSTOR_ICEBERG_*`、`GSTOR_VECTOR_*` |

### 1.15 事件、任务与 Webhook

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| Webhook 事件与负载（`$version: v1`） | `src/storage/events/webhooks/` | libs/webhooks | done | `oldObject.metadata` 取被移动对象的元数据。`reqId` 为请求 ID，设置了 `server_request_id_header` 时取自该请求头，因此网关的 ID 会出现在这里；不发送上游的第二个字段 `sbReqId`（Supabase 网关的 `sb-request-id`） |
| Webhook 投递：Bearer 密钥、超时、指数退避重试 | 同上 | libs/webhooks、libs/jobs | done | |
| 对象管理删除、批量删除、删除某时间之前的全部对象 | `src/storage/events/` | libs/jobs | done | 每个版本一个任务而非批量消息；删除某时间之前的任务在最后一个事务中重新入队自身 |
| 删除孤儿字节前先备份 | 同上 | libs/jobs | done | 上游只在孤儿扫描中使用备份事件；副本写入 `__internal` 租户 |
| 死信处理与重放 | `src/internal/queue/` | libs/jobs | done | 死信即 River 的丢弃任务；重放会重置其尝试次数，并跳过其唯一任务已再次排队的死信 |
| 队列禁用时的同步回退 | `src/internal/queue/middleware.ts` | libs/jobs | done | 重新设计（见 §3）：队列不能禁用，因此没有同步路径。`jobs_enabled = false` 只是让 API 服务器不处理任务 |

### 1.16 CDN 清除

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 清除对象、存储桶、租户（及其变换结果） | `src/storage/cdn/cdn-cache-manager.ts`、`src/http/routes/cdn/` | libs/jobs、apps/server | done | |

### 1.17 管理 API

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 租户增删改查 | `src/http/routes/admin/tenants.ts` | apps/server | done | |
| JWKS 管理 | `src/http/routes/admin/jwks.ts` | apps/server | done | Bearer 验证密钥即租户的 `jwks` 字段，由 `UpdateTenant` 整体替换。URL 签名密钥支持列出、轮换，以及先创建备用密钥再提升 |
| S3 凭证增删改查（最多 50 个） | `src/http/routes/admin/s3.ts` | apps/server | done | |
| 孤儿对象扫描与删除 | `src/http/routes/admin/objects.ts`、`src/storage/scanner/` | libs/storage、apps/server | done | 按键顺序一次合并版本流与后端列举，取代上游的两遍扫描；NDJSON 带 `done` 与 `error` 事件 |
| 生命周期状态与控制 | `src/http/routes/admin/lifecycle.ts` | apps/server | done | `MaintenanceService.RunLifecycle` 最多唤醒 1000 个租户；单租户服务器同样提供。存储桶运行状态见 `GetBucketLifecycle` |
| 迁移：运行、重置、状态 | `src/http/routes/admin/migrations.ts` | apps/server | done | `MigrateTenants` 把过期租户排入 `tenant-migrations` 队列；进度即该队列的统计。重置已舍弃（见 §2） |
| 队列检查与死信重放 | `src/http/routes/admin/queue.ts` | apps/server | done | `GetQueueStats` 与 `ReplayDeadLetters`；一次重放最多移动 10 000 个任务，而非上游的节流轮次，因为 River 的每队列工作者数量已限制负载 |
| pprof | `src/http/routes/admin/pprof.ts` | apps/server | done | `net/http/pprof` |
| Iceberg 分片槽位回收 | `src/http/routes/admin/iceberg.ts` | apps/server, libs/jobs | done | `MaintenanceService.ReclaimIcebergShardSlots` 将一次运行加入队列，默认只演练；不再提供孤立目录相关路由，因为目录只存于租户数据库（§3） |

### 1.18 Iceberg 目录（第 5 阶段）

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 分析存储桶 | `src/storage/protocols/iceberg/` | libs/storage, libs/store | done | `storage.Iceberg`；目录、命名空间和表存于租户数据库；删除目录后由 `iceberg` 作业在上游删除其表 |
| REST 目录代理（配置、命名空间、表、提交） | `src/http/routes/iceberg/` | libs/backend, apps/server | done | `/iceberg/bucket` 与 `/iceberg/v1/{prefix}/…`，仅限 service 角色；以 SigV4 或 bearer 令牌访问上游 REST 目录；表的请求与响应体原样透传 |
| 配额（目录、命名空间、表） | 同上 | libs/storage | done | 按租户限制，零表示采用服务器的值（§3） |
| 分片预留与槽位回收 | `src/internal/sharding/` | libs/store/control, libs/storage, libs/jobs | done | 多租户服务器上按填满优先分配仓库槽位，单租户使用一个固定仓库；回收在 `iceberg` 队列上每批 100 条运行 |
| 经 S3 访问表数据（`--table-s3` 存储桶） | `src/http/plugins/iceberg.ts`、`src/storage/protocols/s3/` | apps/server | done | get、head、对象属性、put、分片上传（含分片列表）及（启用时的）delete 转到表所在的仓库存储桶；拒绝复制、版本控制与生命周期。需要 S3 后端 |

### 1.19 向量存储桶（第 5 阶段）

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| 向量存储桶与索引、配额 | `src/storage/protocols/vector/` | libs/vector、libs/storage、libs/store | done | 请求校验与限制在 libs/vector；用例在 `storage.Vectors`；元数据在租户数据库 |
| 写入、获取、列举、删除、查询向量；元数据过滤 | `src/http/routes/vector/` | apps/server | done | `POST /vector/<Operation>`，仅限 service 角色，通过 JWT 或以 `s3vectors` 服务签名的 S3 凭证；过滤条件转换为与上游相同的 SQL |
| 提供方：S3 Vectors、pgvector | `src/storage/protocols/vector/adapter/` | libs/backend、libs/store | done | S3 Vectors 走其 REST-JSON API，保留返回数字的原文；pgvector 位于租户数据库（§3） |
| 索引分片 | `src/internal/sharding/` | libs/store/control | done | 多租户服务器上的 S3 Vectors 在控制数据库中按“先填满”分配槽位；单租户使用一个固定分片 |

### 1.20 可观测性

| 功能 | 上游源码 | gstor 模块 | 状态 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| HTTP、数据库、缓存、上传、队列和生命周期指标 | `src/internal/monitoring/` | apps/server | done | 来自 otelhttp、otelpgx 与 otelriver 的 OpenTelemetry 语义约定指标名，外加 `gstor.lifecycle.*`，以及多租户服务器上的 `gstor.tenant_cache.*`（按条目类型与结果 `hit`/`miss`/`shared` 统计的查找、加载失败、失效次数与条目数）；上传按 HTTP 请求计量 |
| 追踪 | 同上 | apps/server | done | OTLP/HTTP、W3C 追踪上下文；span 带有请求 ID 与租户 ID |
| 健康检查 | `src/http/routes/health/` | apps/server | done | |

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
| 以 anon key 作为 S3 会话令牌请求的签名密钥 | 兼容旧客户端 |
| 把租户迁移重置到指定迁移（`/migrations/reset/fleet`） | gstor 每个版本只有一个模式版本，没有可回退的目标 |

## 3. 重新设计的行为

| 领域 | 上游 | gstor |
| :--- | :--- | :--- |
| 管理 API | Fastify JSON 路由；错误以 `400` 返回，真实状态放在响应体中 | Protobuf / Connect，经 Vanguard 提供 REST；使用真实的 HTTP 状态 |
| 对象数据平面 | Fastify 路由中元数据与字节混在一起 | 字节用普通 `net/http` 处理函数；元数据操作放在管理 API |
| 队列 | pg-boss 或 SQS | 只用 PostgreSQL 上的 River |
| 任务投递 | 在变更之后产生；队列禁用时在进程内处理（`allowSync`） | 始终排队：在变更的事务中写入租户发件箱，再中继到 River，因此任务不会丢失，也不会为回滚的变更运行 |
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
| Iceberg 目录登记 | 多租户：目录、命名空间与表登记在控制数据库（`iceberg_catalogs`、`iceberg_namespaces`、`iceberg_tables`，按租户区分），与分片目录同库，并有清理孤立资源的管理路由；单租户：存于租户数据库 | 始终存于租户数据库，登记与存储桶在同一事务中变更，不会留下需要查找的孤立资源。表位置只在租户内唯一，因此 `CreateTable` 拒绝客户端指定的 `location`，返回 `400 InvalidRequest`，由目录服务分配位置 |
| Iceberg 配额 | 单租户使用服务器限制（`ICEBERG_MAX_*`）；多租户使用租户自己的限制，为零时不允许创建 | 相同，只是租户限制为零时采用服务器的值 |
| Iceberg 列表 | 偏移分页 | 按名称的键集分页，返回 `next-page-token` |
| Iceberg 分片回收 | `POST /tenants/iceberg/reclaim-shard-slots`，一次同步扫描 | `ReclaimIcebergShardSlots` 将作业加入队列；每个作业检查 100 条预留并排入下一个 |
| 分片上传进度 | `upload_signature` 保存加密的进度，用于检测篡改 | 分片上传表对租户角色不可写，不需要签名；进度在事务中累加并检查 |
| pgvector 存储 | 多租户：表位于每个租户数据库，在元数据事务中写入。单租户：在 `VECTOR_DATABASE_URL` 所在服务器上创建独立的 `storage_vectors` 数据库，不在元数据事务内；该服务器默认使用 OrioleDB 时，此库也设为 OrioleDB | 两种模式下，表都位于每个租户数据库的 `storage_vectors` 模式中，在索引元数据的事务里创建；扩展可位于任意模式（如 `extensions`），其类型与操作符以该模式限定；不支持 OrioleDB；`vector_provider` 默认为 `pgvector` |
| 向量存储桶名称 | 从不校验 | 3 到 63 个 `[a-z0-9-]` 字符，与索引名规则一致 |
| 不存在的向量资源 | 对未知存储桶，`DeleteVectorBucket` 成功、`ListIndexes` 返回空；消息为 `resource "<name>" not found` | 两者都返回 `404 NotFoundException`；消息写明资源：`vector bucket "<name>" not found` |
| 向量维度 | 只有后端检查向量长度 | `PutVectors` 与 `QueryVectors` 按索引检查，返回 `400 InvalidParameter` |
| 向量错误 | Fastify 错误体，含 `statusCode` 与 `error` | gstor 的 JSON 错误体，与其他非 S3 路由一致 |
| 分片预留 | 过期的待定预留会被再次返回 | 过期预留会被替换，其槽位空出 |
| 无法解码的生命周期 continuation | 运行失败并带退避重试，保留 continuation | 丢弃 continuation 并从头运行；评估是幂等的，因此是安全的 |
| 无请求体的 REST 调用 | 在不需要请求体的路由上（如清空或删除存储桶）接受空 JSON 请求体 | 所有 REST `POST` 都把空请求体当作 `{}`；空的 `PUT` 或 `PATCH` 请求体会被拒绝，因为它会写入零值 |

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
| 校验 S3 请求体摘要 | 在 PutObject、UploadPart、DeleteObjects、CompleteMultipartUpload 和 PutBucketLifecycleConfiguration 上，边接收请求体边校验 `Content-MD5` 与 `x-amz-checksum-{crc32,crc32c,crc64nvme,sha1,sha256}`（请求头或 aws-chunked 尾部字段）。不匹配时在写入完成前以 `BadDigest` 拒绝请求；格式错误的 `Content-MD5` 返回 `InvalidDigest`。上游对这些都不校验。校验和不保存，也不返回 |
