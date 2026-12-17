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

# Checks the PostgreSQL migrations in internal/store/postgres/migrations: file
# names and numbering, the Goose features that migrations may not use, and that
# a destructive migration accounts for older releases. With a base ref, also
# checks that nothing merged there was changed or deleted.
#
# Usage: hack/verify-migrations.sh [base-ref]

set -o errexit -o nounset -o pipefail

cd "$(git rev-parse --show-toplevel)"
export LC_ALL=C

DIR="internal/store/postgres/migrations"

if (( $# > 1 )); then
  echo "Usage: $0 [base-ref]" >&2
  exit 2
fi

fail() {
  echo "$1" >&2
  exit 1
}

# Statements that can break a release that does not know about them.
DESTRUCTIVE='(^|[^a-z_])(DROP|RENAME|TRUNCATE|DELETE[[:space:]]+FROM|SET[[:space:]]+NOT[[:space:]]+NULL|CREATE[[:space:]]+UNIQUE|ADD[[:space:]]+(CONSTRAINT|CHECK|UNIQUE|PRIMARY|FOREIGN)|ALTER[[:space:]]+(COLUMN[[:space:]]+)?[a-z_"]+[[:space:]]+(SET[[:space:]]+DATA[[:space:]]+)?TYPE)([^a-z_]|$)'

shopt -s nullglob
migrations=("${DIR}"/*.sql)
(( ${#migrations[@]} > 0 )) || fail "${DIR} has no migrations."

expected=1
for migration in "${migrations[@]}"; do
  name="${migration##*/}"
  [[ "${name}" =~ ^([0-9]{6})_[a-z0-9_]+\.sql$ ]] || fail "${name}: name must match NNNNNN_name.sql."
  version=$((10#${BASH_REMATCH[1]}))
  (( version == expected )) || fail "${name}: expected version $(printf '%06d' "${expected}"). Versions have no gaps and no duplicates."
  [[ "$(grep -Fxc -- '-- +goose Up' "${migration}")" == 1 ]] || fail "${name}: must have exactly one '-- +goose Up' line."
  # Goose accepts many spellings of an annotation, so allow the few that are
  # safe and reject the rest. This rules out down migrations, NO TRANSACTION
  # and ENVSUB: migrations are forward-only and apply fully or not at all.
  other="$(grep -E -- '^[[:space:]]*--.*\+goose' "${migration}" |
    grep -Fxv -e '-- +goose Up' -e '-- +goose StatementBegin' -e '-- +goose StatementEnd' || true)"
  [[ -z "${other}" ]] || fail "${name}: only '-- +goose Up', StatementBegin and StatementEnd are allowed, found: ${other}"
  ! grep -Eiq -- '^[[:space:]]*(BEGIN|START[[:space:]]+TRANSACTION|COMMIT|ROLLBACK)[[:space:]]*;' "${migration}" ||
    fail "${name}: must not control the transaction."
  # The ledger says what exists. A guard would hide a schema that does not match it.
  ! grep -Eiq -- 'IF[[:space:]]+(NOT[[:space:]]+)?EXISTS|OR[[:space:]]+REPLACE' "${migration}" ||
    fail "${name}: must not use IF EXISTS, IF NOT EXISTS or OR REPLACE."
  # A change that can break the previous release must say what it does to the
  # minimum binary version. The pattern catches the common cases and the
  # rollback test is the backstop. See docs/schema-migrations.md.
  sql="$(grep -Ev '^[[:space:]]*--' "${migration}" || true)"
  floor="$(grep -Eio 'UPDATE[[:space:]]+schema_compat[[:space:]]+SET[[:space:]]+min_binary_version[[:space:]]*=[[:space:]]*[0-9]+' <<< "${sql}" |
    grep -Eo '[0-9]+$' | tail -1 || true)"
  if [[ -n "${floor}" ]] && (( 10#${floor} >= version )); then
    fail "${name}: min_binary_version must stay below ${version}, or the previous release cannot start."
  fi
  if grep -Eiq "${DESTRUCTIVE}" <<< "${sql}" ||
    grep -Ei 'ADD[[:space:]]+COLUMN' <<< "${sql}" | grep -Ei 'NOT[[:space:]]+NULL' | grep -Eivq 'DEFAULT'; then
    [[ -n "${floor}" ]] || grep -Eq '^-- schema_compat: unchanged' "${migration}" ||
      fail "${name}: drops, renames or tightens something. Set min_binary_version, or add a '-- schema_compat: unchanged' comment that says why older releases still work."
  fi
  expected=$((expected + 1))
done

# Two pull requests that add the same version do not conflict on their own
# files. Both change this one.
latest="${migrations[${#migrations[@]} - 1]##*/}"
[[ "$(cat "${DIR}/LATEST" 2> /dev/null)" == "${latest}" ]] ||
  fail "${DIR}/LATEST must hold the name of the newest migration, ${latest}."

if (( $# == 0 )); then
  exit 0
fi

# The legacy schema is frozen too: adoption relies on it matching 000001.
frozen=("${DIR}" internal/store/postgres/legacy_schema.sql)
base="$(git merge-base HEAD "$1")"
changed="$(git diff --name-only --no-renames --diff-filter=MD "${base}" HEAD -- "${frozen[@]}" | grep -Fxv "${DIR}/LATEST" || true)"
if [[ -n "${changed}" ]]; then
  echo "Merged migrations and the legacy schema must not change. Add a new migration instead:" >&2
  echo "${changed}" >&2
  exit 1
fi
