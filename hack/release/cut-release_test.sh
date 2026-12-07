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

# Unit tests for hack/release/cut-release.sh using a local bare git repository
# and a fake gh CLI on PATH. Makes no network calls.

set -o errexit -o nounset -o pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${SCRIPT_DIR}/cut-release.sh"

TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

REMOTE_DIR="${TMP}/remote.git"
WORK_DIR="${TMP}/work"
STUBS_DIR="${TMP}/stubs"
FIXTURE_DIR="${TMP}/fixtures"
mkdir -p "${STUBS_DIR}" "${FIXTURE_DIR}"

# Build a fake gh CLI that verifies endpoint paths/flags and serves fixtures.
cat >"${STUBS_DIR}/gh" <<'EOF'
#!/usr/bin/env bash
set -o errexit -o nounset -o pipefail

if [[ "${1:-}" != "api" ]]; then
  echo "unexpected gh subcommand: $*" >&2
  exit 1
fi
shift
endpoint="${1:-}"
shift

has_paginate=false
for arg in "$@"; do
  if [[ "${arg}" == "--paginate" ]]; then
    has_paginate=true
  fi
done

want_repo="${GH_EXPECT_REPO:-google/ax}"
want_branch="${GH_EXPECT_BRANCH:-release-0.4}"
want_sha="${GH_EXPECT_SHA:-}"

case "${endpoint}" in
  "repos/${want_repo}/branches/${want_branch}")
    if [[ -f "${GH_FIXTURE_DIR}/branch.err" ]]; then
      cat "${GH_FIXTURE_DIR}/branch.err" >&2
      exit 1
    fi
    cat "${GH_FIXTURE_DIR}/branch.json"
    ;;
  "repos/${want_repo}/tags?per_page=100")
    [[ "${has_paginate}" == true ]] || { echo "missing --paginate on tags" >&2; exit 1; }
    cat "${GH_FIXTURE_DIR}/tags.json"
    ;;
  "repos/${want_repo}/releases?per_page=100")
    [[ "${has_paginate}" == true ]] || { echo "missing --paginate on releases" >&2; exit 1; }
    cat "${GH_FIXTURE_DIR}/releases.json"
    ;;
  "repos/${want_repo}/commits/${want_sha}/check-suites?per_page=100")
    [[ "${has_paginate}" == true ]] || { echo "missing --paginate on check-suites" >&2; exit 1; }
    cat "${GH_FIXTURE_DIR}/check-suites.json"
    ;;
  "repos/${want_repo}/commits/${want_sha}/check-runs?per_page=100")
    [[ "${has_paginate}" == true ]] || { echo "missing --paginate on check-runs" >&2; exit 1; }
    cat "${GH_FIXTURE_DIR}/check-runs.json"
    ;;
  *)
    echo "unexpected gh api endpoint: ${endpoint}" >&2
    exit 1
    ;;
esac
EOF
chmod +x "${STUBS_DIR}/gh"

export PATH="${STUBS_DIR}:${PATH}"
export GH_FIXTURE_DIR="${FIXTURE_DIR}"
# Isolate tests from ambient CI env (e.g. fork GITHUB_REPOSITORY) and user/system
# git config (core.hooksPath, url.*.insteadOf, signing).
unset GITHUB_REPOSITORY GIT_REMOTE
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

# Create a bare remote repo with release-0.4 and a working clone. Disable GPG
# signing so global user git config never prompts or fails in tests.
git init --quiet --bare "${REMOTE_DIR}"
git init --quiet "${WORK_DIR}"
git -C "${WORK_DIR}" config user.name "Test Release Manager"
git -C "${WORK_DIR}" config user.email "release@example.com"
git -C "${WORK_DIR}" config commit.gpgsign false
git -C "${WORK_DIR}" config tag.gpgsign false
git -C "${WORK_DIR}" remote add upstream "${REMOTE_DIR}"
git -C "${WORK_DIR}" checkout --quiet -b release-0.4

echo "commit 1" >"${WORK_DIR}/file.txt"
git -C "${WORK_DIR}" add file.txt
git -C "${WORK_DIR}" commit --quiet -m "first commit on release-0.4"
SHA1="$(git -C "${WORK_DIR}" rev-parse HEAD)"

