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

# Vets a release-X.Y branch head and pushes an annotated vX.Y.Z[-rc.N] tag to
# start .github/workflows/release.yml (see docs/releasing.md).
#
#   hack/release/cut-release.sh [--dry-run] [--yes] <version> <branch>
#
# --dry-run runs every check and prints the release summary without fetching,
# tagging, or pushing. --yes skips the interactive confirmation prompt.
#
# Needs git, jq, and an authenticated gh. GITHUB_REPOSITORY selects the
# repository (defaults to google/ax). GIT_REMOTE overrides the local git remote
# used to fetch and push the tag.

set -o errexit -o nounset -o pipefail

UPSTREAM_REPO='google/ax'
REPO="${GITHUB_REPOSITORY:-${UPSTREAM_REPO}}"

SEMVER_FINAL='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
SEMVER_RC='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.([1-9][0-9]*)$'

# Required GitHub Actions suites on the release branch head commit:
#   <label>|<comma-separated required check-run names>|<comma-separated ignored advisory check-run names>
# Inspecting check suites on head_branch (joined with their check runs) reads
# directly from GitHub's primary store without Actions search-index lag, and
# prevents an older green check from masking an in-progress rerun.
# Advisory checks (such as E2E's "Release install", which tests a previously
# published release on manual workflow_dispatch) may fail without blocking the
# suite as long as every required check passed and no other check failed.
REQUIRED_SUITES=(
  "Go|build-and-test|"
  "E2E|E2E (Kind / Substrate go.mod),Local install (ax local start)|Release install"
)

usage() {
  echo "usage: $0 [--dry-run] [--yes] <version> <branch>"
  echo "  example: $0 --dry-run v0.4.0-rc.1 release-0.4"
}

tmpdir="$(mktemp -d)"
errfile="${tmpdir}/err"
runs_file="${tmpdir}/runs.json"
trap 'rm -rf "${tmpdir}"' EXIT

# Prints gh's error and any error body, adding the newline gh api leaves off.
_gh_retry_print_failure() {
  cat "$1" "$2" >&2
  if [[ -s "$2" && -n "$(tail -c 1 "$2")" ]]; then
    echo >&2
  fi
}

# gh_with_retries <gh args...> runs gh, retrying HTTP 5xx errors (5 attempts,
# 2s/4s/8s/16s apart). Other errors fail immediately.
gh_with_retries() {
  local attempts=5 backoff=2 attempt=1 rc
  local out="${tmpdir}/gh.out" err="${tmpdir}/gh.err"
  while true; do
    rc=0
    gh "$@" >"${out}" 2>"${err}" || rc=$?
    if [[ ${rc} -eq 0 ]]; then
      cat "${out}"
      cat "${err}" >&2
      break
    fi
    if ! grep -qE 'HTTP 5[0-9]{2}' "${err}"; then
      _gh_retry_print_failure "${err}" "${out}"
      break
    fi
    if ((attempt >= attempts)); then
      _gh_retry_print_failure "${err}" "${out}"
      echo "gave up after ${attempts} attempts" >&2
      break
    fi
    sleep "${backoff}"
    backoff=$((backoff * 2))
    attempt=$((attempt + 1))
  done
  return "${rc}"
}

# api <step> <gh api args...> prints the response, retrying HTTP 5xx errors.
# Pipe the output to jq rather than using gh's --jq, which hides HTTP 5xx pages.
api() {
  local step="$1"
  shift
  if ! gh_with_retries api "$@" 2>"${errfile}"; then
    echo "error: ${step}: $(<"${errfile}")" >&2
    return 1
  fi
}

require_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "error: required command not found on PATH: $1" >&2
    exit 1
  fi
}

lowercase() {
  printf '%s' "$1" | tr '[:upper:]' '[:lower:]'
}

# normalize_github_repo prints owner/repo in lowercase if url points to
# github.com, or nothing otherwise.
normalize_github_repo() {
  local url="$1"
  local rest=""
  url="${url%/}"
  url="${url%.git}"

  case "${url}" in
    https://github.com/*)
      rest="${url#https://github.com/}"
      ;;
    http://github.com/*)
      rest="${url#http://github.com/}"
      ;;
    https://*@github.com/*)
      rest="${url#https://*@github.com/}"
      ;;
    http://*@github.com/*)
      rest="${url#http://*@github.com/}"
      ;;
    git@github.com:*)
      rest="${url#git@github.com:}"
      ;;
    ssh://git@github.com/*)
      rest="${url#ssh://git@github.com/}"
      ;;
    ssh://git@github.com:[0-9]*/*)
      rest="${url#ssh://git@github.com:[0-9]*/}"
      ;;
    *)
      return 0
      ;;
  esac

  lowercase "${rest}"
}

