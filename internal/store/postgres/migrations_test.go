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
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// emptySchema creates an empty PostgreSQL schema and returns a URL whose
// connections use it, so a test can start from a database of its own shape.
func emptySchema(t *testing.T, name string) string {
	t.Helper()
	base := testURL(t)
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(ctx, `DROP SCHEMA IF EXISTS `+pgx.Identifier{name}.Sanitize()+` CASCADE`)
		_ = conn.Close(ctx)
	})
	if _, err := conn.Exec(ctx, `DROP SCHEMA IF EXISTS `+pgx.Identifier{name}.Sanitize()+` CASCADE`); err != nil {
		t.Fatalf("dropping schema: %v", err)
	}
	if _, err := conn.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatalf("creating schema: %v", err)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parsing %s: %v", base, err)
	}
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	return u.String()
}

func openPool(t *testing.T, connURL string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), connURL)
	if err != nil {
		t.Fatalf("connecting: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func latestMigrationVersion(t *testing.T) int64 {
	t.Helper()
	files, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	return int64(len(files))
}

func appliedMigrationVersions(t *testing.T, pool *pgxpool.Pool) []int64 {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT version_id FROM ax_schema_migrations WHERE is_applied ORDER BY id`)
	if err != nil {
		t.Fatalf("reading migration ledger: %v", err)
	}
	versions, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		t.Fatalf("reading migration ledger: %v", err)
	}
	return versions
}

func wantAppliedVersions(t *testing.T) []int64 {
	t.Helper()
	var want []int64
	for v := int64(0); v <= latestMigrationVersion(t); v++ {
		want = append(want, v)
	}
	return want
}

func hasLedger(t *testing.T, pool *pgxpool.Pool) bool {
	t.Helper()
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT to_regclass(quote_ident(current_schema()) || '.ax_schema_migrations') IS NOT NULL`).Scan(&exists); err != nil {
		t.Fatalf("checking migration ledger: %v", err)
	}
	return exists
}

func TestMigrationsEmptyDatabase(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_empty")
	ctx := t.Context()

	s, err := Open(ctx, connURL, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if got, want := appliedMigrationVersions(t, s.pool), wantAppliedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied versions = %v, want %v", got, want)
	}
	if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: "after-migrate"}}); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}

	// A restart has nothing left to apply.
	s2, err := Open(ctx, connURL, Options{})
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = s2.Close() }()
	if got, want := appliedMigrationVersions(t, s2.pool), wantAppliedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied versions after restart = %v, want %v", got, want)
	}
}

func TestMigrationsConcurrentStartup(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_concurrent")
	ctx := t.Context()

	// Simulate several replicas starting at once.
	const replicas = 4
	errs := make(chan error, replicas)
	for range replicas {
		go func() {
			s, err := Open(ctx, connURL, Options{})
			if err == nil {
				err = s.Close()
			}
			errs <- err
		}()
	}
	for range replicas {
		if err := <-errs; err != nil {
			t.Fatalf("Open: %v", err)
		}
	}
	if got, want := appliedMigrationVersions(t, openPool(t, connURL)), wantAppliedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied versions = %v, want each once: %v", got, want)
	}
}

// A binary rolled back to the previous release finds a ledger with versions it
// does not know. It must still start.
func TestMigrationsLedgerAhead(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_ahead")
	ctx := t.Context()

	s, err := Open(ctx, connURL, Options{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO ax_schema_migrations (version_id, is_applied) VALUES ($1, true)`,
		latestMigrationVersion(t)+1); err != nil {
		t.Fatalf("recording a newer migration: %v", err)
	}
	_ = s.Close()

	s, err = Open(ctx, connURL, Options{})
	if err != nil {
		t.Fatalf("Open with a ledger ahead of this binary: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: "after-rollback"}}); err != nil {
		t.Fatalf("SaveTask: %v", err)
	}
}

// A start that runs out of time while another replica migrates reports
// ErrMigrationTimeout. Migrate then applies the migrations without that limit.
func TestOpenMigrationTimeoutAndMigrate(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_timeout")
	ctx := t.Context()

	// Hold the migration lock, as a replica in a long migration does.
	holder, err := pgx.Connect(ctx, connURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close(context.Background()) }()
	if _, err := holder.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1 || ':' || current_schema(), 0))`, migrationLockName); err != nil {
		t.Fatalf("taking the migration lock: %v", err)
	}

	openCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := Open(openCtx, connURL, Options{}); !errors.Is(err, ErrMigrationTimeout) {
		t.Fatalf("Open while another replica migrates: error = %v, want ErrMigrationTimeout", err)
	}
	pool := openPool(t, connURL)
	if hasLedger(t, pool) {
		if got := appliedMigrationVersions(t, pool); !slices.Equal(got, []int64{0}) {
			t.Errorf("applied versions after the timeout = %v, want none", got)
		}
	}

	if err := holder.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, connURL); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
		t.Errorf("applied versions after Migrate = %v, want %v", got, want)
	}

	// The next start has nothing to apply and needs no lock.
	openCtx, cancel = context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	s, err := Open(openCtx, connURL, Options{})
	if err != nil {
		t.Fatalf("Open after Migrate: %v", err)
	}
	_ = s.Close()
}

