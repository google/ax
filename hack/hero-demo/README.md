# AX v0.1 hero demo harness (`hack/hero-demo/`)

A development harness for the four-step AX v0.1 developer demo. It runs the steps in order and prints a scoreboard (`🟢 PASS` / `🟡 STUB` / `🔴 FAIL`), so the demo is tracked in one script on `main` while its pieces land. Steps that depend on work still in progress are `🟡 STUB`, each with a `TODO` in [`run.sh`](./run.sh).

## Running it

```bash
./hack/hero-demo/run.sh                                  # no cluster calls; always runs cleanly
RUN_LIVE_STEPS=1 ./hack/hero-demo/run.sh                 # run what works on main against the AX server of your kube context
./hack/hero-demo/run.sh --step 2                         # one step only
RUN_LIVE_STEPS=1 ./hack/hero-demo/run.sh --remote-context <kube-context>  # and promote the starter task there (Step 4)
```

`./hack/hero-demo/run.sh --help` lists the environment variables.

## The four steps

| Step | Function in `run.sh` | What it verifies | Manifest |
| :--- | :--- | :--- | :--- |
| 1. Local Up | `step1_local_up` | `ax-server` is reachable from the current kube context | |
| 2. Starter Task | `step2_starter_task_session` | A starter image (Antigravity) runs, adds code and tests, and passes the unit tests | [`workspace.yaml`](./workspace.yaml), [`gateway.yaml`](./gateway.yaml), [`task-starter.yaml`](./task-starter.yaml) |
| 3. Custom Image Task | `step3_custom_image_task` | A second Task runs in the same workspace with a custom image and command, with no starter template, and survives suspend/resume | [`task-custom.yaml`](./task-custom.yaml) |
| 4. Remote Cluster Promotion | `step4_remote_promote` | The starter task, with its Gateway and Workspace, is promoted in one command to an existing remote Substrate 1.0 cluster | |

## What works on `main` today

With `RUN_LIVE_STEPS=1`, the harness calls:

- Step 1: `ax get workspaces`, to check `ax-server` is reachable.
- Step 2: check that the cluster has the `hero-demo-gemini` Secret with the `ax.io/credential=true` label (with `kubectl`, when it is installed), `ax apply -f workspace.yaml`, `ax apply -f gateway.yaml`, and `ax apply -f task-starter.yaml`, then `ax resume`, and wait until the agent has finished with output and the unit tests pass.
- Step 3: `ax apply -f workspace.yaml` and `ax apply -f task-custom.yaml`, then `ax resume`; once the task's command has started, `ax suspend` and `ax resume`, and wait until the command has finished with output. The command waits on its first run and runs the unit tests after the resume; the step fails unless they pass.
- Step 4: `ax promote task hero-demo-starter-task --to <remote> --replace --suspend-source`, then wait until the promoted task's agent has finished and passed the unit tests on the remote cluster.

AX leaves command completion and output on the data plane ([#756](https://github.com/google/ax/pull/756)): the task stays `Running` once the sandbox is up. So both tasks set `spec.commands` that write their exit status to `$AX_WORKSPACE/.ax/hero-demo-exit-code` when they finish, and the harness reads it, and the output in `$AX_WORKSPACE/.ax/output` (`$AX_OUTPUT_FILE`), over `ax ssh` (both tasks set `spec.debug`). The starter task's command runs the image's launcher, as `ax-runner` does for a task with a goal and no commands, and does not run the agent again once it has recorded a status.

`task-starter.yaml` pins the published Antigravity CLI starter image (`ghcr.io/agentexecutor/agy-cli`, `v0.0.0-rc.5`, pinned by digest as Substrate requires); pass `STARTER_IMAGE=<image>@sha256:<digest>` to override it for local testing. The manifests find the workspace in `$AX_WORKSPACE`, so the runner volume image (`ax install --runner-volume-image` or `AX_RUNNER_VOLUME_IMAGE`) must be newer than v0.4.0-rc.2.

Step 4 remains `🟡 STUB` unless `REMOTE_CONTEXT` or `--remote-context` is set. Step 3 shows `ax suspend` and `ax resume`.

The manifests use the `v1alpha1` schema on `main`. The starter task reaches the Gemini API through the Gateway in [`gateway.yaml`](./gateway.yaml), which names the Secret that holds the API key.
