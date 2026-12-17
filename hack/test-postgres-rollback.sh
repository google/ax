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

# Checks that ax-server can be upgraded from the previous release and rolled
# back to it: both must work on a database that the other one has used. See
# docs/schema-migrations.md.
#
#   1. The previous release creates the schema and fills it.
#   2. This checkout upgrades it, reads what the previous release wrote, and
#      writes one of each resource.
#   3. The previous release reads them back, then runs its own store tests.
#   4. This checkout runs its store tests again, for the roll forward.
#
# Needs AX_TEST_POSTGRES_URL. The store tests empty the AX tables in it. Step 1
# only creates the schema when the database is empty, as it is in CI.
#
# The previous release is the newest stable tag. On a release-X.Y branch it is
# the newest stable tag up to X.Y. Set AX_ROLLBACK_FROM to test another ref,
# such as a release branch that has no stable tag yet.

set -o errexit -o nounset -o pipefail

cd "$(git rev-parse --show-toplevel)"

if [[ -z "${AX_TEST_POSTGRES_URL:-}" ]]; then
  echo "Set AX_TEST_POSTGRES_URL to a PostgreSQL database for the test." >&2
  exit 2
fi

PKG=./internal/store/postgres

# previous_release prints the newest stable tag that the branch may roll back to.
previous_release() {
  local branch="${GITHUB_BASE_REF:-${GITHUB_REF_NAME:-$(git branch --show-current)}}"
  local max_major="" max_minor="" tag
  if [[ "${branch}" =~ ^release-([0-9]+)\.([0-9]+)$ ]]; then
    max_major="${BASH_REMATCH[1]}"
    max_minor="${BASH_REMATCH[2]}"
  fi
  while read -r tag; do
    if [[ -n "${max_major}" && "${tag}" =~ ^v([0-9]+)\.([0-9]+)\. ]]; then
      if (( BASH_REMATCH[1] > max_major || (BASH_REMATCH[1] == max_major && BASH_REMATCH[2] > max_minor) )); then
        continue
      fi
    fi
    echo "${tag}"
    return
  done < <(git tag --list 'v[0-9]*' --sort=-v:refname | grep -Ex 'v[0-9]+\.[0-9]+\.[0-9]+')
}

from="${AX_ROLLBACK_FROM:-$(previous_release)}"
if [[ -z "${from}" ]]; then
  echo "Found no release tag to roll back to. Fetch tags, or set AX_ROLLBACK_FROM." >&2
  exit 1
fi

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

echo "==> Building the store tests of ${from}"
mkdir "${work}/src"
git archive "${from}" | tar -x -C "${work}/src"
(cd "${work}/src" && go test -c -o "${work}/store.test" "${PKG}")

# previous runs the store tests of the previous release, from their package
# directory as go test does, so they find their testdata.
previous() {
  (cd "${work}/src/${PKG#./}" && "${work}/store.test" "$@")
}

# rollback_data runs one phase of TestRollbackData: "this" or "previous", then
# "write" or "read".
rollback_data() {
  if [[ "$1" == previous ]]; then
    AX_TEST_POSTGRES_ROLLBACK="$2" previous -test.v -test.run '^TestRollbackData$'
  else
    AX_TEST_POSTGRES_ROLLBACK="$2" go test -count=1 -v -run '^TestRollbackData$' "${PKG}"
  fi
}

# A test binary passes when -test.run matches nothing, so check that the
# previous release has the test.
previous_has_data_test=true
if ! previous -test.list '^TestRollbackData$' | grep -qx TestRollbackData; then
  # TODO: Remove this exception once the previous release is v0.5.0 or newer.
  if [[ ! "${from}" =~ ^v0\.[0-4]\. ]]; then
    echo "${from} has no TestRollbackData. It must keep both phases of that test." >&2
    exit 1
  fi
  echo "==> ${from} predates TestRollbackData: not checking the data of the other release"
  previous_has_data_test=false
fi

# These two tests of releases without migrations drop the tables and rebuild
# them from their own schema, which leaves them behind the ledger.
# TODO: Remove this once the previous release is v0.5.0 or newer.
SKIP='^(TestCreateSchemaConcurrent|TestSchemaUpgradesLegacySingleColumnLocksPK)$'

echo "==> ${from} creates and fills the database"
previous -test.skip "${SKIP}"
if [[ "${previous_has_data_test}" == true ]]; then
  rollback_data previous write
fi

echo "==> Upgrading to this checkout"
if [[ "${previous_has_data_test}" == true ]]; then
  rollback_data this read
fi
rollback_data this write
# Also keeps the read phase tested before a release freezes it.
rollback_data this read

echo "==> Rolling back to ${from}"
if [[ "${previous_has_data_test}" == true ]]; then
  rollback_data previous read
fi
previous -test.skip "${SKIP}"

echo "==> Rolling forward to this checkout"
go test -count=1 "${PKG}"

echo "==> ax-server can upgrade from ${from} and roll back to it"
