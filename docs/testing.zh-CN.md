# gstor 测试

> [English](testing.md) | 简体中文

> 相关：[架构](architecture.zh-CN.md) · [领域模型](domain.zh-CN.md) · [功能对齐](parity.zh-CN.md) · [开发](development.zh-CN.md) · [路线图](roadmap.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

---

## 1. 测试分层

| 层 | 范围 | 依赖 | 运行条件 |
| :--- | :--- | :--- | :--- |
| 单元 | 纯库，使用替身的领域服务 | 无 | 始终 |
| 存储 | SQL 模式、RLS 策略、查询、版本化写入、列举函数 | PostgreSQL 容器 | 设置 `-short` 或无 Docker 时跳过 |
| 后端 | S3 与文件后端 | RustFS 容器、临时目录 | 设置 `-short` 或无 Docker 时跳过 |
| 服务器 | 端到端的 HTTP、S3、TUS 与 Connect 处理函数 | PostgreSQL、RustFS、imgproxy 容器 | 设置 `-short` 或无 Docker 时跳过 |
| 协议一致性 | 使用默认选项的 AWS SDK for Go v2 及其传输管理器，以及 TUS 1.0 客户端，测试以 RustFS 为后端的服务器（`apps/server/internal/app` 中的 `TestConformance*`） | PostgreSQL、RustFS 容器 | 使用 `-short` 或无 Docker 时跳过 |

- 单元测试采用表驱动，并且是封闭的。
- 时间以 `now` 参数传入；没有测试靠休眠等待时钟。

## 2. 移植上游测试
- 上游测试位于 `src/test/*.test.ts`，以及源码旁的 `*.test.ts`。
- 移植一个用例时：
  - 在注释或 `testdata` 条目中记录出处，例如 `// source: src/test/s3-protocol.test.ts:1450`；
  - 保留其预期结果，除非该行为被重新设计（见[功能对齐 §3](parity.zh-CN.md#3-重新设计的行为)）或该上游缺陷不被复现（见[功能对齐 §4](parity.zh-CN.md#4-不复现的上游缺陷)）；这时测试中要注明。
- 测试遗留行为的用例（见[功能对齐 §2](parity.zh-CN.md#2-舍弃的遗留行为)）不移植。
- 有公开规范参考向量时优先使用。`libs/sigv4` 使用 AWS SigV4 的示例（GET、预签名 URL、流式上传）。

### 2.1 已移植的测试套件

| 上游套件 | gstor 测试 |
| :--- | :--- |
| `s3-protocol.test.ts`、`s3-object-versioning.test.ts` | `apps/server/internal/app/s3proto_test.go`、`libs/s3xml`、`libs/sigv4` |
| `s3-backend-encoding.test.ts` | `libs/backend/backend_test.go` |
| `object.test.ts` | `apps/server/internal/app/objects_test.go`、`objects_rest_test.go`、`libs/storage`、`libs/store/search_test.go`、`libs/media` |
| `object-list-v2.test.ts` | `libs/listing/listing_test.go` |
| `object-versioning-writes.test.ts`、`-copies`、`-moves` | `apps/server/internal/app/versioning_test.go`、`libs/store/versioning_test.go` |
| `object-versioning-rls.test.ts` | `apps/server/internal/app/versioning_rls_test.go` |
| `object-versioning-bucket-status.test.ts` | `libs/storage/storage_test.go`、`libs/store/buckets_test.go` |
| `object-write-denied-by-trigger.test.ts` | `apps/server/internal/app/trigger_test.go` |
| `object-delete-commit.test.ts` | `apps/server/internal/app/delete_commit_test.go` |
| `rls.test.ts` | `apps/server/internal/app/rls_test.go` |
| `jwt-role.test.ts` | `apps/server/internal/app/jwt_role_test.go` |
| `database-protection.test.ts`、`search-filters.test.ts` | `libs/store/store_test.go`、`buckets_test.go`、`iceberg_test.go` |
| `bucket.test.ts` | `apps/server/internal/app/buckets_test.go` |
| `bucket-lifecycle.test.ts`、`bucket-lifecycle-rest.test.ts`、`bucket-lifecycle-configuration.test.ts` | `apps/server/internal/app/lifecycle_rest_test.go` |
| `noncurrent-lifecycle-executor.test.ts` | `apps/server/internal/app/lifecycle_test.go` |
| `uploader.test.ts`（流式大小限制） | `apps/server/internal/app/uploads_test.go` |
| `tus.test.ts`、`tus-timeout.test.ts` | `apps/server/internal/app/tus_cases_test.go`、`libs/storage/resumable_test.go` |
| `render-routes.test.ts` | `apps/server/internal/app/render_cases_test.go` |
| `webhooks.test.ts` | `apps/server/internal/app/webhooks_test.go` |
| `cdn.test.ts`、`x-forwarded-host.test.ts`、`admin-orphan-objects.test.ts`、`well-known-jwks.test.ts` | `apps/server/internal/app/app_test.go` |
| `scanner.test.ts` | `libs/storage/orphans_test.go` |
| `tenant.test.ts`、`tenant-s3-credentials.test.ts` | `apps/server/internal/app/tenant_admin_test.go`、`libs/store/control` |
| `tenant-jwks.test.ts` | `apps/server/internal/app/app_test.go`、`libs/store/control/control_test.go` |
| `sharding.test.ts` | `libs/store/control/shards_test.go` |
| `iceberg.test.ts`、`iceberg-s3.test.ts` | `apps/server/internal/app/iceberg_test.go`、`libs/storage/iceberg_test.go`、`libs/store/iceberg_test.go` |
| `iceberg-reclaim-shard-slots.test.ts` | `libs/store/control/shards_test.go`、`libs/storage/iceberg_test.go` |
| `vectors.test.ts`、`vectors-pgvector.test.ts`、`vector-pg-store.test.ts`、`pgvector-adapter.test.ts` | `apps/server/internal/app/vectors_test.go`、`libs/store/vectors_test.go` |

以下用例因 gstor 没有对应物而未移植：
- `object-versioning-writes.test.ts:1858`，重放已提交的可恢复上传的完成：gstor 在提交时删除可恢复上传的状态。
- `object-versioning-copies.test.ts:113` 与 `:150`：它们模拟独立任务发送前后的后端失败与时序；gstor 在写入的事务中排队任务。
- 上游的 schema 测试，生命周期租户存储、控制面与迁移升级套件，`tenant-jwks-pg-store.test.ts`，以及 `uploader.test.ts` 中的流管道用例：它们测试上游自己的表、调度队列与请求内部实现。gstor 的 schema 与管理 API 是自己的设计（见[功能对齐 §3](parity.zh-CN.md#3-重新设计的行为)）。
- 上游存储桶状态触发器的消息：gstor 以自己的消息报告同样的状态转换。
- `bucket-lifecycle.test.ts` 与 `bucket-lifecycle-configuration.test.ts` 中关于已装载的续跑、删除存储桶时的 `ResourceReferenced`、SQL 路径控制面触发器、约束名与角色成员探测的用例：它们测试上游的生命周期表与触发器。gstor 把状态保存在 `storage.bucket_lifecycle_states`，其调度与约束有自己的测试。
- `tenant.test.ts` 中关于 `POST` 与 `PATCH`、`ADMIN_RETURN_TENANT_SENSITIVE_DATA`、缓存 TTL 与能力的用例：gstor 的管理 API 以 `PUT` 替换租户、从不返回密钥，并依据变更通知而非 TTL 使缓存失效。
- `iceberg-reclaim-shard-slots.test.ts` 中命名空间锁时序的用例，以及 `s3-error-code.test.ts` 中非 S3 驱动的用例：gstor 的 Iceberg 仓库总是使用 S3 后端；不支持分片列表的后端与上游一样返回 `NotSupported`。
- `s3-backend-encoding.test.ts` 中的流错误用例与 `jwt-role.test.ts` 中对连接的 RLS 探测：gstor 在后端之上执行大小限制，其角色切换经 API 覆盖。

## 3. 测试基础设施

### 3.1 libs/dockertest
- `libs/dockertest` 在本地 Docker 引擎上启动容器：
  - `pgvector/pgvector`（带 pgvector 的 PostgreSQL），用于存储层和服务器测试；
  - `rustfs/rustfs`，作为兼容 S3 的后端；
  - `ghcr.io/imgproxy/imgproxy`，用于渲染测试。
- 容器带有 `io.gstor.dockertest` 标签，名称为 `gstor-*`。
- 容器在一次测试运行之后会保留 `GSTOR_TEST_CONTAINER_LIFETIME` 那么久（使重复运行更快），之后被回收。

### 3.2 libs/store/pgtest
- `pgtest` 为每个测试提供一个全新的数据库，从已迁移的模板克隆而来。
- 测试可以以 `anon`、`authenticated` 或 `service_role` 身份、带指定声明，打开受 RLS 约束的事务。

### 3.3 libs/backend/s3test
- `s3test` 为每个测试二进制运行一个 RustFS 服务器，并为每个测试提供一个新的存储桶及使用它的后端配置。
- 服务器测试会在 PostgreSQL 之外启动它，供一致性测试使用。

## 4. 命令

```bash
pnpm nx run-many -t test                  # 全部测试；有 Docker 时会启动容器
cd libs/sigv4 && go test ./...            # 单个模块
go test -short ./...                      # 跳过容器测试
go test -run TestStreaming -v ./...       # 单个测试
```

## 5. 基准测试
- `libs/sigv4`：请求头签名校验，以及带签名和不带签名的 aws-chunked 解码。
- `libs/backend`：`BenchmarkFilePut` 测量文件后端的持久化写入；设置 `GSTOR_BENCH_DIR` 可测量指定的文件系统。
- `apps/server/internal/app`：`BenchmarkObjects` 在 PostgreSQL 与文件后端上端到端测量经对象路由上传和下载 1 KiB、1 MiB、16 MiB 对象，以及 S3 HEAD 和列举。

```bash
cd libs/sigv4 && go test -run '^$' -bench .
cd apps/server && go test -run '^$' -bench BenchmarkObjects -cpuprofile cpu.out ./internal/app
```
- 带签名的 aws-chunked 解码受 SHA-256 限制（Apple M 系列单核约 2 GB/s）；MD5 限制文件后端的上传速度，小对象上传的耗时主要来自文件后端的 fsync。响应头存放在扩展属性中，因此一次 Put 只需同步一个文件：1 KiB 的 Put 在 Linux ext4 上约 1.3 ms（使用旁路文件时为 2.3 ms），在每次同步都会刷新磁盘缓存的 macOS 上约 7.5 ms（使用旁路文件时为 15 ms）。
