# AX v0.1 hero demo harness (`hack/hero-demo/`)

A development harness for the five-step AX v0.1 developer demo. It runs the steps in order and prints a scoreboard (`🟢 PASS` / `🟡 STUB` / `🔴 FAIL`), so the demo is tracked in one script on `main` while its pieces land. Steps that depend on work still in progress are `🟡 STUB`, each with a `TODO` in [`run.sh`](./run.sh).

## Running it

```bash
./hack/hero-demo/run.sh                                  # no cluster calls; always runs cleanly
RUN_LIVE_STEPS=1 ./hack/hero-demo/run.sh                 # run what works on main against the AX server of your kube context
./hack/hero-demo/run.sh --step 3                         # one step only
RUN_LIVE_STEPS=1 ./hack/hero-demo/run.sh --remote-context <kube-context>  # and promote the starter task there (Step 5)
```

`./hack/hero-demo/run.sh --help` lists the environment variables.

## The five steps

| Step | Function in `run.sh` | What it verifies | Manifest |
| :--- | :--- | :--- | :--- |
| 1. Local Up | `step1_local_up` | `ax-server` is reachable from the current kube context | |
| 2. Warm Workspace Snapshot | `step2_warm_workspace` | The workspace's `spec.setup` is captured in a warm snapshot, and tasks attach to it without re-running setup | [`workspace.yaml`](./workspace.yaml) |
| 3. Starter Task | `step3_starter_task_session` | A starter image (Antigravity) runs, adds code and tests, and passes the unit tests | [`gateway.yaml`](./gateway.yaml), [`task-starter.yaml`](./task-starter.yaml) |
| 4. Custom Image Task | `step4_custom_image_task` | A second Task runs in the same workspace with a custom image and command, with no starter template, and survives suspend/resume | [`task-custom.yaml`](./task-custom.yaml) |
| 5. Remote Cluster Promotion | `step5_remote_promote` | The starter task, with its Gateway and Workspace, is promoted in one command to an existing remote Substrate 1.0 cluster | |

## What works on `main` today

With `RUN_LIVE_STEPS=1`, the harness calls:

- Step 1: `ax get workspaces`, to check `ax-server` is reachable.
- Step 2: `ax create -f workspace.yaml`, which waits for the pre-warm, then `ax describe workspace` to check `SnapshotReady`.
- Step 3: check that the cluster has the `hero-demo-gemini` Secret with the `ax.io/credential=true` label (with `kubectl`, when it is installed), `ax create -f gateway.yaml` and `ax create -f task-starter.yaml`, then `ax resume`, and wait until the agent has finished with output and the unit tests pass.
- Step 4: `ax create -f task-custom.yaml`, then `ax resume`; once the task's command has started, `ax suspend` and `ax resume`, and wait until the command has finished with output. The command waits on its first run and runs the unit tests after the resume; the step fails unless they pass.
- Step 5: `ax promote task hero-demo-starter-task --to <remote> --replace --suspend-source`, then wait until the promoted task's agent has finished and passed the unit tests on the remote cluster.

AX leaves command completion and output on the data plane ([#756](https://github.com/google/ax/pull/756)): the task stays `Running` once the sandbox is up. So both tasks set `spec.commands` that write their exit status to `$AX_WORKSPACE/.ax/hero-demo-exit-code` when they finish, and the harness reads it, and the output in `$AX_WORKSPACE/.ax/output` (`$AX_OUTPUT_FILE`), over `ax ssh` (both tasks set `spec.debug`). The starter task's command runs the image's launcher, as `ax-runner` does for a task with a goal and no commands, and does not run the agent again once it has recorded a status.

`task-starter.yaml` pins the published Antigravity CLI starter image (`ghcr.io/agentexecutor/agy-cli`, `v0.0.0-rc.5`, pinned by digest as Substrate requires); pass `STARTER_IMAGE=<image>@sha256:<digest>` to override it for local testing. The manifests find the workspace in `$AX_WORKSPACE`, so the runner volume image (`ax install --runner-volume-image` or `AX_RUNNER_VOLUME_IMAGE`) must be newer than v0.4.0-rc.2.

Step 5 remains `🟡 STUB` unless `REMOTE_CONTEXT` or `--remote-context` is set. Step 4 shows `ax suspend` and `ax resume`.

## Checking the warm snapshot by hand

Step 2 waits for the pre-warm, so the first run takes as long as the image pull, `spec.setup`, and the snapshot upload. Later runs keep the workspace that exists and return at once.

```bash
ax create -f hack/hero-demo/workspace.yaml
ax describe workspace hero-demo-ws         # Phase: Ready; SnapshotReady names the tag ws-<workspace>-<template>-r1
ax describe task hero-demo-starter-task    # WorkspaceReady: "Workspace seeded from snapshot tag <the same tag>"
ax ssh hero-demo-starter-task -- ls /workspace/app   # after `ax resume`: the files spec.setup wrote
```

While the create runs, `kubectl -n ax-system logs deploy/ax-server -f` shows `provisioning workspace setup actor`. Workspaces are immutable, so to pre-warm again, or to change `STARTER_IMAGE`, delete the tasks and then `ax delete workspace hero-demo-ws`. A cluster that Step 5 promoted to has its own copy of the workspace, to delete the same way.

The manifests use the `v1alpha1` schema on `main`. The starter task reaches the Gemini API through the Gateway in [`gateway.yaml`](./gateway.yaml), which names the Secret that holds the API key. Later runs keep the Gateway that exists, so to change `gateway.yaml`, delete the starter task and then `ax delete gateway hero-demo-gw`.
