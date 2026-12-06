---
name: agent-service
description: >
  How AgentService (pkg/apis/v1alpha1/agent_service.proto) runs an Agent in sessions, and how internal/defaultagent maps it to the Gemini Interactions API.
  Load before changing agent_service.proto or internal/defaultagent, or implementing or calling AgentService.
---

# AgentService

`AgentService` is how clients talk to the built-in agent behind an `Agent`
resource. `internal/defaultagent` implements it, and ax-server serves it next
to `AX` on the same gRPC port (`cmd/ax-server/main.go`).

> **Preview:** AgentService is not stable yet. Its RPCs and messages may
> change in any release without a compatibility guarantee.

## The protocol

The service is the proto version of the openh HTTP API
(<https://github.com/rakyll/openh>, `SPEC.md`). A **session** is a
conversation with one agent. Clients send **inputs** to it; the agent
processes one input at a time, the server keeps the conversation, and the
agent's activity is published as **events**.

- **`Send`:** sends `input`, an `InputEvent`, to a session and returns the `Session` at once,
  in `STATUS_RUNNING`. There is no separate RPC to create a session: its
  first input creates it.
  - `session_id` is a UUID chosen by the client, or empty for a generated
    UUID. A session that does not exist is created with that ID.
  - `agent` is an `AgentRef`; its `atespace` (default `default`) is the
    session's. In the first input, an unset `agent`, or one with an empty
    name, is the default agent (see below). In later inputs the name is
    empty or the session's agent: a session cannot switch agents.
  - `permission_mode` is set by the first input and defaults to `ASK`. In
    later inputs it is unspecified or the session's mode.
  - `input.text` is not blank, at most 1 MiB, and has no NUL bytes.
  - A session that is `RUNNING` fails with `FailedPrecondition` (busy).
- **`GetSession`:** returns the session: its `status`, `last_result` and
  `pending_permissions`.
- **`StreamEvents`:** replays the retained events with a `seq` greater than
  `since_seq`, then follows new ones.
  - The stream does not end when the session is idle. It ends after the
    `STATUS_CLOSED` event, which is sent when the session is deleted.
  - To resume after a disconnect, pass the last `seq` received.
  - A session retains its most recent 10,000 events.
  - A server is notified of the updates it makes itself, and reads the
    store every second for sessions another replica processes.
- **`Cancel`:** interrupts the input the session is processing. The input
  ends `CANCELED` and the session becomes idle. A session that is not
  `RUNNING` fails with `FailedPrecondition`.
- **`AnswerPermission`:** answers a pending permission request.
- **`CompactSession`:** asks the agent to replace its conversation with a
  summary.
- **`DeleteSession`:** closes and removes the session. If this server is
  running its turn, the turn is canceled. A turn another replica runs finds
  the session gone when it saves, and drops its result.

The other RPCs address a session by `atespace` and `session_id`.

| `Status` | Session | Result | Status event |
|---|---|---|---|
| `IDLE` | Accepts a new input | | The session accepts a new input |
| `RUNNING` | Processing an input | The input is running | The session accepted an input; `agent` is the agent |
| `COMPLETED` | | The agent answered | With `usage` |
| `FAILED` | | `error` says why | `error` |
| `CANCELED` | | `error` is `canceled` | `error` |
| `CLOSED` | | | The session was deleted; always the last event |

`Session.last_result` is the `Result` of the most recent input: `status`,
`input`, `output`, `usage`, `error`, `start_time` and `finish_time`. A
session stays usable after a `FAILED` or `CANCELED` input: send another.

An `Event` has a `seq` (from 1, increasing by one), a `time` and one type.
Event type fields start at number 100; 3 to 99 are reserved for fields of
the envelope.

| Event | Fields | Meaning |
|---|---|---|
| `status` | `status`, `agent`, `compaction`, `error`, `usage` | The session's status changed |
| `input` | `text` | The input the session accepted |
| `output` | `text` | Assistant text: a block or a delta. An input may produce several; the final answer is `last_result.output` |
| `thinking` | `text` | Reasoning content, when the agent exposes it |
| `tool_use` | `tool`, `text` | The agent started a tool call |
| `tool_result` | `tool` | A tool call finished |
| `error` | `text` | The agent reported an error |
| `permission_request` | `request` | The agent asks to use a tool |
| `permission_response` | `id`, `tool`, `decision`, `message` | The decision |

One input produces:

```
status RUNNING → input → agent events (thinking, output, …) → status COMPLETED → status IDLE
```

## Storage and execution

- **Store:** sessions are `store.SessionRecord`s, holding the `Session`, its
  `Events`, the `History` (the conversation the model sees) and a version.
  They are kept in the `sessions` table, or in memory. The shared store
  tests are in `internal/store/storetest`.
- **Execution:** when `ax-server` is configured with `--default-agent-image`
  (`AX_DEFAULT_AGENT_IMAGE`), `defaultagent.TaskServer` runs each session in its
  own AX `Task` (`session-<uuid>`) running `cmd/ax-default-agent`
  (`Dockerfile.default-agent`) and proxies `AgentService` RPCs through
  `atenet-router` → `ax-runner` port 80 → `127.0.0.1:8081`. `DeleteSession`
  deletes the session's `Task`, and `DeleteAgent` deletes all sessions and
  `Task`s belonging to that `Agent`. When `--default-agent-image` is unset,
  `ax-server` falls back to running `defaultagent.Server` in-process (each input
  in a goroutine).
- **Versioned updates:** every update is conditional on the version it read
  (`SaveSession` returns `ErrConflict` otherwise).
  - A turn that finishes after `Cancel` is discarded.
  - So is the second of two replicas that ran the same turn.
- **Turns:** a turn retries a model call that fails with `Unavailable`
  (overloaded or 5xx) up to 5 times, with doubling backoff. The turn,
  including its retries, is bounded by `DefaultTurnTimeout` (5 minutes);
  past it, the input fails with `DeadlineExceeded`.
- **Resume:** `Server.Resume`, called when ax-server starts, continues the
  sessions left `RUNNING`. The running input is in `last_result.input`, so
  the turn starts again from the history and that input.
- **Retention:** sessions are kept until `DeleteSession`. There is no TTL
  yet.

## The default agent

`internal/defaultagent.Server` runs each input as **one model turn** on the
Gemini Interactions API (`POST /v1beta/interactions`):
- **Stateless upstream:** it always sends `store=false`, and passes the
  history followed by the input, as a `user_input` step, as `input`.
- **History:** the history holds the Interactions API steps as JSON, exactly
  as Gemini returned them, including the `thought` steps whose `signature`
  lets the model continue its reasoning. A turn's input and steps are added
  when it succeeds; a failed or canceled input leaves no trace in it.
- **Events:** the events of a turn are published once the turn ends:
  - a `thought` step with a summary is a `thinking` event;
  - a `model_output` step is an `output` event, of its text content;
  - the text of all `model_output` steps is `last_result.output`;
  - other step and content types produce no events.
- **Status:**
  - Gemini's `completed` status completes the input.
  - `incomplete` (the model hit its output token limit) fails it, keeping
    the output and the history.
  - Any other status fails it, and so do HTTP errors, which map to gRPC
    codes; for example, 429 becomes `ResourceExhausted` (`httpCode` in
    `gemini.go`). The error, such as
    `ResourceExhausted: gemini: Quota exceeded.`, is in an `error` event
    and in the `FAILED` status event.
- **Usage:** Gemini's `total_input_tokens`, `total_output_tokens`,
  `total_cached_tokens` and `total_tokens` are the `Usage`.
- **Agent:** an `AgentResolver` supplies the model, API key, system
  instruction and generation config. `StoreResolver` reads them from the
  `Agent` resource:
  - `spec.model.parameters` are converted to snake_case and sent as
    `generation_config`. A `systemInstruction` entry is the system
    instruction instead.
  - The API key comes from the `spec.model.secretKey` Secret in the
    atespace.
  - **Thought summaries:** Gemini returns them only when they are turned
    on. Set `thinkingSummaries: auto` in `spec.model.parameters` of the
    Agent.
  - The empty name is the **default agent**. It needs no Agent resource:
    it uses `gemini-4-hydrogen`, with the key in Secret `gemini-api-secret`.
- **No tools yet:** the agent runs no tools, so parts of the protocol have
  nothing to do:
  - it never publishes `tool_use`, `tool_result` or permission events, and
    `pending_permissions` is always empty;
  - `permission_mode` is stored but changes nothing;
  - `AnswerPermission` returns `NotFound`;
  - `CompactSession` returns `Unimplemented`.

Gemini reference: <https://ai.google.dev/api/interactions-api.md.txt>
(Markdown; download it with curl, since it is too long for WebFetch).

## Changing agent_service.proto

- **Follow openh.** RPCs, messages and fields mirror openh's `SPEC.md`.
  Check how openh names and defines something before adding it. The proto
  differs on purpose in its events: the input is an `input` event (in
  openh, the `text` of the running status event), assistant text is an
  `output` event (in openh, `text`), there is no `result` event, and
  status events carry no text. The final answer is `last_result.output`.
- **Event types** take the next number from 100 in `Event`'s `type` oneof.
- **Required fields** are `+k8s:required` tags. They are tested in
  `internal/apivalidation/agent_service_test.go`. The other request checks
  are in `Send` in `internal/defaultagent/server.go`.
- **Keep this skill current.** Update it in the same change.
- Run `make generate`, and then `make verify`.
