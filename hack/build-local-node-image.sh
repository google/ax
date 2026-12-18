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

# Builds a Kind node image for `ax local start` that already holds what a new
# local cluster downloads on its first start: the images of Agent Substrate and
# ax-postgres, and the gVisor releases that atelet fetches. Most of a cold
# `ax local start` is those downloads. Use the image with
# `ax local start --node-image` or $AX_NODE_IMAGE. hack/build-local-cluster.sh
# uses it for a new cluster without either.
#
# The images and gVisor releases are read from the manifests of this checkout,
# so rebuild the image after a Substrate bump. A cluster started from a stale
# image still works; it pulls what the image lacks.
#
# The ax-server and runner volume images are not included: a source build
# serves them from the registry on localhost, and they change with every build.
#
# Configurable environment variables:
#   NODE_IMAGE       Name of the image to build (default: localhost/ax-local-node:<substrate version>-<arch>)
#   BASE_NODE_IMAGE  Kind node image to start from (default: the one `ax local start` uses)
#   CONTAINER_CLI    Container engine (default: podman, else docker)
#   IMAGE_ARCH       Architecture of the images to preload (default: go env GOARCH)
#   PRELOAD_GVISOR   Set to false to leave the gVisor releases out
#   FETCH_JOBS       Images fetched at once (default: 4)
#   ZSTD_IMAGE       Image used to unpack the gVisor releases

set -euo pipefail
export GOWORK=off

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
SUBSTRATE_MANIFESTS="${REPO_ROOT}/internal/install/substrate/manifests"

CONTAINER_CLI="${CONTAINER_CLI:-$(command -v podman || command -v docker || true)}"
IMAGE_ARCH="${IMAGE_ARCH:-$(go env GOARCH)}"
PRELOAD_GVISOR="${PRELOAD_GVISOR:-true}"
FETCH_JOBS="${FETCH_JOBS:-4}"
ZSTD_IMAGE="${ZSTD_IMAGE:-alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab}"
BASE_NODE_IMAGE="${BASE_NODE_IMAGE:-$(sed -n 's/^[[:space:]]*DefaultNodeImage = "\(.*\)"$/\1/p' \
  "${REPO_ROOT}/internal/install/cluster/provider.go")}"
# Under localhost/, where podman commit puts an unqualified name. Kind's podman
# provider would look for one on Docker Hub.
NODE_IMAGE="${NODE_IMAGE:-localhost/ax-local-node:$(tr -d '[:space:]' < "${SUBSTRATE_MANIFESTS}/version.txt")-${IMAGE_ARCH}}"

# atelet's cache of sandbox assets on the node (a hostPath of the atelet pod).
ASSET_CACHE=/var/lib/ate/sandbox-asset-cache

log() {
  printf '\n==> %s\n' "$*" >&2
}

if [[ -z "${CONTAINER_CLI}" ]]; then
  echo "neither podman nor docker found in PATH (or set CONTAINER_CLI)" >&2
  exit 1
fi
if [[ -z "${BASE_NODE_IMAGE}" ]]; then
  echo "cannot read DefaultNodeImage from internal/install/cluster/provider.go (or set BASE_NODE_IMAGE)" >&2
  exit 1
fi

