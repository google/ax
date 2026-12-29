# Working on AX

AX is a declarative, Kubernetes-shaped orchestrator for sandboxed agent tasks
on [Agent Substrate](https://github.com/agent-substrate/substrate): four kinds
(`Task`, `Workspace`, `Model`, `Gateway`; `ax.io/v1alpha1`) and a `kubectl`-like
CLI. Read `DESIGN.md` before touching the task manager or server.

## Layout

```
cmd/ax                  CLI
cmd/ax-server           Control plane (gRPC API: AX, and AgentService from internal/defaultagent; task actor lifecycle)
cmd/ax-runner, runner/  PID 1 in the sandbox: sets up the Workspace, supervises the agent
client/                 Public Go client (alpha)
pkg/apis/v1alpha1       API: *.proto (source) -> *.pb.go (generated), types.go (YAML codec)
internal/apivalidation  Server-side manifest admission
internal/controller     Task and workspace lifecycle on Substrate
internal/defaultagent   Built-in AgentService manager: runs uniharness in per-session Tasks
internal/uniharness     Imported uniharness (agy/claude/codex CLI harnesses, sessions)
internal/server         gRPC handlers
internal/store          memory + postgres backends
internal/substrate      The only client of the Substrate Control API
internal/tasklogs       Live task output: Source interface + opt-in Kubernetes pods/log adapter
internal/install        ax local / ax install: Kind cluster, Substrate bootstrap
internal/workspace      spec.setup: git, files, skills, commands
internal/metadata, internal/guest  In-sandbox metadata server and guest services
deploy/                 Canonical ax-server + postgres manifests (embedded)
test/e2e                Kind-based E2E; skips unless AX_E2E=true
docs/manifests.md       User-facing API reference
```

## Build and test

CI runs exactly this:

```bash
make verify               # generate, tidy, fmt, golangci-lint; CI fails on any diff
go build ./cmd/ax ./cmd/ax-server ./cmd/ax-runner
go test ./...             # E2E tiers self-skip
```

Opt-in tiers (`docs/development.md`, `test/e2e/README.md`):

- Postgres: `AX_TEST_POSTGRES_URL=postgres://ax:ax@localhost:5432/ax?sslmode=disable go test -count=1 ./internal/store/postgres/...`
- E2E: `make test-e2e`
- Local install: `make test-local-install`

## Rules

- **Generated code.** `*.pb.go` and the `zz_generated.validation.go` files are
  generated; edit the `.proto` or `.validation-extensions.yaml` and run
  `make generate`.
- **New API fields** go in the kind's `.proto` (shared messages in
  `common.proto`), get mapped in `types.go`, get validated with `+k8s:` tags or
  in `internal/apivalidation`, and get documented in `docs/manifests.md`.
- **Postgres schema.** Change it with a new `NNNNNN_name.sql` file in
  `internal/store/postgres/migrations`. Never edit a merged migration or
  `legacy_schema.sql`. The previous release must keep working on the new
  schema: read `docs/schema-migrations.md` first.
- **Substrate.** Only `internal/substrate/client.go` constructs a Control API
  client; add new calls there. Unit tests use the in-process fakes
  (`mockControlServer` in `internal/controller/task_test.go`,
  `internal/substrate/substratetest`). Load `/substrate` first.
- **Images** in `profile.image` must be digest-pinned; Substrate rejects tags.
- **`ax ssh`** works only when the task sets `spec.remoteAccess.enabled: true`.
- **License header.** Every `.go`, `.sh`, `Makefile`, and `Dockerfile` carries
  the Apache-2.0 header (copy it from `Makefile`).

## Skills

Load the matching skill before editing:

| Skill | Load when |
|---|---|
| `/substrate` | Touching `internal/substrate`, `internal/install`, `internal/guest`, `internal/metadata`, or any `ate-system` address; bumping Substrate; triaging E2E |

Skills live in `skills/<name>/SKILL.md`. Add a row here when you add one.

## Done means

1. `make verify`, the build, and `go test ./...` pass.
2. The Postgres, E2E, or local install tier passes if you touched that area.