echo "commit 2" >"${WORK_DIR}/file.txt"
git -C "${WORK_DIR}" add file.txt
git -C "${WORK_DIR}" commit --quiet -m "second commit on release-0.4"
SHA2="$(git -C "${WORK_DIR}" rev-parse HEAD)"

git -C "${WORK_DIR}" push --quiet upstream release-0.4

write_branch_fixture() {
  local sha="$1"
  export GH_EXPECT_SHA="${sha}"
  rm -f "${FIXTURE_DIR}/branch.err"
  cat >"${FIXTURE_DIR}/branch.json" <<EOF
{
  "name": "release-0.4",
  "commit": {
    "sha": "${sha}",
    "commit": {
      "message": "second commit on release-0.4\r\n\r\ndetails",
      "author": {
        "name": "Test Release Manager",
        "date": "2026-12-04T12:00:00Z"
      }
    }
  }
}
EOF
}

write_green_ci() {
  cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
  cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 4,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 13, "name": "Release install", "status": "completed", "conclusion": "skipped", "check_suite": {"id": 200}}
  ]
}
EOF
}

clean_tags() {
  local t
  for t in $(git -C "${WORK_DIR}" tag -l); do
    git -C "${WORK_DIR}" tag -d "${t}" >/dev/null
  done
  for t in $(git --git-dir="${REMOTE_DIR}" tag -l); do
    git --git-dir="${REMOTE_DIR}" tag -d "${t}" >/dev/null
  done
}

reset_fixtures() {
  clean_tags
  write_branch_fixture "${SHA2}"
  echo '[]' >"${FIXTURE_DIR}/tags.json"
  echo '[]' >"${FIXTURE_DIR}/releases.json"
  write_green_ci
  rm -f "${REMOTE_DIR}/hooks/pre-receive"
}

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

run_cut() {
  (cd "${WORK_DIR}" && GIT_REMOTE=upstream "${SCRIPT}" "$@")
}

expect_fail() {
  local desc="$1"
  local pattern="$2"
  shift 2
  local out rc=0
  out="$(run_cut "$@" 2>&1)" || rc=$?
  if [[ ${rc} -eq 0 ]]; then
    fail "${desc}: expected failure, got exit 0 (output: ${out})"
    return
  fi
  if ! grep -Fq -- "${pattern}" <<<"${out}"; then
    fail "${desc}: expected error containing '${pattern}', got: ${out}"
  fi
}

expect_pass() {
  local desc="$1"
  local pattern="$2"
  shift 2
  local out rc=0
  out="$(run_cut "$@" 2>&1)" || rc=$?
  if [[ ${rc} -ne 0 ]]; then
    fail "${desc}: expected exit 0, got ${rc} (output: ${out})"
    return
  fi
  if [[ -n "${pattern}" ]] && ! grep -Fq -- "${pattern}" <<<"${out}"; then
    fail "${desc}: expected output containing '${pattern}', got: ${out}"
  fi
}

# 0. Help flag and outside-git-repo check.
reset_fixtures
expect_pass "help exits 0" "usage:" --help
out=""
rc=0
out="$(cd "${TMP}" && "${SCRIPT}" --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || rc=$?
if [[ ${rc} -eq 0 ]] || ! grep -Fq "must be run inside a git repository" <<<"${out}"; then
  fail "outside git repo check: rc=${rc}, out=${out}"
fi

# 1. Version format validation.
reset_fixtures
expect_fail "missing v prefix" "not a valid release version" --dry-run 0.4.0 release-0.4
expect_fail "leading zero in major" "not a valid release version" --dry-run v00.4.0 release-0.4
expect_fail "rc.0 rejected" "not a valid release version" --dry-run v0.4.0-rc.0 release-0.4
expect_fail "leading zero in rc" "not a valid release version" --dry-run v0.4.0-rc.01 release-0.4
expect_fail "non-rc prerelease rejected" "not a valid release version" --dry-run v0.4.0-alpha.1 release-0.4
expect_fail "missing patch rejected" "not a valid release version" --dry-run v0.4 release-0.4

# 2. Branch mismatch validation.
expect_fail "main branch rejected" "must be tagged from release-0.4, not main" --dry-run v0.4.0-rc.1 main
expect_fail "wrong release branch rejected" "must be tagged from release-0.4, not release-0.3" --dry-run v0.4.0-rc.1 release-0.3

