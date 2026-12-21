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

# Runs the research loop. Each round, worker tasks each propose a new
# solver.py, scoring tasks grade every proposal on instances the workers never
# see, and a proposal replaces the best solver only if its score is lower.
# Task names are fixed, so run one loop at a time on a cluster.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NAME=research-loop
MAX_ROUNDS="${MAX_ROUNDS:-3}"
CANDIDATES="${CANDIDATES:-1}"
# Set MODEL= (empty) to use the image's default model.
MODEL="${MODEL-gemini-4-hydrogen-low}"
HIDDEN_SEEDS="${HIDDEN_SEEDS:-$(seq -s, 9001 9020)}"
TASK_TIMEOUT="${TASK_TIMEOUT:-900}"
# The hard backstop above is measured on this machine with $SECONDS. Each
# worker also gets a deadline two thirds of the way in, which its commands
# write to /workspace/deadline.txt with the sandbox's own clock, so it works
# when this machine and the node disagree on the time. Agents that overran
# their stated budget did so by 3+ minutes, hence the large buffer.
BUDGET_SECONDS=$((TASK_TIMEOUT * 2 / 3))
if [ "$BUDGET_SECONDS" -lt 60 ]; then
  BUDGET_SECONDS=60
fi
MAX_SOLVER_BYTES=8192
HINTS=(
  "change the order the items are considered in and the rule for choosing a bin"
  "after a first packing, try to empty the least full bins by moving or swapping items"
  "look for groups of items that together nearly fill a bin"
)

for tool in ax python3; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    echo "$tool is not in PATH" >&2
    exit 1
  fi
done

# Releases up to v0.4.0 have `ax apply` instead of `ax create`.
ax_help="$(ax --help 2>&1 || true)"
if [[ "$ax_help" != *$'\n  create '* ]]; then
  echo "This example needs an ax CLI that supports ax create (newer than v0.4.0)." >&2
  echo "Upgrade ax, or build from source with make build-local-cluster and put bin/ in PATH first." >&2
  exit 1
fi

AX_ARGS=()
if [ -n "${AX_CONTEXT:-}" ]; then
  AX_ARGS+=(--context "$AX_CONTEXT")
fi

ax_cmd() {
  ax ${AX_ARGS[@]+"${AX_ARGS[@]}"} "$@"
}

OUT_DIR="${OUT_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/research-loop.XXXXXX")}"
RESULTS="$OUT_DIR/results.tsv"
WORK="$(mktemp -d)"
TASKS=()

cleanup() {
  local task
  for task in ${TASKS[@]+"${TASKS[@]}"}; do
    ax_cmd delete task "$task" >/dev/null 2>&1 || true
  done
  rm -rf "$WORK"
}
trap cleanup EXIT

delete_task() {
  ax_cmd delete task "$1" >/dev/null 2>&1 || true
}

# Resources are create-only, so tolerate AlreadyExists when reusing the
# gateway or workspace from an earlier run. AX refuses a Workspace that has the
# same name but different files, which happens after solver.py or evaluate.py
# is edited.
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
  if [[ "$out" == *"already exists and is immutable"* ]]; then
    echo "The Workspace from an earlier run has other copies of solver.py or evaluate.py." >&2
    echo "Delete it so this run creates it again: ax delete workspace $NAME" >&2
  fi
  return 1
}

wait_workspace_ready() {
  echo "Waiting for workspace $1 to be Ready..."
  for _ in $(seq 1 90); do
    if ax_cmd describe workspace "$1" 2>/dev/null | grep -q "^Phase:[[:space:]]*Ready"; then
      return 0
    fi
    sleep 2
  done
  echo "Timed out waiting for workspace $1" >&2
  ax_cmd describe workspace "$1" >&2 || true
  return 1
}

# wait_file <task> <path> [deadline]: waits until <deadline> (in shell SECONDS,
# default SECONDS + TASK_TIMEOUT) for a file, always checking at least once.
wait_file() {
  local deadline="${3:-$((SECONDS + TASK_TIMEOUT))}"
  while true; do
    if ax_cmd ssh "$1" -- test -f "$2" >/dev/null 2>&1; then
      return 0
    fi
    if [ "$SECONDS" -ge "$deadline" ]; then
      return 1
    fi
    sleep 2
  done
}

