# Security Policy

Please use https://g.co/vulnz to report security vulnerabilities.

We use https://g.co/vulnz for our intake and triage. For valid issues we will do coordination and disclosure here on GitHub (including using a GitHub Security Advisory when necessary).

The Google Security Team will process your report within a day, and respond within a week (although it will depend on the severity of your report).

## Current trust boundary

AX is in heavy development. Until authentication and isolation land, treat a deployment as follows:

- The `ax-server` API has no authentication or authorization. Anyone who can reach it can read, create, suspend, resume and delete any Task, Workspace or Model. Only expose it to trusted clients.
- Atespaces organize resources. They are not a tenant isolation boundary.
- Setting `spec.debug: true` turns on the guest services, which allow arbitrary command execution and file access inside the sandbox. Whoever can create a Task can set it.
- Anything inside a task's sandbox, including the agent and the task runner, should be treated as untrusted. Don't rely on values reported from inside the sandbox for security decisions.

## Opt-in task log streaming

Task log streaming is off by default and must stay off until both of these
are done:

- The API authenticates its callers and authorizes them for an atespace
  ([#376](https://github.com/google/ax/issues/376)). Today any client that
  can reach `ax-server` can request the logs of any task. Filtering by actor
  UID selects the records of one actor. It does not authorize their reader.
- Agent Substrate has a log API for one actor
  ([agent-substrate/substrate#2043](https://github.com/agent-substrate/substrate/issues/2043)).
  Until then `ax-server` reads the Kubernetes log of the worker pod, which
  holds the output of each actor on that worker.

Before you enable it with `--enable-task-logs`, restrict the API to trusted
clients. `--max-task-log-streams` bounds how many streams one `ax-server`
serves, because any client can open one.

Task output is untrusted and is forwarded without secret redaction. A
credential that a task prints appears in its output, in the worker's log, and
in this stream. Keep real credentials out of tasks: let the Gateway inject
them into requests outside the sandbox (see
[Injecting credentials](docs/manifests.md#injecting-credentials)), and give
the task a placeholder. Enabling streaming does not remove this risk.

`ax-server` needs `get` on `pods/log` in each worker-pool namespace. The
default manifests do not grant it. Apply the optional manifest once for each
of these namespaces:

```bash
kubectl apply -n <worker-pool-namespace> -f deploy/task-logs-rbac.yaml
```

The RoleBinding's subject names the namespace where `ax-server` runs,
`ax-system` by default; change it if yours differs. Kubernetes cannot limit
this permission to one actor, so `ax-server` can read the log of each
container in that namespace. Grant it only in namespaces whose worker logs
this deployment may read, and list them in `--task-logs-namespaces`.