// A migration that fails keeps the ones before it, and the next start resumes.
func TestMigrationsResumeAfterFailure(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_failure")
	ctx := t.Context()
	pool := openPool(t, connURL)
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	files := fstest.MapFS{}
	names, err := fs.Glob(migrations, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		data, err := fs.ReadFile(migrations, name)
		if err != nil {
			t.Fatal(err)
		}
		files[name] = &fstest.MapFile{Data: data}
	}
	next := latestMigrationVersion(t) + 1
	bad := fmt.Sprintf("%06d_bad.sql", next+1)
	files[fmt.Sprintf("%06d_ok.sql", next)] = &fstest.MapFile{Data: []byte("-- +goose Up\nCREATE TABLE resume_ok (id integer);\n")}
	files[bad] = &fstest.MapFile{Data: []byte(
		"-- +goose Up\nCREATE TABLE resume_partial (id integer);\nSELECT * FROM no_such_table;\n")}

	err = applyMigrationsFrom(ctx, pool, files)
	if err == nil {
		t.Fatal("applyMigrationsFrom succeeded with a failing migration")
	}
	if want := fmt.Sprintf("now at %d of %d", next, next+1); !strings.Contains(err.Error(), want) {
		t.Errorf("error = %v, want it to contain %q", err, want)
	}
	if got, want := appliedMigrationVersions(t, pool), append(wantAppliedVersions(t), next); !slices.Equal(got, want) {
		t.Errorf("applied versions after the failure = %v, want %v", got, want)
	}
	var partial bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('resume_partial') IS NOT NULL`).Scan(&partial); err != nil {
		t.Fatal(err)
	}
	if partial {
		t.Error("the failed migration left a table behind")
	}

	files[bad].Data = []byte("-- +goose Up\nCREATE TABLE resume_partial (id integer);\n")
	if err := applyMigrationsFrom(ctx, pool, files); err != nil {
		t.Fatalf("applyMigrationsFrom after the fix: %v", err)
	}
	if got, want := appliedMigrationVersions(t, pool), append(wantAppliedVersions(t), next, next+1); !slices.Equal(got, want) {
		t.Errorf("applied versions after the fix = %v, want %v", got, want)
	}
}

// An empty database is set up without the TEMPORARY privilege, as it was
// before migrations. Only adoption builds temporary tables.
func TestMigrationsEmptyDatabaseWithoutTemporaryPrivilege(t *testing.T) {
	connURL := emptySchema(t, "ax_migrations_no_temp")
	ctx := t.Context()
	admin := openPool(t, connURL)
	const role = "ax_migrations_no_temp"
	var database string
	if err := admin.QueryRow(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	db := pgx.Identifier{database}.Sanitize()
	if _, err := admin.Exec(ctx, `DROP ROLE IF EXISTS `+role+`; CREATE ROLE `+role+` LOGIN PASSWORD 'ax'`); err != nil {
		t.Skipf("the test user cannot create roles: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `GRANT TEMPORARY ON DATABASE `+db+` TO PUBLIC; DROP OWNED BY `+role+`; DROP ROLE `+role)
	})
	if _, err := admin.Exec(ctx, `
		REVOKE TEMPORARY ON DATABASE `+db+` FROM PUBLIC;
		GRANT ALL ON SCHEMA `+role+` TO `+role); err != nil {
		t.Fatalf("revoking TEMPORARY: %v", err)
	}
	u, err := url.Parse(connURL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, "ax")

	s, err := Open(ctx, u.String(), Options{})
	if err != nil {
		t.Fatalf("Open without the TEMPORARY privilege: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: "no-temp"}}); err != nil {
		t.Errorf("SaveTask: %v", err)
	}
}

func TestSchemaCompat(t *testing.T) {
	latest := latestMigrationVersion(t)
	for _, tc := range []struct {
		name string
		// set is what a migration of some release left in schema_compat.
		set     string
		args    []any
		wantErr string
	}{
		{name: "one release behind the binary", set: `UPDATE schema_compat SET min_binary_version = $1`, args: []any{latest - 1}},
		{name: "the binary's own version", set: `UPDATE schema_compat SET min_binary_version = $1`, args: []any{latest}},
		// What a newer release does when it drops something this binary uses.
		{
			name: "newer than the binary", set: `UPDATE schema_compat SET min_binary_version = $1`, args: []any{latest + 1},
			wantErr: fmt.Sprintf("needs an ax-server with migration %d or newer, and this one has up to %d", latest+1, latest),
		},
		{name: "no row", set: `DELETE FROM schema_compat`, wantErr: "schema_compat has no row"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connURL := emptySchema(t, "ax_migrations_compat")
			ctx := t.Context()
			s, err := Open(ctx, connURL, Options{})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := s.pool.Exec(ctx, tc.set, tc.args...); err != nil {
				t.Fatalf("changing schema_compat: %v", err)
			}
			_ = s.Close()

			s, err = Open(ctx, connURL, Options{})
			if err == nil {
				_ = s.Close()
			}
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("Open: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("Open error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}

// A database at each earlier version, holding data, upgrades to the latest.
func TestMigrationsUpgradeFromEachVersion(t *testing.T) {
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	for from := int64(1); from < latestMigrationVersion(t); from++ {
		t.Run(fmt.Sprintf("from %d", from), func(t *testing.T) {
			connURL := emptySchema(t, fmt.Sprintf("ax_migrations_upgrade_%d", from))
			ctx := t.Context()
			pool := openPool(t, connURL)

			provider, err := newMigrationProvider(ctx, stdlib.OpenDBFromPool(pool), migrations)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := provider.UpTo(ctx, from); err != nil {
				t.Fatalf("migrating to version %d: %v", from, err)
			}
			if err := provider.Close(); err != nil {
				t.Fatal(err)
			}
			// One row in every table of the initial migration.
			if _, err := pool.Exec(ctx, `
				INSERT INTO tasks (atespace, name, data, saved_at)
				VALUES ('default', 'before-upgrade', '{"metadata": {"name": "before-upgrade"}}', now());
				INSERT INTO workspaces (atespace, name, data, saved_at) VALUES ('default', 'w', '{"metadata": {"name": "w"}}', now());
				INSERT INTO gateways (atespace, name, data, saved_at) VALUES ('default', 'g', '{"metadata": {"name": "g"}}', now());
				INSERT INTO models (atespace, name, data, saved_at) VALUES ('default', 'm', '{"metadata": {"name": "m"}}', now());
				INSERT INTO sessions (atespace, id, version, last_seq, data, saved_at)
				VALUES ('default', 's', 1, 1, '{"id": "s", "atespace": "default"}', now());
				INSERT INTO session_events (atespace, session_id, seq, data) VALUES ('default', 's', 1, '{"seq": "1"}');
				INSERT INTO locks (key, token, mode, expires_at) VALUES ('k', 'held', 'X', now() + interval '1 hour')`); err != nil {
				t.Fatalf("filling tables at version %d: %v", from, err)
			}

			s, err := Open(ctx, connURL, Options{})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = s.Close() }()
			if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
				t.Errorf("applied versions = %v, want %v", got, want)
			}
			if _, err := s.GetTask(ctx, "default", "before-upgrade"); err != nil {
				t.Errorf("GetTask saved before the upgrade: %v", err)
			}
			if _, err := s.GetWorkspace(ctx, "default", "w"); err != nil {
				t.Errorf("GetWorkspace: %v", err)
			}
			if _, err := s.GetGateway(ctx, "default", "g"); err != nil {
				t.Errorf("GetGateway: %v", err)
			}
			if _, err := s.GetModel(ctx, "default", "m"); err != nil {
				t.Errorf("GetModel: %v", err)
			}
			if _, err := s.GetSession(ctx, "default", "s"); err != nil {
				t.Errorf("GetSession: %v", err)
			}
			if events, err := s.ListSessionEvents(ctx, "default", "s", 0); err != nil || len(events) != 1 {
				t.Errorf("ListSessionEvents = %d events, %v, want 1", len(events), err)
			}
			var held int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM locks WHERE key = 'k'`).Scan(&held); err != nil || held != 1 {
				t.Errorf("locks held before the upgrade = %d, %v, want 1", held, err)
			}
		})
	}
}

