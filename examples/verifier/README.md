# Verification Example: Iterative Self-Repair

This directory is an example of **isolated verification** in AX, demonstrated through an **iterative self-repair** workflow: a coding agent (`agy-cli`) attempts to fix a bug, an independent verifier `Task` checks the resulting patch in a clean sandbox with hidden tests, and any failure output is fed back into the next attempt until verification passes.

## Why isolate verification?

Running checks in a separate verifier `Task` (instead of trusting the worker's own sandbox) ensures:
- **Clean environment:** The verifier starts from a fresh `Workspace` snapshot, so the worker cannot alter test files, `PATH`, or build tools.
- **Hidden tests:** The verifier's `Workspace` can include tests the worker never sees.
- **Separate network policy:** The worker binds a `Gateway` to reach the Gemini API, while the verifier runs with no `Gateway` (no external egress).

## How it works

1. **Two isolated Workspaces:**
   - [`workspace-worker.yaml`](workspace-worker.yaml) (`wordcount-worker`) uses the `agy-cli` image with `wordcount.py` (`return len(text)`), `test_public.py`, and `AGENTS.md`.
   - [`workspace-verifier.yaml`](workspace-verifier.yaml) (`wordcount-verifier`) uses the stock `python:3.12` image (which includes `python3` and `git`; AX mounts `ax-runner` at runtime) with the same starting code plus `test_hidden.py` (which also requires hyphenated words like `"well-known"` to count as separate words—never exposed to the worker).
2. **Gateway ([`gateway.yaml`](gateway.yaml)):**
   - `gemini` injects the `GEMINI_API_KEY` from the `gemini-api` Kubernetes Secret into requests to `generativelanguage.googleapis.com`.
   - Only the worker `Task` binds `gemini`; the verifier `Task` has no `Gateway`.
3. **Worker ([`task-worker.yaml.tmpl`](task-worker.yaml.tmpl)):**
   - Inherits `spec.profile` from `wordcount-worker` workspace and has no `commands` wrapper: `ax-runner` invokes `/usr/local/bin/ax-launcher` directly with `spec.goal.text` and writes `/workspace/.ax/task-done` when finished. On retry attempts, `spec.goal.text` includes the previous patch and the verifier's failure output.
4. **Verifier ([`task-verifier.yaml.tmpl`](task-verifier.yaml.tmpl)):**
   - Inherits `spec.profile` from `wordcount-verifier` workspace and runs as a self-contained `Task`: its `commands` read `patchB64` from `spec.config` (`$AX_CONFIG_FILE`), apply it on a clean `wordcount-verifier` workspace with `git apply --exclude=test_*.py` (so tests always come from the verifier's `Workspace`), and—if the patch applies cleanly—run `python3 -m unittest discover -v`, writing output to `$AX_OUTPUT_FILE` (`/workspace/.ax/output`) and the exit code to `/workspace/.ax/verify.rc`. If `git apply` fails, the verifier stops without running tests and records the apply error so the worker gets that feedback. Because the command exits `0`, `ax-runner` automatically writes `/workspace/.ax/task-done`.
5. **Coordinator ([`run.sh`](run.sh)):**
   - Creates and resumes `verifier-worker-<attempt>`, waits for `/workspace/.ax/task-done`, and exports `git diff --cached start --binary` over `ax ssh`.
   - Creates and resumes `verifier-check-<attempt>` with the exported patch in `spec.config.patchB64`, and waits for `/workspace/.ax/task-done`.
   - Reads `/workspace/.ax/verify.rc` and `/workspace/.ax/output`; if verification fails, feeds the patch and failure output into `spec.goal.text` for the next attempt.

Both tasks set `spec.remoteAccess.enabled: true` so `ax ssh` can export the worker's patch and read the verifier's result.

## Passing larger diffs

For smaller diffs (like this example), passing the patch inline in `spec.goal.text` or via `spec.config` (`$AX_CONFIG_FILE`) keeps each `Task` self-contained (within AX's 16 KiB `spec.config` / 31 KiB encoded `Task` limits). For larger diffs that exceed those limits, consider:

- **Git:** push the worker's changes to a remote branch and have the verifier (or next worker attempt) fetch that ref.
- **Direct `ax ssh`:** pipe the patch into the running sandbox (for example, `ax ssh <task> -- git apply < patch`). When using `ax ssh` to inject inputs, be careful with the task's startup `commands` so the check or agent does not race ahead before the patch is applied. For example, the default `agy` image immediately runs `/usr/local/bin/ax-launcher` for `spec.goal.text` when `spec.commands` is omitted, so you must override `spec.commands` to wait for a signal/marker file before starting `/usr/local/bin/ax-launcher` (or trigger the check over `ax ssh` after applying the patch).

## Prerequisites

1. A running AX cluster (for example, `ax local start`) with `ax` in `$PATH`.
2. A labeled `gemini-api` Secret in the `default` namespace (same as [the Antigravity quickstart](../../docs/quickstart.md)):

   ```bash
   test -n "$GEMINI_API_KEY" && printf "%s" "$GEMINI_API_KEY" | kubectl create secret generic gemini-api -n default --from-file=api-key=/dev/stdin
   kubectl label secret gemini-api -n default ax.io/credential=true
   ```

## Run

```bash
./examples/verifier/run.sh
```

To target a specific kubeconfig context:

```bash
AX_CONTEXT=ax-local ./examples/verifier/run.sh
```
