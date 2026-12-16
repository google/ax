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

# End-to-end demo of the Interactions API backed by ax-uniharness running in a
# per-conversation AX Task on a local Kind cluster.
#
# Usage:
#   GEMINI_API_KEY=... ./hack/uniharness.sh
#
# Configurable environment variables:
#   AX_LOCAL_CLUSTER  Name of the local cluster (default: ax-local)
#   REGISTRY_PORT     Local registry port if not already running (default: 5001)
#   CONTAINER_CLI     Container engine (default: podman, else docker)
#   IMAGE_ARCH        Image architecture (default: go env GOARCH)
#   BUILD             Set to true to build and push the images and (re)start the
#                     local cluster with them. By default the demo runs
#                     against the already-deployed local cluster.
#   PROMPT            Prompt to send to the agent (default: a small coding task)
#   VERBOSE           Set to true to stream build and deploy output instead of
#                     writing it to a log file
#   NO_COLOR          Set to disable colored output

set -euo pipefail
export GOWORK=off

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${REPO_ROOT}"

CLUSTER="${AX_LOCAL_CLUSTER:-ax-local}"
REGISTRY_PORT="${REGISTRY_PORT:-5001}"
REGISTRY_IMAGE="${REGISTRY_IMAGE:-registry:3@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c}"
CONTAINER_CLI="${CONTAINER_CLI:-$(command -v docker || command -v podman || true)}"
IMAGE_ARCH="${IMAGE_ARCH:-$(go env GOARCH)}"
AX="${REPO_ROOT}/bin/ax"
GATEWAY_NAME="${GATEWAY_NAME:-uniharness-demo-gw-$$}"
BUILD="${BUILD:-false}"
VERBOSE="${VERBOSE:-false}"
PROMPT="${PROMPT:-Create a Node.js script /workspace/fib.js that prints the first 10 Fibonacci numbers (comma-separated), add a unit test in /workspace/fib.test.js using node:test, and run the tests with node --test.}"

if [[ -t 2 && -z "${NO_COLOR:-}" ]]; then
  bold=$'\033[1m' dim=$'\033[2m' cyan=$'\033[36m' green=$'\033[32m' red=$'\033[31m' reset=$'\033[0m'
else
  bold="" dim="" cyan="" green="" red="" reset=""
fi

# Output of the build and deploy commands goes here unless VERBOSE=true.
TMP_ROOT="${TMPDIR:-/tmp}"
LOG="$(mktemp "${TMP_ROOT%/}/ax-uniharness.XXXXXX")"
START="${SECONDS}"

# step prints the heading of the next stage of the demo.
step() {
  printf '\n%s==>%s %s%s%s\n' "${cyan}${bold}" "${reset}" "${bold}" "$*" "${reset}" >&2
}

# info prints a detail line under the current step.
info() {
  printf '    %s\n' "$*" >&2
}

die() {
  printf '%serror:%s %s\n' "${red}${bold}" "${reset}" "$*" >&2
  exit 1
}

# run runs a command under a one-line label, reporting how long it took. The
# command's output goes to the log file, and its tail is shown if it fails.
run() {
  local label="$1"
  shift
  local started="${SECONDS}"
  if [[ "${VERBOSE}" == "true" ]]; then
    printf '    %s\n%s      $ %s%s\n' "${label}" "${dim}" "$*" "${reset}" >&2
    "$@" >&2
    return
  fi
  printf '    %s ... ' "${label}" >&2
  local offset
  offset="$(($(wc -l < "${LOG}") + 1))"
  printf '$ %s\n' "$*" >> "${LOG}"
  if "$@" >> "${LOG}" 2>&1; then
    printf '%sdone%s %s(%ds)%s\n' "${green}" "${reset}" "${dim}" "$((SECONDS - started))" "${reset}" >&2
  else
    printf '%sfailed%s\n\n' "${red}" "${reset}" >&2
    tail -n "+${offset}" "${LOG}" | tail -n 40 | sed 's/^/      /' >&2
    printf '\n' >&2
    die "${label} failed; full log: ${LOG}"
  fi
}

if [[ -z "${GEMINI_API_KEY:-}" ]]; then
  die "GEMINI_API_KEY is not set"
fi

