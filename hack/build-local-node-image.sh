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
# The images and gVisor releases are read from the manifests of this checkout.
# The tag of the image ends in a key of that content, so a change to it, such
# as a Substrate bump, gives the image a new name. A cluster started from a
# stale image still works; it pulls what the image lacks.
#
#   hack/build-local-node-image.sh               Build the image; print its name
#   hack/build-local-node-image.sh --print-name  Print the name, build nothing
#   hack/build-local-node-image.sh --merge       Push the multi-arch image (below)
#
# To publish the image, set NODE_IMAGE_REPO and PUSH=true on a host of each
# architecture, then run --merge once. A build is skipped when the registry
# already has the image, so publishing unchanged content pushes nothing.
# --merge joins <repo>:<tag>-<arch> of every architecture in IMAGE_ARCHES into
# <repo>:<tag>. Publishing needs docker.
#
# The ax-server and runner volume images are not included: a source build
# serves them from the registry on localhost, and they change with every build.
#
# Configurable environment variables:
#   NODE_IMAGE_REPO  Repository of the image (default: localhost/ax-local-node)
#   NODE_IMAGE       Name of the image to build (default: <repo>:<substrate version>-<key>-<arch>)
#   PUSH             Set to true to push the image to NODE_IMAGE_REPO
#   IMAGE_ARCHES     Architectures that --merge joins (default: "amd64 arm64")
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
NODE_IMAGE_REPO="${NODE_IMAGE_REPO:-localhost/ax-local-node}"
PUSH="${PUSH:-false}"
IMAGE_ARCHES="${IMAGE_ARCHES:-amd64 arm64}"

# atelet's cache of sandbox assets on the node (a hostPath of the atelet pod).
ASSET_CACHE=/var/lib/ate/sandbox-asset-cache

log() {
  printf '\n==> %s\n' "$*" >&2
}

mode="build"
case "${1:-}" in
  "") ;;
  --print-name) mode="print-name" ;;
  --merge) mode="merge" ;;
  *)
    echo "usage: $0 [--print-name | --merge]" >&2
    exit 2
    ;;
esac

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
# default SandboxConfig enables for architecture $1. atelet does not fetch the
# releases of Disabled versions.
gvisor_assets() {
  awk -v arch="$1" '
    $1 == "-" && $2 == "name:" { enabled = 1; cur = ""; next }
    $1 == "state:" { enabled = ($2 != "Disabled"); next }
    /^[[:space:]]+(amd64|arm64):[[:space:]]*$/ { cur = $1; sub(":", "", cur); next }
    enabled && cur == arch && $1 == "url:" { url = $2; gsub("\"", "", url); next }
    enabled && cur == arch && $1 == "sha256:" && url != "" {
      sum = $2; gsub("\"", "", sum); print url, sum; url = ""
    }
  ' "${SUBSTRATE_MANIFESTS}/03-sandboxconfig.yaml"
}

sha256() {
  if command -v sha256sum > /dev/null 2>&1; then
    sha256sum | cut -d' ' -f1
  else
    shasum -a 256 | cut -d' ' -f1
  fi
}

refs="$(image_refs)"
if [[ -z "${refs}" ]]; then
  echo "found no images in ${SUBSTRATE_MANIFESTS} and deploy/" >&2
  exit 1
fi

# content_key prints a key of what the image holds, the same on every
# architecture. Bump the leading number when this script changes how it lays
# that content out.
content_key() {
  {
    echo "1 ${BASE_NODE_IMAGE} gvisor=${PRELOAD_GVISOR}"
    printf '%s\n' "${refs}"
    if [[ "${PRELOAD_GVISOR}" != "false" ]]; then
      gvisor_assets amd64
      gvisor_assets arm64
    fi
  } | sha256 | cut -c1-12
}

tag="$(tr -d '[:space:]' < "${SUBSTRATE_MANIFESTS}/version.txt")-$(content_key)"
NODE_IMAGE="${NODE_IMAGE:-${NODE_IMAGE_REPO}:${tag}-${IMAGE_ARCH}}"

if [[ "${mode}" == "print-name" ]]; then
  echo "${NODE_IMAGE}"
  exit 0
fi

if [[ -z "${CONTAINER_CLI}" ]]; then
  echo "neither podman nor docker found in PATH (or set CONTAINER_CLI)" >&2
  exit 1
fi

# docker manifest talks to the registry itself, and takes --insecure for the
# plain HTTP of a registry on localhost.
manifest_flags=""
if [[ "${NODE_IMAGE_REPO}" == localhost:* || "${NODE_IMAGE_REPO}" == 127.0.0.1:* ]]; then
  manifest_flags="--insecure"
fi

# in_registry reports whether the registry has image $1.
in_registry() {
  # shellcheck disable=SC2086
  docker manifest inspect ${manifest_flags} "$1" > /dev/null 2>&1
}

if [[ "${mode}" == "merge" ]]; then
  merged="${NODE_IMAGE_REPO}:${tag}"
  if in_registry "${merged}"; then
    log "${merged} exists; not replacing it."
    echo "${merged}"
    exit 0
  fi
  arch_images=""
  for arch in ${IMAGE_ARCHES}; do
    if ! in_registry "${merged}-${arch}"; then
      echo "${merged}-${arch} is not in the registry; build it with PUSH=true on ${arch} first" >&2
      exit 1
    fi
    arch_images="${arch_images} ${merged}-${arch}"
  done
  log "Pushing ${merged} for ${IMAGE_ARCHES}..."
  # shellcheck disable=SC2086
  docker manifest create ${manifest_flags} "${merged}" ${arch_images} > /dev/null
  # shellcheck disable=SC2086
  docker manifest push ${manifest_flags} --purge "${merged}" > /dev/null
  echo "${merged}"
  exit 0
fi

if [[ "${PUSH}" == "true" ]] && in_registry "${NODE_IMAGE}"; then
  log "${NODE_IMAGE} exists; not rebuilding it."
  echo "${NODE_IMAGE}"
  exit 0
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
  assets="$(gvisor_assets "${IMAGE_ARCH}")"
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
# The label links a published image to this repository on ghcr.io.
"${CONTAINER_CLI}" commit --change "ENTRYPOINT ${entrypoint}" --change 'CMD []' \
  --change 'LABEL org.opencontainers.image.source=https://github.com/google/ax' \
  "${builder}" "${NODE_IMAGE}" > /dev/null

if [[ "${PUSH}" == "true" ]]; then
  log "Pushing ${NODE_IMAGE}..."
  "${CONTAINER_CLI}" push "${NODE_IMAGE}" > /dev/null
fi

cat >&2 << EOF

==> Built ${NODE_IMAGE} ($("${CONTAINER_CLI}" image inspect --format '{{.Size}}' "${NODE_IMAGE}" | awk '{printf "%.1f GB", $1 / 1e9}')).
    It is used when a cluster is created, not by a running one. make
    build-local-cluster picks it up. For ax local start:

    export AX_NODE_IMAGE="${NODE_IMAGE}"   # or: ax local start --node-image
EOF
echo "${NODE_IMAGE}"
