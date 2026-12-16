# PostgreSQL schema migrations

`ax-server` owns its PostgreSQL schema. On start it applies the migrations in
[`internal/store/postgres/migrations`](../internal/store/postgres/migrations)
that the database does not have yet, with [Goose](https://github.com/pressly/goose),
and records each one in the `ax_schema_migrations` table. Replicas that start
together take a lock, so each migration runs once.

Migrations only go forward. Rolling `ax-server` back to the previous release
does not roll the schema back, so the previous release must keep working on the
newer schema. The rules below are what make that true.

## Compatibility contract

- Releases N and N+1 may run against the same database. Upgrade one release at
  a time, and roll back to the release you came from and no further.
- Every migration keeps the reads and writes of the previous release working.
- Goose commits one migration at a time, and a failed start can leave any
  number of them applied. Each migration must be safe on its own, without a
  later one.
- Patch releases add no migrations. An upgrade can skip patch releases and a
  rollback can land on any of them.

Skipping a release is not supported and nothing stops it. A server two releases
ahead applies its migrations while replicas of the old release still run.

## Changing the schema

Prefer additive changes: a new table, a new index, or a new column that is
nullable or has a default. The previous release does not know the column and
its inserts must still succeed.

Do not, in one release:

- drop or rename a table or column that the previous release uses
- change a column's type or meaning
- add a constraint that writes from the previous release can violate
- remove a default that the previous release relies on

To replace or remove something, spread it over three releases:

1. Release N adds the new structure and keeps the old one.
2. Release N+1 stops using the old structure.
3. Release N+2 removes the old structure and raises the minimum binary version
   to the last migration of release N+1.

Keep migrations short. They run during startup, under the migration lock,
before the server is ready. Do not backfill a large table in a migration.

Most of a resource lives in the `data` protojson column, so most API changes
need no migration. They still need the same care: the previous release reads
documents that the new release wrote.

## Minimum binary version

`schema_compat.min_binary_version` is the lowest migration version an
`ax-server` must embed to use the database. A server whose latest migration is
below it refuses to start. This turns a rollback that goes too far into a clear
error instead of failed queries.

Only a migration that removes or tightens something raises it, in the same
file:

```sql
-- +goose Up
ALTER TABLE tasks DROP COLUMN legacy_state;
UPDATE schema_compat SET min_binary_version = 7;
```

Set it to the last migration of the oldest release that still works, never
higher than the last migration of the previous release. Otherwise the previous
release cannot start and rollback is lost.

Limits:

- The check runs at startup only. It does not stop a replica that is already
  running, which is why upgrades go one release at a time.
- v0.4.0 and older have no check and are never refused. The first release with
  migrations must therefore not remove anything that v0.4.0 uses.

## Migration files

- Name the file `NNNNNN_name.sql` with the next number. Numbers have no gaps.
- Put the file name in `migrations/LATEST`. Two pull requests that add the same
  number then conflict in git.
- Start with one `-- +goose Up` line. There are no down migrations. The only
  other Goose annotations allowed are `StatementBegin` and `StatementEnd`.
- Write plain SQL. Goose runs the file in one transaction, so do not add
  `BEGIN` or `COMMIT`.
- Do not use `IF EXISTS`, `IF NOT EXISTS` or `OR REPLACE`. The ledger says what
  exists, and a guard would hide a database that does not match it.
- Never change or delete a merged migration. Fix a mistake with a new one.
- A file that drops, renames, or tightens something must set
  `min_binary_version`, or carry a `-- schema_compat: unchanged` comment that
  says why older releases still work.
- Never edit `ax_schema_migrations` or `schema_compat` by hand.

`hack/verify-migrations.sh` checks the file rules, and that a migration with a
common destructive statement mentions `schema_compat`. It reads SQL with
patterns, so it does not catch every breaking change. `make verify` runs it, and
CI also runs it against the target branch to catch a changed migration:

```bash
hack/verify-migrations.sh origin/main
AX_TEST_POSTGRES_URL=postgres://ax:ax@localhost:5432/ax?sslmode=disable go test -count=1 ./internal/store/postgres/...
```

## Rollback test

`hack/test-postgres-rollback.sh` checks the contract, and CI runs it on every
pull request. It builds the store tests of the previous release from its tag,
then against one database:

1. The previous release creates the schema and fills it.
2. This checkout upgrades it, reads what the previous release wrote, and writes
   one of each resource.
3. The previous release reads them back and runs its own store tests.
4. This checkout runs its store tests again.

```bash
AX_TEST_POSTGRES_URL=postgres://ax:ax@localhost:5432/ax?sslmode=disable hack/test-postgres-rollback.sh
```

It fails when a migration breaks the previous release. What it cannot do yet:

- While the previous release is v0.4.0, it has no `TestRollbackData` and no
  minimum binary version check. Reading back the data of the other release, and
  failing when `min_binary_version` passes the previous release, start with the
  release after this one.
- It covers the store only, and one version at a time. It does not run two
  releases against the database at once.
- The previous release is the newest stable tag. Between cutting a
  `release-X.Y` branch and tagging `vX.Y.0`, set `AX_ROLLBACK_FROM` to that
  branch to test main against it.
- The `postgres-rollback` and `verify-migrations` jobs are not required checks
  yet. They will be once they have run reliably for a while.

## Operating

`ax-server` logs `postgres migrations ready` with the versions once the schema
is current. When it cannot start, the error names the cause. The database state
is in two tables:

```sql
SELECT max(version_id) FROM ax_schema_migrations;
SELECT min_binary_version FROM schema_compat;
```

| Error | Cause | What to do |
|---|---|---|
| `applying postgres migrations (started at version A, now at B of C ...)` | A migration failed. The ones before it stay applied and the failed one left nothing. | The previous release still works on this database, so roll back to it. The next start of the new release resumes at version B+1. |
| `schema migrations did not finish within the startup limit` | The migrations, or the wait for another replica that is applying them, took longer than the minute that startup allows. Nothing was half applied. | Run `ax-server migrate` as described below, then start `ax-server` again. |
| `unsupported postgres schema: it needs an ax-server with migration N or newer` | This server is older than the database allows. | Run the release you rolled back from, or a newer one. |
| `unsupported postgres schema: AX tables exist without a migration ledger and do not match the initial migration` | A database from before migrations has something AX did not create. The error lists each difference. | Nothing was changed. Keep running the old release, drop or fix the listed objects, and start the new release again. |

### Running migrations apart from startup

`ax-server` applies pending migrations when it starts, and gives the store one
minute. A migration that needs longer, such as an index on a large table, makes
it exit with the error above. The previous release keeps serving.

`ax-server migrate` applies the same migrations with no time limit and exits:

```bash
ax-server migrate --store='postgres://ax@ax-postgres.ax-system.svc.cluster.local:5432/ax?sslmode=disable'
```

It takes the same `--store` flag, `AX_STORE` and libpq variables such as
`PGPASSWORD` as the server. In Kubernetes, run it from the image of the new
release, for example as a one-off Job with the Deployment's database settings.
It is safe to run while replicas start or restart: they wait for it, and the
next start after it finishes has nothing left to apply.

## Databases from before migrations

Releases up to v0.4.0 ran one idempotent `schema.sql` on every start and kept
no ledger. The first start of a release with migrations adopts such a database,
in one transaction:

1. It runs that script one last time (now `legacy_schema.sql`, frozen).
2. It drops the runner columns that v0.4.0-rc.1 added to `tasks`. No later
   release used them, and none could drop them.
3. It checks that the AX tables match `000001_initial.sql` exactly.
4. It records version 1.

If the tables do not match, for example because of an index or column that
someone added by hand, `ax-server` refuses to start, names the differences, and
leaves the database unchanged.

Adoption compares against temporary tables, so the database role needs the
`TEMPORARY` privilege for that one start. An empty database does not need it.