# redact_url_creds strips embedded userinfo from scheme:// URLs (such as
# https://user:token@github.com/...) while leaving SCP-style git@ URLs intact.
redact_url_creds() {
  local url="$1"
  local cred_re='^([a-zA-Z][a-zA-Z0-9+.-]*://)[^/@]+@(.+)$'
  if [[ "${url}" =~ ${cred_re} ]]; then
    printf '%s%s\n' "${BASH_REMATCH[1]}" "${BASH_REMATCH[2]}"
  else
    printf '%s\n' "${url}"
  fi
}

# resolve_remote prints the local git remote whose push URL matches REPO, or
# GIT_REMOTE when set. Prefers upstream over origin when multiple remotes match.
resolve_remote() {
  if [[ -n "${GIT_REMOTE:-}" ]]; then
    if ! git remote get-url "${GIT_REMOTE}" >/dev/null 2>&1; then
      echo "error: GIT_REMOTE '${GIT_REMOTE}' is not a configured git remote" >&2
      exit 1
    fi
    echo "${GIT_REMOTE}"
    return 0
  fi

  local want_repo name url kind norm
  local first_match="" has_upstream=false has_origin=false
  want_repo="$(lowercase "${REPO}")"

  while read -r name url kind; do
    [[ "${kind}" == "(push)" ]] || continue
    norm="$(normalize_github_repo "${url}")"
    if [[ -n "${norm}" && "${norm}" == "${want_repo}" ]]; then
      if [[ "${name}" == "upstream" ]]; then
        has_upstream=true
      elif [[ "${name}" == "origin" ]]; then
        has_origin=true
      elif [[ -z "${first_match}" ]]; then
        first_match="${name}"
      fi
    fi
  done < <(git remote -v)

  if [[ "${has_upstream}" == true ]]; then
    echo "upstream"
  elif [[ "${has_origin}" == true ]]; then
    echo "origin"
  elif [[ -n "${first_match}" ]]; then
    echo "${first_match}"
  else
    echo "error: no git remote points to ${REPO}; add one or set GIT_REMOTE" >&2
    exit 1
  fi
}

dry_run=false
auto_yes=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    --dry-run)
      dry_run=true
      shift
      ;;
    --yes)
      auto_yes=true
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    --)
      shift
      break
      ;;
    -*)
      echo "error: unknown flag: $1" >&2
      usage >&2
      exit 2
      ;;
    *)
      break
      ;;
  esac
done