# resume_task <task>: starts a task, and says what to do if the cluster has no
# free worker for it.
resume_task() {
  local out
  if out="$(ax_cmd resume task "$1" 2>&1)"; then
    printf '%s\n' "$out"
    return 0
  fi
  printf '%s\n' "$out" >&2
  if [[ "$out" == *"ResourceExhausted"* ]]; then
    echo "No free worker for $1. Lower CANDIDATES, or give the cluster at least" >&2
    echo "$CANDIDATES workers (see \"Run\" in README.md)." >&2
  fi
  return 1
}

# render <template> <output> [KEY=value | KEY:json=file]...
# Replaces each {{KEY}}. KEY:json inserts the file's text as a quoted string.
render() {
  python3 - "$@" <<'PY'
import json
import re
import sys

template, output, *pairs = sys.argv[1:]
values = {}
for pair in pairs:
    key, value = pair.split("=", 1)
    if key.endswith(":json"):
        key = key[: -len(":json")]
        # Keep UTF-8 raw: YAML rejects JSON surrogate pairs (\uD83D...) for
        # non-BMP characters such as emoji, and errors="replace" tolerates
        # bad bytes from a worker's summary.txt.
        with open(value, encoding="utf-8", errors="replace") as f:
            value = json.dumps(f.read(), ensure_ascii=False)
    values[key] = value
with open(template, encoding="utf-8") as f:
    text = f.read()
text = re.sub(r"\{\{(\w+)\}\}", lambda m: values.get(m.group(1), m.group(0)), text)
with open(output, "w", encoding="utf-8") as f:
    f.write(text)
PY
}

# is_better <a> <b>: true when score a is lower than score b.
is_better() {
  awk -v a="$1" -v b="$2" 'BEGIN { exit !(a + 0 < b + 0) }'
}

record() {
  printf '%s\t%s\t%s\t%s\t%s\n' "$@" >> "$RESULTS"
}

# b64 <file>: the file as one line of base64.
b64() {
  base64 < "$1" | tr -d '\n'
}

# write_goal <output> <candidate number>: program.md plus where the loop stands.
write_goal() {
  local best_bytes
  best_bytes="$(wc -c < "$BEST_SOLVER" | tr -d '[:space:]')"
  {
    cat "$DIR/program.md"
    printf '\n## This attempt\n\n'
    printf 'The score to beat is %s, measured on the unseen instances.\n' "$BEST_SCORE"
    printf 'The best solver so far is %s of the %s bytes allowed.\n' "$best_bytes" "$MAX_SOLVER_BYTES"
    printf 'Your deadline is the UTC time (HH:MM) in `/workspace/deadline.txt`. Check the time with `date -u`, and write `summary.txt` and stop by then. If time runs out, the `solver.py` you have at that moment is scored.\n'
    printf '\nWhat has been tried (tab-separated; a lower score is better):\n\n```\n'
    head -n 1 "$RESULTS"
    tail -n +2 "$RESULTS" | tail -n 30
    printf '```\n'
    if [ "$CANDIDATES" -gt 1 ]; then
      printf '\nOther attempts run alongside this one. Your direction: %s.\n' \
        "${HINTS[$((($2 - 1) % ${#HINTS[@]}))]}"
    fi
  } > "$1"
}

# start_worker <task> <goal file>: the worker's commands put the best solver
# into /workspace/solver.py before the agent starts. In the first round the
# Workspace already has it.
start_worker() {
  local solver_b64=""
  if [ "$BEST_IS_START" != 1 ]; then
    solver_b64="$(b64 "$BEST_SOLVER")"
  fi
  render "$DIR/task-worker.yaml.tmpl" "$WORK/$1.yaml" \
    "NAME=$1" "GOAL_JSON:json=$2" "CONFIG_BLOCK=$CONFIG_BLOCK" "SOLVER_B64=$solver_b64" \
    "BUDGET_SECONDS=$BUDGET_SECONDS"
  delete_task "$1"
  TASKS+=("$1")
  ax_cmd create -f "$WORK/$1.yaml"
  resume_task "$1"
}

# first_line_summary: reads stdin and prints its first line, at most 120 UTF-8
# bytes without splitting a multibyte character, with tabs replaced by spaces.
first_line_summary() {
  python3 -c '
import sys
line = sys.stdin.buffer.readline().decode("utf-8", "replace")
line = line.replace("\r", "").rstrip("\n").replace("\t", " ")
out = line.encode("utf-8")[:120].decode("utf-8", "ignore")
if out:
    print(out)
'
}

