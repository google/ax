# AX Local Installer

Install the `ax` CLI, run AX on a local Kind cluster, run a task, and move it to a remote cluster.

## 1. Install `ax`

```bash
curl -fsSL https://github.com/google/ax/releases/latest/download/install.sh | sh
export PATH="$HOME/.ax/bin:$PATH"
ax version
```

`install.sh` installs `ax` from release `AX_VERSION` into `~/.ax/bin`, verifying its SHA-256 digest, and prints the release's images. It never needs `sudo`. Without `AX_VERSION` it installs the latest stable release. To build and run AX from source instead, see [development.md](development.md).

> [!NOTE]
> On `v0.4.0`, use `ax apply` where this page says `ax create`.

## 2. Start a local cluster

Requirements: a running rootful `docker` or `podman` whose host (or macOS VM) has Linux kernel 6.8+ and at least 4 GiB RAM (6 GiB recommended). On macOS, use OrbStack, Docker Desktop, or Colima:

```bash
brew install docker colima
colima start --cpu 4 --memory 8 --disk 60 --vm-type vz --mount-type virtiofs
```

Then:

```bash
ax local start     # ~3 minutes: Kind cluster "ax-local", Agent Substrate, AX
ax local status
```

`ax` downloads `kind` and `kubectl` into `~/.ax/bin` if they are not on `PATH`, and switches your kubeconfig context to `ax-local`.

- Release builds deploy their matching `ax-server` and `ax-runner-volume` images automatically.
- Task images must be public because the local cluster has no registry credentials.

Or use [AX Studio](https://github.com/agentexecutor/studio) to do this and create tasks from a local UI.

## 3. Run a task

Set `AX_TASK_IMAGE` to any digest-pinned image (for example `alpine:3.21`):

```bash
export AX_TASK_IMAGE="alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab"
cat <<EOF > /tmp/demo-task.yaml
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: demo-task
  atespace: default
spec:
  remoteAccess:
    enabled: true
  profile:
    image: "${AX_TASK_IMAGE}"
  commands: ["sleep", "infinity"]
EOF

ax create -f /tmp/demo-task.yaml   # created suspended
ax resume task demo-task
ax ssh demo-task -- sh -c 'echo hello > /workspace/hello.txt'
ax suspend task demo-task         # checkpoints /workspace
ax resume task demo-task
ax ssh demo-task -- cat /workspace/hello.txt
```

`ax` opens a background tunnel to `ax-server` per kube context; `ax ctx` lists contexts and their tunnels. See [manifests.md](manifests.md) for the full API.

## 4. Deploy to a remote cluster

The cluster needs Kubernetes 1.36+ (GKE 1.37+) with `ClusterTrustBundle` and `PodCertificateRequest` enabled, Agent Substrate `v1.0.0` in `ate-system` with a gVisor `WorkerPool` and a snapshot location, and a default `StorageClass`.

```bash
ax ctx <remote-context>
ax install
ax create -f /tmp/demo-task.yaml   # the same manifest, unchanged
```

To copy a running local task (with its Workspace and Gateway) instead of creating it again:

```bash
ax ctx ax-local
ax promote task demo-task --to <remote-context> --suspend-source
```

`ax promote` does not copy the sandbox's state or the Secrets a Gateway names; `--preflight-only` shows what it would do. Run `ax promote --help` for the other flags.

## 5. Clean up

```bash
ax ctx <remote-context> && ax uninstall   # keeps the ax-postgres PVC and Secret
ax local delete                           # deletes the ax-local cluster and context
rm -rf ~/.ax                              # binaries, tunnels, certificates
```

`ax local stop` pauses the local cluster instead; `ax local start` resumes it. Suspend tasks first so their `/workspace` is saved.
