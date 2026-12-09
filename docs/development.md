# gstor Development Guide

> English | [简体中文](development.zh-CN.md)

> Related: [Architecture](architecture.md) · [Domain Model](domain.md) · [Feature Parity](parity.md) · [Testing](testing.md) · [Roadmap](roadmap.md) · [AGENTS.md](../AGENTS.md)

---

## 1. Toolchain
`mise.toml` pins every tool:

| Tool | Version | Used for |
| :--- | :--- | :--- |
| go | 1.27.2 | all Go modules |
| node | 26.11.1 | Nx |
| pnpm | 12.11.2 | installing Nx |
| buf | 1.73.0 | Protobuf lint and generation |
| golangci-lint | 2.14.0 | lint and formatting checks |
| sqlc | 1.31.1 | query code generation in `libs/store` |

```bash
mise install
pnpm install
```

A Docker-compatible engine (OrbStack, Docker Desktop, Colima) is needed only for integration tests.

## 2. Nx
- `tools/nx-go` infers one Nx project per `go.mod`, named after its directory.

  | Target | Command | Condition |
  | :--- | :--- | :--- |
  | `build` | `go build ./...` | always |
  | `test` | `go test ./...` | always |
  | `bench` | `go test -run=^$ -bench=. ./...` | always |
  | `lint` | `golangci-lint run ./...` | always |
  | `tidy-check` | `GOWORK=off go mod tidy -diff` | always |
  | `generate` | `buf generate` | when the module has a `buf.yaml` |
  | `buf-lint` | `buf lint` | when the module has a `buf.yaml` |

- Project dependencies come from the in-repo `require` lines in each `go.mod`, so `nx affected` follows the Go import graph.

```bash
pnpm nx run sigv4:test
pnpm nx affected -t lint test
pnpm nx graph
```

## 3. Go Modules
- Module paths are `github.com/caredai/gstor/<dir>`, and the `go` directive is `1.27.1`.
- In-repo dependencies are listed in `go.work` and, in each `go.mod`, as `require` plus a relative `replace` ([AGENTS.md](../AGENTS.md#modules-and-dependencies)).
- `tidy-check` runs with `GOWORK=off`, so every module must build on its own.

## 4. Code Generation
| Generator | Source | Output | Command |
| :--- | :--- | :--- | :--- |
| buf | `libs/proto/gstor/**/*.proto` | `libs/proto/gen/`, `libs/proto/descriptor/gstor.binpb` | `pnpm nx run proto:generate` |
| sqlc | `libs/store/schema/`, `libs/store/queries/` | `libs/store/internal/db/` | `pnpm nx run store:generate` |

- Generated code is committed.
- CI regenerates it and fails on any difference.

## 5. Code Quality
`.golangci.yml` configures the lint and formatting checks:
- the standard linter set, plus `errorlint`, `misspell`, `nolintlint`, `unconvert` and `usestdlibvars`;
- gofumpt and goimports, with `github.com/caredai/gstor` as the local import prefix;
- depguard, which enforces the dependency direction ([architecture §3.2](architecture.md#32-dependency-direction)). A new library is added to the matching depguard rule in the same change.

## 6. Continuous Integration
`.github/workflows/ci.yml` runs on every push and pull request:
1. Install the toolchain with mise and Nx with pnpm.
2. Run `buf-lint lint tidy-check build test` on affected projects (all projects on `main`).
3. Regenerate code and check that the tree is clean.

Integration tests run in CI, where a Docker engine is available.

## 7. Working with the Upstream Source
- The upstream checkout lives at `~/Code/frameworks/supabase-storage`, at tag `v1.106.5`.
- When porting a feature:
  1. Read the route, the service and the SQL behind it.
  2. Port the tests first ([testing §2](testing.md#2-porting-upstream-tests)).
  3. Record the feature's status in [parity.md](parity.md).
- Ignore code that exists only for backward compatibility ([parity §2](parity.md#2-dropped-legacy-behavior)).
