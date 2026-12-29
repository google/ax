# AX End-to-End (E2E) Tests

This directory contains the end-to-end test suite for **AX** running on
**Substrate** in a local [Kind](https://kind.sigs.k8s.io/) cluster, along with
the manifests and Dockerfiles used to deploy AX for the tests.

The suite exercises real gVisor sandboxes, Substrate's `ate-api-server`,
in-cluster RustFS snapshot storage, PostgreSQL, `ax-server`, `ax-runner`, and
the `ax` CLI, against a configurable Substrate branch, tag, or commit.

| Path | Purpose |
|---|---|
| `harness_test.go` | `TestMain`, cluster connection setup, and shared helpers |
| `e2e_test.go` | The test cases |
| `agent_test.go` | AgentService session creation, streaming, compaction, suspension, and recovery |
| `manifests/` | Namespace, WorkerPool, PostgreSQL, ax-server, credential policy, and echo server manifests (rendered with `envsubst`) |
| `Dockerfile.runner.e2e` | Builds the standalone E2E task image with test fixtures (a sample Git repo, stand-in `ax-launcher`, and `ax-server uniharness` with an offline `agy` ACP fixture) |

## Quick Start

Provision a cluster and run the suite against the Substrate version pinned in `go.mod`:

```bash
make test-e2e
```

A second, smaller cluster (`ax-e2e-remote`) is provisioned as well, in the same
kubeconfig: `TestE2E_Promote` promotes a task to it, and is skipped without it.

Against another Substrate release:

```bash
make test-e2e SUBSTRATE_REF=v1.0.0-rc.3
```

Substrate is never built: it is installed from the release's published images
in `ghcr.io/agent-substrate/substrate`, so `SUBSTRATE_REF` must be a release tag
(`vX.Y.Z` or `vX.Y.Z-rc.N`). The Substrate checkout only supplies the manifests
and `ate-setup`, and must be clean at that tag. Branches, commits, and Go
pseudo-versions are rejected.

### Iterating

Provisioning takes several minutes; reuse the cluster between runs:

```bash
make e2e-setup                     # provision Kind + Substrate + AX (re-run after changing server code)
make e2e-run                       # run all tests
make e2e-run E2E_ARGS='-test.run TestE2E_ModelCRUD'
make e2e-cleanup                   # delete the Kind clusters
```

`make e2e-run` rebuilds the `ax` CLI, but not the in-cluster `ax-server`,
`ax-runner-volume`, or E2E task images; re-run `make e2e-setup` to redeploy those.

`go test ./...` skips this package unless `-args --e2e` is passed or `AX_E2E=true` is set.

### AgentService

The session tests run the real uniharness server inside a Task. A small
[agy ACP fixture](agy) replaces the external CLI so the tests need no
provider credentials. Re-run setup if the cluster predates this fixture.

```bash
make e2e-run E2E_ARGS='-test.run TestE2E_Agent'
AX_E2E_LONG=true make e2e-run E2E_ARGS='-test.run TestE2E_AgentLongInput'
```

The long test waits 320 seconds for a single answer, crossing the router's
five-minute stream timeout, and verifies that the next input succeeds.

## Configuration

`hack/setup-e2e-kind.sh` reads these environment variables and writes the
resolved values the tests need to `.tmp/e2e.env`.

| Variable | Default | Description |
|---|---|---|
| `SUBSTRATE_REF` | version in `go.mod` | Substrate release tag (`vX.Y.Z` or `vX.Y.Z-rc.N`) |
| `SUBSTRATE_DIR` | `../substrate` if present | Local Substrate checkout. If its `HEAD` is not `SUBSTRATE_REF`, a detached worktree is created under `.tmp/` |
| `SUBSTRATE_REPO` | `https://github.com/agent-substrate/substrate.git` | Cloned into `.tmp/substrate` when no local checkout exists |
| `KIND_CLUSTER_NAME` | `ax-e2e` | Kind cluster name |
| `KUBECONFIG` | `.tmp/kubeconfig-${KIND_CLUSTER_NAME}` | Kubeconfig for the Kind cluster |
| `AX_SYSTEM_NAMESPACE` | `ax-system` | Namespace for `ax-postgres`, `ax-server`, and the `ax-workers` WorkerPool |
| `AX_WORKER_REPLICAS` | `4` | gVisor worker replicas |
| `RECREATE_KIND` | `false` | Delete and recreate the Kind cluster |
| `SKIP_REMOTE_KIND` | `false` | Do not set up the second cluster, `${KIND_CLUSTER_NAME}-remote` |
| `FORCE_INSTALL_SUBSTRATE` | `false` | Reinstall Substrate even if the requested commit is already installed |
| `SUBSTRATE_IMAGE_REPO` | `ghcr.io/agent-substrate/substrate` | Registry holding Substrate's published release images (for a mirror) |
| `CLEANUP_KIND` | `false` | `hack/run-e2e-kind.sh` only: delete the cluster on exit |
| `SKIP_SETUP` | `false` | `hack/run-e2e-kind.sh` only: skip provisioning |
| `E2E_TIMEOUT` | `30m` | `go test` timeout |

## Live task logs

E2E runs ax-server with `--enable-task-logs` and applies
`deploy/task-logs-rbac.yaml` in the WorkerPool's namespace. After setup:

```bash
make e2e-run E2E_ARGS='-test.run TestE2E_TaskLogs'
```

| Test | Checks |
|------|--------|
| `TestE2E_TaskLogs` | A suspended task is refused and stays suspended. A running task streams its own lines. A suspend ends the stream cleanly. A new stream follows the task after a resume, on another worker if Substrate moves it. |
| `TestE2E_TaskLogsQuietWorker` | A stream stays open while the task writes nothing for more than 10 seconds. |
| `TestE2E_TaskLogsLongLine` | A 2 MiB line of the task does not end its stream. |
| `TestE2E_TaskLogsOtherActor` | While another actor on the same worker writes 2 MiB lines, a stream stays open and shows only its own task's lines. The test starts tasks until two share a worker, and skips if Substrate never places them so. |
| `TestE2E_TaskLogsRecreatedTask` | A task is deleted and created again between two of the server's reads of its actor. The stream on the old actor ends with `Aborted`, and a new stream shows only the new actor's output. |
| `TestE2E_LogsCommand` | `ax logs -f` refuses a suspended task and leaves it suspended, prints a running task's lines to stdout as JSON, and exits with status 0 when the task is suspended. Without `-f` it prints a hint. |

Two cases need conditions that this cluster does not give, so unit tests
cover them: a worker log line over 1 MiB (`internal/tasklogs`; a v1.1.0
worker splits lines at 32 KiB), and an actor that moves to another worker
while its stream is open (`internal/server/task_logs_test.go`; here a move
goes through a suspend, which ends the stream).
