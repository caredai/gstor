# AGENTS.md

> [English](AGENTS.md) | 简体中文

这是面向 AI 编码代理和新开发者的仓库工作指南。它汇总各项规则，细节在下列文档中。本文件与这些文档冲突时以文档为准，并须修正本文件。

| 文档 | 内容 |
| :--- | :--- |
| [docs/architecture.zh-CN.md](docs/architecture.zh-CN.md) | 系统设计：技术选型、仓库结构、依赖方向、API 接口、授权、存储、后端、任务、部署 |
| [docs/domain.zh-CN.md](docs/domain.zh-CN.md) | 领域模型：实体、枚举、版本控制、生命周期规则、命名 |
| [docs/parity.zh-CN.md](docs/parity.zh-CN.md) | Supabase Storage v1.106.5 的每项功能、对应的 gstor 模块与状态；舍弃的遗留行为 |
| [docs/development.zh-CN.md](docs/development.zh-CN.md) | 工具链、Nx、Go 模块约定、代码生成、代码质量、CI |
| [docs/testing.zh-CN.md](docs/testing.zh-CN.md) | 测试分层、上游测试移植、测试基础设施 |
| [docs/roadmap.zh-CN.md](docs/roadmap.zh-CN.md) | 阶段、完成标准、当前状态 |

## 项目概述

gstor 是一个以 Go 服务器为核心的开源对象存储服务，在现代技术栈上重新实现 Supabase Storage 的功能，许可证为 **Apache-2.0**（见 [NOTICE](NOTICE)）。

作为参考的上游源码位于仓库之外的 `~/Code/frameworks/supabase-storage`，是一个 TypeScript / Fastify 代码库。对齐基线是 **v1.106.5** 版本（提交 `790c44ae`）。