# collect_worker <task> <solver output> [deadline]: waits for the agent to exit
# or for the deadline, then copies solver.py, the agent's exit code, and the
# first line of summary.txt out of the sandbox. Sets WORKER_STATE to finished,
# timeout (solver.py was copied while the agent still ran), or lost (nothing
# could be copied).
collect_worker() {
  WORKER_STATE=finished
  if wait_file "$1" /workspace/.ax/agent-exit "${3:-}"; then
    ax_cmd ssh "$1" -- cat /workspace/.ax/agent-exit | tr -d '[:space:]' > "$2.exit" || true
  else
    WORKER_STATE=timeout
  fi
  if ! ax_cmd ssh "$1" -- cat /workspace/solver.py > "$2"; then
    rm -f "$2"
    WORKER_STATE=lost
    return 0
  fi
  ax_cmd ssh "$1" -- cat /workspace/summary.txt 2>/dev/null \
    | first_line_summary > "$2.summary" || true
}

# add_note <candidate> <text>: appends to the candidate's note.
add_note() {
  note[$1]="${note[$1]:+${note[$1]}; }$2"
}

# start_scoring <task> <solver file, or "" for the starting solver>
start_scoring() {
  local solver_b64=""
  if [ -n "$2" ]; then
    solver_b64="$(b64 "$2")"
  fi
  render "$DIR/task-verifier.yaml.tmpl" "$WORK/$1.yaml" \
    "NAME=$1" "SOLVER_B64=$solver_b64" "SEEDS=$HIDDEN_SEEDS"
  delete_task "$1"
  TASKS+=("$1")
  ax_cmd create -f "$WORK/$1.yaml"
  resume_task "$1"
}

# read_score <task> <log output> [deadline]: sets RESULT to "SCORE=<number>" or
# "INVALID reason=<why>", and saves the scoring log.
read_score() {
  RESULT="INVALID reason=scoring_timeout"
  if wait_file "$1" /workspace/.ax/result "${3:-}"; then
    RESULT="$(ax_cmd ssh "$1" -- cat /workspace/.ax/result | tr -d '\r' | tail -n 1)" \
      || RESULT="INVALID reason=no_result"
    ax_cmd ssh "$1" -- cat /workspace/.ax/output > "$2" 2>/dev/null || true
  fi
  if [[ ! "$RESULT" =~ ^(SCORE=[0-9]+\.[0-9]+|INVALID\ reason=[A-Za-z0-9_=\ ]+)$ ]]; then
    RESULT="INVALID reason=bad_result"
  fi
}

CONFIG_BLOCK=""
if [ -n "$MODEL" ]; then
  CONFIG_BLOCK="  config:"$'\n'"    model: $(python3 -c 'import json, sys; print(json.dumps(sys.argv[1], ensure_ascii=False))' "$MODEL")"$'\n'
fi

mkdir -p "$OUT_DIR/candidates"
printf 'round\tcandidate\tscore\tstatus\tnote\n' > "$RESULTS"

echo "Creating gateway and workspace..."
render "$DIR/workspace.yaml.tmpl" "$WORK/workspace.yaml" \
  "SOLVER_JSON:json=$DIR/solver.py" "EVALUATE_JSON:json=$DIR/evaluate.py"
ax_create_if_absent "$DIR/gateway.yaml"
ax_create_if_absent "$WORK/workspace.yaml"
wait_workspace_ready "$NAME"

echo ""
echo "=== Round 0: scoring the starting solver ==="
start_scoring "$NAME-r0-score" ""
read_score "$NAME-r0-score" "$OUT_DIR/candidates/start.score.log"
delete_task "$NAME-r0-score"
if [[ "$RESULT" != SCORE=* ]]; then
  echo "The starting solver did not get a score: $RESULT" >&2
  exit 1
fi
BEST_SCORE="${RESULT#SCORE=}"
BEST_SOLVER="$DIR/solver.py"
BEST_IS_START=1
record 0 start "$BEST_SCORE" keep "starting solver"
echo "Starting score: $BEST_SCORE"

