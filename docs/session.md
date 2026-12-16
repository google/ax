# Sessions

For ordinary Tasks, `spec.sessionId` associates tasks that belong to one conversation or one multi-turn piece of work. Your agent manages the conversation history. The preview [Interactions API](manifests.md#interactions-api) separately manages a Task per conversation and persists each interaction created through `/v1beta/interactions`.

## The session ID

Set `spec.sessionId` on every task that continues the same conversation:

```yaml
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: fix-bug-turn-2
spec:
  sessionId: "session-42"   # optional; defaults to metadata.uid on creation
  goal:
    text: "Now add a unit test for the fix."
```

When a task leaves it empty, `CreateTask` sets it to the task's server-assigned `metadata.uid`, so every task has a session ID and a first turn can start a session without picking a name. A later turn reuses that ID by copying it from `ax describe task`. Like the rest of the spec, the session ID cannot change once the task is created.

AX does not check that tasks sharing a session ID are related, ordered, or in the same atespace. It is a correlation ID, and its meaning belongs to your agent.

## How the session ID is passed around

The session ID travels with the task wherever the task goes:

| Where | What you see |
|---|---|
| `ax describe task <name>` | A `Session ID:` line |
| The task pushed to the runner, `AX_TASK_YAML`, and `$AX_METADATA_URL/metadata/v1alpha1/ax/task` | `spec.sessionId` in the task YAML |
| The environment of the task's command or launcher | `AX_SESSION_ID`, holding the ID itself |

The runner always sets `AX_SESSION_ID` in the command's environment, so an agent reads the ID directly instead of opening a file. Launchers that read the former `AX_SESSION_FILE` must switch to `AX_SESSION_ID`; the runner no longer writes a session file.