# qualify prints an image reference the way containerd's CRI plugin names it:
# with its registry, and without the tag when it has a digest.
qualify() {
  local ref="$1" name digest="" first
  if [[ "${ref}" == *@* ]]; then
    digest="@${ref##*@}"
    ref="${ref%%@*}"
    # Drop the tag, but not the port of a registry.
    if [[ "${ref##*/}" == *:* ]]; then
      ref="${ref%:*}"
    fi
  fi
  name="${ref}"
  first="${name%%/*}"
  if [[ "${name}" != */* ]]; then
    name="docker.io/library/${name}"
  elif [[ "${first}" != *.* && "${first}" != *:* && "${first}" != "localhost" ]]; then
    name="docker.io/${name}"
  fi
  printf '%s%s\n' "${name}" "${digest}"
}

# image_refs prints the images that a new local cluster pulls: every
# digest-pinned reference in the Substrate manifests, and the literal images of
# deploy/ (ax-postgres; ax-server's is a ${...} placeholder).
image_refs() {
  {
    grep -rhoE '[a-zA-Z0-9./_-]+(:[a-zA-Z0-9._-]+)?@sha256:[a-f0-9]{64}' "${SUBSTRATE_MANIFESTS}"
    sed -n 's/^[[:space:]]*image:[[:space:]]*"\{0,1\}\([^"$[:space:]]*\)"\{0,1\}[[:space:]]*$/\1/p' \
      "${REPO_ROOT}"/deploy/*.yaml
  } | while read -r ref; do
    if [[ -n "${ref}" ]]; then
      qualify "${ref}"
    fi
  done | sort -u
}

# gvisor_assets prints "<url> <sha256>" for each gVisor release that the
# default SandboxConfig enables for IMAGE_ARCH. atelet does not fetch the
# releases of Disabled versions.
gvisor_assets() {
  awk -v arch="${IMAGE_ARCH}" '
    $1 == "-" && $2 == "name:" { enabled = 1; cur = ""; next }
    $1 == "state:" { enabled = ($2 != "Disabled"); next }
    /^[[:space:]]+(amd64|arm64):[[:space:]]*$/ { cur = $1; sub(":", "", cur); next }
    enabled && cur == arch && $1 == "url:" { url = $2; gsub("\"", "", url); next }
    enabled && cur == arch && $1 == "sha256:" && url != "" {
      sum = $2; gsub("\"", "", sum); print url, sum; url = ""
    }
  ' "${SUBSTRATE_MANIFESTS}/03-sandboxconfig.yaml"
}

refs="$(image_refs)"
if [[ -z "${refs}" ]]; then
  echo "found no images in ${SUBSTRATE_MANIFESTS} and deploy/" >&2
  exit 1
fi

builder="ax-node-image-build-$$"
zstd_helper="ax-node-image-zstd-$$"
cleanup() {
  "${CONTAINER_CLI}" rm -f "${builder}" "${zstd_helper}" > /dev/null 2>&1 || true
}
trap cleanup EXIT

log "Starting containerd in ${BASE_NODE_IMAGE}..."
# No /var volume, unlike a Kind node, so that the image store is committed with
# the container.
"${CONTAINER_CLI}" run -d --privileged --name "${builder}" --entrypoint sleep "${BASE_NODE_IMAGE}" infinity > /dev/null
"${CONTAINER_CLI}" exec -d "${builder}" containerd
for _ in $(seq 1 60); do
  "${CONTAINER_CLI}" exec "${builder}" ctr version > /dev/null 2>&1 && break
  sleep 0.5
done
"${CONTAINER_CLI}" exec "${builder}" ctr version > /dev/null

log "Fetching $(printf '%s\n' "${refs}" | wc -l | tr -d ' ') images for linux/${IMAGE_ARCH}..."
# Fetched without unpacking, like the images that Kind itself preloads; the
# node unpacks an image when a pod first uses it.
printf '%s\n' "${refs}" | "${CONTAINER_CLI}" exec -i "${builder}" \
  xargs -P "${FETCH_JOBS}" -n 1 sh -c \
  'ctr -n k8s.io content fetch --platform "$0" "$1" > /dev/null 2>/tmp/fetch.$$ || { echo "fetching $1:" >&2; cat /tmp/fetch.$$ >&2; rm -f /tmp/fetch.$$; exit 255; }; rm -f /tmp/fetch.$$; echo "    $1" >&2' \
  "linux/${IMAGE_ARCH}"

if [[ "${PRELOAD_GVISOR}" != "false" ]]; then
  assets="$(gvisor_assets)"
  if [[ -z "${assets}" ]]; then
    echo "found no gVisor releases for ${IMAGE_ARCH} in 03-sandboxconfig.yaml (or set PRELOAD_GVISOR=false)" >&2
    exit 1
  fi
  log "Adding the gVisor releases to atelet's cache..."
  # The node image has no zstd.
  "${CONTAINER_CLI}" run -d --name "${zstd_helper}" "${ZSTD_IMAGE}" sleep infinity > /dev/null
  "${CONTAINER_CLI}" exec "${zstd_helper}" apk add --no-cache --quiet zstd
  "${CONTAINER_CLI}" exec "${builder}" mkdir -p "${ASSET_CACHE}/entries" "${ASSET_CACHE}/tmp"
  printf '%s\n' "${assets}" | while read -r url sum; do
    if [[ "${url}" != gs://* ]]; then
      echo "unsupported gVisor release URL ${url}" >&2
      exit 1
    fi
    # </dev/null keeps exec from reading the list of assets.
    "${CONTAINER_CLI}" exec "${zstd_helper}" sh -c \
      'wget -q -O /tmp/gvisor.tar.zstd "$0" && echo "$1  /tmp/gvisor.tar.zstd" | sha256sum -c - > /dev/null' \
      "https://storage.googleapis.com/${url#gs://}" "${sum}" < /dev/null
    # An entry of atelet's file cache: a directory named by the SHA-256 of the
    # key, with the key in meta.json and the unpacked release in data/. If
    # atelet changes this layout it ignores the entry and downloads the release.
    key="sha256:${sum}"
    entry="${ASSET_CACHE}/entries/$("${CONTAINER_CLI}" exec "${zstd_helper}" sh -c 'printf %s "$0" | sha256sum | cut -d" " -f1' "${key}" < /dev/null)"
    "${CONTAINER_CLI}" exec "${builder}" sh -c \
      'mkdir -p "$0/data" && chmod 700 "$0/data" && printf "{\"key\":\"%s\",\"createdAt\":\"%s\"}" "$1" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$0/meta.json"' \
      "${entry}" "${key}" < /dev/null
    "${CONTAINER_CLI}" exec "${zstd_helper}" zstd -dc /tmp/gvisor.tar.zstd < /dev/null |
      "${CONTAINER_CLI}" exec -i "${builder}" tar -x -f - -C "${entry}/data"
    echo "    ${url}" >&2
  done
fi

log "Committing ${NODE_IMAGE}..."
"${CONTAINER_CLI}" exec "${builder}" pkill -TERM containerd
for _ in $(seq 1 60); do
  "${CONTAINER_CLI}" exec "${builder}" pgrep -x containerd > /dev/null 2>&1 || break
  sleep 0.5
done
entrypoint="$("${CONTAINER_CLI}" inspect --format '{{json .Config.Entrypoint}}' "${BASE_NODE_IMAGE}")"
"${CONTAINER_CLI}" commit --change "ENTRYPOINT ${entrypoint}" --change 'CMD []' "${builder}" "${NODE_IMAGE}" > /dev/null

cat >&2 << EOF

==> Built ${NODE_IMAGE} ($("${CONTAINER_CLI}" image inspect --format '{{.Size}}' "${NODE_IMAGE}" | awk '{printf "%.1f GB", $1 / 1e9}')).
    It is used when a cluster is created, not by a running one. make
    build-local-cluster picks it up. For ax local start:

    export AX_NODE_IMAGE="${NODE_IMAGE}"   # or: ax local start --node-image
EOF