for round in $(seq 1 "$MAX_ROUNDS"); do
  if is_better "$BEST_SCORE" 1.00005; then
    echo ""
    echo "The best solver reached the lower bound on every instance. Nothing can beat it."
    break
  fi
  echo ""
  echo "=== Round $round of $MAX_ROUNDS (best so far: $BEST_SCORE) ==="
  score=()
  note=()
  summary=()
  to_score=()

  for c in $(seq 1 "$CANDIDATES"); do
    task="$NAME-r$round-c$c"
    write_goal "$WORK/$task.goal" "$c"
    start_worker "$task" "$WORK/$task.goal"
  done

  deadline=$((SECONDS + TASK_TIMEOUT))
  for c in $(seq 1 "$CANDIDATES"); do
    task="$NAME-r$round-c$c"
    solver="$OUT_DIR/candidates/r$round-c$c.solver.py"
    collect_worker "$task" "$solver" "$deadline"
    # A worker that ran out of time or whose agent failed may still have left
    # a better solver.py, so it is checked and scored like any other; the
    # note says what happened.
    if [ "$WORKER_STATE" = timeout ]; then
      add_note "$c" "worker_timeout"
    fi
    if [ -s "$solver.exit" ] && [ "$(cat "$solver.exit")" != 0 ]; then
      add_note "$c" "agent_exit=$(cat "$solver.exit")"
    fi
    if [ "$WORKER_STATE" = lost ]; then
      add_note "$c" "solver_not_copied"
    elif [ ! -s "$solver" ]; then
      add_note "$c" "empty_solver"
    elif cmp -s "$solver" "$BEST_SOLVER"; then
      add_note "$c" "unchanged"
    elif [ "$(wc -c < "$solver")" -gt "$MAX_SOLVER_BYTES" ]; then
      score[c]="INVALID"
      add_note "$c" "solver_too_large"
    else
      to_score[c]=1
    fi
    if [ -s "$solver.summary" ]; then
      summary[c]="$(cat "$solver.summary")"
    fi
    delete_task "$task"
    echo "Candidate c$c: ${note[c]:-collected} ${summary[c]:-}"
  done

  # Workers are gone before scoring starts, so a round never needs more
  # running tasks than CANDIDATES.
  for c in $(seq 1 "$CANDIDATES"); do
    if [ -n "${to_score[c]:-}" ]; then
      start_scoring "$NAME-r$round-c$c-score" "$OUT_DIR/candidates/r$round-c$c.solver.py"
    fi
  done

  deadline=$((SECONDS + TASK_TIMEOUT))
  for c in $(seq 1 "$CANDIDATES"); do
    if [ -n "${to_score[c]:-}" ]; then
      read_score "$NAME-r$round-c$c-score" "$OUT_DIR/candidates/r$round-c$c.score.log" "$deadline"
      delete_task "$NAME-r$round-c$c-score"
      if [[ "$RESULT" == SCORE=* ]]; then
        score[c]="${RESULT#SCORE=}"
      else
        score[c]="INVALID"
        note[c]="${note[c]:+${note[c]}; }${RESULT#INVALID reason=}"
      fi
      echo "Candidate c$c: $RESULT"
    fi
  done

  # The ratchet: the best candidate replaces the best solver only if it is
  # strictly better. Everything else is dropped.
  winner=0
  winner_score="$BEST_SCORE"
  for c in $(seq 1 "$CANDIDATES"); do
    if [[ "${score[c]:-}" =~ ^[0-9] ]] && is_better "${score[c]}" "$winner_score"; then
      winner="$c"
      winner_score="${score[c]}"
    fi
  done

  for c in $(seq 1 "$CANDIDATES"); do
    status=discard
    if [ "$c" = "$winner" ]; then
      status=keep
    fi
    text="${note[c]:-}"
    if [ -n "${summary[c]:-}" ]; then
      text="${text:+$text; }${summary[c]}"
    fi
    record "$round" "c$c" "${score[c]:--}" "$status" "$text"
  done

  if [ "$winner" != 0 ]; then
    cp "$OUT_DIR/candidates/r$round-c$winner.solver.py" "$OUT_DIR/best_solver.py"
    BEST_SOLVER="$OUT_DIR/best_solver.py"
    BEST_SCORE="$winner_score"
    BEST_IS_START=0
    echo "Kept c$winner: $BEST_SCORE"
  else
    echo "Nothing beat $BEST_SCORE this round."
  fi
done

echo ""
echo "=== Results ==="
if command -v column >/dev/null 2>&1; then
  column -t -s $'\t' "$RESULTS"
else
  cat "$RESULTS"
fi
echo ""
echo "Experiment log: $RESULTS"
if [ "$BEST_IS_START" = 1 ]; then
  echo "No candidate beat the starting solver ($BEST_SCORE)."
else
  echo "Best solver ($BEST_SCORE): $OUT_DIR/best_solver.py"
fi
