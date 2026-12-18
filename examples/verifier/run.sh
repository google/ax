#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MAX_ATTEMPTS="${MAX_ATTEMPTS:-3}"
MODEL="${MODEL:-Gemini 4 Hydrogen (Low)}"
AX_ARGS=()
if [ -n "${AX_CONTEXT:-}" ]; then
  AX_ARGS+=(--context "$AX_CONTEXT")
fi

ax_cmd() {
  ax "${AX_ARGS[@]}" "$@"
}

# Resources are create-only, so tolerate AlreadyExists when reusing the
# gateway or workspaces from an earlier run.
ax_create_if_absent() {
  local out
  if out="$(ax_cmd create -f "$1" 2>&1)"; then
    printf '%s\n' "$out"
    return 0
  fi
  if [[ "$out" == *"AlreadyExists"* ]]; then
    echo "$(basename "$1"): already exists; reusing."
    return 0
  fi
  printf '%s\n' "$out" >&2
  return 1
}

TMPDIR="$(mktemp -d)"
ACTIVE_TASKS=()

cleanup() {
  for t in "${ACTIVE_TASKS[@]:-}"; do
    ax_cmd delete task "$t" >/dev/null 2>&1 || true
  done
  rm -rf "$TMPDIR"
}
trap cleanup EXIT

delete_task() {
  local name="$1"
  ax_cmd delete task "$name" >/dev/null 2>&1 || true
}

wait_workspace_ready() {
  local name="$1"
  echo "Waiting for workspace $name to be Ready..."
  for _ in $(seq 1 90); do
    if ax_cmd describe workspace "$name" 2>/dev/null | grep -q "^Phase:[[:space:]]*Ready"; then
      return 0
    fi
    sleep 2
  done
  echo "Timed out waiting for workspace $name" >&2
  ax_cmd describe workspace "$name" >&2 || true
  return 1
}

wait_file() {
  local task="$1"
  local path="$2"
  for _ in $(seq 1 150); do
    if ax_cmd ssh "$task" -- test -f "$path" >/dev/null 2>&1; then
      return 0
    fi
    sleep 2
  done
  echo "Timed out waiting for $path on task $task" >&2
  return 1
}

render_task() {
  local tmpl="$1"
  local out="$2"
  local attempt="$3"
  local patch_b64="$4"
  local goal_file="${5:-}"
  python3 - "$tmpl" "$out" "$attempt" "$patch_b64" "$goal_file" "$MODEL" <<'PY'
import json
import sys

tmpl_path, out_path, attempt, patch_b64, goal_file, model = sys.argv[1:]
with open(tmpl_path, "r", encoding="utf-8") as f:
    text = f.read()
cfg_block = f"  config:\n    model: {json.dumps(model)}\n" if model else ""
text = (
    text.replace("{{ATTEMPT}}", attempt)
    .replace("{{PATCH_B64}}", patch_b64)
    .replace("{{CONFIG_BLOCK}}", cfg_block)
)
if goal_file:
    with open(goal_file, "r", encoding="utf-8") as f:
        goal_json = json.dumps(f.read().strip())
    text = text.replace("{{GOAL_JSON}}", goal_json)
with open(out_path, "w", encoding="utf-8") as f:
    f.write(text)
PY
}

echo "Creating gateway, worker workspace, and verifier workspace..."
ax_create_if_absent "$DIR/gateway.yaml"
ax_create_if_absent "$DIR/workspace-worker.yaml"
ax_create_if_absent "$DIR/workspace-verifier.yaml"
wait_workspace_ready wordcount-worker
wait_workspace_ready wordcount-verifier

GOAL_FILE="$TMPDIR/goal.txt"
cat <<'EOF' > "$GOAL_FILE"
The test suite in this repository has a failing test. Make it pass without changing the tests, then reply with what you changed.
EOF

for attempt in $(seq 1 "$MAX_ATTEMPTS"); do
  echo ""
  echo "=== Attempt $attempt / $MAX_ATTEMPTS ==="
  worker="verifier-worker-$attempt"
  verifier="verifier-check-$attempt"

  # Ensure clean names if a previous manual run left tasks behind.
  delete_task "$worker"
  delete_task "$verifier"

  worker_yaml="$TMPDIR/worker-$attempt.yaml"
  render_task "$DIR/task-worker.yaml.tmpl" "$worker_yaml" "$attempt" "" "$GOAL_FILE"
  ACTIVE_TASKS+=("$worker")
  ax_cmd create -f "$worker_yaml"
  ax_cmd resume task "$worker"

  # Wait for ax-runner's task-done marker (written automatically when
  # ax-launcher exits 0), then export the diff.
  wait_file "$worker" /workspace/.ax/task-done
  echo "Agent finished."

  patch_file="$TMPDIR/attempt-$attempt.patch"
  ax_cmd ssh "$worker" -- sh -c 'cd /workspace && git -c safe.directory=/workspace add -A && git -c safe.directory=/workspace diff --cached start --binary' > "$patch_file"
  echo "Exported patch ($(wc -c < "$patch_file") bytes) from $worker."

  # Pass the patch to the verifier via spec.config ($AX_CONFIG_FILE).
  # ax-runner writes /workspace/.ax/task-done once spec.commands exits 0.
  patch_b64="$(base64 < "$patch_file" | tr -d '\n')"
  verifier_yaml="$TMPDIR/verifier-$attempt.yaml"
  render_task "$DIR/task-verifier.yaml.tmpl" "$verifier_yaml" "$attempt" "$patch_b64"
  ACTIVE_TASKS+=("$verifier")
  ax_cmd create -f "$verifier_yaml"
  ax_cmd resume task "$verifier"

  wait_file "$verifier" /workspace/.ax/task-done
  verify_rc="$(ax_cmd ssh "$verifier" -- cat /workspace/.ax/verify.rc | tr -d '[:space:]')"
  verify_out_file="$TMPDIR/verify-$attempt.out"
  ax_cmd ssh "$verifier" -- cat /workspace/.ax/output > "$verify_out_file"

  echo "--- Verifier output (exit $verify_rc) ---"
  cat "$verify_out_file"

  delete_task "$worker"
  delete_task "$verifier"

  if [ "$verify_rc" = "0" ]; then
    echo ""
    echo "Verification PASSED on attempt $attempt!"
    exit 0
  fi

  echo "Verification FAILED on attempt $attempt; feeding output into attempt $((attempt + 1))..."
  # Inline the diff in spec.goal.text rather than spec.config on the worker:
  # agy-cli's ax-launcher converts every spec.config key into a CLI flag, so
  # inlining keeps task-worker.yaml.tmpl free of any wrapper script.
  {
    echo "First, apply your previous patch with \`git apply\` (or reproduce its changes):"
    echo '```diff'
    cat "$patch_file"
    echo '```'
    echo ""
    echo "Your previous fix did not pass independent verification. Here is the verifier output:"
    echo ""
    cat "$verify_out_file"
    echo ""
    echo "Fix the remaining failures without changing the tests, then reply with what you changed."
  } > "$GOAL_FILE"
done

echo ""
echo "Self-repair did not pass within $MAX_ATTEMPTS attempts." >&2
exit 1
