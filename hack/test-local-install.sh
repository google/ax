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

# Smoke test of the local installer. By default it does what "Using locally
# built images" in docs/development.md describes: it builds the AX images
# into a registry on localhost, runs `ax local start` with them, and runs a task
# using the locally built runner volume. With AX_VERSION set to a published release tag, it
# installs that release via install.sh without building anything locally, runs
# zero-flag `ax local start` and `ax install`, applies the release's
# postgres.yaml and ax-server.yaml manifests, and runs examples/simple.yaml and
# a task against the published ghcr.io/google/ax images.
#
# The cluster gets its own kubeconfig and AX home below .tmp, so the test does
# not change ~/.kube/config or ~/.ax. On exit it deletes the cluster, and the
# registry container if it started one.
#
# Configurable environment variables:
#   AX_VERSION        Published AX release tag to test via install.sh (empty builds from checkout)
#   AX_NODE_IMAGE     Node image of hack/build-local-node-image.sh to start the cluster from;
#                     the test then fails if the cluster downloads what the image holds
#   AX_LOCAL_CLUSTER  Name of the local cluster (default: ax-smoke)
#   REGISTRY_PORT     Port of the registry on localhost (default: 5001)
#   REGISTRY_IMAGE    Image of the registry container
#   CONTAINER_CLI     Container engine for the images, the registry and the cluster (default: docker)
#   KEEP_CLUSTER      Set to true to leave the cluster and the registry running

set -euo pipefail
export GOWORK=off

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="${REPO_ROOT}/.tmp"
mkdir -p "${TMP_DIR}/bin"

CLUSTER="${AX_LOCAL_CLUSTER:-ax-smoke}"
REGISTRY_PORT="${REGISTRY_PORT:-5001}"
REGISTRY_IMAGE="${REGISTRY_IMAGE:-registry:3@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c}"
export CONTAINER_CLI="${CONTAINER_CLI:-docker}"
export KUBECONFIG="${TMP_DIR}/kubeconfig-${CLUSTER}"
export AX_HOME="${TMP_DIR}/ax-home-${CLUSTER}"
unset AX_SERVER AX_SERVER_IMAGE AX_RUNNER_VOLUME_IMAGE AX_RUNNER_VOLUME_BUILD_IMAGE
unset AX_INSTALL_DIR AX_RELEASE_BASE_URL AX_INSTALL_LOCAL_BIN

AX="${TMP_DIR}/bin/ax"
TASK="local-smoke"
started_registry=false

log() {
  printf '\n==> %s\n' "$*" >&2
}

cleanup() {
  local status=$?
  # Without a current context there is no cluster to describe: the failure
  # was before `ax local start` created one.
  if ((status != 0)) && kubectl config current-context > /dev/null 2>&1; then
    log "Failed. State of the cluster:"
    kubectl get pods -A -o wide >&2 || true
    kubectl -n ax-system logs deployment/ax-server --tail=100 >&2 || true
  fi
  if [[ "${KEEP_CLUSTER:-false}" != "true" ]]; then
    if [[ -x "${AX}" ]]; then
      "${AX}" local delete --name "${CLUSTER}" > /dev/null 2>&1 || true
    fi
    if [[ "${started_registry}" == "true" ]]; then
      "${CONTAINER_CLI}" rm -f -v "${registry_name}" > /dev/null 2>&1 || true
    fi
  fi
  exit "${status}"
}
trap cleanup EXIT

# `ax create` is `ax apply` in v0.4 releases.
# TODO: Drop this once v0.5.0 is released.
create_cmd="create"
if [[ "${AX_VERSION:-}" == v0.4.* ]]; then
  create_cmd="apply"
fi

if [[ -n "${AX_VERSION:-}" ]]; then
  AX="${AX_HOME}/bin/ax"
  rm -rf "${AX_HOME}/bin"
  log "Installing ax ${AX_VERSION} via install.sh..."
  AX_VERSION="${AX_VERSION}" sh "${REPO_ROOT}/install.sh"
  [[ "$("${AX}" version)" == "ax version ${AX_VERSION} "* ]]

  log "Running ax local start and ax install (${AX_VERSION})..."
  "${AX}" local start --name "${CLUSTER}"
  "${AX}" local status --name "${CLUSTER}"
  "${AX}" install

  log "Running examples/simple.yaml..."
  "${AX}" "${create_cmd}" -f "${REPO_ROOT}/examples/simple.yaml"
  "${AX}" resume task simple-task
  "${AX}" ssh simple-task -- ls -la /workspace > /dev/null
  "${AX}" suspend task simple-task
  "${AX}" delete task simple-task

  log "Applying release manifests (${AX_VERSION})..."
  kubectl_bin="$(command -v kubectl || echo "${AX_HOME}/bin/kubectl")"
  release_url="https://github.com/google/ax/releases/download/${AX_VERSION}"
  "${kubectl_bin}" apply -f "${release_url}/postgres.yaml"
  "${kubectl_bin}" -n ax-system rollout status statefulset/ax-postgres --timeout=180s
  "${kubectl_bin}" apply -f "${release_url}/ax-server.yaml"
  "${kubectl_bin}" -n ax-system rollout status deployment/ax-server --timeout=180s
  "${AX}" tunnel stop > /dev/null 2>&1 || true
