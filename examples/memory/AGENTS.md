# Running the Memory & Sessions example

Follow these steps when the user asks you to run and explain the AX Memory & Sessions example in `examples/memory/`.

## Boundaries

- **Always:** run the steps in order, verify each task's `/workspace/.ax/result` and `/workspace/.ax/report.txt`, pass the GCP OAuth token to `kubectl` only via stdin, and explain what each step proved in plain language.
- **Ask first:** before installing the AX CLI, starting or deleting the local cluster, or creating a new Vertex AI Agent Engine in the user's GCP project (unless the user already asked you to).
- **Never:**
  - print, echo, or log the GCP OAuth access token or write it to disk.
  - edit the YAML files, unit tests, or task goals to force a step to pass.
  - reuse a finished task by calling `ax resume` again (delete and re-apply it instead).
  - copy `debug: true` into production tasks.

When waiting for `/workspace/.ax/result`, poll every 5–10 seconds (up to 5 minutes per task). If a step fails, follow "If a step fails" in `README.md`.

## Steps

Ensure `ax` is on `PATH` (for example `export PATH="$HOME/.ax/bin:$PATH"`).

1. **Check prerequisites**:
   - Confirm `ax local status` shows `ax-local` running (if not, ask the user before running `ax local start`).
   - Confirm `GOOGLE_CLOUD_PROJECT` and `AGENT_ENGINE_ID` are set (or inspect `gcloud config get-value project` and ask the user for their `AGENT_ENGINE_ID`).
   - Set:
     ```bash
     export VERTEX_LOCATION="${VERTEX_LOCATION:-us-central1}"
     export ADK_MODEL="${ADK_MODEL:-gemini-3-flash-preview}"
     export AX_USER_ID="ax-memory-demo-$(date +%s)"
     export AX_DEMO_SESSION_1="memory-demo-s1-$(date +%s)"
     export AX_DEMO_SESSION_2="memory-demo-s2-$(date +%s)"
     export AX_VARS='$GOOGLE_CLOUD_PROJECT $VERTEX_LOCATION $AGENT_ENGINE_ID $AX_USER_ID $AX_DEMO_SESSION_1 $AX_DEMO_SESSION_2 $ADK_MODEL'
     ```

2. **Clean any leftover tasks from earlier runs**:
   ```bash
   for t in memory-probe memory-turn-1 memory-turn-2 memory-cross-repo; do
     ax delete task "$t" 2>/dev/null || true
   done
   ```

3. **Store a short-lived GCP OAuth token in Secret `default/gcp-token`** (never print `$GCP_TOKEN`):
   ```bash
   GCP_TOKEN=$(gcloud auth application-default print-access-token | tr -d '[:space:]')
   kubectl --context ax-local -n default delete secret gcp-token --ignore-not-found
   test -n "$GCP_TOKEN" && printf "%s" "$GCP_TOKEN" | kubectl --context ax-local -n default create secret generic gcp-token --from-file=token=/dev/stdin
   kubectl --context ax-local -n default label secret gcp-token ax.io/credential=true
   unset GCP_TOKEN
   ```

4. **Apply the Gateways and Workspaces directly** (no `envsubst` needed):
   ```bash
   ax apply -f gateway.yaml
   ax apply -f workspace-ratelimit.yaml
   ax apply -f workspace-cache.yaml
   ```
   Wait until `ax describe workspace ratelimit-ws` and `ax describe workspace cache-ws` both show `SnapshotReady True` (the first run installs `google-adk[gcp]` once into each snapshot).

5. **Run Step 0 (`task-probe.yaml`)**:
   ```bash
   envsubst "$AX_VARS" < task-probe.yaml | ax apply -f -
   ax resume memory-probe
   ```
   Wait for `/workspace/.ax/result`, then read `/workspace/.ax/report.txt`. Confirm `GOOGLE_OAUTH_ACCESS_TOKEN=placeholder`, Vertex AI returns `HTTP 200`, and both `storage.googleapis.com` and `example.com` are blocked.

6. **Run Step 1 (`task-1-fix.yaml`)**:
   ```bash
   envsubst "$AX_VARS" < task-1-fix.yaml | ax apply -f -
   ax resume memory-turn-1
   ```
   Wait for `/workspace/.ax/result` (`0`), then read `/workspace/.ax/report.txt`. Confirm a new Vertex AI Session was created, `unittest` passed, and events were consolidated into Memory Bank.

7. **Run Step 2 (`task-2-review.yaml`)**:
   ```bash
   envsubst "$AX_VARS" < task-2-review.yaml | ax apply -f -
   ax resume memory-turn-2
   ```
   Wait for `/workspace/.ax/result` (`0`), then read `/workspace/.ax/report.txt`. Confirm `PASS: resumed existing Vertex AI Session`, the reviewer accurately summarized Turn 1's `time.monotonic()` fix, and the 4-thread benchmark ran.

8. **Run Step 3 (`task-3-cross-repo.yaml`)**:
   ```bash
   envsubst "$AX_VARS" < task-3-cross-repo.yaml | ax apply -f -
   ax resume memory-cross-repo
   ```
   Wait for `/workspace/.ax/result` (`0`), then read `/workspace/.ax/report.txt`. Confirm `prior_events=0` (brand-new session), Memory Bank recalled the Turn 1 preferences, `unittest` passed, and all three AST checks printed `True` (`uses_monotonic=True`, `has_type_hints=True`, `has_notes_docstring=True`).

9. **Ask the user whether to clean up** the tasks, workspaces, gateways, and `gcp-token` Secret.

## Report to the user

After all four steps finish, present a concise walkthrough explaining:
1. **Security boundary (Step 0)**: why the sandbox never held real GCP credentials and how Gateway blocked unlisted hosts.
2. **Workspace file memory + Session/Memory write (Step 1)**: what bug the coder fixed using `AGENTS.md`/`MEMORY.md` and what was saved to Vertex AI.
3. **Cross-task Session handoff (Step 2)**: how the reviewer resumed the exact Vertex AI Session from a fresh Workspace snapshot via `AX_SESSION_ID` (and how the same manifest can run on a remote GKE cluster without `ax promote`).
4. **Cross-session, cross-repo Memory Bank recall (Step 3)**: why switching both `Workspace` (`cache-ws`) and `sessionId` (`prior_events=0`) proves that `PreloadMemoryTool` — not chat history or local files — drove the `time.monotonic()`, type hints, and `Notes:` docstring output.
