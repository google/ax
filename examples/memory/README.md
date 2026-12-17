# Memory & Sessions with Vertex AI Agent Engine (ADK)

This example runs a Google ADK agent inside an AX gVisor sandbox and demonstrates how a Substrate actor uses **Workspace file/git memory**, **Vertex AI Sessions**, and **Vertex AI Memory Bank** with zero credentials inside the sandbox — and **no custom Docker image build required**.

**Estimated time:** ~10–11 minutes from a cold start (~6–7 minutes if `ax-local` is already running; ~4–5 minutes for Steps 0–3 with warm Workspaces). See [Timing breakdown](#timing-breakdown) at the end.

See [PATTERNS.md](PATTERNS.md) for a 1-page guide on choosing between Workspace file/git, Sessions, and Memory Bank.

## Run with a coding agent (recommended)

You can hand this folder to any coding agent (such as Gemini CLI, Claude Code, Codex, or Antigravity). Copy and paste the prompt below — [`AGENTS.md`](AGENTS.md) gives the agent the exact steps, safety boundaries, and verification checks:

> Run the AX Memory & Sessions example in `examples/memory/` following `examples/memory/AGENTS.md`.
> Use GCP project `<your-project-id>` and Vertex AI Agent Engine `<your-agent-engine-id>` (in `us-central1`).
> Execute Steps 0 through 3 in order, verify every `/workspace/.ax/result` and `/workspace/.ax/report.txt`, and then explain in plain language what each step proved (zero-secret Gateway isolation, Workspace file memory, cross-task Vertex Session handoff, and cross-repo Memory Bank recall).

---

## Files in this example

| File | Purpose |
| :--- | :--- |
| `README.md` | Step-by-step walkthrough and troubleshooting guide. |
| `AGENTS.md` | Instructions, safety boundaries, and verification checklist for running this example with a coding agent. |
| `PATTERNS.md` | 1-page guide comparing Workspace file/git memory, Vertex AI Sessions, and Vertex AI Memory Bank. |
| `gateway.yaml` | Defines two egress Gateways: `pypi-setup` (used only during Workspace pre-warming to install `google-adk[gcp]`) and `vertex-ai` (runtime Gateway that injects Secret `default/gcp-token` only for Vertex AI hosts). |
| `workspace-ratelimit.yaml` | **Repo A (`ratelimit-ws`)**: Python sliding-window rate limiter with a `time.time()` clock-rollback bug, unit tests, repo-scoped `AGENTS.md` (coding rules) and `MEMORY.md` (architecture notes), plus the embedded ADK runner (`.ax/agent.py`). |
| `workspace-cache.yaml` | **Repo B (`cache-ws`)**: Separate `TTLCache` repo with unit tests and minimal `AGENTS.md` (no `MEMORY.md` and no style hints), used to verify cross-repo Memory Bank recall. |
| `task-probe.yaml` | **Step 0**: Security probe verifying `placeholder` token isolation and Gateway egress blocking (no LLM call). |
| `task-1-fix.yaml` | **Step 1**: Coder Task on `ratelimit-ws` that fixes the bug, records the turn in Vertex AI Sessions, and saves preferences + lessons to Memory Bank. |
| `task-2-review.yaml` | **Step 2**: Reviewer Task on a fresh `ratelimit-ws` snapshot reusing Step 1's `sessionId` to verify Vertex AI Session continuity (local or remote GKE). |
| `task-3-cross-repo.yaml` | **Step 3**: Coder Task on `cache-ws` with a brand-new `sessionId` (0 prior events) that deterministically verifies Memory Bank recall across repos and sessions. |

## What the four steps prove

| Layer / Capability | Step | How it is demonstrated | Verification signal |
| :--- | :--- | :--- | :--- |
| **Zero-secret egress boundary** | Step 0 (`task-probe.yaml`) | Sandbox holds only `placeholder`; calls Vertex AI + unlisted hosts (`storage.googleapis.com`, `example.com`) with no LLM call. | `GOOGLE_OAUTH_ACCESS_TOKEN=placeholder`, Vertex AI `HTTP 200`, unlisted hosts blocked (`HTTP 000`). |
| **Workspace file / git memory** | Step 1 (`task-1-fix.yaml`) | Reads `AGENTS.md` (rules) and `MEMORY.md` (NTP clock-rollback context) in `ratelimit-ws` (`git init` + `git tag start`), fixes `ratelimit.py`, and consolidates preferences + lessons into Vertex AI. | `test_ratelimit.py` untouched, `unittest` passes, `git diff --stat start` shows only `ratelimit.py`, Memory Bank consolidated. |
| **Managed Sessions** (Vertex AI Sessions) | Step 2 (`task-2-review.yaml`) | Fresh `ratelimit-ws` snapshot (no local edits from Step 1) + `AX_AGENT_ROLE=reviewer` reusing Step 1's `spec.sessionId` (`AX_SESSION_ID`); works locally or on remote GKE without `ax promote`. | `RESUMED Vertex AI Session ... (prior_events=...)`, accurate summary of Step 1's `time.monotonic()` fix + 4-thread benchmark. |
| **Managed Memory Bank** (Vertex AI Memory Bank) | Step 3 (`task-3-cross-repo.yaml`) | Different Workspace (`cache-ws`, no `MEMORY.md`) + brand-new `sessionId` (`prior_events=0`) + prompt omitting all style/clock rules. | `PreloadMemoryTool` recalls Step 1's preferences; `unittest` passes; AST checks print `uses_monotonic=True`, `has_type_hints=True`, `has_notes_docstring=True`. |

## Prerequisites

1. **Install AX and start a local cluster** (see [Quickstart](../../docs/quickstart.md); no custom image build is needed because the Workspaces use the public `python:3.12` image and install `google-adk[gcp]` once during Workspace pre-warming):

   ```bash
   curl -fsSL https://github.com/google/ax/releases/latest/download/install.sh | sh
   export PATH="$HOME/.ax/bin:$PATH"
   ax local start
   ax local status
   ```

2. **A Google Cloud project with the Vertex AI API enabled** — see [Set up a project and development environment](https://cloud.google.com/vertex-ai/docs/start/cloud-environment), or enable it via CLI:

   ```bash
   gcloud auth application-default login
   gcloud services enable aiplatform.googleapis.com --project "<your-project-id>"
   ```

3. **A Vertex AI Agent Engine instance** (provides managed [Sessions](https://cloud.google.com/vertex-ai/generative-ai/docs/agent-engine/sessions/overview) and [Memory Bank](https://docs.cloud.google.com/gemini-enterprise-agent-platform/scale/memory-bank); see [Agent Engine overview](https://cloud.google.com/vertex-ai/generative-ai/docs/agent-engine/overview)):

   If you do not have one yet, create an empty Agent Engine instance once:

   ```bash
   python3 -c "import vertexai; c = vertexai.Client(project='<your-project-id>', location='us-central1'); print(c.agent_engines.create().api_resource.name)"
   ```

   Copy the numeric ID at the end of the printed resource name (`.../reasoningEngines/<AGENT_ENGINE_ID>`), then export the variables used by the Task manifests:

   ```bash
   export GOOGLE_CLOUD_PROJECT="<your-project-id>"
   export VERTEX_LOCATION="us-central1"
   export AGENT_ENGINE_ID="<your-agent-engine-id>"
   export ADK_MODEL="gemini-3-flash-preview"
   export AX_USER_ID="ax-memory-demo-$(date +%s)"
   export AX_DEMO_SESSION_1="memory-demo-s1-$(date +%s)"
   export AX_DEMO_SESSION_2="memory-demo-s2-$(date +%s)"
   export AX_VARS='$GOOGLE_CLOUD_PROJECT $VERTEX_LOCATION $AGENT_ENGINE_ID $AX_USER_ID $AX_DEMO_SESSION_1 $AX_DEMO_SESSION_2 $ADK_MODEL'
   ```

## 1. Store a short-lived GCP OAuth token in the cluster

The sandbox never receives GCP credentials. It sends `Authorization: Bearer placeholder`, and the `Gateway` swaps in the Secret outside the sandbox.

```bash
# 1. Mint a 1-hour OAuth access token into a shell variable (without printing it)
GCP_TOKEN=$(gcloud auth application-default print-access-token | tr -d '[:space:]')

# 2. Remove any expired Secret from an earlier run
kubectl --context ax-local -n default delete secret gcp-token --ignore-not-found

# 3. Create Secret default/gcp-token from stdin (keeps the token out of shell history and ps)
test -n "$GCP_TOKEN" && printf "%s" "$GCP_TOKEN" | kubectl --context ax-local -n default create secret generic gcp-token --from-file=token=/dev/stdin

# 4. Label the Secret so Substrate's credential policy lets the Gateway read it, then clear the shell var
kubectl --context ax-local -n default label secret gcp-token ax.io/credential=true
unset GCP_TOKEN
```

> `gcloud` OAuth access tokens expire after **1 hour**. Re-run these four lines if Vertex AI returns `401 UNAUTHENTICATED`.

## 2. Create the Gateways and Workspaces

`gateway.yaml` and both `workspace-*.yaml` files have no user-specific placeholders, so you can apply them directly with `ax apply`:

```bash
cd examples/memory
ax apply -f gateway.yaml
ax apply -f workspace-ratelimit.yaml
ax apply -f workspace-cache.yaml
```

Why two Workspaces:
- `ratelimit-ws` (**Repo A**): a sliding-window rate limiter with a `time.time()` clock-rollback bug, plus repo-scoped `AGENTS.md` (rules) and `MEMORY.md` (architecture notes). Used in Steps 0–2.
- `cache-ws` (**Repo B**): a separate `TTLCache` repo with no `MEMORY.md` and no coding-style hints. Used in Step 3 to prove that **Memory Bank** carries learned preferences and pitfalls across different repositories.

> **Why inline `setup.files` + `git init` instead of `setup.git`?** Keeping the sample repos inline makes this example self-contained—anyone can run it without setting up a personal GitHub fork or PAT—while `git init` still gives the sandbox a real local Git repository (`git diff`, `git commit`). For real repositories, replace `setup.files` with `setup.git` (and add `github.com` to your Gateway); see [Workspace manifests](../../docs/manifests.md#workspace).
>
> **What happens during `ax apply`:** `gateway.yaml` creates `pypi-setup` (used only while pre-warming the Workspaces to install `google-adk[gcp]`; Tasks do not inherit it) and `vertex-ai` (used by Tasks at runtime). Each Workspace installs `google-adk[gcp]` once and saves a warm snapshot (~1 minute on the first run).
>
> If your Agent Engine is not in `us-central1`, update `us-central1-aiplatform.googleapis.com` in `gateway.yaml` before applying.

## 3. Step 0 — Verify the zero-secret egress boundary

New AX Tasks start in the `Suspended` phase when created with `ax apply`, so call `ax resume` to start execution:

```bash
envsubst "$AX_VARS" < task-probe.yaml | ax apply -f -
ax resume memory-probe
```

Once `/workspace/.ax/result` appears, inspect the report with `ax ssh`:

```bash
ax ssh memory-probe -- cat /workspace/.ax/report.txt
```

> [!NOTE]
> `ax ssh` works only when `spec.debug: true` is set on the Task. All tasks in this example enable `debug: true` **for local development and verification only**—do not enable `debug: true` on production tasks (production tasks should report results through their own API or structured logs).

Expected: `GOOGLE_OAUTH_ACCESS_TOKEN=placeholder`, Vertex AI returns `HTTP 200`, and both `storage.googleapis.com` and `example.com` are refused by the Gateway.

## 4. Step 1 — Local Coder fixes bug & saves Session + Memory Bank

`task-1-fix.yaml` runs on `ax-local` (`1 CPU / 2Gi`) with `spec.sessionId: "$AX_DEMO_SESSION_1"`. It reads `AGENTS.md` (repo rules: don't modify tests, stdlib only) and `MEMORY.md` (repo-scoped notes: VMs run periodic NTP syncs), fixes the `time.time()` clock-rollback bug in `ratelimit.py`, runs `unittest`, records the turn in Vertex AI Sessions, and consolidates the user's preferences and `time.monotonic()` lesson into Memory Bank.

```bash
envsubst "$AX_VARS" < task-1-fix.yaml | ax apply -f -
ax resume memory-turn-1
ax ssh memory-turn-1 -- cat /workspace/.ax/report.txt
```

## 5. Step 2 — Reviewer handoff in a fresh Task (same `sessionId`)

`task-2-review.yaml` starts from a fresh `ratelimit-ws` snapshot, switches `AX_AGENT_ROLE=reviewer`, and reuses `spec.sessionId: "$AX_DEMO_SESSION_1"`. It resumes the Vertex AI Session via `AX_SESSION_ID`, summarizes Turn 1's root cause and fix, and runs a 4-thread throughput check.

```bash
envsubst "$AX_VARS" < task-2-review.yaml | ax apply -f -
ax resume memory-turn-2
ax ssh memory-turn-2 -- cat /workspace/.ax/report.txt
```

Expected: `PASS: resumed existing Vertex AI Session` and a review referencing Turn 1's `time.monotonic()` fix.

> **Optional — run Step 2 on a remote GKE cluster (larger compute):** Create the same `gcp-token` Secret, `gateway.yaml`, and `workspace-ratelimit.yaml` on your remote cluster (and optionally add a larger `spec.profile` in `task-2-review.yaml`), then run:
> ```bash
> envsubst "$AX_VARS" < task-2-review.yaml | ax --context <remote-context> apply -f -
> ax --context <remote-context> resume memory-turn-2
> ```
> No `ax promote` is needed because the session lives in Vertex AI.

## 6. Step 3 — Cross-repo, new-session Memory Bank recall

`task-3-cross-repo.yaml` binds a **different Workspace** (`cache-ws`) and a **brand-new `sessionId`** (`$AX_DEMO_SESSION_2`, 0 prior session events). Its prompt does not mention type hints, `Notes:` docstrings, or `time.monotonic()`.

```bash
envsubst "$AX_VARS" < task-3-cross-repo.yaml | ax apply -f -
ax resume memory-cross-repo
ax ssh memory-cross-repo -- cat /workspace/.ax/report.txt
```

Expected: `CREATED Vertex AI Session ... (prior_events=0)`, Memory Bank recalls the preferences from Step 1, `unittest` passes, and the deterministic AST check prints:

```text
uses_monotonic=True
has_type_hints=True
has_notes_docstring=True
```

## Clean up

```bash
for t in memory-probe memory-turn-1 memory-turn-2 memory-cross-repo; do
  ax delete task "$t"
done
ax delete workspace ratelimit-ws
ax delete workspace cache-ws
ax delete gateway vertex-ai
ax delete gateway pypi-setup
kubectl --context ax-local -n default delete secret gcp-token
```

## If a step fails

- **HTTP 403 / `egress denied` calling Vertex AI**: `gcp-token` is missing, unlabeled (`ax.io/credential=true`), or in another namespace; or `VERTEX_LOCATION` does not match the hostname in `gateway.yaml`.
- **HTTP 401 `UNAUTHENTICATED`**: the 1-hour `gcloud` access token expired. Re-run Step 1.
- **`ax ssh` refuses to connect**: keep `spec.debug: true` on the Task for local inspection.
- **No `/workspace/.ax/result`**: check the agent log and task status:
  ```bash
  ax ssh <task-name> -- cat /tmp/agent.log
  ax describe task <task-name>
  ```

## Timing breakdown

Measured end-to-end on `ax v0.4.0` (`ax-local` Kind cluster, `gemini-3-flash-preview`, `us-central1` Agent Engine):

| Phase | Typical duration | Notes |
| :--- | :--- | :--- |
| Install `ax` CLI | ~15s–2m | One-time (faster manually; a coding agent may spend ~1–2m inspecting the environment first) |
| `ax local start` (Kind + Substrate + `ax-server`) | ~2m | One-time while `ax-local` stays running |
| Secret + Gateways + Workspace pre-warming (`ratelimit-ws`, `cache-ws`) | ~2m | Installs `google-adk[gcp]` once into each Workspace snapshot |
| Step 0 (`memory-probe`) | ~15–20s | Zero-secret Gateway probe (no LLM call) |
| Step 1 (`memory-turn-1`) | ~55s | Fix `ratelimit.py` + Vertex Session create + Memory Bank consolidation |
| Step 2 (`memory-turn-2`) | ~1–2m | Resume Vertex Session + review + 4-thread benchmark |
| Step 3 (`memory-cross-repo`) | ~50s | New session on `cache-ws` + Memory Bank recall + AST checks |
| Cleanup | ~2s | Leaves `ax-local` running |

- **Cold start (install + `ax local start` + pre-warm + Steps 0–3 + cleanup):** ~10–11 minutes
- **With `ax-local` already running (pre-warm + Steps 0–3 + cleanup):** ~6–7 minutes
- **Steps 0–3 alone (warm Workspaces):** ~4–5 minutes