// legacyPreRLockSchema is what a build from before v0.4.0 left behind: the
// single-column locks primary key, one index, and no sessions.
const legacyPreRLockSchema = `
CREATE TABLE tasks (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE INDEX tasks_saved_at_idx ON tasks (saved_at DESC, atespace, name);
CREATE TABLE workspaces (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE TABLE gateways (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE TABLE models (
    atespace text        NOT NULL,
    name     text        NOT NULL,
    data     jsonb       NOT NULL,
    saved_at timestamptz NOT NULL,
    PRIMARY KEY (atespace, name)
);
CREATE TABLE locks (
    key        text        PRIMARY KEY,
    token      text        NOT NULL,
    expires_at timestamptz NOT NULL
);
INSERT INTO tasks (atespace, name, data, saved_at)
VALUES ('default', 'before-adoption', '{"metadata": {"name": "before-adoption"}}', now());
`

func TestAdoptLegacySchema(t *testing.T) {
	t.Run("last schema without a ledger", func(t *testing.T) {
		connURL := emptySchema(t, "ax_migrations_adopt_latest")
		ctx := t.Context()
		pool := openPool(t, connURL)
		if _, err := pool.Exec(ctx, legacySchema); err != nil {
			t.Fatalf("creating legacy schema: %v", err)
		}

		s, err := Open(ctx, connURL, Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()
		if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
			t.Errorf("applied versions = %v, want %v", got, want)
		}
	})

	// The schemas that releases created, byte for byte, each with a row in
	// every table.
	for _, release := range []struct {
		name    string
		scripts []string
	}{
		{"v0.4.0", []string{"testdata/v0.4.0_schema.sql"}},
		// The runner columns of rc.1 stay when a later release runs its schema.
		{"v0.4.0-rc.1 then v0.4.0", []string{"testdata/v0.4.0-rc.1_schema.sql", "testdata/v0.4.0_schema.sql"}},
	} {
		t.Run(release.name, func(t *testing.T) {
			connURL := emptySchema(t, "ax_migrations_adopt_release")
			ctx := t.Context()
			pool := openPool(t, connURL)
			for _, script := range release.scripts {
				sql, err := os.ReadFile(script)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := pool.Exec(ctx, string(sql)); err != nil {
					t.Fatalf("running %s: %v", script, err)
				}
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO tasks (atespace, name, data, saved_at) VALUES ('default', 't', '{"metadata": {"name": "t"}}', now());
				INSERT INTO workspaces (atespace, name, data, saved_at) VALUES ('default', 'w', '{"metadata": {"name": "w"}}', now());
				INSERT INTO gateways (atespace, name, data, saved_at) VALUES ('default', 'g', '{"metadata": {"name": "g"}}', now());
				INSERT INTO models (atespace, name, data, saved_at) VALUES ('default', 'm', '{"metadata": {"name": "m"}}', now());
				INSERT INTO locks (key, token, mode, expires_at) VALUES ('k', 'held', 'X', now() + interval '1 hour')`); err != nil {
				t.Fatalf("filling tables: %v", err)
			}

			s, err := Open(ctx, connURL, Options{})
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer func() { _ = s.Close() }()
			if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
				t.Errorf("applied versions = %v, want %v", got, want)
			}
			if _, err := s.GetTask(ctx, "default", "t"); err != nil {
				t.Errorf("GetTask: %v", err)
			}
			if _, err := s.GetWorkspace(ctx, "default", "w"); err != nil {
				t.Errorf("GetWorkspace: %v", err)
			}
			if _, err := s.GetGateway(ctx, "default", "g"); err != nil {
				t.Errorf("GetGateway: %v", err)
			}
			if _, err := s.GetModel(ctx, "default", "m"); err != nil {
				t.Errorf("GetModel: %v", err)
			}
			var held int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM locks WHERE key = 'k'`).Scan(&held); err != nil || held != 1 {
				t.Errorf("locks held before adoption = %d, %v, want 1", held, err)
			}
			if err := s.SaveTask(ctx, &v1alpha1.Task{Metadata: &v1alpha1.ObjectMeta{Name: "after-adoption"}}); err != nil {
				t.Errorf("SaveTask: %v", err)
			}
		})
	}

	t.Run("older schema", func(t *testing.T) {
		connURL := emptySchema(t, "ax_migrations_adopt_older")
		ctx := t.Context()
		pool := openPool(t, connURL)
		if _, err := pool.Exec(ctx, legacyPreRLockSchema); err != nil {
			t.Fatalf("creating legacy schema: %v", err)
		}

		s, err := Open(ctx, connURL, Options{LockTTL: time.Second, LockRetryInterval: 20 * time.Millisecond})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()
		if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
			t.Errorf("applied versions = %v, want %v", got, want)
		}
		if _, err := s.GetTask(ctx, "default", "before-adoption"); err != nil {
			t.Errorf("GetTask saved before adoption: %v", err)
		}

		// Two shared locks on one key need the (key, token) primary key.
		u1, err := s.RLock(ctx, "workspace", "default", "adopted")
		if err != nil {
			t.Fatalf("first RLock: %v", err)
		}
		defer u1()
		u2, err := s.RLock(ctx, "workspace", "default", "adopted")
		if err != nil {
			t.Fatalf("second RLock: %v", err)
		}
		defer u2()

		// The next start finds the ledger and does not adopt again.
		s2, err := Open(ctx, connURL, Options{})
		if err != nil {
			t.Fatalf("second Open: %v", err)
		}
		defer func() { _ = s2.Close() }()
		if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
			t.Errorf("applied versions after restart = %v, want %v", got, want)
		}
	})

	t.Run("concurrent startup", func(t *testing.T) {
		connURL := emptySchema(t, "ax_migrations_adopt_concurrent")
		ctx := t.Context()
		pool := openPool(t, connURL)
		if _, err := pool.Exec(ctx, legacyPreRLockSchema); err != nil {
			t.Fatalf("creating legacy schema: %v", err)
		}

		const replicas = 4
		errs := make(chan error, replicas)
		for range replicas {
			go func() {
				s, err := Open(ctx, connURL, Options{})
				if err == nil {
					err = s.Close()
				}
				errs <- err
			}()
		}
		for range replicas {
			if err := <-errs; err != nil {
				t.Fatalf("Open: %v", err)
			}
		}
		if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
			t.Errorf("applied versions = %v, want each once: %v", got, want)
		}
	})

	t.Run("refuses a schema that does not match", func(t *testing.T) {
		connURL := emptySchema(t, "ax_migrations_adopt_mismatch")
		ctx := t.Context()
		pool := openPool(t, connURL)
		if _, err := pool.Exec(ctx, legacyPreRLockSchema+`ALTER TABLE tasks ADD COLUMN owner text NOT NULL DEFAULT ''`); err != nil {
			t.Fatalf("creating legacy schema: %v", err)
		}

		_, err := Open(ctx, connURL, Options{})
		if err == nil {
			t.Fatal("Open adopted a schema that does not match the initial migration")
		}
		for _, want := range []string{"without a migration ledger", "unexpected: tasks column owner"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Open error = %v, want it to contain %q", err, want)
			}
		}
		if hasLedger(t, pool) {
			t.Error("Open created a migration ledger for an unsupported schema")
		}
		// The legacy upgrade ran in the refused transaction.
		var upgraded bool
		if err := pool.QueryRow(ctx, `SELECT to_regclass('sessions') IS NOT NULL`).Scan(&upgraded); err != nil {
			t.Fatal(err)
		}
		if upgraded {
			t.Error("Open changed a schema that it refused")
		}
	})

	t.Run("ignores tables that are not from AX", func(t *testing.T) {
		connURL := emptySchema(t, "ax_migrations_adopt_foreign")
		ctx := t.Context()
		pool := openPool(t, connURL)
		if _, err := pool.Exec(ctx, `CREATE TABLE actors (id integer)`); err != nil {
			t.Fatalf("creating table: %v", err)
		}

		s, err := Open(ctx, connURL, Options{})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = s.Close() }()
		if got, want := appliedMigrationVersions(t, pool), wantAppliedVersions(t); !slices.Equal(got, want) {
			t.Errorf("applied versions = %v, want %v", got, want)
		}
	})
}
