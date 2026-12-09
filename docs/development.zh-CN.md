# gstor 开发指南

> [English](development.md) | 简体中文

> 相关：[架构](architecture.zh-CN.md) · [领域模型](domain.zh-CN.md) · [功能对齐](parity.zh-CN.md) · [测试](testing.zh-CN.md) · [路线图](roadmap.zh-CN.md) · [AGENTS.md](../AGENTS.zh-CN.md)

---

## 1. 工具链
`mise.toml` 固定了所有工具的版本：

| 工具 | 版本 | 用途 |
| :--- | :--- | :--- |
| go | 1.27.2 | 所有 Go 模块 |
| node | 26.11.1 | Nx |
| pnpm | 12.11.2 | 安装 Nx |
| buf | 1.73.0 | Protobuf 检查与生成 |
| golangci-lint | 2.14.0 | 代码检查与格式检查 |
| sqlc | 1.31.1 | `libs/store` 中的查询代码生成 |

```bash
mise install
pnpm install
```

只有集成测试需要兼容 Docker 的引擎（OrbStack、Docker Desktop、Colima）。

## 2. Nx
- `tools/nx-go` 为每个 `go.mod` 推断一个 Nx 项目，项目以目录名命名。

  | 目标 | 命令 | 条件 |
  | :--- | :--- | :--- |
  | `build` | `go build ./...` | 始终 |
  | `test` | `go test ./...` | 始终 |
  | `bench` | `go test -run=^$ -bench=. ./...` | 始终 |
  | `lint` | `golangci-lint run ./...` | 始终 |
  | `tidy-check` | `GOWORK=off go mod tidy -diff` | 始终 |
  | `generate` | `buf generate` | 模块中有 `buf.yaml` 时 |
  | `buf-lint` | `buf lint` | 模块中有 `buf.yaml` 时 |

- 项目依赖来自每个 `go.mod` 中的仓库内 `require` 行，因此 `nx affected` 会跟随 Go 的导入图。

```bash
pnpm nx run sigv4:test
pnpm nx affected -t lint test
pnpm nx graph
```

## 3. Go 模块
- 模块路径为 `github.com/caredai/gstor/<dir>`，`go` 指令为 `1.27.1`。
- 仓库内依赖列在 `go.work` 中，并在各自的 `go.mod` 中以 `require` 加相对路径 `replace` 声明（见 [AGENTS.md](../AGENTS.zh-CN.md#模块与依赖)）。
- `tidy-check` 以 `GOWORK=off` 运行，因此每个模块都必须能独立构建。

## 4. 代码生成
| 生成器 | 源 | 输出 | 命令 |
| :--- | :--- | :--- | :--- |
| buf | `libs/proto/gstor/**/*.proto` | `libs/proto/gen/`、`libs/proto/descriptor/gstor.binpb` | `pnpm nx run proto:generate` |
| sqlc | `libs/store/schema/`、`libs/store/queries/` | `libs/store/internal/db/` | `pnpm nx run store:generate` |

- 生成的代码会提交到仓库。
- CI 会重新生成，若有任何差异则失败。

## 5. 代码质量
`.golangci.yml` 配置代码检查与格式检查：
- 标准检查器集合，外加 `errorlint`、`misspell`、`nolintlint`、`unconvert` 和 `usestdlibvars`；
- gofumpt 与 goimports，本地导入前缀为 `github.com/caredai/gstor`；
- depguard，强制执行依赖方向（见[架构 §3.2](architecture.zh-CN.md#32-依赖方向)）。新增库时，在同一变更中把它加入相应的 depguard 规则。

## 6. 持续集成
`.github/workflows/ci.yml` 在每次推送和每个拉取请求上运行：
1. 用 mise 安装工具链，用 pnpm 安装 Nx。
2. 对受影响的项目（在 `main` 上为全部项目）运行 `buf-lint lint tidy-check build test`。
3. 重新生成代码并检查工作区是否干净。

集成测试在 CI 中运行，那里有 Docker 引擎可用。

## 7. 使用上游源码
- 上游检出位于 `~/Code/frameworks/supabase-storage`，处于标签 `v1.106.5`。
- 移植一项功能时：
  1. 阅读其背后的路由、服务和 SQL。
  2. 先移植测试（见[测试 §2](testing.zh-CN.md#2-移植上游测试)）。
  3. 在 [parity.zh-CN.md](parity.zh-CN.md) 中记录该功能的状态。
- 忽略仅为向后兼容而存在的代码（见[功能对齐 §2](parity.zh-CN.md#2-舍弃的遗留行为)）。
