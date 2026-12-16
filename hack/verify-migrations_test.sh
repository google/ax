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

# Tests hack/verify-migrations.sh against small git repositories.

set -o errexit -o nounset -o pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/verify-migrations.sh"
DIR="internal/store/postgres/migrations"
TMP="$(mktemp -d)"
trap 'rm -rf "${TMP}"' EXIT

failures=0

# new_repo makes a repository with one merged migration on branch base.
new_repo() {
  rm -rf "${TMP}/repo"
  mkdir -p "${TMP}/repo/${DIR}"
  cd "${TMP}/repo"
  git init -q -b base
  git config user.name test
  git config user.email test@example.com
  migration 000001_initial.sql 'CREATE TABLE tasks (name text);'
  echo '-- frozen' > internal/store/postgres/legacy_schema.sql
  commit
  git checkout -q -b change
}

# migration writes a migration with the given body and makes it the latest.
migration() {
  printf -- '-- +goose Up\n%b\n' "$2" > "${DIR}/$1"
  echo "$1" > "${DIR}/LATEST"
}

commit() {
  git add -A
  git commit -q -m change
}

# expect runs the script with a base ref and checks whether it passes.
expect() {
  local want="$1" name="$2" got=pass
  "${SCRIPT}" base > "${TMP}/out" 2>&1 || got=fail
  if [[ "${got}" != "${want}" ]]; then
    echo "FAIL: ${name}: got ${got}, want ${want}"
    sed 's/^/    /' "${TMP}/out"
    failures=$((failures + 1))
  fi
}

new_repo
expect pass "one merged migration"

new_repo
migration 000002_add_owner.sql 'ALTER TABLE tasks ADD COLUMN owner text;'
commit
expect pass "new migration"

new_repo
migration 000003_gap.sql 'CREATE TABLE a (id int);'
expect fail "gap in versions"

new_repo
migration 000002_one.sql 'CREATE TABLE a (id int);'
migration 000002_two.sql 'CREATE TABLE b (id int);'
expect fail "duplicate version"

new_repo
migration 000002_Upper.sql 'CREATE TABLE a (id int);'
expect fail "name with upper case"

new_repo
migration 000002_add_owner.sql 'CREATE TABLE a (id int);'
echo 000001_initial.sql > "${DIR}/LATEST"
expect fail "LATEST not updated"

new_repo
echo 'CREATE TABLE a (id int);' > "${DIR}/000002_no_up.sql"
echo 000002_no_up.sql > "${DIR}/LATEST"
expect fail "no Up annotation"

new_repo
migration 000002_two_ups.sql 'CREATE TABLE a (id int);\n-- +goose Up\nCREATE TABLE b (id int);'
expect fail "two Up annotations"

# Goose strips the dashes and trims, so it honors all of these.
for annotation in '-- +goose Down' '--+goose Down' '-- +goose  down' '--  +goose NO TRANSACTION' '-- +goose ENVSUB ON'; do
  new_repo
  migration 000002_annotation.sql "CREATE TABLE a (id int);\n${annotation}\nDROP TABLE a;"
  expect fail "annotation '${annotation}'"
done

new_repo
migration 000002_function.sql '-- +goose StatementBegin\nCREATE FUNCTION f() RETURNS int AS $$ BEGIN RETURN 1; END $$ LANGUAGE plpgsql;\n-- +goose StatementEnd'
expect pass "StatementBegin and StatementEnd"

for guard in 'CREATE TABLE IF NOT EXISTS a (id int);' 'DROP TABLE IF EXISTS a;' 'CREATE OR REPLACE VIEW v AS SELECT 1;'; do
  new_repo
  migration 000002_guard.sql "${guard}"
  expect fail "guard '${guard}'"
done

new_repo
migration 000002_transaction.sql 'BEGIN;\nCREATE TABLE a (id int);\nCOMMIT;'
expect fail "transaction control"

new_repo
echo '-- edited' >> "${DIR}/000001_initial.sql"
commit
expect fail "merged migration changed"

new_repo
git rm -q "${DIR}/000001_initial.sql"
migration 000001_other.sql 'CREATE TABLE tasks (name text);'
commit
expect fail "merged migration replaced"

new_repo
echo '-- edited' >> internal/store/postgres/legacy_schema.sql
commit
expect fail "legacy schema changed"

if (( failures > 0 )); then
  echo "${failures} verify-migrations test(s) failed"
  exit 1
fi
echo "verify-migrations tests passed"
