# gstor 路线图

> [English](roadmap.md) | 简体中文

> 相关：[架构](architecture.zh-CN.md) · [领域模型](domain.zh-CN.md) · [功能对齐](parity.zh-CN.md) · [开发](development.zh-CN.md) · [测试](testing.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

---

gstor 自底向上构建。当一个阶段涵盖的所有条目在 [parity.zh-CN.md](parity.zh-CN.md) 中都为 `done` 且 CI 通过时，该阶段即告完成。

| 阶段 | 范围 | 状态 |
| :--- | :--- | :--- |
| 0. 基础 | Monorepo、Nx 插件、mise、CI、检查规则、`libs/dockertest`、文档 | 已完成 |
| 1. 纯库 | `sigv4`、`naming`、`media`、`delivery`、`listing`、`lifecycle`、`transform`、`tusproto`、`s3xml`、`token` | 已完成 |
| 2. 领域核心 | `core` 的实体、错误与接口；基于替身的 `storage` 服务 | done |
| 3. 基础设施 | `store`（模式、RLS 作用域、版本化写入、列举、租户注册表、迁移）、`backend`（S3、文件）、`jobs`、`webhooks`、`proto` | 已完成 |
| 4. 服务器 | 管理 API、对象数据平面、渲染、S3、TUS、管理后台 API、多租户、生命周期调度器、遥测 | 已完成 |
| 5. 分析与向量 | Iceberg REST 目录代理、分片、向量存储桶（S3 Vectors、pgvector） | 已完成 |
| 6. 超越对齐 | 针对 AWS SDK 的一致性测试套件、性能优化、部署产物 | 进行中 |

## 第 1 阶段状态

| 库 | 状态 |
| :--- | :--- |
| sigv4 | 已完成 |
| naming | 已完成 |
| media | 已完成 |
| delivery | 已完成 |
| listing | 已完成 |
| lifecycle | 已完成 |
| transform | 已完成 |
| tusproto | 已完成 |
| s3xml | 已完成 |
| token | 已完成 |

## 第 2 阶段状态

这些服务基于 `libs/core/coretest` 的内存替身进行测试。服务器已对外提供全部服务，因此它们在对齐表中的条目为 `done`。

| 库 | 状态 |
| :--- | :--- |
| core | 已完成 |
| storage：存储桶、生命周期配置 | done |
| storage：上传、下载、信息、复制、移动、删除、列举 | done |
| storage：S3 分片上传 | done |
| storage：签名 URL 与签名上传 URL | done |

## 第 3 阶段状态

集成测试在 PostgreSQL 与 RustFS 容器上运行。

| 库 | 状态 |
| :--- | :--- |
| store：模式、RLS 作用域、试探、版本化写入、列举、分片上传、任务发件箱、迁移 | done |
| store：租户注册表、连接池、控制数据库 | done |
| backend：S3、文件 | done |
| jobs：River 工作者、发件箱中继 | done |
| webhooks | done |
| proto | done |

## 第 4 阶段状态

`apps/server` 在 PostgreSQL 上做端到端测试，覆盖 Connect、REST、对象、S3 与 TUS 路由。

| 范围 | 状态 |
| :--- | :--- |
| 配置，`gstor serve`、`gstor worker`、`gstor migrate` | 已完成 |
| 单租户与多租户组装、迁移策略、发件箱中继 | 已完成 |
| 管理 API（存储桶、对象、生命周期配置），经由 Connect 与 REST | 已完成 |
| 对象数据平面：上传、下载、HEAD、公开与签名 URL、签名上传 | 已完成 |
| 管理后台 API：租户、S3 凭证、签名密钥、迁移、pprof | 已完成 |
| 管理维护：队列统计、死信重放、生命周期唤醒、批量迁移 | 已完成 |
| 孤儿对象扫描、删除与备份 | 已完成 |
| S3 协议，使用 AWS SDK for Go 测试 | 已完成 |
| TUS，含签名上传 | 已完成 |
| 渲染与限流 | 已完成 |
| CDN 清除路由 | 已完成 |
| 生命周期调度器与执行器 | 已完成 |
| 遥测：指标与追踪 | 已完成 |

## 第 5 阶段状态

| 范围 | 状态 |
| :--- | :--- |
| S3 Vectors 与 pgvector 上的向量存储桶和索引，`/vector` 路由 | done |
| 分析存储桶与 Iceberg REST 目录代理，`/iceberg` 路由 | done |
| 仓库与索引分片、槽位回收 | done |
| 经 S3 协议访问 Iceberg 表数据 | done |

## 第 6 阶段状态

第 6 阶段没有对应的对齐条目，保持开放以继续超越对齐的工作。

| 范围 | 状态 |
| :--- | :--- |
| 服务器镜像、Docker Compose 部署栈、`gstor health` | done |
| 基于 RustFS 的一致性测试：AWS SDK for Go v2（对象、列举、分片上传、预签名 URL）、TUS 可续传上传、Iceberg 表数据 | done |
| SigV4 与对象数据面的基准测试（[测试 §5](testing.zh-CN.md#5-基准测试)） | done |
| 基于基准测试结果的后续性能优化 | open |