else
  # The Agent Substrate that `ax local start` installs names the registry that
  # serves the images of localhost to the cluster, and `ax` reads the name from
  # the same manifest.
  endpoint="$(sed -n 's/.*--localhost-registry-replacement=\([^[:space:]"]*\).*/\1/p' \
    "${REPO_ROOT}/internal/install/substrate/manifests/05-ate-system.yaml" | head -n1)"
  if [[ "${endpoint}" != *:* ]]; then
    echo "cannot read the local registry from the embedded Substrate manifests (got '${endpoint}')" >&2
    exit 1
  fi
  registry_name="${endpoint%%:*}"
  registry_container_port="${endpoint##*:}"

  if [[ "$("${CONTAINER_CLI}" inspect -f '{{.State.Running}}' "${registry_name}" 2> /dev/null)" == "true" ]]; then
    REGISTRY_PORT="$("${CONTAINER_CLI}" port "${registry_name}" "${registry_container_port}/tcp" | head -n1 | sed 's/.*://')"
    log "Using the running registry container '${registry_name}' on localhost:${REGISTRY_PORT}."
  else
    log "Starting the registry container '${registry_name}' on localhost:${REGISTRY_PORT}..."
    "${CONTAINER_CLI}" run -d -p "127.0.0.1:${REGISTRY_PORT}:${registry_container_port}" \
      --name "${registry_name}" "${REGISTRY_IMAGE}" > /dev/null
    started_registry=true
  fi
  for _ in $(seq 1 30); do
    curl -fsS -o /dev/null "http://localhost:${REGISTRY_PORT}/v2/" 2> /dev/null && break
    sleep 1
  done

  log "Building ax and the AX images into localhost:${REGISTRY_PORT}..."
  (
    cd "${REPO_ROOT}"
    CGO_ENABLED=0 go build -o "${AX}" ./cmd/ax
    make images AX_IMAGE_REPO="localhost:${REGISTRY_PORT}" IMAGE_ARCH="$(go env GOARCH)" > "${TMP_DIR}/local-install-images.log" 2>&1 ||
      { tail -n 40 "${TMP_DIR}/local-install-images.log" >&2; exit 1; }
  )
  server_image="localhost:${REGISTRY_PORT}/ax-server@$(cat "${REPO_ROOT}/bin/ax-server.digest")"
  runner_volume_image="localhost:${REGISTRY_PORT}/ax-runner-volume@$(cat "${REPO_ROOT}/bin/ax-runner-volume.digest")"

  log "Running ax local start with ${server_image}..."
  "${AX}" local start --name "${CLUSTER}" --server-image "${server_image}" \
    --runner-volume-image "${runner_volume_image}"
  "${AX}" local status --name "${CLUSTER}"
fi

# A cluster from a node image of hack/build-local-node-image.sh downloads none
# of what the image holds. Each check also needs a match of the message that
# reports the opposite, so it fails when Kubernetes or Substrate rewords them.
if [[ -n "${AX_NODE_IMAGE:-}" ]]; then
  log "Checking that the cluster used what ${AX_NODE_IMAGE} holds..."
  kubectl_bin="$(command -v kubectl || echo "${AX_HOME}/bin/kubectl")"
  pulled="$("${kubectl_bin}" get events -A --field-selector reason=Pulled \
    -o jsonpath='{range .items[*]}{.message}{"\n"}{end}')"
  if ! grep -q 'already present on machine' <<< "${pulled}"; then
    echo "no pod started from an image that was already on the node" >&2
    exit 1
  fi
  # The AX images are not in the node image.
  fetched="$(grep '^Successfully pulled image' <<< "${pulled}" |
    grep -v -E 'image "(localhost:|ghcr\.io/google/ax/)' || true)"
  if [[ -n "${fetched}" ]]; then
    printf 'the cluster pulled images that the node image should hold:\n%s\n' "${fetched}" >&2
    exit 1
  fi
  atelet_log="$("${kubectl_bin}" -n ate-system logs daemonset/atelet --all-containers)"
  if grep 'gVisor release cache miss' <<< "${atelet_log}" >&2; then
    echo "atelet downloaded a gVisor release that the node image should hold" >&2
    exit 1
  fi
  if ! grep -q 'filecache: hit' <<< "${atelet_log}"; then
    echo "atelet did not read a gVisor release from its cache" >&2
    exit 1
  fi
fi

task_image="$(awk '$1 == "image:" { gsub(/"/, "", $2); print $2; exit }' "${REPO_ROOT}/examples/simple.yaml")"
if [[ "${task_image}" != *@sha256:* ]]; then
  echo "cannot read digest-pinned image from examples/simple.yaml (got '${task_image}')" >&2
  exit 1
fi

log "Running a task from ${task_image}..."
"${AX}" "${create_cmd}" -f - << EOF
apiVersion: ax.io/v1alpha1
kind: Task
metadata:
  name: ${TASK}
  atespace: default
spec:
  debug: true
  profile:
    image: "${task_image}"
  commands: ["sleep", "infinity"]
  env:
    - name: GREETING
      value: "hello-from-ax"
EOF
"${AX}" resume task "${TASK}"
# The sandbox expands $GREETING, not this shell.
# shellcheck disable=SC2016
got="$("${AX}" ssh "${TASK}" -- sh -c 'test -x /opt/ax/ax-runner && echo "ENV=$GREETING"' | tr -d '\r')"
if [[ "${got}" != "ENV=hello-from-ax" ]]; then
  echo "ax ssh ${TASK} printed '${got}', want 'ENV=hello-from-ax'" >&2
  exit 1
fi
"${AX}" delete task "${TASK}"

if [[ -n "${AX_VERSION:-}" ]]; then
  log "The release install (${AX_VERSION}) works."
else
  log "The local install works: ax local start, and a task using the locally built runner volume."
fi
