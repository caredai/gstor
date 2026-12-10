# gstor

> [English](README.md) | 简体中文

gstor 是一个以 Go 服务器为核心的开源对象存储服务，包括：
- 存放在 PostgreSQL 中的存储桶与对象元数据，以行级安全（RLS）作为授权模型；
- 对象版本控制，以及让非当前版本过期的生命周期规则；
- 兼容 S3 的协议端点（SigV4、分片上传、POST 策略）；
- TUS 断点续传上传；
- 签名 URL；
- 通过 imgproxy 的图片变换；
- Webhook；
- 单租户与多租户部署。

字节数据存放在兼容 S3 的后端或本地文件系统中。gstor 在现代技术栈上重新实现了 [Supabase Storage](https://github.com/supabase/storage)（v1.106.5 版本）的功能。它的管理 API 是带 REST 转码的 Protobuf / Connect，与 Supabase Storage 的 HTTP API 不兼容；S3 与 TUS 接口遵循各自的公开协议，因此标准客户端可以直接使用。

状态：已与 Supabase Storage v1.106.5 功能对齐；第 6 阶段（超越对齐）进行中，见[路线图](docs/roadmap.zh-CN.md)。

## 文档

| 文档 | 内容 |
| :--- | :--- |
| [架构](docs/architecture.zh-CN.md) | 系统设计：技术选型、仓库结构、API 接口、授权、存储、后端、任务、部署 |
| [领域模型](docs/domain.zh-CN.md) | 实体、枚举、版本控制与生命周期语义、命名规则 |
| [功能对齐](docs/parity.zh-CN.md) | Supabase Storage v1.106.5 的每项功能及其在 gstor 中的状态 |
| [开发](docs/development.zh-CN.md) | 工具链、Nx、Go 约定、代码生成、CI |
| [测试](docs/testing.zh-CN.md) | 测试分层与上游测试移植 |
| [路线图](docs/roadmap.zh-CN.md) | 阶段、完成标准、当前状态 |
| [AGENTS.zh-CN.md](AGENTS.zh-CN.md) | AI 编码代理与贡献者的工作规则 |

## 快速开始

运行带 PostgreSQL、RustFS 与 imgproxy 的单租户服务器：

```bash
docker compose -f deploy/compose/compose.yaml up --build
```

公开 API 位于 http://localhost:8000（S3 位于 `/s3`），管理 API 位于 http://localhost:8001。示例密钥写在 compose 文件中。

构建并检查代码：

```bash
mise install
pnpm install
pnpm nx run-many -t build test lint
```

## 许可证

[Apache-2.0](LICENSE)，另见 [NOTICE](NOTICE)。
