# gstor 架构蓝图

> [English](architecture.md) | 简体中文

> 相关：[领域模型](domain.zh-CN.md) · [功能对齐](parity.zh-CN.md) · [开发](development.zh-CN.md) · [测试](testing.zh-CN.md) · [路线图](roadmap.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

本文描述 gstor 的系统设计。行为正确的地方，它遵循 Supabase Storage **v1.106.5**；在 Go 和全新模式能带来更清晰设计的地方，它另行设计。每一处偏离都记录在[功能对齐 §3](parity.zh-CN.md#3-重新设计的行为)。上游路径相对于 `~/Code/frameworks/supabase-storage`。

---

## 1. 定位与原则

### 1.1 目标
- **Supabase Storage v1.106.5 的全部当前功能**：
  - 存储桶与对象；
  - 签名 URL；
  - 版本控制与非当前版本生命周期；
  - S3 协议；
  - TUS 断点续传；
  - 图片变换；
  - Webhook；
  - CDN 清除；
  - 管理操作；
  - 单租户与多租户部署；
  - Iceberg 目录与向量存储桶。
- **PostgreSQL 行级安全（RLS）是授权模型。**
  - 存储桶与对象行存放在租户数据库中。
  - 请求以调用者的角色和 JWT 声明运行，由租户自己的 RLS 策略决定访问权限。
- **全程流式。**
  - 对象字节从请求体直接流向后端，不在内存中保留。
  - 下载以同样方式代理。
- **单一静态二进制。** 不用 CGO，不需要 Node 运行时。图片处理通过 HTTP 交给 imgproxy。

### 1.2 非目标
- **上游的向后兼容。** gstor 移植的是 v1.106.5 *当前* 的工作方式。备用环境变量名、已被取代的迁移、已弃用的列和队列模式升级迁移都不包括在内（见[功能对齐 §2](parity.zh-CN.md#2-舍弃的遗留行为)）。
- **与 Supabase Storage HTTP API 兼容。**
  - 管理 API 是 gstor 自己的设计：Protobuf / Connect，并通过 Vanguard 提供 REST。
  - S3 与 TUS 接口保持线协议兼容，因为它们是拥有大量客户端的公开协议。
- **SQS 作为队列后端。** 任务运行在 PostgreSQL 上的 River 中。
- **Node 特有的运维机制**：基于事件循环利用率的性能剖析，以及用于连接池定量的 ECS/EKS 集群发现。由 Go 运行时和显式的连接池上限取代。

### 1.3 工程原则
- 自底向上构建：先纯库（见[路线图](roadmap.zh-CN.md)），再领域核心、基础设施，最后是服务器。
- 带着测试移植行为。每个移植的用例都注明其上游测试。
- 把安全敏感的逻辑放在小而测试详尽的库中：SigV4、POST 策略、JWT、路径校验、RLS 作用域。
- 避免隐藏的全局状态。配置在 `apps/server` 中加载一次，再向下传递。

### 1.4 许可证
gstor 使用 Apache-2.0 许可证，与 Supabase Storage 相同。NOTICE 中注明上游项目，并声明 gstor 与 Supabase 无隶属关系。

## 2. 技术选型

| 关注点 | 选择 | 说明 |
| :--- | :--- | :--- |
| 语言 | Go 1.27，`CGO_ENABLED=0` | |
| HTTP | 使用路由模式的 `net/http` | 数据平面、S3、TUS 和渲染用普通处理函数 |
| 管理 API | Protobuf（edition 2023）+ Connect，经 Vanguard 提供 REST | 存储桶、签名、生命周期、管理 |
| 数据库 | PostgreSQL 15+，通过 pgx v5；手写 SQL | 每张租户表都启用 RLS |
| 迁移 | 由 `libs/store/schema` 生成的版本化 SQL | 一个基线；不重放上游的 82 个迁移 |
| 任务 | River | Webhook、延迟删除、生命周期、CDN 清除、租户迁移 |
| 对象后端 | AWS SDK for Go v2（兼容 S3）、本地文件系统 | |
| JWT | `golang-jwt/jwt/v5` + JWKS | HS256/384/512、RS*、ES*、EdDSA |
| 图片变换 | 通过 HTTP 调用 imgproxy | |
| 配置 | Cobra + koanf，`GSTOR_*` 环境变量，可选 YAML 文件 | |
| ID | gstor 创建的行使用 UUIDv7 | 对象版本同样如此 |
| 遥测 | OpenTelemetry（追踪、指标）、`log/slog` | 服务器内置 Prometheus 导出器 |
| 构建 | Nx 加本地 `tools/nx-go` 插件、mise | |

## 3. 仓库结构

### 3.1 目录结构

```text
apps/
  server/          组装、配置、HTTP 与 Connect 处理函数、工作进程
libs/
  sigv4/           AWS SigV4：请求头/查询串/POST 策略校验、分块负载           （纯）
  naming/          存储桶与键校验、路径辅助函数、后端键布局                   （纯）
  media/           大小限制解析、MIME 允许列表、内容类型规则                  （纯）
  delivery/        Range、条件请求、Cache-Control、Content-Disposition       （纯）
  listing/         列举游标、前缀/分隔符折叠                                  （纯）
  lifecycle/       生命周期规则模型、校验、S3 XML 归一化、截止时间            （纯）
  transform/       imgproxy 选项、限制与 URL 构造                             （纯）
  tusproto/        TUS 请求头、上传元数据、上传 ID                            （纯）
  s3xml/           S3 XML 请求与响应类型、S3 错误码                           （纯）
  token/           JWT 校验、JWKS、签名 URL 令牌                              （纯）
  core/            实体、错误、操作、仓储与后端接口
  storage/         服务：上传、下载、复制、移动、删除、版本控制、生命周期执行器
  store/           PostgreSQL：模式、查询、RLS 作用域、租户注册表、迁移
  vector/          向量请求校验、限制、元数据过滤                             （纯）
  backend/         对象后端：s3、file；S3 Vectors 引擎
  jobs/            River 队列与工作者
  webhooks/        Webhook 投递
  proto/           Protobuf 契约与生成代码
  dockertest/      测试容器（仅测试使用）
tools/
  nx-go/           推断 Go 项目的 Nx 插件
```

`libs/vector`（纯库）校验向量请求，并把元数据过滤条件转换为 SQL。`storage.Vectors` 实现向量存储桶用例；pgvector 引擎在 `store` 中，S3 Vectors 引擎在 `backend` 中，分片目录在 `store/control` 中。`storage.Iceberg` 基于 `core.IcebergCatalog` 实现分析存储桶用例，`backend` 以 Iceberg REST 目录客户端实现该接口；仓库槽位与向量索引一样分片。

### 3.2 依赖方向

```text
apps/server ──► storage ──► core ──► 纯库
     │             │
     ├──► store ───┤（实现 core 接口）
     ├──► backend ─┘
     ├──► jobs、webhooks
     └──► proto
```

- **纯库**只导入标准库和彼此。它们不做 I/O，也不读时钟，只使用传入的 `now`。
- `core` 定义实体以及由 `store` 和 `backend` 实现的接口，只导入纯库。
- `storage` 承载用例。它依赖 `core` 的接口，从不直接依赖 `store` 或 `backend`。
- `store`、`backend`、`jobs` 和 `webhooks` 属于基础设施，导入 `core` 和纯库。
- 只有 `apps/server` 负责把实现组装起来。
- `dockertest` 只被测试、`libs/store/pgtest` 和 `libs/backend/s3test` 导入。

`.golangci.yml` 中的 depguard 强制执行这些规则。

## 4. API 接口

一个服务器进程在公共端口上提供多个接口，另在单独的端口上提供管理接口。

| 接口 | 路径 | 协议 | 处理方式 |
| :--- | :--- | :--- | :--- |
| 管理 | `/gstor.*`（Connect）与 `/v1/...`（经 Vanguard 的 REST） | Protobuf / JSON | Connect |
| 对象数据平面 | `/v1/objects/{bucket}/{key...}` 及其签名/公开变体 | 原始字节、multipart 表单 | `net/http` |
| 渲染 | `/v1/render/...` | 原始字节 | `net/http` |
| S3 | `/s3/...`（前缀可配置） | S3 REST + XML，SigV4 | `net/http` |
| TUS | `/upload/resumable/...` | TUS 1.0.0 | `net/http` |
| 向量 | `/vector/<Operation>` | JSON，JWT 或 SigV4 | `net/http` |
| Iceberg | `/iceberg/bucket`、`/iceberg/v1/{prefix}/...` | Iceberg REST 目录 JSON | `net/http` |
| 管理后台 | 管理端口 | Connect + REST、NDJSON | Connect、`net/http`（见 §4.6） |
| 健康检查与指标 | `/healthz`、`/metrics` | | `net/http` |

REST 请求体中出现 API 未定义的字段时返回 400，而不是被静默丢弃。Connect 客户端仍保持 protobuf 对未知字段的通常容忍。

### 4.1 管理 API
- 覆盖存储桶（创建、获取、列举、更新、删除、清空）、生命周期配置、对象元数据（信息、列举、搜索、复制、移动、批量删除）和签名（签名下载 URL、签名上传 URL）。
- 采用 AIP 风格的资源，每个请求都经过 protovalidate 校验。
- 错误携带 gstor 错误码、与之匹配的 HTTP 状态和详情。状态码从不像上游那样被挪用（返回 `400`，真实状态放在响应体中）。

### 4.2 对象数据平面
- **上传**：
  - `POST` 创建对象；带 upsert 的 `PUT` 覆盖对象。
  - 接受原始请求体或 `multipart/form-data` 文件字段，附带 `Cache-Control`、`Content-Type` 和用户元数据。
  - 在写入第一个字节之前检查大小与 MIME 限制。
- **下载**：分为认证、公开存储桶和签名令牌三种变体。支持 Range、`If-None-Match`、`If-Modified-Since`，以及用于 Content-Disposition 的 `?download=`。
- **签名上传**：签名上传令牌授权对一个键执行一次 `PUT`。

### 4.3 S3 协议
- 支持存储桶与对象操作、分片上传、ListObjects（V1、V2）、ListMultipartUploads、版本控制和生命周期配置。
- 不支持的操作返回 `NotImplemented`（501），不支持的方法返回 405。
- 身份验证采用 SigV4，有四种形式：Authorization 请求头、预签名查询串、POST 策略表单、流式分块负载（`libs/sigv4`）。
- 凭证来自三种来源之一：
  - 单租户的静态密钥对；
  - 控制数据库中的租户级凭证，每个凭证携带它所代表的 JWT 声明；
  - 会话令牌：访问密钥是租户 ID，会话令牌是用户 JWT。

### 4.4 TUS
- 实现 TUS 1.0.0，包括 creation、creation-with-upload、creation-defer-length、termination 和 expiration 扩展。
- 上传 ID 编码了租户、存储桶、键和版本。
- 上传存储为后端分片上传。PostgreSQL 咨询锁使同一上传上的 PATCH 请求串行执行。

### 4.5 渲染
- 图片变换按租户启用。
- 服务器像下载一样对对象授权，然后让 imgproxy 通过一个短期内部 URL 按变换选项抓取对象。
- 进程内令牌桶按租户、客户端地址与路径限制渲染速率。只有配置了 imgproxy URL 时才挂载渲染路由。

### 4.6 管理后台
- 管理端口要求提供某个管理 API 密钥，可放在 `apikey` 头或 Bearer 令牌中。
- 租户服务（租户、S3 凭证、签名密钥、迁移）是 Connect，并经 Vanguard 提供 REST，仅在多租户服务器上提供。
- 维护服务在所有服务器上提供：
  - `GetQueueStats` 统计每个队列的可运行、已调度、运行中、待重试任务数及其死信（被丢弃的任务）数；
  - `ReplayDeadLetters` 把某队列最多 10 000 条死信重新置为可运行并重置尝试次数，其唯一任务已再次排队的死信保持不变；
  - `RunLifecycle` 唤醒最多 1000 个租户的生命周期调度；
  - `MigrateTenants` 为每个过期租户排入一个 `TenantMigrate` 任务（仅多租户）。
- 孤儿扫描是普通的 `net/http` 处理器，因为它以流式输出：
  - `GET /v1/tenants/{tenant}/buckets/{bucket}/orphan-objects?before=` 报告孤儿；
  - 对同一路径的 `DELETE`，请求体为 `{"rows", "bytes", "before"}`，用于删除孤儿。
  - 孤儿行是指其字节在后端缺失的版本；孤儿字节是指没有任何版本引用的后端键。只统计早于 `before`（默认一小时前）的孤儿，因此进行中的写入不受影响。
  - 扫描按后端键顺序合并两个流：在一个只读事务中读取的存储桶版本，以及后端列举结果。可恢复上传的中间产物会被跳过。
  - 响应为 NDJSON：每批最多 1000 个孤儿输出一行 `data`，每 10 秒输出一行 `ping`，最后是 `done`；若扫描在流开始后失败，则输出 `error`。
  - 删除孤儿行会移除这些版本（并提升剩余的最新版本）。删除孤儿字节会排入一个 `ObjectBackup` 任务，先把字节复制到 `__internal` 租户，再删除原件。

## 5. 授权

### 5.1 调用者
- **JWT 持有者**：
  - 按令牌的 `kid` 从租户的 JWKS 中选择密钥，否则使用租户的共享密钥。
  - 令牌的 `role` 声明决定 PostgreSQL 角色，缺省时为 `anon`。
  - 角色 `none` 会被拒绝。在多租户模式下，数据库超级用户也会被拒绝。
- **签名 URL 令牌**：用租户的 URL 签名密钥（HS512 或 ES256）签名的 JWT，指明对象、操作和过期时间。不扮演任何数据库角色，仅凭令牌本身判断访问权限。
- **S3 凭证**：见 §4.3。凭证或会话附带的声明成为请求的角色和声明。
- **管理 API 密钥**：仅用于管理端口上的管理端点。

### 5.2 RLS 作用域
每个涉及租户元数据的请求都在一个事务中运行。事务的第一条语句设置下列事务本地设置：

| 设置 | 值 |
| :--- | :--- |
| `role` | 来自声明的角色 |
| `request.jwt.claims` | 完整声明的 JSON |
| `request.jwt.claim.role`、`request.jwt.claim.sub` | 便捷副本 |
| `request.headers`、`request.method`、`request.path` | HTTP 请求信息 |
| `storage.operation` | 操作 ID，例如 `storage.object.upload` |
| `statement_timeout` | 来自配置 |

租户策略可以使用 SQL 辅助函数 `storage.foldername`、`storage.filename`、`storage.extension`、`storage.operation()`、`storage.allow_only_operation` 和 `storage.allow_any_operation`（见[领域模型 §6](domain.zh-CN.md#6-命名与路径规则)）。

### 5.3 通过服务角色写入
- 读取和列举以调用者身份运行，因此由 RLS 的 SELECT 策略过滤行。
- 写操作先以调用者身份*试探*：它在一个总会回滚的保存点中运行，这样由 RLS 的 INSERT、UPDATE 和 DELETE 策略做出判断。真正的写入随后以服务角色执行。
- 调用者与服务角色共享同一个事务：存储层按语句切换 `role`。以调用者身份执行的写入从不使用 `RETURNING`；行由服务角色读回，因此允许写入但不允许读取的策略不会使其失败。
- 批量和内部工作始终使用服务作用域：生命周期运行、延迟删除、孤儿扫描。

## 6. 存储

### 6.1 租户数据库
`storage` 模式包含：
- `buckets`、`objects`、`s3_multipart_uploads` 和 `s3_multipart_uploads_parts`；
- `job_outbox`，即 §9 的事务性发件箱；
- `bucket_lifecycle_states`，即每个存储桶的生命周期调度与进度（§8）；
- 分析存储桶、Iceberg 命名空间与表、向量相关的表。

[domain.zh-CN.md](domain.zh-CN.md) 描述了每张表。保护性触发器保留在数据库中：
- 在 API 作用域之外，禁止对 buckets 或 objects 执行语句级 DELETE。
- 强制执行版本控制状态转换。
- 生命周期列只允许服务角色写入。
- 生命周期批次进行中时不能删除存储桶。

这些措施即使面对租户用户的直接 SQL 也能保护数据。

### 6.2 控制数据库（多租户）
控制数据库包含：
- 租户，附带加密的密钥和功能限制；
- 租户级 S3 凭证；
- 租户级 JWKS；
- 生命周期的租户调度；
- Iceberg 仓库与向量索引的分片表；
- River 任务表。

租户、凭证和密钥的变更会发出 `NOTIFY`，所有服务器随之使其缓存失效。

### 6.3 迁移
- 租户模式和控制模式各有一套迁移，分别由 `libs/store/schema` 和 `libs/store/control/schema` 生成。
- 租户数据库在会话级咨询锁下迁移，有三种策略：
  - `on_request`：租户首次被使用时迁移；
  - `progressive`：见到租户时将其入队；
  - `full_fleet`：此外还在后台遍历所有租户。
- 租户行记录迁移版本和状态。
- 管理端的 `MigrateTenants` 调用则把过期租户排入 `tenant-migrations` 队列，由所有实例的工作者共同处理。

### 6.4 列举
- 列举在 `(bucket_id, name COLLATE "C")` 上做跳跃扫描，即时推导公共前缀，没有前缀表。
- 同一个 SQL 函数同时服务于管理 API 的列举、S3 ListObjects（V1 与 V2）。
- 搜索列举（`objects:search`）列出一个文件夹，按偏移分页，借助 `(bucket_id, lower(name) COLLATE "C")` 上的索引不区分大小写地匹配名称。它每一页都折叠整个文件夹，因此适合小文件夹；大文件夹应使用游标分页列举。

## 7. 后端
```go
type Backend interface {
    Get(ctx, key, version string, r *Range) (*Reader, error)
    Put(ctx, key, version string, body io.Reader, meta PutMeta) (ObjectInfo, error)
    Head(ctx, key, version string) (ObjectInfo, error)
    Copy(ctx, src, dst Location, cond Conditions) (ObjectInfo, error)
    Delete(ctx, keys ...Location) error
    // 分片：Create、UploadPart、UploadPartCopy、Complete、Abort
    // 为 imgproxy 内部抓取生成预签名
}
```
- 后端键布局为 `<tenant>/<bucket>/<key>/<version>`。
- S3 后端对流式请求体使用分片上传，分片大小和并发度可配置。
- 文件后端把对象的响应头以 JSON 形式存放在其文件的 `user.gstor.meta` 扩展属性中，使数据和响应头只需一次同步即可一起持久化。它以原子方式写入，并拒绝逃出根目录的路径。其目录必须位于支持用户扩展属性的文件系统上（ext4、XFS、btrfs、ZFS、APFS），服务器在启动时检查这一点。

## 8. 版本控制与生命周期
- 版本控制在 `objects` 表之上遵循 S3 语义（见[领域模型 §4](domain.zh-CN.md#4-版本控制)）。
- **生命周期执行**：
  - 存储桶的规则或版本控制状态一旦改变，触发器就让它到期。
  - 一次运行通过租约认领存储桶的状态行，按归档顺序、以有界分页、依据其快照时间遍历非当前版本。
  - 每个删除批次在同一个事务中删除其行、经由发件箱为其字节排入 `ObjectDelete` 任务，并保存续传状态。因此崩溃的运行不会丢失任何东西：其认领过期后，下一次运行从保存的游标继续。
  - 运行达到时间预算时让出，几秒后由新任务继续。规则已改变的运行从头开始。
- 调度在 `lifecycle` 队列上进行：
  - `LifecycleTenantWake` 为租户的每个到期存储桶启动一个 `LifecycleBucketRun`，并为租户下一个到期的存储桶安排一次唤醒。生命周期变更通过发件箱排入唤醒。
  - 完成的存储桶运行会为其下次运行安排唤醒。
  - 周期性的 `LifecycleScan` 唤醒所有租户（`lifecycle_scan_interval`，默认一小时），因此丢失的唤醒最多把运行推迟一次扫描。

## 9. 任务与事件

| 队列 | 任务 | 用途 |
| :--- | :--- | :--- |
| `webhooks` | `Webhook` | 把对象事件 POST 到配置的 URL，按指数退避重试 |
| `object-delete` | `ObjectDelete`、`ObjectDeleteAllBefore`、`ObjectBackup` | 元数据变更后删除后端字节；删除孤儿字节前先把它们备份到 `__internal/<tenant>/<bucket>/<key>/<version>`（见 §4.6） |
| `lifecycle` | `LifecycleScan`、`LifecycleTenantWake`、`LifecycleBucketRun` | 见 §8 |
| `cdn-purge` | `PurgeCdnCache` | 调用 CDN 清除端点 |
| `tenant-migrations` | `TenantMigrate` | 迁移租户数据库（见 §6.3、§4.6） |
| `jwks` | `CreateSigningKey`、`RollSigningKey` | URL 签名密钥管理 |
| `iceberg` | `IcebergCatalogDelete`、`IcebergReclaimShardSlots` | 在上游删除已删除分析存储桶的表；回收表已不存在的仓库槽位，每个作业处理 100 条预留 |

- 必须跟随元数据变更的任务，与该变更在同一事务中插入租户的 `storage.job_outbox`。一个中继把发件箱的行移入控制数据库中的 River 并删除它们，因此尽管两者位于不同数据库，任务存在当且仅当其变更已提交。投递至少一次：插入 River 之后失败的中继事务会再次交出这些行，因此每个工作者都是幂等的。
- 租户可以禁用选定的事件类型（`disable_events`），从而屏蔽相应的 Webhook。
- **Webhook 事件**：`ObjectCreated:Put`、`ObjectCreated:Post`、`ObjectCreated:Copy`、`ObjectCreated:Move`、`ObjectRemoved:Delete`、`ObjectRemoved:Move`、`ObjectPromoted:Delete` 和 `ObjectPromoted:Move`。

## 10. 租户
- **单租户**：一个租户数据库。密钥、S3 凭证和功能开关都来自配置。
- **多租户**：
  - 用配置的正则表达式从转发的主机名中解析出租户。
  - 租户配置从控制数据库加载，用加密密钥解密后缓存。
  - 每个租户有自己的 pgx 连接池，按租户的上限定量。空闲连接池会被关闭。
- 按租户控制的功能：图片变换、S3 协议、CDN 清除、对象版本控制、Iceberg 目录、向量存储桶。

## 11. 部署与配置

### 11.1 角色
`gstor serve` 运行 API，并在工作者未被禁用时同时运行工作者；`gstor worker` 只运行工作者；`gstor migrate` 执行模式迁移；`gstor health` 请求本机服务器的 `/healthz`，供容器健康检查使用。

### 11.2 配置
- 配置从 `GSTOR_*` 环境变量和可选的 YAML 文件读取。每个设置只有一个名字，没有备用别名。
- 分组：服务器、租户、数据库、认证、上传、TUS、S3 协议、后端、图片变换、限流、CDN、生命周期、队列、Webhook、向量、Iceberg、遥测。
- [功能对齐 §1.14](parity.zh-CN.md#114-配置) 给出了上游变量到 gstor 设置的映射。

### 11.3 制品
- `apps/server/Dockerfile` 构建静态二进制（`CGO_ENABLED=0`），放入 distroless 的非 root 镜像，支持 `linux/amd64` 与 `linux/arm64`。须在仓库根目录构建；CI 在每次变更时构建它。
- `deploy/compose/compose.yaml` 运行单租户服务器，带 PostgreSQL（pgvector）、作为 S3 后端的 RustFS 和 imgproxy。一次性的 `migrate` 服务在 `serve` 启动前迁移数据库。其中的密钥仅为示例。

## 12. 安全与可观测性
- 存放在控制数据库中的密钥用配置的密钥以 AES-GCM 加密：租户 JWT 密钥、服务密钥、数据库 URL、S3 秘密密钥和 JWK。
- 每个请求都有请求 ID，传播到日志、追踪和 Webhook 负载中。
- 指标覆盖 HTTP 请求、数据库查询与连接池、队列任务和生命周期结果，以 Prometheus 格式在管理端口的 `/metrics` 提供，无需管理 API 密钥。租户 ID 绝不作为指标属性。
- 设置 `telemetry_otlp_endpoint` 时，追踪通过 OTLP/HTTP 导出，按 `telemetry_trace_sample_ratio` 采样，并遵循 W3C 追踪上下文。请求 span 带有请求 ID 与租户 ID。
- `net/http/pprof` 在管理端口上提供。
