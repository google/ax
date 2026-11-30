---
name: interactions
description: >
  How InteractionsService (pkg/apis/v1alpha1/interactions_service.proto) maps to the Gemini Interactions API, and the parts of that API it does not support.
  Load before changing interactions_service.proto or implementing or calling InteractionsService.
---

# InteractionsService and the Gemini Interactions API

`InteractionsService` is how clients interact with the built-in agent behind an
`Agent` resource. Its data types follow the
[Gemini Interactions API](https://aistudio.google.com/docs/interactions-overview):
an `Interaction` is one exchange with the agent, made of `Step`s, and steps
hold `Content`. InteractionsService is a **smaller set** of that API: every type
and field it has uses the Interactions name and meaning, but much of the API
is missing. `internal/defaultagent` implements it on Gemini, and ax-server
serves it next to `AX` on the same gRPC port (`cmd/ax-server/main.go`).

## The default agent

`internal/defaultagent.Server` runs each interaction as one model turn on
the Gemini Interactions API (`POST /v1beta/interactions`):
- **Stateless upstream:** it always sends `store=false` and passes `inputs`
  as the `input` steps. It never sends `background`; it runs background
  interactions in a goroutine itself.
- **Codec:** `codec.go` maps the protos to the API's JSON. A oneof named
  `type` becomes a `"type"` key, and the set message's fields are flattened
  next to it. Enums lose their prefix and are lowercased. Bytes are base64.
  Step and content types that AX does not serve are dropped from responses.
- **Agent:** an `AgentResolver` supplies the model, API key, system
  instruction and generation config. `StoreResolver` reads an `Agent`
  resource:
  - `spec.model.parameters` are converted to snake_case and used as the
    base `generation_config`. A `systemInstruction` entry is the agent's
    system instruction.
  - The API key comes from the `spec.model.secretKey` Secret in the
    atespace.
- **Memory only:** interactions are kept in memory and are lost on restart.
  Steps are not streamed; they arrive in `interaction_completed`.

Reference: <https://aistudio.google.com/api-reference/interactions-api>.
The page is too long for WebFetch, which truncates it before the `Step` and
event schemas. Download it with curl and strip the HTML instead.

## 1. What InteractionsService supports

| Area | Supported |
|---|---|
| RPCs | `CreateInteraction` (with `background`), `StreamInteraction`, `GetInteraction`, `CancelInteraction` |
| Statuses | all seven: in_progress, requires_action, completed, failed, cancelled, incomplete, requires_continuation (with `continuation_token`) |
| Steps | `user_input`, `model_output`, `thought`, `function_call`, `function_result`, `mcp_server_tool_call`, `mcp_server_tool_result` |
| Content | `text`, with `url_citation`, `file_citation` and `place_citation` annotations |
| Tools | `function` declarations only |
| Generation config | `temperature`, `top_p`, `seed`, `stop_sequences`, `max_output_tokens`, `thinking_level`, `thinking_summaries` |
| Stream events | `interaction.created`, `interaction.completed`, `error`, each with the fields of its `InteractionSseEvent` type |

Human in the loop works as in the Interactions API. A call to a client tool
is a `function_call` step, and the interaction stops with status
`REQUIRES_ACTION`. The client answers in a new interaction with
`function_result` steps matched by `call_id`. There are no custom approval
types.

AX additions that are not in the Interactions API:
- **`atespace`**: the atespace the interaction runs in.
- **`agent`**: required. It is always the name of an AX `Agent`, never a
  Gemini agent ID.
- **`model`**: overrides the Agent's `spec.model.model`, using the same
  provider and secret key.
- **Workspace**: this comes from the Agent's spec. Requests do not carry
  it.
- **`system_instruction`**: added to the agent's own system instruction
  rather than replacing it.

## 2. What InteractionsService does not support today

- **Server-side history**: `previous_interaction_id` is reserved. Clients
  resend the conversation so far in `inputs`.
- **Storage controls**: there is no `store=false` and no `DeleteInteraction`.
  Every interaction is stored.
- **Built-in tool steps**: these 14 steps are reserved in `Step`:
  - code_execution
  - file_search
  - google_maps
  - google_search
  - processing
  - tool_search
  - url_context

  Each comes as a call/result pair. The tool declarations behind them are
  also missing: Google Search, code execution, URL context, file search,
  remote MCP server tools and tool search.
- **Step events**: `step_start`, `step_delta` and `step_stop` are reserved.
  Steps are not streamed; `interaction_completed` carries them all.
- **Media content**: `image`, `audio`, `document` and `video` are reserved
  in `Content`. Content is text only, and media content in a model response
  is dropped.
- **Speech annotations**: `speech_metadata` and `word_info` are reserved in
  `Annotation`, and are dropped from a model response.
- **Status updates**: `interaction.status_update` is reserved. The stream
  reports the final status in `interaction_completed`.
- **Usage**: there are no token counts and no `service_tier`.
- **Request options**: these are all missing:
  - `response_format` (structured output)
  - `tool_choice`
  - `video_config`
  - `transcription_config`
  - the environment and agent config
- **Input forms**: `inputs` is only a list of steps. The API also accepts a
  string, a single Content or a list of Content.
- **Streaming flag**: there is no `stream=true`. Streaming is the separate
  `StreamInteraction` RPC.
- **Wire format**: InteractionsService is gRPC, not the REST endpoint, and its
  protobuf JSON differs from the API's:
  - Variants are oneofs (`{"text":{"text":"hi"}}`), not a `type` field
    (`{"type":"text","text":"hi"}`). Stream events are the
    `event_type` oneof (`{"error":{"error":{}}}`), not an `event_type` field
    (`{"event_type":"error","error":{}}`).
  - Enums serialize as `INTERACTION_STATUS_REQUIRES_ACTION`, not
    `requires_action`.
  - Timestamps are `create_time` and `update_time`, not `created` and
    `updated`.

  An Interactions SDK cannot call InteractionsService without an adapter.

## 3. Changing interactions_service.proto

- **Use the API's names and meanings.** Proto field names are the API's
  snake_case JSON keys. Before adding a field, look it up in the reference.
- **Reserve what you drop.** When you remove a field or a oneof variant,
  reserve both its number and its name. The reserved sets on `Interaction`,
  `Step`, `Content`, `Annotation`, `InteractionEvent` and
  `CreateInteractionRequest` are this list of unsupported features in code. To support one of them, un-reserve it and use
  the same number.
- **No `optional` fields.** A zero value means "unset, use the Agent's
  setting".
- **Keep this skill current.** Update sections 1 and 2 in the same change
  that adds or removes support.
- Run `make generate` and then `make verify`. Required fields are
  `+k8s:required` tags and are tested in
  `internal/apivalidation/interactions_service_test.go`.
