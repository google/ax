// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package postgres

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/database"
	"github.com/pressly/goose/v3/lock"
)

const (
	migrationTableName = "ax_schema_migrations"
	// The schema is appended, so two AX installs in one database do not share
	// a lock.
	migrationLockName = "ax:postgres:migrations"
	// How long a replica waits for another one to finish migrating.
	migrationLockTimeout = 5 * time.Minute

	initialMigrationFile    = "000001_initial.sql"
	initialMigrationVersion = 1
)

// migrationFiles are applied in order, once each, and recorded in the
// ax_schema_migrations ledger. They are forward-only: a merged migration never
// changes, and a mistake is fixed by a new one.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// legacySchema is what ax-server ran on every start before it had a ledger.
//
//go:embed legacy_schema.sql
var legacySchema string

// legacyTables are the tables legacySchema creates. One of them without a
// ledger means the database is from a release without migrations.
var legacyTables = []string{"tasks", "workspaces", "gateways", "models", "sessions", "session_events", "locks"}

// dropLegacyRunnerColumns removes the columns of the runner pull protocol.
// v0.4.0-rc.1 added them and rc.2 stopped using them, but no release could drop
// them, because legacySchema ran on every start.
const dropLegacyRunnerColumns = `
ALTER TABLE tasks
    DROP COLUMN IF EXISTS generation,
    DROP COLUMN IF EXISTS actor_uid,
    DROP COLUMN IF EXISTS runnable,
    DROP COLUMN IF EXISTS active_run_id,
    DROP COLUMN IF EXISTS run_seq,
    DROP COLUMN IF EXISTS runner_token_hash,
    DROP COLUMN IF EXISTS runner_token_confirmed,
    DROP COLUMN IF EXISTS claim_nonce,
    DROP COLUMN IF EXISTS last_acked_runner_seq`

// legacySchemaLockID is the advisory lock those releases take around
// legacySchema. Adoption takes it too, so it serializes with an old replica
// that starts at the same time.
const legacySchemaLockID = 0x6178_7363_6865_6d61 // "axschema"

// applyMigrations brings the schema to the latest embedded migration. Replicas
// that start together apply each migration once.
func applyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return fmt.Errorf("opening embedded postgres migrations: %w", err)
	}
	return applyMigrationsFrom(ctx, pool, migrations)
}

func applyMigrationsFrom(ctx context.Context, pool *pgxpool.Pool, migrations fs.FS) error {
	db := stdlib.OpenDBFromPool(pool)
	if err := adoptLegacySchema(ctx, db, migrations); err != nil {
		_ = db.Close()
		return err
	}
	provider, err := newMigrationProvider(ctx, db, migrations)
	if err != nil {
		_ = db.Close()
		return err
	}
	err = migrateToLatest(ctx, provider)
	if err == nil {
		err = checkSchemaCompat(ctx, db, provider)
	}
	// Close also closes db, but not the pool behind it.
	return errors.Join(err, provider.Close())
}

func newMigrationProvider(ctx context.Context, db *sql.DB, migrations fs.FS) (*goose.Provider, error) {
	var lockID int64
	if err := db.QueryRowContext(ctx,
		`SELECT hashtextextended($1 || ':' || current_schema(), 0)`, migrationLockName).Scan(&lockID); err != nil {
		return nil, fmt.Errorf("getting postgres migration lock ID: %w", err)
	}
	// Goose retries every second. The caller's context can end the wait sooner.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(lockID),
		lock.WithLockTimeout(1, uint64(migrationLockTimeout/time.Second)))
	if err != nil {
		return nil, fmt.Errorf("creating postgres migration locker: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations,
		goose.WithTableName(migrationTableName),
		goose.WithSessionLocker(locker),
	)
	if err != nil {
		return nil, fmt.Errorf("creating postgres migration provider: %w", err)
	}
	return provider, nil
}

