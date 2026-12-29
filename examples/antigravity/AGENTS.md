# Instructions for coding agents

These instructions are for a coding agent that runs this example for a user. They run the Antigravity coding agent (`agy`) as an AX task on a local cluster, then check what its sandbox can see. Run the steps below from this folder, one at a time, and check each output before you go on. The [quickstart page](../../docs/quickstart.md) explains each step.

To change these files as an AX contributor, follow the [root AGENTS.md](../../AGENTS.md) instead, and keep `docs/quickstart.md` in sync with them.

## Before you run

- A container engine (Docker Engine, Docker Desktop, OrbStack, or Colima) must be running. `ax local start` checks the rest of its requirements and says what is missing.
- `GEMINI_API_KEY` comes from [Google AI Studio](https://aistudio.google.com/apikey), in a project on the paid tier. The agent task uses agy's default model. In our tests that was Gemini 3.1 Pro, which has no free tier.
- The user exports `GEMINI_API_KEY` in their own shell.

## Boundaries

- **Always:** run the steps in order, check each output against what the step expects, pass the key to `kubectl` only through standard input (step 3), and report what the result files say.
- **Ask first:** before you install the AX CLI, start the local cluster, or delete it, unless the user's request already asks for that. The cluster can hold the user's other tasks.
- **Never:**
  - ask the user to paste the key into the chat, print it, or write it to a file.
  - edit the YAML files, `test_wordcount.py`, or the task's goal to make a step pass.
  - edit the user's shell profile.
  - resume the agent task after it finishes. Its command finds the result file and exits without running the agent again, so create a new task instead.
  - copy `remoteAccess.enabled: true` into production tasks. It is for this local example only, and production tasks should report their result through their own API.

When a step says to wait, check every 15 seconds. If the condition is not met after 10 minutes, stop and follow "If a step fails" in `README.md`.

## Steps

Every command below needs `~/.ax/bin` on the `PATH`. If each command runs in a new shell, start it with `export PATH="$HOME/.ax/bin:$PATH"`.

1. If `ax version` fails or prints a version older than `v0.4.0`, install the CLI. On `v0.4.0`, run `ax apply` wherever a step says `ax create`. Then start AX locally. `ax local start` reuses the local cluster if it already exists:

   ```bash
   curl -fsSL https://github.com/google/ax/releases/latest/download/install.sh | sh
   export PATH="$HOME/.ax/bin:$PATH"
   ax local start
   ax local status
   ```

   `ax local start` takes a few minutes. Go on when `ax local status` shows the AX server as available.

2. Run `ax get tasks`. If it lists `fix-test` or `probe` from an earlier run, delete them, because `ax create` fails for a task that already exists:

   ```bash
   ax delete task fix-test
   ax delete task probe
   ```

3. Store the key in a labeled Secret. The Gateway reads it from there. The first command removes a Secret left by an earlier run:

   ```bash
   kubectl --context ax-local delete secret gemini-api -n default --ignore-not-found
   test -n "$GEMINI_API_KEY" && printf "%s" "$GEMINI_API_KEY" | kubectl --context ax-local create secret generic gemini-api -n default --from-file=api-key=/dev/stdin
   kubectl --context ax-local label secret gemini-api -n default ax.io/credential=true
   ```

   If `GEMINI_API_KEY` is empty, stop and ask the user to export it.

4. Create the Workspace, the files each task starts from, and the Gateway, which lists the hosts a task may reach. If `ax create` reports that one already exists from an earlier run, keep it and go on:

   ```bash
   ax create -f workspace.yaml
   ax create -f gateway.yaml
   ```

   Wait until `ax describe workspace wordcount` shows `SetupComplete True` and `SnapshotReady True`.

5. Run the agent task. New tasks start suspended:

   ```bash
   ax create -f task-agent.yaml
   ax resume task fix-test
   ```

   The task state stays `Running` after the agent finishes, so it is not the result. Wait until `ax ssh fix-test -- cat /workspace/.ax/result` prints the test exit status (`0` means the tests pass). Then read the report:

   ```bash
   ax ssh fix-test -- cat /workspace/.ax/report.txt
   ```

6. Run the probe task, which runs no agent and prints what its sandbox can see:

   ```bash
   ax create -f task-probe.yaml
   ax resume task probe
   ```

   The probe writes `/workspace/.ax/probe-done` after its output. Wait until `ax ssh probe -- test -f /workspace/.ax/probe-done` succeeds, then read the output:

   ```bash
   ax ssh probe -- cat /workspace/.ax/output
   ```

7. If the user asked to keep the cluster, skip the cleanup: the quickstart's next step promotes `fix-test` from it. Otherwise delete the example's objects:

   ```bash
   ax delete task fix-test
   ax delete task probe
   ax delete workspace wordcount
   ax delete gateway gemini
   kubectl --context ax-local delete secret gemini-api -n default
   ```

   Then ask the user whether to delete the local cluster with `ax local delete`.

   Whether or not you cleaned up, end your report by reminding the user to unset `GEMINI_API_KEY` in their shell when they are done with the example, and to revoke the key in Google AI Studio if they created it for this example.

## Report to the user

Report what the result files say, not the task state: AX does not record whether a task's command passed or failed.

- The agent task's report: the agent's change (`git diff --stat start`), the hash of `test_wordcount.py`, and the test result.
- The probe output, line by line:
  - the value of `GEMINI_API_KEY` inside the sandbox: the word `placeholder` from `task-probe.yaml`, never the real key
  - the test result in the probe's own copy of the Workspace, and the hash of `test_wordcount.py`
  - the HTTP status of the Gemini call, and the result for the host the Gateway does not list.
