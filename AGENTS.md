# AGENTS.md

> English | [简体中文](AGENTS.zh-CN.md)

This is the repository working guide for AI coding agents and new developers. It summarizes the rules; the details live in the documents below. If this file conflicts with them, the documents win and this file must be corrected.

| Document | Contents |
| :--- | :--- |
| [docs/architecture.md](docs/architecture.md) | System design: technology choices, repository structure, dependency direction, API surfaces, authorization, storage, backends, jobs, deployment |
| [docs/domain.md](docs/domain.md) | Domain model: entities, enumerations, versioning, lifecycle rules, naming |
| [docs/parity.md](docs/parity.md) | Every Supabase Storage v1.106.5 feature, its gstor module and status; dropped legacy behavior |
| [docs/development.md](docs/development.md) | Toolchain, Nx, Go module conventions, code generation, code quality, CI |
| [docs/testing.md](docs/testing.md) | Test layers, porting upstream tests, test infrastructure |
| [docs/roadmap.md](docs/roadmap.md) | Phases, completion criteria, current status |

## Project Overview

gstor is an open-source object storage service with a Go server at its core. It reimplements the functionality of Supabase Storage on a modern stack. It is licensed under **Apache-2.0** (see [NOTICE](NOTICE)).

The upstream source used as a reference lives outside this repository at `~/Code/frameworks/supabase-storage`, a TypeScript / Fastify codebase. The parity baseline is release **v1.106.5** (commit `790c44ae`).

gstor ports **only the current behavior of that release**. Upstream's historical compatibility is out of scope ([parity §2](docs/parity.md#2-dropped-legacy-behavior)), including:
- fallback environment-variable names;
- superseded migrations and columns;
- queue-schema upgrade drains;
- deprecated fields.

The S3 and TUS surfaces follow their public protocols. Everything else, including the management API, the database schema and the configuration, is gstor's own design.

## Environment and Common Commands

Tool versions are pinned in `mise.toml`: go, node, pnpm, buf, golangci-lint, sqlc.

```bash
mise install            # Install the pinned toolchain
pnpm install            # Install Nx
pnpm nx run-many -t build test lint tidy-check     # Check everything
pnpm nx affected -t build test lint tidy-check     # Check affected projects only
pnpm nx show projects                              # List projects (name = directory name)
```

Every Go module also works without Nx: `cd libs/sigv4 && mise exec -- go test ./...`. Integration tests that need PostgreSQL or RustFS start containers on the local Docker engine through `libs/dockertest`.

## Go Conventions

### Modules and Dependencies
- Every Go project in `apps/*`, `libs/*` and `tools/*` is an independent module.
  - The module path is `github.com/caredai/gstor/<dir>`.
  - The `go` directive is `1.27.1` everywhere.
- Declare in-repo dependencies **both** in `go.work` and in each `go.mod`, as `require` plus a relative `replace`. Then `GOWORK=off go mod tidy` works:
  ```bash
  go mod edit -require=github.com/caredai/gstor/libs/naming@v0.0.0 -replace=github.com/caredai/gstor/libs/naming=../naming
  GOWORK=off go mod tidy
  ```
- To add a module:
  1. Create the directory.
  2. Run `go mod init github.com/caredai/gstor/<dir>`.
  3. Set the `go` directive to `1.27.1`.
  4. Add the module to `use` in `go.work`.

  Nx infers the project from `go.mod`.
- The dependency direction of [architecture §3.2](docs/architecture.md#32-dependency-direction) is enforced by depguard in `.golangci.yml`.
  - Pure libraries import only the standard library and other pure libraries.
  - **Only `apps/server` does wiring.**

### Third-party Dependencies
- **No CGO**: everything builds with `CGO_ENABLED=0`. Image processing is delegated to imgproxy over HTTP.
- Licenses must be compatible with Apache-2.0: MIT, BSD, ISC, Apache-2.0 or MPL-2.0. GPL and AGPL libraries are not allowed.
- Do not add a library for what the standard library or `golang.org/x/*` already does.

### Code Style
- Formatting is gofumpt plus goimports, with this repository's imports in their own group. golangci-lint checks it.
- Log with `log/slog`, using the `*Context` variants when a context is available. Never use `fmt.Print*` for logging.
- Telemetry follows OpenTelemetry.
  - Libraries use only the OTel API and take providers through options.
  - Only `apps/server` imports the SDK and the exporters.
  - Tenant IDs go on spans and logs, never on metric attributes.
- `context.Context` is the first parameter of anything that blocks or does I/O.
- Wrap errors with `fmt.Errorf("...: %w", err)` and inspect them with `errors.Is` / `errors.As`. Never swallow errors.
- No mutable package-level state. Inject dependencies through constructors.
- Prefer modern standard-library features: `iter.Seq`, `slices`, `maps`, `cmp`, and `net/http` routing patterns.
- Every package has a package comment (`doc.go`), and every exported identifier has a doc comment.
- Store times as `time.Time` in UTC.
- Stream object bytes as `io.Reader` and `io.Writer`. Never buffer a whole object in memory.

## Protobuf / Connect Conventions
- Sources live in `libs/proto/gstor/<domain>/v1/`, with `edition = "2023"` and package `gstor.<domain>.v1`.
- Go code uses the Opaque API. Connect handlers use simple signatures.
- Public RPCs carry `google.api.http` annotations for Vanguard. JSON uses proto names (snake_case).
- After changing a `.proto`:
  - run `pnpm nx run proto:generate`;
  - commit `gen/` and `descriptor/gstor.binpb`; never edit `gen/` by hand;
  - make sure `buf lint` passes.
- Object bytes never travel through Connect. Upload, download, render, S3 and TUS are plain `net/http` handlers ([architecture §4](docs/architecture.md#4-api-surfaces)).

## Storage Conventions (libs/store)
- The SQL schema in `libs/store/schema/` is the single source of truth. Migrations are generated from it. **Merged migrations are never modified.**
- **Pre-release rule**: until the first public release, nothing is kept for compatibility. The schema changes in place, and the migrations may be squashed back into one baseline.
- Requests run in a transaction scoped to the caller's role and claims, so that RLS applies ([architecture §5](docs/architecture.md#5-authorization)). Only privileged internal work uses the service scope.
- Expose only the repository interfaces from `libs/core` upward. sqlc and pgx types stay inside `libs/store`.

## Testing Conventions
- Prefer table-driven tests. Failure messages use `got = …, want = …`.
- When you port upstream test cases, record their source. For example: `// source: src/test/object.test.ts:812`. See [docs/testing.md](docs/testing.md).
- Library tests are hermetic.
- Integration tests that need containers:
  - are skipped with `t.Skip` when no Docker engine is reachable or `-short` is set;
  - run in CI.

## Documentation
- Documents in `docs/` are written in English, each with a Simplified Chinese translation beside it (`x.md` and `x.zh-CN.md`). Each file starts with the language switch line. Change both versions in the same commit.
- Update [docs/parity.md](docs/parity.md) whenever a feature is implemented. Update [docs/roadmap.md](docs/roadmap.md) when a phase's status changes.

## Commits
- Use Conventional Commits, such as `feat(sigv4): …`, `fix(store): …` or `docs: …`.
- Make one logical change per commit.
