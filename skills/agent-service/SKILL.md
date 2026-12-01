---
name: agent-service
description: >
  How AgentService (pkg/apis/v1alpha1/agent_service.proto) runs an Agent step by step, and how internal/defaultagent maps it to the Gemini Interactions API.
  Load before changing agent_service.proto or internal/defaultagent, or implementing or calling AgentService.
---

# AgentService

`AgentService` is how clients talk to the built-in agent behind an `Agent`
resource. `internal/defaultagent` implements it, and ax-server serves it next
to `AX` on the same gRPC port (`cmd/ax-server/main.go`).

> **Preview:** AgentService is not stable yet. Its RPCs and messages may
> change in any release without a compatibility guarantee.

## The protocol

An execution is long-running. There are four RPCs:
- **`CreateExecution`:** starts the agent on `steps` and returns the execution at once,
  in `RUNNING`. It takes `agent`, an `AgentRef` (`name`, and `atespace`,
  which defaults to `default`); `steps` (required); and `functions`, which
  are the client's function declarations. An unset `agent`, or one with an
  empty name, is the default agent (see below).
  - The execution's `agent` is that reference, with its atespace set.
  - The execution lives in the agent's atespace; the other RPCs address it
    by `atespace` and `id`.
- **`StreamExecution`:** follows the execution.
  - The first message is the execution with its steps from `step_offset` on.
    `last_step_index` is always the index of the latest step, or -1 if
    there is none.
  - Each later message is sent when the execution changes and holds only the new
    steps.
  - The stream ends once the execution is not `RUNNING`. After `SubmitInputs`,
    stream again from the number of steps received.
  - A server is notified of the updates it makes itself, and reads the
    store every second for executions another replica executes.
- **`SubmitInputs`:** adds the client's `user_input` and
  `function_result` steps to an execution that is not `RUNNING`, and the execution goes
  back to `RUNNING`:
  - In `REQUIRES_ACTION`, the steps must answer every pending
    `function_call`.
  - In `COMPLETED` or `INCOMPLETE`, a `user_input` continues the
    conversation in the same execution.
  - Afterwards, the whole conversation must pass the same checks as
    `CreateExecution`.
- **`CancelExecution`:** stops an execution that is `RUNNING` or in `REQUIRES_ACTION`.

- **`DeleteExecution`:** removes an execution and its steps. If this
  server is running it, its turn is cancelled. Streams following it end
  with `NotFound`. A turn another replica runs finds the execution gone
  when it saves, and drops its result.

`SubmitInputs`, `CancelExecution` and `DeleteExecution` return nothing. Follow the execution
with `StreamExecution` to see its new state and steps.

`Execution.steps` holds the steps added during the execution: the agent's steps and the
submitted steps. They follow the `CreateExecutionRequest` steps.

| State | Meaning |
|---|---|
| `RUNNING` | The agent is working |
| `REQUIRES_ACTION` | Waiting for `function_result` steps in `SubmitInputs` |
| `COMPLETED` | The agent answered |
| `INCOMPLETE` | The model hit its output token limit |
| `FAILED` | `error` says why, for example `ResourceExhausted: gemini: Quota exceeded.` |
| `CANCELLED` | |

An execution can hold a whole conversation: continue it with `SubmitInputs`.
A `FAILED` or `CANCELLED` execution cannot be continued. Create a new execution with the
conversation so far instead.

| Step | Added by | Notes |
|---|---|---|
| `user_input` | client | |
| `model_output` | agent | |
| `thought` | agent | The client must send it back unchanged; `signature` lets the model continue its reasoning, and `summary` is readable text when thought summaries are on |
| `function_call` | agent | The client runs the function |
| `function_result` | client | Matched to a call by `call_id` |
| `mcp_server_tool_call` | agent | The agent runs the tool itself |
| `mcp_server_tool_result` | agent | |

`Content` is text only: a `type` oneof with a single `text` string.

`CreateExecution` rejects a request with `InvalidArgument`, before it calls the
model, when:
- `steps` is missing;
- a step has no type;
- the last step is not `user_input` or `function_result`;
- a `function_call` has no `function_result`, or a `function_result`
  answers no `function_call`.

## Storage and execution

- **Store:** executions are `store.ExecutionRecord`s, holding the `CreateExecutionRequest`,
  the `Execution` and a version. They are kept in the `executions` table, or in memory.
  The shared store tests are in `internal/store/storetest`.
- **Execution:** each turn runs in a goroutine of the ax-server that started
  it.
- **Versioned updates:** every update is conditional on the version it read
  (`SaveExecution` returns `ErrConflict` otherwise).
  - A turn that finishes after `CancelExecution` is discarded.
  - So is the second of two replicas that ran the same turn.
- **Turns:** a turn retries a model call that fails with `Unavailable`
  (overloaded or 5xx) up to 5 times, with doubling backoff. The turn,
  including its retries, is bounded by `DefaultTurnTimeout` (5 minutes);
  past it, the execution fails with `DeadlineExceeded`.
- **Resume:** `Server.Resume`, called when ax-server starts, continues the
  executions left `RUNNING`. Because an execution is just its steps, the turn starts
  again from them.
- **Retention:** executions are kept until `DeleteExecution`. There is no
  TTL yet.

## The default agent

`internal/defaultagent.Server` executions each turn of an execution as **one model turn**
on the Gemini Interactions API (`POST /v1beta/interactions`):
- **Stateless upstream:** it always sends `store=false`, and passes `steps`
  as `input`.
- **Codec:** `codec.go` converts the protos to and from the API's JSON:
  - A oneof named `type` becomes a `"type"` key.
  - A set message's fields are flattened next to that key.
  - A set scalar keeps its own key: `{"type":"text","text":"hi"}`.
  - Step types, content types and fields that AX lacks are dropped from
    responses: built-in tool steps, media and annotations.
- **Functions:** each `FunctionDeclaration` is sent as a
  `{"type":"function", ...}` tool.
- **Status:**
  - Gemini's `completed`, `requires_action` and `incomplete` statuses map to
    the `COMPLETED`, `REQUIRES_ACTION` and `INCOMPLETE` execution states. Any other
    status fails the execution.
  - HTTP errors map to gRPC codes; for example, 429 becomes
    `ResourceExhausted` (`httpCode` in `gemini.go`).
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
    Agent, or of the `default-model` Model for the default agent.
  - The empty name is the **default agent**. It needs no Agent resource:
    - it uses the atespace's `default-model` Model, as Tasks do;
    - if there is no such Model, it uses `gemini-3.8-flash`, with the key
      in Secret `gemini-api-secret`.
- **No MCP yet:** the agent does not run MCP tools, so it never produces the
  two MCP steps. They are accepted as history. Running them means looping
  over model turns until the model answers or calls a client function; that
  loop needs a cap on turns.
- **Steps per turn:** the steps of a turn are added once the turn ends.

Gemini reference: <https://aistudio.google.com/api-reference/interactions-api>.
The page is too long for WebFetch, which truncates it before the `Step`
schemas. Download it with curl and strip the HTML instead.

## Changing agent_service.proto

- **Keep it small.** Add a field or a step type only when the default agent
  produces or consumes it.
- **Gemini names.** Step type and field names match the Gemini Interactions
  API's JSON keys, which the codec relies on. Look a name up in the
  reference before adding it.
- **Required fields** are `+k8s:required` tags. They are tested in
  `internal/apivalidation/agent_service_test.go`. Checks that span several
  steps are in `pendingCalls` and `checkLastStep` in
  `internal/defaultagent/server.go`.
- **Keep this skill current.** Update it in the same change.
- Execution `make generate`, and then `make verify`.
