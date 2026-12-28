# Development

To install a prebuilt release binary without Go or a source checkout, follow the [Quick start](../README.md#quick-start) or [Local Installer](local_installer.md) guide instead.

## Prerequisites

- Go 1.27+
- Podman or Docker for building container images
- A Kubernetes cluster and kubeconfig (or `ax local` with Docker or Podman)

## Build

```bash
make build                 # bin/ax, bin/ax-server
make install               # install the ax CLI into $(go env GOPATH)/bin
make images                # build and push ax-server and ax-runner-volume to $AX_IMAGE_REPO
```

### Using locally built images

`make build-local-cluster` builds `ax` and the AX images from your checkout, pushes them to a `kind-registry` container on `localhost:5001`, and starts the local Kind cluster with them. Rerun it after a code change to roll out a new `ax-server`:

```bash
make build-local-cluster
```

### Faster cold starts

Most of a first `ax local start` goes to downloads: the Agent Substrate and Postgres images, and the gVisor releases. `make local-node-image` builds a Kind node image that already holds them, from the manifests of your checkout. `make build-local-cluster` then creates new clusters from it:

```bash
make local-node-image
make build-local-cluster
```

To use it with `ax local start` directly, pass the image it prints as `--node-image` or in `$AX_NODE_IMAGE`.

A node image applies when a cluster is created, so run `ax local delete` first to move an existing cluster onto it. `ax local start` warns when it is given a node image that the cluster does not run. The tag of the image ends in a key of what it holds, so after a change to the Substrate manifests `make build-local-cluster` no longer picks the old image: run `make local-node-image` again.

To run the steps by hand against `kind-registry`:

```bash
docker run -d -p 127.0.0.1:5001:5000 --name kind-registry registry:3
make build
make images AX_IMAGE_REPO=localhost:5001 IMAGE_ARCH=$(go env GOARCH) CONTAINER_CLI=docker   # prints the AX_SERVER_IMAGE and AX_RUNNER_VOLUME_IMAGE exports to run
./bin/ax local start --server-image "$AX_SERVER_IMAGE" --runner-volume-image "$AX_RUNNER_VOLUME_IMAGE"
```

### Build and push to a remote registry

Unversioned source builds require `--server-image` and `--runner-volume-image` (or `$AX_SERVER_IMAGE` and `$AX_RUNNER_VOLUME_IMAGE`) instead of official release defaults:

```bash
export AX_IMAGE_REPO=<your-registry>   # e.g. gcr.io/my-project
make images                            # prints the digest of each pushed image
export AX_SERVER_IMAGE="$AX_IMAGE_REPO/ax-server@sha256:<digest>"
export AX_RUNNER_VOLUME_IMAGE="$AX_IMAGE_REPO/ax-runner-volume@sha256:<digest>"
./bin/ax install --server-image "$AX_SERVER_IMAGE" --runner-volume-image "$AX_RUNNER_VOLUME_IMAGE"
```

### Tour

After starting a cluster with `make build-local-cluster`, run [`./hack/tour.sh`](../hack/tour.sh) against the current context (override the default stock task image with `AX_TASK_IMAGE` if needed):

```bash
./hack/tour.sh
```

It walks through Tasks, Gateways, Workspaces with setup, suspend and resume, fan-out from a workspace snapshot, atespaces, and Models, and deletes everything it creates when it exits.

## Test

Runs everything, including the mock Substrate gRPC server, in-memory store validation, and API server tests:

```bash
make test        # or: go test -v ./...
```

Smoke test of `ax local start` on a real Kind cluster, with images built into a registry on `localhost` (needs Docker; about 3 minutes):

```bash
make test-local-install
```

With `AX_NODE_IMAGE` set to a node image of `make local-node-image`, the smoke test starts the cluster from it and also fails if the cluster downloads an image or a gVisor release that the node image should hold.

Changing the PostgreSQL schema means adding a migration. [schema-migrations.md](schema-migrations.md) has the rules and the Postgres test command.

## Contributing

See [CONTRIBUTING.md](../CONTRIBUTING.md) for contribution guidelines, CLA requirements, and PR workflows.