func migrateToLatest(ctx context.Context, provider *goose.Provider) error {
	started := time.Now()
	starting, latest, err := provider.GetVersions(ctx)
	if err != nil {
		return fmt.Errorf("getting postgres migration versions: %w", err)
	}

	results, upErr := provider.Up(ctx)
	applied := len(results)
	var partial *goose.PartialError
	if errors.As(upErr, &partial) {
		// Each migration commits on its own, so the ones before the failure stay.
		applied = len(partial.Applied)
	}
	current, _, err := provider.GetVersions(ctx)
	if err != nil {
		return errors.Join(upErr, fmt.Errorf("getting postgres migration versions: %w", err))
	}
	if upErr != nil {
		return fmt.Errorf("applying postgres migrations (started at version %d, now at %d of %d, applied %d): %w",
			starting, current, latest, applied, upErr)
	}
	slog.InfoContext(ctx, "postgres migrations ready",
		"startingVersion", starting,
		"currentVersion", current,
		"latestVersion", latest,
		"appliedMigrations", applied,
		"duration", time.Since(started),
	)
	return nil
}

// checkSchemaCompat refuses a database whose migrations removed something this
// binary still uses. That happens when ax-server is rolled back further than
// the previous release. It does not stop a replica that is already running.
func checkSchemaCompat(ctx context.Context, db *sql.DB, provider *goose.Provider) error {
	_, latest, err := provider.GetVersions(ctx)
	if err != nil {
		return fmt.Errorf("getting postgres migration versions: %w", err)
	}
	var minVersion int64
	err = db.QueryRowContext(ctx, `SELECT min_binary_version FROM schema_compat`).Scan(&minVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return errors.New("unsupported postgres schema: schema_compat has no row")
	}
	if err != nil {
		return fmt.Errorf("reading postgres schema compatibility: %w", err)
	}
	if latest < minVersion {
		return fmt.Errorf("unsupported postgres schema: it needs an ax-server with migration %d or newer, and this one has up to %d. Run a newer ax-server", minVersion, latest)
	}
	return nil
}