if [[ $# -ne 2 ]]; then
  usage >&2
  exit 2
fi
version="$1"
branch="$2"

require_cmd git
require_cmd gh
require_cmd jq

if ! git rev-parse --git-dir >/dev/null 2>&1; then
  echo "error: must be run inside a git repository" >&2
  exit 1
fi

is_rc=false
rc_num=""
if [[ "${version}" =~ ${SEMVER_RC} ]]; then
  is_rc=true
  major="${BASH_REMATCH[1]}"
  minor="${BASH_REMATCH[2]}"
  patch="${BASH_REMATCH[3]}"
  rc_num="${BASH_REMATCH[4]}"
elif [[ "${version}" =~ ${SEMVER_FINAL} ]]; then
  major="${BASH_REMATCH[1]}"
  minor="${BASH_REMATCH[2]}"
  patch="${BASH_REMATCH[3]}"
else
  echo "error: '${version}' is not a valid release version (expected vMAJOR.MINOR.PATCH or vMAJOR.MINOR.PATCH-rc.N)" >&2
  exit 1
fi

base="v${major}.${minor}.${patch}"
expected_branch="release-${major}.${minor}"
if [[ "${branch}" != "${expected_branch}" ]]; then
  echo "error: version ${version} must be tagged from ${expected_branch}, not ${branch}" >&2
  exit 1
fi

remote="$(resolve_remote)"

if git rev-parse --verify --quiet "refs/tags/${version}" >/dev/null; then
  echo "error: local tag ${version} already exists; remove it first if stale (git tag -d ${version})" >&2
  exit 1
fi

if ! branch_json="$(gh_with_retries api "repos/${REPO}/branches/${branch}" 2>"${errfile}")"; then
  if grep -q 'HTTP 404' "${errfile}"; then
    echo "error: branch ${branch} does not exist in ${REPO}" >&2
  else
    echo "error: reading branch ${branch}: $(<"${errfile}")" >&2
  fi
  exit 1
fi

head_sha="$(jq -r '.commit.sha // empty' <<<"${branch_json}")"
if [[ ! "${head_sha}" =~ ^[0-9a-f]{40}$ ]]; then
  echo "error: could not read commit SHA for ${branch} in ${REPO}" >&2
  exit 1
fi
commit_subject="$(jq -r '(.commit.commit.message // "") | split("\n")[0] | rtrimstr("\r")' <<<"${branch_json}")"
commit_author="$(jq -r '.commit.commit.author.name // "unknown"' <<<"${branch_json}")"
commit_date="$(jq -r '.commit.commit.author.date // "unknown"' <<<"${branch_json}")"

# Fetch all tags with their commit SHAs to check duplicates and ordering.
tags_json="$(api "listing tags" "repos/${REPO}/tags?per_page=100" --paginate | jq -s 'add // []')"

if [[ "$(jq -r --arg tag "${version}" 'any(.[]; .name == $tag)' <<<"${tags_json}")" == true ]]; then
  echo "error: tag ${version} already exists in ${REPO}" >&2
  exit 1
fi

if (( patch > 0 )); then
  prev_patch="v${major}.${minor}.$((patch - 1))"
  if [[ "$(jq -r --arg tag "${prev_patch}" 'any(.[]; .name == $tag)' <<<"${tags_json}")" != true ]]; then
    echo "error: previous patch release ${prev_patch} does not exist in ${REPO}" >&2
    exit 1
  fi
fi

higher_tag="$(
  jq -r \
    --argjson maj "${major}" \
    --argjson min "${minor}" \
    --argjson pat "${patch}" \
    '[ .[] | .name as $n
       | (try ($n | capture("^v(?<maj>0|[1-9][0-9]*)\\.(?<min>0|[1-9][0-9]*)\\.(?<pat>0|[1-9][0-9]*)(?:-rc\\.[1-9][0-9]*)?$")) catch empty)
       | select((.maj | tonumber) == $maj and (.min | tonumber) == $min and (.pat | tonumber) > $pat)
       | $n
     ] | first // empty' <<<"${tags_json}"
)"
if [[ -n "${higher_tag}" ]]; then
  echo "error: newer release tag ${higher_tag} already exists in ${REPO}" >&2
  exit 1
fi

minor_release_re="^v${major}\\.${minor}\\.(0|[1-9][0-9]*)(-rc\\.[1-9][0-9]*)?$"
rc_prefix="${base}-rc."

if [[ "${is_rc}" == true ]]; then
  if [[ "$(jq -r --arg tag "${base}" 'any(.[]; .name == $tag)' <<<"${tags_json}")" == true ]]; then
    echo "error: final release ${base} already exists in ${REPO}; cannot cut ${version}" >&2
    exit 1
  fi

  max_rc="$(
    jq -r --arg rc_prefix "${rc_prefix}" \
      '[ .[] | .name
         | select(startswith($rc_prefix))
         | ltrimstr($rc_prefix)
         | select(test("^[1-9][0-9]*$"))
         | tonumber
       ] | max // 0' <<<"${tags_json}"
  )"
  expected_rc=$((max_rc + 1))
  if (( rc_num != expected_rc )); then
    echo "error: expected next release candidate ${base}-rc.${expected_rc}, got ${version}" >&2
    exit 1
  fi

  same_sha_tag="$(
    jq -r --arg sha "${head_sha}" --arg re "${minor_release_re}" \
      '[ .[] | select(.commit.sha == $sha and (.name | test($re))) | .name ] | first // empty' \
      <<<"${tags_json}"
  )"
  if [[ -n "${same_sha_tag}" ]]; then
    echo "error: commit ${head_sha:0:12} is already tagged as ${same_sha_tag}; refusing duplicate RC tag" >&2
    exit 1
  fi
else
  # A final release may tag the same commit as its own release candidate
  # (vX.Y.Z-rc.N), but not an earlier release on this branch.
  same_sha_tag="$(
    jq -r --arg sha "${head_sha}" --arg re "${minor_release_re}" --arg rc_prefix "${rc_prefix}" \
      '[ .[]
         | select(.commit.sha == $sha and (.name | test($re)))
         | select((.name | startswith($rc_prefix) and (ltrimstr($rc_prefix) | test("^[1-9][0-9]*$"))) | not)
         | .name
       ] | first // empty' <<<"${tags_json}"
  )"
  if [[ -n "${same_sha_tag}" ]]; then
    echo "error: commit ${head_sha:0:12} is already tagged as ${same_sha_tag}; refusing to tag the same commit again" >&2
    exit 1
  fi
