# Writing manifests

`Task`, `Workspace`, `Gateway`, and `Model` manifests can live in one multi-document YAML file. The examples below show every kind; [`examples/simple.yaml`](../examples/simple.yaml) is the smallest working Task.

Resources are immutable once created: `ax create` fails for a resource that already exists. To change one, create it under a new name, or delete it and create it again.

`metadata.name` and `metadata.atespace` become Substrate resource names, so they must be lowercase RFC 1123 labels: at most 63 lowercase alphanumeric characters or `-`, starting and ending with an alphanumeric character. `ax create` rejects anything else up front rather than letting Agent Substrate refuse it.

When `metadata.atespace` is omitted, `ax create -a team-a -f manifest.yaml` uses `team-a`. Without `-a` or `--atespace`, the manifest's atespace is preserved, or defaults to `default` if omitted. If an explicit flag disagrees with `metadata.atespace`, that resource is rejected before it is submitted.

`metadata.uid`, `metadata.createTime`, `metadata.updateTime`, `metadata.deleteTime`, and `status` are assigned by the server and ignored in a manifest, so the output of `ax get <kind> <name> -o yaml` can be used as a manifest as it is.

## Task

```yaml
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: task123
  atespace: default
  labels:
    team: platform
spec:
  profile:
    image: "ghcr.io/my-org/my-agent-image@sha256:..."   # image or ateTemplate.name; pinned by digest. Omit spec.profile to use the Workspace's
    resources:
      limits:
        cpu: "2"
        memory: "4Gi"
    # Or use an existing Substrate ActorTemplate directly (mutually exclusive with image and resources):
    # ateTemplate:
    #   name: "base-tmpl"
    #   atespace: "shared"   # optional; defaults to the task's atespace

  commands: ["python", "agent.py"]
  env:
    - name: ENVIRONMENT
      value: "production"

  workspace:
    name: default-workspace
    path: "/workspace"   # optional; this is the default

  goal:
    text: "Fix the failing unit tests."

  sessionId: "session-42"   # optional; defaults to metadata.uid on creation
  debug: true               # serve guest services inside the sandbox so `ax ssh` works; off by default
```

### Task lifecycle (initial `Suspended` phase)

`ax create` provisions a new task's `ActorTemplate` and `Actor` in the `Suspended` phase (`Ready=False`, `Reason=Suspended`) without running `spec.commands` immediately. Start execution by resuming the task:

```bash
ax resume task task123
```

`ax resume` waits for the sandbox and workspace to report `Ready=True`, which is also required before connecting with `ax ssh`. Run `ax suspend task task123` to checkpoint the sandbox and pause it again.

### Actor identity

`status.actorUid` is the current actor's Substrate UID, also recorded as
`ate.actor.uid` in Substrate telemetry. Use it to correlate a task with
Substrate logs and events. `ax describe task <name>` shows it as `Actor UID`.
AX reads it from Substrate on each get or list and never stores it. It changes
if the actor is recreated and is empty when the actor is missing or Substrate
cannot be reached; `describe` shows `<none>` in those cases.

### Compute profile and image references

`spec.profile` configures the task's sandbox compute environment (`image` and `resources.limits`, or a mutually exclusive `ateTemplate.name` referencing an existing `ActorTemplate`, in the task's atespace unless `ateTemplate.atespace` names another).

A Task runs the image named by its `spec.profile.image` or `spec.profile.ateTemplate.name`; there is no server-wide default image. When a task binds a `Workspace`, profile selection operates on the **whole `Profile`** rather than merging individual fields:

- **Omitted `Task.spec.profile` (warm path):** the task uses `Workspace.spec.profile` and starts directly from the Workspace's pre-warmed snapshot. ax-server rejects a Task that omits `spec.profile` unless it binds a Workspace whose `spec.profile` sets `image` or `ateTemplate.name`.
- **Explicit `Task.spec.profile` (independent override / cold-boot on mismatch):** it must set `image` or `ateTemplate.name` and is used **as-is**; `Workspace.spec.profile` never constrains or leaks fields into it. Unset `resources.limits` default to `1` CPU (`1000m`) and `512Mi` memory, never to `Workspace.spec.profile`. If the profile differs from `Workspace.spec.profile`, the task misses the pre-warmed snapshot and cold-boots to run workspace setup in its own sandbox first.

