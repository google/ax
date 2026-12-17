# Memory & Sessions Pattern Guide for AX

AX sandboxes are isolated and short-lived, and `Workspace` snapshots are immutable (each `Task` gets its own fresh copy). This guide summarizes the three memory layers demonstrated in [README.md](README.md) and when to use each.

## Choosing the Right Layer

| Layer | Where state lives | Scope & lifetime | Best for | Avoid for | Demonstrated in |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **Workspace file / git** | `Workspace` snapshot (`AGENTS.md`, `MEMORY.md`, git history) | Bound to a repository/code version; shared across tasks via git branches | Repo conventions, architecture notes, build/test commands, reviewable team docs | Per-user preferences across repos, raw multi-turn chat history | [Step 1](README.md#what-the-four-steps-prove) ([`workspace-ratelimit.yaml`](workspace-ratelimit.yaml), [`task-1-fix.yaml`](task-1-fix.yaml)) |
| **Managed Sessions** (Vertex AI Sessions) | External cloud service, keyed by `AX_SESSION_ID` (`spec.sessionId`) | Single conversation across multiple `Task`s, roles, or clusters | Multi-turn workflows (e.g. coder → reviewer handoff, PR comment follow-ups, local → GKE handoff) | Cross-conversation knowledge that should apply to unrelated tasks | [Step 2](README.md#what-the-four-steps-prove) ([`task-2-review.yaml`](task-2-review.yaml)) |
| **Managed Memory Bank** (Vertex AI Memory Bank) | External cloud service, keyed by `user_id` / team | Cross-session, cross-task, cross-workspace, cross-cluster | Learned coding preferences, recurring pitfalls (e.g. "always use `time.monotonic()`"), personal/team habits | Verbatim transcripts, large source files, deterministic repo rules | [Step 3](README.md#what-the-four-steps-prove) ([`workspace-cache.yaml`](workspace-cache.yaml), [`task-3-cross-repo.yaml`](task-3-cross-repo.yaml)) |

## When You Need Managed Sessions & Memory Bank

Use external managed services with AX when:
1. **Work spans multiple tasks or clusters**: e.g., a local lightweight diagnosis task (`1 CPU`) hands off to a remote GKE verification/benchmark task (`4+ CPU`), or a CI bot handles follow-up PR review comments in a new sandbox.
2. **Agents should improve across unrelated tasks and repositories**: e.g., avoiding previously discovered pitfalls and following user/team conventions without copy-pasting them into every prompt or `AGENTS.md`.
3. **Strict sandbox isolation is required**: the agent runs untrusted code and shell commands inside gVisor with zero credentials, while the AX `Gateway` injects OAuth tokens only on allowlisted Vertex AI endpoints.

Skip managed memory when:
- A task is a **one-shot job** with no follow-up turns → a plain `Task` is enough.
- A rule applies to **every contributor in one repo** → commit it to `AGENTS.md` / `MEMORY.md` in git so it is versioned and code-reviewed.

## Security Pattern (Zero-Secret Egress)

```text
[gVisor Sandbox: ADK agent]
    Authorization: Bearer placeholder
            │
            ▼
[AX Gateway: vertex-ai]  ── allows only aiplatform.googleapis.com / <region>-aiplatform.googleapis.com
    replaces header with Secret default/gcp-token (ax.io/credential=true)
            │
            ▼
[Vertex AI: Gemini + Sessions + Memory Bank]
```

- The sandbox never mounts service account keys or host ADC files.
- Requests to unlisted hosts (even other `*.googleapis.com` APIs such as `storage.googleapis.com`) are refused by the Gateway.
- Verified in [Step 0](README.md#what-the-four-steps-prove) ([`gateway.yaml`](gateway.yaml), [`task-probe.yaml`](task-probe.yaml)).

## Known Limitations & Roadmap Notes

- **Token TTL**: This reference uses a 1-hour `gcloud` OAuth access token in a Kubernetes Secret for quick local setup. Production deployments should use Workload Identity Federation or an external credential provider.
- **Memory as a Workspace object**: Treating memory stores as first-class `Workspace` resources is an active design discussion for future AX releases.
