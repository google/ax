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

# End-to-end demo of AgentService backed by ax-uniharness running in a
# per-session AX Task on a local Kind cluster.
#
# Usage:
#   GEMINI_API_KEY=... ./hack/uniharness.sh
#
# Configurable environment variables:
#   AX_LOCAL_CLUSTER  Name of the local cluster (default: ax-local)
#   REGISTRY_PORT     Local registry port if not already running (default: 5001)
#   CONTAINER_CLI     Container engine (default: podman, else docker)
#   IMAGE_ARCH        Image architecture (default: go env GOARCH)
#   SKIP_BUILD        Set to true to reuse the already-deployed local cluster
#   INTERACTIVE       Set to true to open an interactive chat instead of a scripted demo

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

log() {
  printf '\n==> %s\n' "$*" >&2
}

if [[ -z "${GEMINI_API_KEY:-}" ]]; then
  echo "error: GEMINI_API_KEY is not set" >&2
  exit 1
fi

if [[ "${SKIP_BUILD:-false}" != "true" ]]; then
  if [[ -z "${CONTAINER_CLI}" ]]; then
    echo "error: neither docker nor podman found in PATH (or set CONTAINER_CLI)" >&2
    exit 1
  fi

  registry_name="kind-registry"
  registry_container_port="5000"
  if [[ "$("${CONTAINER_CLI}" inspect -f '{{.State.Running}}' "${registry_name}" 2> /dev/null)" == "true" ]]; then
    log "Using running local registry '${registry_name}'."
  elif "${CONTAINER_CLI}" inspect "${registry_name}" > /dev/null 2>&1; then
    log "Starting stopped local registry '${registry_name}'..."
    "${CONTAINER_CLI}" start "${registry_name}" > /dev/null
  else
    log "Starting local registry '${registry_name}' on localhost:${REGISTRY_PORT}..."
    "${CONTAINER_CLI}" run -d -p "127.0.0.1:${REGISTRY_PORT}:${registry_container_port}" \
      --name "${registry_name}" "${REGISTRY_IMAGE}" > /dev/null
  fi
  REGISTRY_PORT="$("${CONTAINER_CLI}" port "${registry_name}" "${registry_container_port}/tcp" | head -n1 | sed 's/.*://')"
  for _ in $(seq 1 30); do
    curl -fsS -o /dev/null "http://localhost:${REGISTRY_PORT}/v2/" 2> /dev/null && break
    sleep 1
  done

  log "Building ax, ax-server, ax-runner-volume, and ax-uniharness (linux/${IMAGE_ARCH})..."
  mkdir -p bin "bin/linux_${IMAGE_ARCH}"
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "${AX}" ./cmd/ax
  GOOS=linux GOARCH="${IMAGE_ARCH}" CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "bin/linux_${IMAGE_ARCH}/ax-server" ./cmd/ax-server
  "${CONTAINER_CLI}" build --platform "linux/${IMAGE_ARCH}" --build-arg "TARGETARCH=${IMAGE_ARCH}" \
    -t "localhost:${REGISTRY_PORT}/ax-server:latest" -f Dockerfile.server .
  "${CONTAINER_CLI}" push "localhost:${REGISTRY_PORT}/ax-server:latest"
  server_image="$("${CONTAINER_CLI}" image inspect --format '{{index .RepoDigests 0}}' "localhost:${REGISTRY_PORT}/ax-server:latest")"

  make push-runner-volume AX_IMAGE_REPO="localhost:${REGISTRY_PORT}" CONTAINER_CLI="${CONTAINER_CLI}" IMAGE_ARCH="${IMAGE_ARCH}"
  runner_volume_image="localhost:${REGISTRY_PORT}/ax-runner-volume@$(cat bin/ax-runner-volume.digest)"

  make push-uniharness AX_IMAGE_REPO="localhost:${REGISTRY_PORT}" CONTAINER_CLI="${CONTAINER_CLI}" IMAGE_ARCH="${IMAGE_ARCH}"
  uniharness_image="localhost:${REGISTRY_PORT}/ax-uniharness@$(cat bin/ax-uniharness.digest)"

  log "Starting local cluster '${CLUSTER}' with ax-uniharness..."
  "${AX}" local start \
    --name "${CLUSTER}" \
    --server-image "${server_image}" \
    --runner-volume-image "${runner_volume_image}" \
    --uniharness-image "${uniharness_image}"
fi

log "Configuring gemini-api-secret and Gateway '${GATEWAY_NAME}'..."
kubectl create secret generic gemini-api-secret \
  --from-literal=GEMINI_API_KEY="${GEMINI_API_KEY}" \
  --dry-run=client -o yaml | kubectl apply -f -
kubectl label secret gemini-api-secret ax.io/credential=true --overwrite

tasks_before="$("${AX}" get tasks 2> /dev/null | awk 'NR>1 {print $1}' || true)"

cleanup() {
  local tasks_after task
  tasks_after="$("${AX}" get tasks 2> /dev/null | awk 'NR>1 {print $1}' || true)"
  for task in ${tasks_after}; do
    if ! printf '%s\n' "${tasks_before}" | grep -Fxq "${task}"; then
      log "Deleting demo session Task '${task}'..."
      "${AX}" delete task "${task}" || true
    fi
  done
  log "Deleting Gateway '${GATEWAY_NAME}'..."
  "${AX}" delete gateway "${GATEWAY_NAME}" || true
}
trap cleanup EXIT

"${AX}" apply -f - <<EOF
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

log "Talking to AgentService via examples/agent (-gateway ${GATEWAY_NAME})..."
if [[ "${INTERACTIVE:-false}" == "true" ]]; then
  go run ./examples/agent -gateway "${GATEWAY_NAME}"
else
  printf 'What is the capital of France? Answer in one short sentence.\nAnd of Italy?\n\n' \
    | go run ./examples/agent -gateway "${GATEWAY_NAME}"
fi

log "Active session Tasks:"
"${AX}" get tasks