# 3. Missing remote branch.
echo "gh: Branch not found (HTTP 404)" >"${FIXTURE_DIR}/branch.err"
expect_fail "missing remote branch" "error: branch release-0.4 does not exist in google/ax" --dry-run v0.4.0-rc.1 release-0.4

# 4. Duplicate remote tag (including multi-page pagination) and duplicate local tag.
reset_fixtures
printf '[{"name":"v0.3.0","commit":{"sha":"%s"}}]\n[{"name":"v0.4.0-rc.1","commit":{"sha":"%s"}}]\n' \
  "${SHA1}" "${SHA1}" >"${FIXTURE_DIR}/tags.json"
expect_fail "existing remote tag on page 2" "tag v0.4.0-rc.1 already exists" --dry-run v0.4.0-rc.1 release-0.4

reset_fixtures
git -C "${WORK_DIR}" tag v0.4.0-rc.1 "${SHA1}"
expect_fail "existing local tag" "local tag v0.4.0-rc.1 already exists" --dry-run v0.4.0-rc.1 release-0.4

# 5. Existing GitHub release (including multi-page pagination).
reset_fixtures
printf '[{"id": 1, "tag_name": "v0.3.0"}]\n[{"id": 42, "tag_name": "v0.4.0-rc.1"}]\n' >"${FIXTURE_DIR}/releases.json"
expect_fail "existing GitHub release on page 2" "a GitHub release for v0.4.0-rc.1 already exists" --dry-run v0.4.0-rc.1 release-0.4

# 6. Tag ordering, non-release tags, and duplicate-SHA guardrails.
reset_fixtures
expect_fail "skipped rc.1" "expected next release candidate v0.4.0-rc.1, got v0.4.0-rc.2" --dry-run v0.4.0-rc.2 release-0.4
expect_fail "patch RC without previous final" "previous patch release v0.4.0 does not exist" --dry-run v0.4.1-rc.1 release-0.4

printf '[{"name":"v0.4.0-rc.1","commit":{"sha":"%s"}}]\n' "${SHA1}" >"${FIXTURE_DIR}/tags.json"
expect_fail "skipped rc.2" "expected next release candidate v0.4.0-rc.2, got v0.4.0-rc.3" --dry-run v0.4.0-rc.3 release-0.4
expect_pass "valid rc.2 on new commit" "Dry run: no tag created or pushed." --dry-run v0.4.0-rc.2 release-0.4

# Non-release ad-hoc tag on head_sha must not block cutting an RC or final.
printf '[{"name":"v0.4.0-test.1","commit":{"sha":"%s"}}]\n' "${SHA2}" >"${FIXTURE_DIR}/tags.json"
expect_pass "ad-hoc tag on same SHA ignored for RC" "Dry run: no tag created or pushed." --dry-run v0.4.0-rc.1 release-0.4
expect_pass "ad-hoc tag on same SHA ignored for final" "Dry run: no tag created or pushed." --dry-run v0.4.0 release-0.4

printf '[{"name":"v0.4.0-rc.1","commit":{"sha":"%s"}}]\n' "${SHA2}" >"${FIXTURE_DIR}/tags.json"
expect_fail "duplicate SHA for new RC" "already tagged as v0.4.0-rc.1; refusing duplicate RC tag" --dry-run v0.4.0-rc.2 release-0.4
expect_pass "final release may share RC commit" "Dry run: no tag created or pushed." --dry-run v0.4.0 release-0.4

printf '[{"name":"v0.4.0","commit":{"sha":"%s"}}]\n' "${SHA1}" >"${FIXTURE_DIR}/tags.json"
expect_fail "RC after final" "final release v0.4.0 already exists" --dry-run v0.4.0-rc.1 release-0.4
expect_fail "skipped patch v0.4.1" "previous patch release v0.4.1 does not exist" --dry-run v0.4.2 release-0.4
expect_pass "valid patch v0.4.1 on new commit" "Dry run: no tag created or pushed." --dry-run v0.4.1 release-0.4
expect_pass "valid patch RC v0.4.1-rc.1 on new commit" "Dry run: no tag created or pushed." --dry-run v0.4.1-rc.1 release-0.4