fi

existing_release="$(
  api "checking existing releases" "repos/${REPO}/releases?per_page=100" --paginate \
    | jq -s -r --arg tag "${version}" '(add // [])[] | select(.tag_name == $tag) | .id'
)"
if [[ -n "${existing_release}" ]]; then
  echo "error: a GitHub release for ${version} already exists in ${REPO}" >&2
  exit 1
fi

# Verify every required GitHub Actions check suite succeeded on head_sha for
# this release branch. Using check-suites + check-runs avoids Actions search
# index lag while still checking whole-workflow completion and branch scope.
suites_json="$(
  api "reading check suites for ${head_sha}" \
    "repos/${REPO}/commits/${head_sha}/check-suites?per_page=100" --paginate \
    | jq -s --arg branch "${branch}" \
      '[.[].check_suites[]
        | select(.app.slug == "github-actions" and .head_branch == $branch)
        | {id, status, conclusion}]'
)"
# Write slimmed check runs to a file so --slurpfile never hits argv limits on
# commits with many reruns or large check-run output bodies.
api "reading check runs for ${head_sha}" \
  "repos/${REPO}/commits/${head_sha}/check-runs?per_page=100" --paginate \
  | jq -s '[.[].check_runs[] | {id, name, status, conclusion, suite_id: .check_suite.id}]' \
  >"${runs_file}"