// adoptLegacySchema records version 1 for a database that an ax-server without
// a ledger created, so Goose does not try to create tables that already exist.
// It first runs legacySchema, as every such release did on start, and drops the
// columns those releases left behind. Then it requires the AX tables to match
// the initial migration exactly. Anything else is refused and left untouched.
func adoptLegacySchema(ctx context.Context, db *sql.DB, migrations fs.FS) error {
	initial, err := fs.ReadFile(migrations, initialMigrationFile)
	if err != nil {
		return fmt.Errorf("reading initial postgres migration: %w", err)
	}
	ledger, err := database.NewStore(database.DialectPostgres, migrationTableName)
	if err != nil {
		return fmt.Errorf("creating postgres migration ledger store: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("adopting postgres schema: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(legacySchemaLockID)); err != nil {
		return fmt.Errorf("adopting postgres schema: %w", err)
	}
	var hasLedger bool
	if err := tx.QueryRowContext(ctx,
		`SELECT to_regclass(quote_ident(current_schema()) || '.' || quote_ident($1)) IS NOT NULL`,
		migrationTableName).Scan(&hasLedger); err != nil {
		return fmt.Errorf("checking postgres migration ledger: %w", err)
	}
	if hasLedger {
		return nil
	}

	var existing int
	if err := tx.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_class
		WHERE relnamespace = current_schema()::regnamespace AND relkind IN ('r', 'p') AND relname = ANY($1)`,
		legacyTables).Scan(&existing); err != nil {
		return fmt.Errorf("checking for postgres tables without a migration ledger: %w", err)
	}
	if existing == 0 {
		// Empty database. Goose creates the ledger and the tables.
		return nil
	}

	if _, err := tx.ExecContext(ctx, legacySchema); err != nil {
		return fmt.Errorf("upgrading postgres schema without a migration ledger: %w", err)
	}
	if _, err := tx.ExecContext(ctx, dropLegacyRunnerColumns); err != nil {
		return fmt.Errorf("dropping postgres columns of the runner pull protocol: %w", err)
	}
	// Needs the TEMPORARY privilege, so only databases that are adopted pay for it.
	want, err := initialSchemaShape(ctx, tx, string(initial))
	if err != nil {
		return fmt.Errorf("reading the shape of the initial postgres migration: %w", err)
	}
	got, err := schemaShape(ctx, tx, `current_schema()::regnamespace`, shapeTables(want))
	if err != nil {
		return fmt.Errorf("reading the shape of the postgres schema: %w", err)
	}
	if !slices.Equal(got, want) {
		return fmt.Errorf("unsupported postgres schema: AX tables exist without a migration ledger and do not match the initial migration (missing: %s; unexpected: %s)",
			shapeDiff(want, got), shapeDiff(got, want))
	}

	if err := ledger.CreateVersionTable(ctx, tx); err != nil {
		return fmt.Errorf("creating postgres migration ledger: %w", err)
	}
	// Goose starts every ledger with version 0.
	for _, version := range []int64{0, initialMigrationVersion} {
		if err := ledger.Insert(ctx, tx, database.InsertRequest{Version: version}); err != nil {
			return fmt.Errorf("recording postgres migration version %d: %w", version, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("adopting postgres schema: %w", err)
	}
	slog.InfoContext(ctx, "adopted postgres schema without a migration ledger", "version", initialMigrationVersion)
	return nil
}

// initialSchemaShape returns the shape the initial migration produces. It
// builds the tables as temporary ones and rolls them back, so the comparison
// uses this server's own rendering of types, defaults, and index definitions.
func initialSchemaShape(ctx context.Context, tx *sql.Tx, initial string) (shape []string, err error) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT initial_schema_shape`); err != nil {
		return nil, err
	}
	defer func() {
		if _, rollbackErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT initial_schema_shape`); rollbackErr != nil {
			err = errors.Join(err, rollbackErr)
		}
	}()
	if _, err := tx.ExecContext(ctx, `SET LOCAL search_path = pg_temp`); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, initial); err != nil {
		return nil, err
	}
	return schemaShape(ctx, tx, `pg_my_temp_schema()`, nil)
}

// schemaShape describes the columns, constraints, and indexes of tables in a
// namespace, one sorted line each, starting with the table name. A nil tables
// means every table. Column order is left out: a table that gained a column
// in a later release has it in a different position.
func schemaShape(ctx context.Context, tx *sql.Tx, namespace string, tables []string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH t AS (
			SELECT c.oid, c.relname, n.nspname
			FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE c.relnamespace = `+namespace+` AND c.relkind = 'r'
			AND ($1::text[] IS NULL OR c.relname = ANY($1))
		)
		SELECT t.relname || ' column ' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod)
			|| CASE WHEN a.attnotnull THEN ' NOT NULL' ELSE '' END
			|| COALESCE(' DEFAULT ' || pg_get_expr(d.adbin, d.adrelid), '')
		FROM t
		JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		UNION ALL
		SELECT t.relname || ' constraint ' || con.conname || ' ' || pg_get_constraintdef(con.oid)
		FROM t
		JOIN pg_constraint con ON con.conrelid = t.oid AND con.contype IN ('p', 'u', 'f', 'c')
		UNION ALL
		SELECT t.relname || ' index ' || replace(replace(pg_get_indexdef(i.indexrelid), ' ON pg_temp.', ' ON '), ' ON ' || quote_ident(t.nspname) || '.', ' ON ')
		FROM t
		JOIN pg_index i ON i.indrelid = t.oid
		ORDER BY 1`, tables)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var shape []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		shape = append(shape, line)
	}
	return shape, rows.Err()
}

func shapeTables(shape []string) []string {
	var tables []string
	for _, line := range shape {
		table, _, _ := strings.Cut(line, " ")
		if !slices.Contains(tables, table) {
			tables = append(tables, table)
		}
	}
	return tables
}

// shapeDiff lists the lines of a that are not in b.
func shapeDiff(a, b []string) string {
	var diff []string
	for _, line := range a {
		if !slices.Contains(b, line) {
			diff = append(diff, line)
		}
	}
	if len(diff) == 0 {
		return "none"
	}
	return strings.Join(diff, ", ")
}