Substrate requires `spec.profile.image` (and a Workspace's `spec.profile.image`) to be pinned by digest, e.g. `ghcr.io/my-org/my-agent-image@sha256:...`. A tag-only reference such as `my-agent:v1` is rejected when the ActorTemplate is created, because a tag can move and would silently invalidate the actor's snapshots. If that happens `ax create` fails with the Substrate error and the task is not created. Resolve a tag to its digest with `docker buildx imagetools inspect <image:tag>` or `crane digest <image:tag>`.

### Binding a workspace

A task binds at most one `Workspace` through `spec.workspace`. The binding needs a `name`; without a `path` the workspace is mounted at `/workspace`. That path is the working directory of `spec.commands`, and the task reports `WorkspaceReady` once the workspace is prepared. A task with no `workspace` gets an empty working directory at `/workspace`. `spec.commands`, the workspace's `spec.setup` commands and `ax ssh` sessions find the path in `AX_WORKSPACE`.

The bound `Workspace` must already exist in the task's atespace. Creating a task that binds a missing workspace fails with `FailedPrecondition` and stores nothing. `ax create` creates documents in file order, so list a `Workspace` before the `Task` that binds it. A `Workspace` cannot be deleted while a task binds it.

To work on content from several sources, put it all in one `Workspace`, for example by listing several repositories under `spec.setup.git` or adding files through `spec.setup.files`.

### Binding a gateway

A task binds at most one `Gateway` through `spec.gateway`, for example `gateway: {name: review-bot-gw}`, and can reach only the external hosts that gateway's rules allow. A task with no `gateway` has no external network access. Workspace setup runs in the task's sandbox, so the same rules apply to it: allow the hosts that the workspace's `spec.setup` reaches, such as its Git repositories.

A task gets a copy of the gateway's rules when it is created. A `Gateway` is immutable, so those stay the rules of the `Gateway` the task names. The bound `Gateway` must already exist in the task's atespace, so list it before the `Task` that binds it, and it cannot be deleted while a task binds it.

If Agent Substrate refuses one of the rules, `ax create` fails and the task is not created.

### Binding a budget

Not available yet: ax-server rejects a task that sets `spec.budget` until [Budgets](#budget) are enforced.

A task binds at most one `Budget` through `spec.budget`, for example `budget: {name: standard-cap}`. The Budget's limits cap what this task alone uses: tasks that bind the same Budget do not share usage. When the task reaches a limit, AX suspends it with its workspace intact and refuses to resume it.

### Sizing the sandbox

`spec.profile.resources.limits` caps the CPU and memory of the task's sandbox. The controller copies the limits onto the Substrate `ActorTemplate` it provisions for the task, using Kubernetes quantity syntax (`500m`, `2`, `4Gi`). Only `cpu` and `memory` are supported, each quantity must be greater than zero, and the CPU limit must be below 1000 cores. `ax create` rejects values outside these rules, and a task whose limits Substrate refuses is not created rather than run without them. Because Substrate requires both CPU and memory limits on every `ActorTemplate`, any omitted dimension defaults to `1` CPU (`1000m`) and `512Mi` memory.

Substrate sizes sandboxes by limits alone, so `spec.profile.resources.requests` is not supported and `ax create` rejects a manifest that sets it.

### Goal and session ID

- **`spec.goal.text`** is an optional natural-language description of the task's objective, delivered as part of the task metadata.
- **`spec.sessionId`** associates related tasks or multi-turn runs with one correlation ID. When omitted, `CreateTask` defaults it to the server-assigned `metadata.uid`. Setting this field alone does not persist conversation history. See [Sessions](session.md).

### Runner configuration

`spec.config` is an arbitrary YAML object of per-task settings for the task's [runner](runner.md) or command. AX stores it and hands it over unchanged as part of the `Task`, both in `AX_TASK_YAML` and from the `/metadata/v1alpha1/ax/task` endpoint, so one runner image can serve many tasks that differ only in their settings. Nested maps and lists are kept as they are, instead of being flattened into `spec.env` strings.

The control plane does not interpret `spec.config`; its schema belongs to the runner. `ax create` only rejects a config that is not an object or whose JSON encoding exceeds 16 KiB. The whole task, config included, must also stay under 31 KiB once encoded as YAML, because it reaches the runner in a single environment variable and Substrate caps each value at 32 KiB. Numbers are stored as JSON numbers (double precision), so quote large integers or IDs that must survive exactly. Like the rest of the spec, the config is immutable once the task is created: changing it means creating a new task.

`spec.config` is stored in plain text and shown by `ax get task -o yaml` and `ax describe task`, so don't put credentials in it. Use secrets instead, for example `Model.spec.secretKey`.

Inside the task, the command can read its config through the metadata server:

```bash
curl -s "$AX_METADATA_URL/metadata/v1alpha1/ax/task" | yq .spec.config
```

## Workspace

Workspaces are **immutable** once created (`CreateWorkspace`): creating a Workspace that already exists fails, with `AlreadyExists` for an identical manifest and `FailedPrecondition` for a modified one. To evolve an environment cleanly, create a new Workspace name (for example `backend-ws-v2`) and delete the old one once tasks drain.

```yaml
apiVersion: ax.io/v1alpha1
kind: Workspace
metadata:
  name: default-workspace
  atespace: default
spec:
  profile:
    image: "ghcr.io/my-org/my-agent-image@sha256:..."
    resources:
      limits:
        cpu: "2"
        memory: "4Gi"
    # Or use an existing Substrate ActorTemplate directly (mutually exclusive with image and resources):
    # ateTemplate:
    #   name: "base-tmpl"
    #   atespace: "shared"   # optional; defaults to the workspace's atespace

  setup:
    git:
      - name: origin
        repo: "https://github.com/chalk/chalk.git"
        ref: "main"                  # branch, tag, or commit SHA (defaults to "main")
        dir: "."                     # relative to workspace root (defaults to repo basename)
        depth: 1                     # optional shallow clone depth (>= 0)
    files:
      - path: "AGENTS.md"
        content: |
          # Project Guidelines
          - Run `npm test` before submitting changes.
          - Keep dependencies minimal.
    skills:
      registries:
        - provider: google
          project: my-gcp-project
          query: "skills.tags:nodejs"
      path: "/workspace/.ax/skills"  # optional; defaults to <workspace>/.ax/skills
    commands:
      - "npm ci --prefer-offline"
    # gateway:                       # egress for setup only; the Gateway must already exist
    #   name: build-egress

  mcp:
    registries:
      - provider: google
        project: my-gcp-project
        query: "mcp.tags:build"
    servers:
      - name: git-tools
        endpoint: "http://git-mcp.default.svc.cluster.local:8080/mcp"
      - name: local-stdio
        command: "git-mcp"
        args: ["--repo", "/workspace"]
```

### Workspace fields

- **`spec.profile`** defines the compute profile pre-warmed upon Workspace creation for fast warm task startup (`image` and `resources.limits`, which synthesize an AX-managed `ActorTemplate` defaulting to `ROOTFS` snapshot fidelity, or a mutually exclusive `ateTemplate.name` referencing an existing `ActorTemplate`, in the workspace's atespace unless `ateTemplate.atespace` names another). It must set `image` or `ateTemplate.name`, and a Workspace with setup steps must set it, because setup runs in a sandbox started from it. Tasks that bind this Workspace and omit `Task.spec.profile` use `Workspace.spec.profile` as their default profile and start warm from the snapshot; tasks that set their own `Task.spec.profile` use it as-is without field-merging from `Workspace.spec.profile` (cold-booting workspace setup when the profiles differ). Because `ateTemplate.name` is used directly without `BuildActorTemplate`, a user-supplied template must provide the [sandbox contract](sandbox.md) itself (`ax-runner` entrypoint, HTTP `/readyz` wakeup probe on port 80, durable `/workspace` volume, and the `egress-trust-bundle` `SystemInfo` mount at `/run/ate/egress-trust-bundle/trust-bundle.pem` for Gateway HTTPS).
- **`spec.setup`** groups deterministic environment preparation steps executed once when initializing the workspace volume:
  - `git`: HTTPS repositories cloned under the workspace directory (`dir` must stay within the workspace root and differ for each repository; `ref` accepts a branch, tag, or commit SHA and defaults to `"main"`; `depth` optionally configures `--depth`).
  - `files`: inline files written under the workspace directory (relative paths that traverse outside the workspace root are rejected).
  - `skills`: skill registries (`provider`, `project`, `query`) and optional destination `path` (defaults to `<workspace>/.ax/skills`).
  - `commands`: deterministic shell commands executed sequentially (`sh -c`) inside the workspace, whose path is in `AX_WORKSPACE`, after git/files/skills complete (30m timeout per command). A non-zero exit or timeout aborts workspace setup without recording the initialization marker.
  - `gateway`: optional `Gateway` binding for setup-time network egress (applies to the setup actor only; tasks do not inherit it).
- **`spec.mcp`** declares static `servers` (remote `endpoint` or local `command`/`args`) and `registries` (`provider`, `project`, `query`) read by agents through the in-sandbox metadata server.

### Workspace pre-warming

A Workspace with a `spec.profile` or any `spec.setup` step is pre-warmed when it is created. `ax create` returns once that finishes (the CLI waits up to 5 minutes), so it takes as long as the image pull, the setup steps, and the snapshot upload:

1. `ax-server` starts a temporary setup actor from the workspace's profile.
2. The actor runs `spec.setup` in `/workspace`.
3. `ax-server` suspends the actor, tags its snapshot, and deletes the actor.

`ax describe workspace <name>` shows the result: `Phase` is `Ready`, and the `SnapshotReady` condition names the snapshot tag. A task that binds the Workspace at the default path (`/workspace`) is created from that tag, so `spec.setup` does not run again; `ax describe task <name>` shows `Workspace seeded from snapshot tag <tag>` on its `WorkspaceReady` condition. A task that mounts the Workspace at another `spec.workspace.path` skips the snapshot and runs setup in its own sandbox.

If setup fails, `Phase` is `Failed` and `Last Error` holds the cause; delete the Workspace and create it again. If the create is interrupted, `Phase` stays `Preparing` and creating the same manifest again retries.

## Gateway

A `Gateway` lists the external traffic a task may send. Traffic that matches no rule is refused. Gateways are **immutable** once created: to change the rules, create a Gateway under a new name (for example `review-bot-gw-v2`) and bind new tasks to it.

```yaml
apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: review-bot-gw
  atespace: default
spec:
  egress:
    - https:
        hostnames: ["api.anthropic.com"]
        effects:
          replaceHeaders:
            - header: x-api-key
              credentialUri: "ate-secret://k8s.io/default/default/anthropic-creds/api-key"
    - https:
        hostnames: ["github.com", "api.github.com", "*.githubusercontent.com"]
    - tlsPassthrough:
        hostnames: ["smtp.example.com"]
        ports:
          numbers: [465]
```

Each entry of `spec.egress` is an Agent Substrate `EgressRule` and sets exactly one of:

- `http`: cleartext HTTP to the named hosts, on port 80 unless `ports` is set.
- `https`: HTTPS to the named hosts, on port 443 unless `ports` is set. The egress gateway intercepts these connections so that it can apply `effects` to each request.
- `tlsPassthrough`: TLS to the named hosts, forwarded without decryption. `ports` is required. The connection must begin with TLS: a protocol that starts in cleartext and upgrades, such as PostgreSQL's, does not match.

`hostnames` are lowercase DNS names. `*` can stand for the whole leftmost label: `*.example.com` matches `api.example.com`, but not `example.com` or `a.b.example.com`. `ports` is either `numbers: [443, 8443]` or `all: {}`.

### Injecting credentials

`effects.replaceHeaders` adds a credential to matching requests outside the sandbox, so the task never holds it. The task sends the header with any placeholder value, and the egress gateway replaces that value with `prefix` followed by the credential that `credentialUri` names. A request that does not send the header is forwarded unchanged. Every host the rule matches gets the credential, including each host a wildcard hostname matches, so use a wildcard only where every host under it should receive it. On an `http` rule the credential leaves the egress gateway in cleartext, so replace headers there only where something else encrypts the connection, such as a service mesh.

A tool sends the header only when it has a key, so give it a placeholder: set the variable it reads its key from to any value, in the task's `spec.env` or in the image. For the gateway above:

```yaml
spec:
  gateway:
    name: review-bot-gw
  env:
    - name: ANTHROPIC_API_KEY
      value: placeholder   # replaced with the real key outside the sandbox
```

`credentialUri` has the form `ate-secret://<provider>/<path>` and is resolved by a credential provider registered with Agent Substrate. For the bundled Kubernetes Secrets provider it is `ate-secret://k8s.io/default/<namespace>/<secret>/<key>`. That provider denies by default: matching requests get a 403 until a cluster admin grants the task's atespace the Secret's namespace in the `k8s-credential-provider-namespace-policy` ConfigMap in `ate-system`. A grant can be limited to Secrets with given labels, such as `ax.io/credential: "true"`, so that other Secrets in that namespace stay out of reach. See Substrate's [egress credential injection](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/egress-credential-injection.md) guide.

Instead of `credentialUri`, a header can take `actorJwt`: the egress gateway then injects a short-lived JWT that identifies the task, signed by Agent Substrate. See [Actor JWTs](https://github.com/agent-substrate/substrate/blob/v1.1.0/docs/guides/egress-credential-injection.md#actor-jwts) in the same guide.

### What `ax create` rejects

`ax create` rejects a rule that:

- uses `*` alone as a hostname, which would match every host, including hosts inside the cluster;
- names an IP address;
- names `localhost` or a name under it, which would be the egress gateway's own: a task reaches its own localhost without a rule;
- is a `tlsPassthrough` rule without `ports`.

A hostname can name a service inside the cluster, such as `git-mcp.default.svc.cluster.local`: the egress gateway resolves it and connects from inside the cluster. Name only the hosts the task should reach.

Substrate checks the rest of a rule's syntax when a task that binds the gateway is created.

## Budget

Not available yet: `ax create` does not accept `kind: Budget`. This section describes the manifest.

A `Budget` sets the most that may be used of each unit, such as tokens. It holds only limits, so many tasks and sessions can use the same one: each task that [binds it](#binding-a-budget) gets a cap of its own, and a session gets one cap for all of its tasks.

```yaml
apiVersion: ax.io/v1alpha1
kind: Budget
metadata:
  name: standard-cap
  atespace: default
spec:
  limits:
    tokens: 5000000
    acme.io/eval_runs: 25
```

`spec.limits` maps each unit to its maximum cumulative usage. It needs at least one entry, and a limit is a whole number that is not negative. The cluster's operator configures which units exist, and a Budget that limits any other unit is rejected.

A unit is a name such as `tokens`, optionally with a domain prefix, as in `acme.io/eval_runs`. It is at most 253 characters long, prefix included, uses lowercase letters, digits, `-`, `_`, and `.`, and starts and ends with a letter or digit.

## Model

`google` is the only supported `provider` for now. Store the API key in a Secret:

```bash
kubectl create secret generic gemini-api-secret --from-literal=GEMINI_API_KEY="AIzaSy..."
```

Then reference it from the `Model`:

```yaml
apiVersion: ax.io/v1alpha1
kind: Model
metadata:
  name: default-model
  atespace: default
spec:
  provider: google
  model: gemini-3.8-flash
  secretKey:
    name: gemini-api-secret
    key: GEMINI_API_KEY
```

## AgentService sessions

The preview [AgentService API](../pkg/apis/v1alpha1/agent_service.proto) creates a managed Task for each session. Configure the server with a digest-pinned uniharness image. The following fields belong to the `CreateSession` RPC.

| Request field | Behavior |
|---|---|
| `atespace` | Omit or use `default`. Other atespaces fail with `InvalidArgument` before provisioning. |
| `session_id` | Optional UUID. AX generates one if omitted. |
| `agent` | `agy` (default), `claude`, or `codex`. |
| `model` | Optional model ID understood by that agent. Omit to let the CLI choose. If agy rejects the ID, the turn fails before sending the prompt. This field is independent of AX Model resources. |
| `resources.limits.cpu` | CPU limit in Task quantity syntax. Defaults to `2`. |
| `resources.limits.memory` | Memory limit in Task quantity syntax. Defaults to `4Gi`. |
| `gateway.name` | An existing Gateway in `default`. When omitted, AX creates or reuses the agent's default Gateway. |

The default Gateway reads a Secret labeled `ax.io/credential=true` in the `default` namespace. Use `gemini-api-secret` with `GEMINI_API_KEY` for agy, `anthropic-api-secret` with `ANTHROPIC_API_KEY` for Claude, or `openai-api-secret` with `OPENAI_API_KEY` for Codex. The [example client](../examples/agent/main.go) accepts `-agent`, `-model`, `-cpu`, `-memory`, and `-gateway`.

A session processes one input or compaction at a time. Follow its events with `StreamEvents` and resume with the last received event's `seq`. `Session.last_seq` reports the latest sequence available from that service. Compaction publishes its own `RUNNING` and `IDLE` events with `compaction` set. If an external suspension or crash interrupts an input, the terminal `IDLE` event carries an error. AX does not resubmit the input.