failed_checks=()
ignored_notes=()
reported_pending_ids=()
e2e_missing=false
for entry in "${REQUIRED_SUITES[@]}"; do
  IFS='|' read -r label check_csv ignore_csv <<<"${entry}"
  suite_summary="$(
    jq -r --slurpfile runs_wrap "${runs_file}" --arg csv "${check_csv}" --arg ignore_csv "${ignore_csv}" \
      '($runs_wrap[0]) as $runs
       | ($csv | split(",")) as $want
       | ($ignore_csv | split(",") | map(select(length > 0))) as $ignore
       | [ .[] as $s
           | ($runs | map(select(.suite_id == $s.id))) as $sruns
           | select($sruns | any(.name as $n | $want | index($n) != null))
           | {suite: $s, runs: $sruns}
         ]
       | if length == 0 then
           "missing|none||"
         else
           (max_by(.suite.id) as $latest
            | if $latest.suite.status != "completed" then
                ($latest.suite.status // "none") + "|none|" + ($latest.suite.id | tostring) + "|"
              else
                ([ $want[] as $w
                   | ($latest.runs | map(select(.name == $w))) as $m
                   | if ($m | length) == 0 then
                       ($w + ": missing")
                     else
                       ($m | max_by(.id)
                        | if .status != "completed" then ($w + ": " + (.status // "none"))
                          elif .conclusion != "success" then ($w + ": " + (.conclusion // "none"))
                          else empty
                          end)
                     end
                 ]) as $bad
                | if ($bad | length) > 0 then
                    "bad_runs|" + ($bad | join("; ")) + "||"
                  elif $latest.suite.conclusion == "success" then
                    "completed|success||"
                  else
                    ([ $latest.runs | group_by(.name)[] | max_by(.id)
                       | select(.status != "completed" or ((.conclusion == "success" or .conclusion == "skipped" or .conclusion == "neutral") | not))
                     ]) as $non_passing
                    | ([ $non_passing[]
                         | select(.status != "completed" or (.name as $n | $ignore | index($n) == null))
                         | .name + ": " + (if .status != "completed" then (.status // "none") else (.conclusion // "none") end)
                       ]) as $unignored_bad
                    | if ($unignored_bad | length) > 0 then
                        "bad_runs|" + ($unignored_bad | join("; ")) + "||"
                      elif ($non_passing | length) > 0 then
                        "completed|success||" + ($non_passing | map(.name + " (" + (.conclusion // "none") + ")") | join(", "))
                      else
                        "completed|" + ($latest.suite.conclusion // "none") + "||"
                      end
                  end
              end)
         end' <<<"${suites_json}"
  )"
  IFS='|' read -r status detail suite_id ignored_note <<<"${suite_summary}"
  if [[ "${status}" == "missing" ]]; then
    failed_checks+=("  - ${label}: missing (no GitHub Actions suite on ${branch} for ${head_sha:0:12})")
    if [[ "${label}" == "E2E" ]]; then
      e2e_missing=true
    fi
  elif [[ "${status}" == "bad_runs" ]]; then
    failed_checks+=("  - ${label}: ${detail}")
  elif [[ "${status}" != "completed" ]]; then
    failed_checks+=("  - ${label}: ${status}")
    if [[ -n "${suite_id}" ]]; then
      reported_pending_ids+=("${suite_id}")
    fi
  elif [[ "${detail}" != "success" ]]; then
    failed_checks+=("  - ${label}: ${detail}")
  elif [[ -n "${ignored_note}" ]]; then
    ignored_notes+=("${label} ignored advisory check(s): ${ignored_note}")
  fi
done

# Also report any other queued or running GitHub Actions suite on this
# branch/commit (for example, a newly queued workflow before its jobs appear).
reported_ids_json="[]"
if (( ${#reported_pending_ids[@]} > 0 )); then
  reported_ids_json="$(printf '%s\n' "${reported_pending_ids[@]}" | jq -R 'tonumber' | jq -s '.')"
fi
pending_suites="$(
  jq -r --argjson reported "${reported_ids_json}" \
    '[ .[]
       | select(.status != "completed")
       | select(.id as $id | ($reported | index($id)) == null)
       | (.id | tostring) + " (" + (.status // "pending") + ")"
     ] | join(", ")' <<<"${suites_json}"
)"
if [[ -n "${pending_suites}" ]]; then
  failed_checks+=("  - pending GitHub Actions suite(s) on ${branch}: ${pending_suites}")
fi

if (( ${#failed_checks[@]} > 0 )); then
  echo "error: required CI suites are not green on ${branch} (${head_sha:0:12}):" >&2
  printf '%s\n' "${failed_checks[@]}" >&2
  if [[ "${e2e_missing}" == true ]]; then
    echo "hint: if the latest commit on ${branch} only changed docs/metadata (skipped by e2e.yml paths-ignore)," >&2
    echo "      dispatch E2E manually: gh workflow run e2e.yml --repo ${REPO} --ref ${branch}" >&2
  fi
  exit 1
fi

kind_label="final release"
if [[ "${is_rc}" == true ]]; then
  kind_label="release candidate"
fi

remote_push_url="$(redact_url_creds "$(git remote get-url --push "${remote}")")"

echo "Release summary:"
echo "  Repository: ${REPO}"
echo "  Branch:     ${branch}"
echo "  Commit:     ${head_sha:0:12} (${commit_subject})"
echo "  Author:     ${commit_author} (${commit_date})"
echo "  Tag:        ${version} (${kind_label})"
echo "  Remote:     ${remote} (${remote_push_url})"
echo "  CI suites:  all ${#REQUIRED_SUITES[@]} required suites passed"
if (( ${#ignored_notes[@]} > 0 )); then
  for note in "${ignored_notes[@]}"; do
    echo "  CI note:    ${note}"
  done
fi

if [[ "${dry_run}" == true ]]; then
  echo
  echo "Dry run: no tag created or pushed."
  exit 0
fi

if [[ "${auto_yes}" != true ]]; then
  if [[ ! -t 0 ]]; then
    echo "error: stdin is not a terminal; pass --yes to push without prompting" >&2
    exit 1
  fi
  echo
  printf 'Create and push annotated tag %s on %s to %s? [y/N] ' "${version}" "${head_sha:0:12}" "${remote}"
  if ! read -r reply; then
    echo
    reply=""
  fi
  if [[ "${reply}" != "y" && "${reply}" != "Y" ]]; then
    echo "Aborted."
    exit 1
  fi
fi

# Fetch the branch head and verify it did not move since we checked CI.
git fetch --no-tags "${remote}" "refs/heads/${branch}"
fetched_sha="$(git rev-parse FETCH_HEAD)"
if [[ "${fetched_sha}" != "${head_sha}" ]]; then
  echo "error: ${branch} moved from ${head_sha:0:12} to ${fetched_sha:0:12} since checks were inspected; aborting" >&2
  exit 1
fi

git tag -a "${version}" -m "Release ${version}" "${head_sha}"
if ! git push "${remote}" "refs/tags/${version}"; then
  git tag -d "${version}" >/dev/null 2>&1 || true
  exit 1
fi

echo
echo "Pushed tag ${version} (${head_sha:0:12}) to ${remote}."
echo "Watch the release workflow: https://github.com/${REPO}/actions/workflows/release.yml"