gstor **只移植该版本的当前行为**。上游的历史兼容不在范围内（见[功能对齐 §2](docs/parity.zh-CN.md#2-舍弃的遗留行为)），包括：
- 备用的环境变量名；
- 已被取代的迁移和列；
- 队列模式的升级迁移；
- 已弃用的字段。

S3 与 TUS 接口遵循各自的公开协议。其余部分，包括管理 API、数据库模式和配置，都是 gstor 自己的设计。

## 环境与常用命令

工具版本固定在 `mise.toml` 中：go、node、pnpm、buf、golangci-lint、sqlc。

```bash
mise install            # 安装固定版本的工具链
pnpm install            # 安装 Nx
pnpm nx run-many -t build test lint tidy-check     # 检查全部项目
pnpm nx affected -t build test lint tidy-check     # 只检查受影响的项目
pnpm nx show projects                              # 列出项目（名称即目录名）
```

每个 Go 模块也可以脱离 Nx 使用：`cd libs/sigv4 && mise exec -- go test ./...`。需要 PostgreSQL 或 RustFS 的集成测试会通过 `libs/dockertest` 在本地 Docker 引擎上启动容器。

## Go 约定

### 模块与依赖
- `apps/*`、`libs/*` 和 `tools/*` 中的每个 Go 项目都是独立模块。
  - 模块路径为 `github.com/caredai/gstor/<dir>`。
  - `go` 指令统一为 `1.27.1`。
- 仓库内依赖**同时**在 `go.work` 和各自的 `go.mod` 中声明，形式为 `require` 加相对路径的 `replace`。这样 `GOWORK=off go mod tidy` 才能工作：
  ```bash
  go mod edit -require=github.com/caredai/gstor/libs/naming@v0.0.0 -replace=github.com/caredai/gstor/libs/naming=../naming
  GOWORK=off go mod tidy
  ```
- 新增模块的步骤：
  1. 创建目录。
  2. 运行 `go mod init github.com/caredai/gstor/<dir>`。
  3. 将 `go` 指令设为 `1.27.1`。
  4. 把模块加入 `go.work` 的 `use`。

  Nx 会根据 `go.mod` 推断出项目。
- [架构 §3.2](docs/architecture.zh-CN.md#32-依赖方向) 规定的依赖方向由 `.golangci.yml` 中的 depguard 强制执行。
  - 纯库只能导入标准库和其他纯库。
  - **只有 `apps/server` 负责组装。**

### 第三方依赖
- **禁止 CGO**：一切都以 `CGO_ENABLED=0` 构建。图片处理通过 HTTP 交给 imgproxy。
- 许可证必须与 Apache-2.0 兼容：MIT、BSD、ISC、Apache-2.0 或 MPL-2.0。不允许 GPL 和 AGPL 库。
- 标准库或 `golang.org/x/*` 已能做到的事，不要引入新库。

### 代码风格
- 格式化使用 gofumpt 加 goimports，本仓库的导入单独成组，由 golangci-lint 检查。
- 使用 `log/slog` 记录日志，有 context 时用 `*Context` 变体。不要用 `fmt.Print*` 记录日志。
- 遥测遵循 OpenTelemetry。
  - 库只使用 OTel API，并通过选项接收 provider。
  - 只有 `apps/server` 导入 SDK 和导出器。
  - 租户 ID 放在 span 和日志中，绝不作为指标属性。
- 凡是会阻塞或做 I/O 的函数，`context.Context` 都是第一个参数。
- 用 `fmt.Errorf("...: %w", err)` 包装错误，用 `errors.Is` / `errors.As` 判断错误。不要吞掉错误。
- 不使用可变的包级状态，依赖通过构造函数注入。
- 优先使用现代标准库特性：`iter.Seq`、`slices`、`maps`、`cmp` 和 `net/http` 路由模式。
- 每个包都有包注释（`doc.go`），每个导出标识符都有文档注释。
- 时间以 UTC 的 `time.Time` 存储。
- 对象字节以 `io.Reader` 和 `io.Writer` 流式处理，绝不把整个对象缓冲在内存中。

## Protobuf / Connect 约定
- 源文件位于 `libs/proto/gstor/<domain>/v1/`，使用 `edition = "2023"`，包名为 `gstor.<domain>.v1`。
- Go 代码使用 Opaque API，Connect 处理函数使用简单签名。
- 公开 RPC 带有供 Vanguard 使用的 `google.api.http` 注解，JSON 使用 proto 字段名（snake_case）。
- 修改 `.proto` 之后：
  - 运行 `pnpm nx run proto:generate`；
  - 提交 `gen/` 和 `descriptor/gstor.binpb`，不要手工编辑 `gen/`；
  - 确保 `buf lint` 通过。
- 对象字节从不经过 Connect。上传、下载、渲染、S3 和 TUS 都是普通的 `net/http` 处理函数（见[架构 §4](docs/architecture.zh-CN.md#4-api-接口)）。

## 存储约定（libs/store）
- `libs/store/schema/` 中的 SQL 模式是唯一的事实来源，迁移由它生成。**已合并的迁移永不修改。**
- **发布前规则**：在第一次公开发布之前，不为兼容保留任何东西。模式可以原地修改，迁移也可以重新压缩成一个基线。
- 请求在一个按调用者角色和声明划定作用域的事务中运行，以便 RLS 生效（见[架构 §5](docs/architecture.zh-CN.md#5-授权)）。只有特权的内部工作才使用服务作用域。
- 只向上暴露 `libs/core` 中的仓储接口。sqlc 和 pgx 的类型留在 `libs/store` 内部。

## 测试约定
- 优先使用表驱动测试。失败信息采用 `got = …, want = …` 格式。
- 移植上游测试用例时要记录出处，例如 `// source: src/test/object.test.ts:812`。详见 [docs/testing.zh-CN.md](docs/testing.zh-CN.md)。
- 库测试是封闭的，不依赖外部环境。
- 需要容器的集成测试：
  - 在无法连接 Docker 引擎或设置了 `-short` 时用 `t.Skip` 跳过；
  - 在 CI 中运行。

## 文档
- `docs/` 中的文档用英文撰写，并在旁边附一份简体中文译本（`x.md` 与 `x.zh-CN.md`）。每个文件以语言切换行开头。两个版本在同一个提交中修改。
- 每实现一项功能就更新 [docs/parity.zh-CN.md](docs/parity.zh-CN.md)。阶段状态变化时更新 [docs/roadmap.zh-CN.md](docs/roadmap.zh-CN.md)。

## 提交
- 使用 Conventional Commits，例如 `feat(sigv4): …`、`fix(store): …` 或 `docs: …`。
- 每个提交只做一个逻辑变更。