printf '[{"name":"v0.4.0","commit":{"sha":"%s"}}]\n' "${SHA2}" >"${FIXTURE_DIR}/tags.json"
expect_fail "final patch on same commit as previous final" "already tagged as v0.4.0; refusing to tag the same commit again" --dry-run v0.4.1 release-0.4
expect_fail "patch RC on same commit as previous final" "already tagged as v0.4.0; refusing duplicate RC tag" --dry-run v0.4.1-rc.1 release-0.4

printf '[{"name":"v0.4.1-rc.1","commit":{"sha":"%s"}}]\n' "${SHA1}" >"${FIXTURE_DIR}/tags.json"
expect_fail "older patch blocked by newer RC" "newer release tag v0.4.1-rc.1 already exists" --dry-run v0.4.0 release-0.4

# 7. Check-suite & check-run vetting (branch scoping, in-progress, failed, reruns, pagination).
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "main", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "queued", "conclusion": null}
  ]
}
EOF
expect_fail "Go on main does not satisfy release-0.4" "- Go: missing" --dry-run v0.4.0-rc.1 release-0.4
expect_fail "queued E2E reported" "- E2E: queued" --dry-run v0.4.0-rc.1 release-0.4

# Missing E2E suite prints the paths-ignore workflow_dispatch hint.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 1,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 1,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}}
  ]
}
EOF
expect_fail "missing E2E includes manual dispatch hint" "gh workflow run e2e.yml --repo google/ax --ref release-0.4" --dry-run v0.4.0-rc.1 release-0.4

# Newer in-progress suite blocks even when an older suite passed on the same SHA.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 3,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 101, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "in_progress", "conclusion": null},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 4,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 20, "name": "build-and-test", "status": "in_progress", "conclusion": null, "check_suite": {"id": 101}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
expect_fail "newer in_progress suite blocks despite older passing suite" "- Go: in_progress" --dry-run v0.4.0-rc.1 release-0.4

# Pending suite without jobs yet also blocks.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 3,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 300, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "queued", "conclusion": null}
  ]
}
EOF
expect_fail "queued suite without check runs still blocks" "pending GitHub Actions suite(s) on release-0.4: 300 (queued)" --dry-run v0.4.0-rc.1 release-0.4

# Cancelled suite fails.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "cancelled"}
  ]
}
EOF
expect_fail "cancelled suite fails" "- E2E: cancelled" --dry-run v0.4.0-rc.1 release-0.4

# Missing required check inside an otherwise passing suite fails.
reset_fixtures
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 2,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
expect_fail "missing Local install check inside E2E suite fails" "- E2E: Local install (ax local start): missing" --dry-run v0.4.0-rc.1 release-0.4

# Queued suite with no check runs yet is still reported alongside a missing required suite.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 300, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "queued", "conclusion": null}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 2,
  "check_runs": [
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
queued_out=""
queued_rc=0
queued_out="$(run_cut --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || queued_rc=$?
if [[ ${queued_rc} -eq 0 ]] \
  || ! grep -Fq -- "- Go: missing" <<<"${queued_out}" \
  || ! grep -Fq -- "- pending GitHub Actions suite(s) on release-0.4: 300 (queued)" <<<"${queued_out}"; then
  fail "queued suite with no check runs should report pending suite (rc=${queued_rc}): ${queued_out}"
fi

# Non-completed suite already reported by label is not duplicated under pending suites.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "in_progress", "conclusion": null},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
inprog_out=""
inprog_rc=0
inprog_out="$(run_cut --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || inprog_rc=$?
if [[ ${inprog_rc} -eq 0 ]] \
  || ! grep -Fq -- "- Go: in_progress" <<<"${inprog_out}" \
  || grep -Fq -- "pending GitHub Actions suite(s)" <<<"${inprog_out}"; then
  fail "in_progress suite should not be duplicated under pending suites (rc=${inprog_rc}): ${inprog_out}"
fi

# Rerun succeeded across paginated check-suites and check-runs (other branch failures ignored).
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 4,
  "check_suites": [
    {"id": 90, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "failure"},
    {"id": 95, "app": {"slug": "github-actions"}, "head_branch": "release-99.0", "status": "completed", "conclusion": "failure"}
  ]
}
{
  "total_count": 4,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 5,
  "check_runs": [
    {"id": 1, "name": "build-and-test", "status": "completed", "conclusion": "failure", "check_suite": {"id": 90}},
    {"id": 2, "name": "build-and-test", "status": "completed", "conclusion": "failure", "check_suite": {"id": 95}},
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}}
  ]
}
{
  "total_count": 5,
  "check_runs": [
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
expect_pass "newer passing suite wins across pages" "all 2 required suites passed" --dry-run v0.4.0-rc.1 release-0.4

# Failing advisory "Release install" job does not block E2E when branch-head jobs pass.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "failure"}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 4,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 13, "name": "Release install", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}}
  ]
}
EOF
expect_pass "failing Release install ignored when branch-head E2E jobs pass" \
  "CI note:    E2E ignored advisory check(s): Release install (failure)" \
  --dry-run v0.4.0-rc.1 release-0.4