if [[ "${BUILD}" == "true" ]]; then
  if [[ -z "${CONTAINER_CLI}" ]]; then
    die "neither docker nor podman found in PATH (or set CONTAINER_CLI)"
  fi

  step "Local registry"
  registry_name="kind-registry"
  registry_container_port="5000"
  if [[ "$("${CONTAINER_CLI}" inspect -f '{{.State.Running}}' "${registry_name}" 2> /dev/null)" == "true" ]]; then
    :
  elif "${CONTAINER_CLI}" inspect "${registry_name}" > /dev/null 2>&1; then
    run "Starting stopped registry '${registry_name}'" "${CONTAINER_CLI}" start "${registry_name}"
  else
    run "Starting registry '${registry_name}'" \
      "${CONTAINER_CLI}" run -d -p "127.0.0.1:${REGISTRY_PORT}:${registry_container_port}" \
      --name "${registry_name}" "${REGISTRY_IMAGE}"
  fi
  REGISTRY_PORT="$("${CONTAINER_CLI}" port "${registry_name}" "${registry_container_port}/tcp" | head -n1 | sed 's/.*://')"
  for _ in $(seq 1 30); do
    curl -fsS -o /dev/null "http://localhost:${REGISTRY_PORT}/v2/" 2> /dev/null && break
    sleep 1
  done
  info "${registry_name} at localhost:${REGISTRY_PORT}"

  step "Building images (linux/${IMAGE_ARCH})"
  mkdir -p bin "bin/linux_${IMAGE_ARCH}"
  run "ax CLI" env CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "${AX}" ./cmd/ax
  run "ax-server binary" env GOOS=linux GOARCH="${IMAGE_ARCH}" CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o "bin/linux_${IMAGE_ARCH}/ax-server" ./cmd/ax-server
  run "ax-server image" "${CONTAINER_CLI}" build --platform "linux/${IMAGE_ARCH}" --build-arg "TARGETARCH=${IMAGE_ARCH}" \
    -t "localhost:${REGISTRY_PORT}/ax-server:latest" -f Dockerfile.server .
  run "ax-server push" "${CONTAINER_CLI}" push "localhost:${REGISTRY_PORT}/ax-server:latest"
  server_image="$("${CONTAINER_CLI}" image inspect --format '{{index .RepoDigests 0}}' "localhost:${REGISTRY_PORT}/ax-server:latest")"

  run "ax-runner-volume image" \
    make push-runner-volume AX_IMAGE_REPO="localhost:${REGISTRY_PORT}" CONTAINER_CLI="${CONTAINER_CLI}" IMAGE_ARCH="${IMAGE_ARCH}"
  runner_volume_image="localhost:${REGISTRY_PORT}/ax-runner-volume@$(cat bin/ax-runner-volume.digest)"

  run "ax-uniharness image" \
    make push-uniharness AX_IMAGE_REPO="localhost:${REGISTRY_PORT}" CONTAINER_CLI="${CONTAINER_CLI}" IMAGE_ARCH="${IMAGE_ARCH}"
  uniharness_image="localhost:${REGISTRY_PORT}/ax-uniharness@$(cat bin/ax-uniharness.digest)"

  step "Local cluster '${CLUSTER}'"
  info "server:        ${server_image}"
  info "runner volume: ${runner_volume_image}"
  info "uniharness:    ${uniharness_image}"
  run "Starting cluster" "${AX}" local start \
    --name "${CLUSTER}" \
    --server-image "${server_image}" \
    --runner-volume-image "${runner_volume_image}" \
    --uniharness-image "${uniharness_image}"
elif [[ ! -x "${AX}" ]]; then
  die "${AX} not found; run with BUILD=true to build the images and start the local cluster"
fi

step "Credentials and egress"

apply_secret() {
  kubectl create secret generic gemini-api-secret \
    --from-literal=GEMINI_API_KEY="${GEMINI_API_KEY}" \
    --dry-run=client -o yaml | kubectl apply -f -
  kubectl label secret gemini-api-secret ax.io/credential=true --overwrite
}

apply_gateway() {
  "${AX}" apply -f - << EOF
apiVersion: ax.io/v1alpha1
kind: Gateway
metadata:
  name: ${GATEWAY_NAME}
  atespace: default
spec:
  egress:
    - https:
        hostnames: ["generativelanguage.googleapis.com"]
        effects:
          replaceHeaders:
            - header: x-goog-api-key
              credentialUri: "ate-secret://k8s.io/default/default/gemini-api-secret/GEMINI_API_KEY"
EOF
}

cleanup() {
  local status=$?
  step "Cleaning up"
  if "${AX}" delete gateway "${GATEWAY_NAME}" >> "${LOG}" 2>&1; then
    info "Deleted Gateway '${GATEWAY_NAME}'"
  fi
  if [[ "${status}" -eq 0 ]]; then
    rm -f "${LOG}"
    printf '\n%sDone%s in %ds.\n' "${green}${bold}" "${reset}" "$((SECONDS - START))" >&2
  elif [[ -s "${LOG}" ]]; then
    printf '\n%sFailed%s after %ds; log: %s\n' "${red}${bold}" "${reset}" "$((SECONDS - START))" "${LOG}" >&2
  fi
}

run "Secret 'gemini-api-secret'" apply_secret
trap cleanup EXIT
run "Gateway '${GATEWAY_NAME}'" apply_gateway

step "Running the agent (examples/agent)"
printf '    %sprompt:%s %s\n' "${dim}" "${reset}" "${PROMPT}" >&2
go run ./examples/agent -gateway "${GATEWAY_NAME}" -prompt "${PROMPT}"

step "Remaining Tasks"
tasks="$("${AX}" get tasks)"
if [[ "$(wc -l <<< "${tasks}")" -le 1 ]]; then
  info "None: the session's Task was deleted with the session."
else
  sed 's/^/    /' <<< "${tasks}"
fi
