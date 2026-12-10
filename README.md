# gstor

> English | [简体中文](README.zh-CN.md)

gstor is an open-source object storage service with a Go server at its core. It has these parts:
- buckets and objects whose metadata lives in PostgreSQL, with Row Level Security as the authorization model;
- object versioning, and lifecycle rules that expire noncurrent versions;
- an S3-compatible protocol endpoint (SigV4, multipart uploads, POST policies);
- TUS resumable uploads;
- signed URLs;
- image transformation through imgproxy;
- webhooks;
- single-tenant and multi-tenant deployments.

The bytes go to an S3-compatible backend or to the local filesystem. gstor reimplements the functionality of [Supabase Storage](https://github.com/supabase/storage) (release v1.106.5) on a modern stack. Its management API is Protobuf / Connect with REST transcoding, and it is not compatible with Supabase Storage's HTTP API. The S3 and TUS surfaces follow their public protocols, so standard clients work against them.

Status: feature parity with Supabase Storage v1.106.5 is complete; phase 6 (beyond parity) is in progress. See the [roadmap](docs/roadmap.md).

## Documentation

| Document | Contents |
| :--- | :--- |
| [Architecture](docs/architecture.md) | System design: technology choices, repository structure, API surfaces, authorization, storage, backends, jobs, deployment |
| [Domain Model](docs/domain.md) | Entities, enumerations, versioning and lifecycle semantics, naming rules |
| [Feature Parity](docs/parity.md) | Every Supabase Storage v1.106.5 feature and its gstor status |
| [Development](docs/development.md) | Toolchain, Nx, Go conventions, code generation, CI |
| [Testing](docs/testing.md) | Test layers and porting upstream tests |
| [Roadmap](docs/roadmap.md) | Phases, completion criteria, current status |
| [AGENTS.md](AGENTS.md) | Working rules for AI coding agents and contributors |

## Quick Start

Run a single-tenant server with PostgreSQL, RustFS and imgproxy:

```bash
docker compose -f deploy/compose/compose.yaml up --build
```

The public API is at http://localhost:8000 (S3 at `/s3`), the admin API at http://localhost:8001. The example keys are in the compose file.

Build and check the code:

```bash
mise install
pnpm install
pnpm nx run-many -t build test lint
```

## License

[Apache-2.0](LICENSE). See [NOTICE](NOTICE).