# Failing required E2E job still blocks even when Release install also failed.
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 4,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 13, "name": "Release install", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}}
  ]
}
EOF
expect_fail "failing required E2E job blocks alongside Release install failure" \
  "- E2E: E2E (Kind / Substrate go.mod): failure" \
  --dry-run v0.4.0-rc.1 release-0.4

# Failing non-ignored extra job in E2E still blocks alongside Release install failure.
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 5,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 13, "name": "Release install", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}},
    {"id": 14, "name": "Extra E2E check", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}}
  ]
}
EOF
expect_fail "failing unignored job in E2E still blocks" \
  "- E2E: Extra E2E check: failure" \
  --dry-run v0.4.0-rc.1 release-0.4

# Passing rerun of an extra job inside the same suite does not block when only Release install failed.
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 6,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 13, "name": "Release install", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}},
    {"id": 14, "name": "Extra E2E check", "status": "completed", "conclusion": "failure", "check_suite": {"id": 200}},
    {"id": 24, "name": "Extra E2E check", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
expect_pass "passing rerun of extra job leaves only ignored Release install failure" \
  "CI note:    E2E ignored advisory check(s): Release install (failure)" \
  --dry-run v0.4.0-rc.1 release-0.4

# Failing extra job in Go (which has no ignored advisory checks) still blocks.
reset_fixtures
cat >"${FIXTURE_DIR}/check-suites.json" <<'EOF'
{
  "total_count": 2,
  "check_suites": [
    {"id": 100, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "failure"},
    {"id": 200, "app": {"slug": "github-actions"}, "head_branch": "release-0.4", "status": "completed", "conclusion": "success"}
  ]
}
EOF
cat >"${FIXTURE_DIR}/check-runs.json" <<'EOF'
{
  "total_count": 4,
  "check_runs": [
    {"id": 10, "name": "build-and-test", "status": "completed", "conclusion": "success", "check_suite": {"id": 100}},
    {"id": 14, "name": "lint", "status": "completed", "conclusion": "failure", "check_suite": {"id": 100}},
    {"id": 11, "name": "E2E (Kind / Substrate go.mod)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}},
    {"id": 12, "name": "Local install (ax local start)", "status": "completed", "conclusion": "success", "check_suite": {"id": 200}}
  ]
}
EOF
expect_fail "failing extra job in Go still blocks" "- Go: lint: failure" --dry-run v0.4.0-rc.1 release-0.4

# 8. Non-interactive stdin requires --yes; --dry-run creates no tags; CRLF stripped.
reset_fixtures
expect_fail "non-interactive without --yes" "pass --yes" v0.4.0-rc.1 release-0.4 </dev/null
dry_out="$(run_cut --dry-run v0.4.0-rc.1 release-0.4 2>&1)"
if ! grep -Fq "Commit:     ${SHA2:0:12} (second commit on release-0.4)" <<<"${dry_out}"; then
  fail "dry-run commit summary mismatch or CRLF not stripped: ${dry_out}"
fi
if git -C "${WORK_DIR}" rev-parse --verify --quiet refs/tags/v0.4.0-rc.1 >/dev/null; then
  fail "dry-run created local tag"
fi
if git --git-dir="${REMOTE_DIR}" rev-parse --verify --quiet refs/tags/v0.4.0-rc.1 >/dev/null; then
  fail "dry-run pushed remote tag"
fi

# 9. Race condition: remote branch moved after checks were inspected.
reset_fixtures
write_branch_fixture "${SHA1}"
expect_fail "branch moved race detected" "moved from ${SHA1:0:12} to ${SHA2:0:12}" --yes v0.4.0-rc.1 release-0.4
if git -C "${WORK_DIR}" rev-parse --verify --quiet refs/tags/v0.4.0-rc.1 >/dev/null; then
  fail "race condition left local tag"
fi

# 10. Failed push cleans up the local tag it created.
reset_fixtures
cat >"${REMOTE_DIR}/hooks/pre-receive" <<'EOF'
#!/usr/bin/env bash
echo "rejected by protect-tags" >&2
exit 1
EOF
chmod +x "${REMOTE_DIR}/hooks/pre-receive"
expect_fail "rejected tag push fails" "rejected by protect-tags" --yes v0.4.0-rc.1 release-0.4
if git -C "${WORK_DIR}" rev-parse --verify --quiet refs/tags/v0.4.0-rc.1 >/dev/null; then
  fail "failed push left local tag behind"
fi

# 11. Happy path: creates and pushes an annotated tag pointing to head_sha.
reset_fixtures
expect_pass "push annotated tag" "Pushed tag v0.4.0-rc.1 (${SHA2:0:12}) to upstream." --yes v0.4.0-rc.1 release-0.4
tag_type="$(git --git-dir="${REMOTE_DIR}" cat-file -t refs/tags/v0.4.0-rc.1)"
if [[ "${tag_type}" != "tag" ]]; then
  fail "pushed tag is not annotated (type: ${tag_type})"
fi
tagged_sha="$(git --git-dir="${REMOTE_DIR}" rev-parse 'refs/tags/v0.4.0-rc.1^{commit}')"
if [[ "${tagged_sha}" != "${SHA2}" ]]; then
  fail "pushed tag points to ${tagged_sha}, expected ${SHA2}"
fi

# 12. Remote auto-detection: upstream preferred over origin when both match REPO,
#     SSH/case-insensitive URLs match, push URL credentials are redacted in
#     summary output, and missing remote fails loudly.
reset_fixtures
AUTO_DIR="${TMP}/auto"
git init --quiet "${AUTO_DIR}"
git -C "${AUTO_DIR}" remote add origin "https://github.com/google/ax.git"
git -C "${AUTO_DIR}" remote add upstream "ssh://git@github.com:22/Google/AX.git"
auto_out=""
auto_rc=0
auto_out="$(cd "${AUTO_DIR}" && "${SCRIPT}" --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || auto_rc=$?
if [[ ${auto_rc} -ne 0 ]] || ! grep -Fq "Remote:     upstream (ssh://github.com:22/Google/AX.git)" <<<"${auto_out}"; then
  fail "auto-detection did not prefer upstream or print redacted push URL (rc=${auto_rc}): ${auto_out}"
fi

CRED_DIR="${TMP}/cred"
git init --quiet "${CRED_DIR}"
git -C "${CRED_DIR}" remote add upstream "https://bot:secret-token@github.com/google/ax.git"
cred_out=""
cred_rc=0
cred_out="$(cd "${CRED_DIR}" && "${SCRIPT}" --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || cred_rc=$?
if [[ ${cred_rc} -ne 0 ]] \
  || ! grep -Fq "Remote:     upstream (https://github.com/google/ax.git)" <<<"${cred_out}" \
  || grep -Fq "secret-token" <<<"${cred_out}"; then
  fail "embedded URL credentials were not redacted in summary (rc=${cred_rc}): ${cred_out}"
fi

NO_MATCH_DIR="${TMP}/nomatch"
git init --quiet "${NO_MATCH_DIR}"
git -C "${NO_MATCH_DIR}" remote add origin "git@github.com:someone/ax.git"
nomatch_out=""
nomatch_rc=0
nomatch_out="$(cd "${NO_MATCH_DIR}" && "${SCRIPT}" --dry-run v0.4.0-rc.1 release-0.4 2>&1)" || nomatch_rc=$?
if [[ ${nomatch_rc} -eq 0 ]] || ! grep -Fq "no git remote points to google/ax" <<<"${nomatch_out}"; then
  fail "unmatched remote should fail (rc=${nomatch_rc}): ${nomatch_out}"
fi

if (( failures > 0 )); then
  echo "${failures} test(s) failed." >&2
  exit 1
fi
echo "All cut-release.sh tests passed."
