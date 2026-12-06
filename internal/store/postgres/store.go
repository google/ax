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

// Package postgres implements store.Store and lock.Locker on PostgreSQL.
//
// Open takes a libpq-style connection URL; standard libpq environment
// variables such as PGPASSWORD fill in what it leaves out.
// Open creates any missing tables and indexes.
package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/ax/internal/lock"
	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const defaultPageLimit = 50

var unmarshalOpts = protojson.UnmarshalOptions{DiscardUnknown: true}

// Options configures the Postgres backend.
type Options struct {
	// LockTTL is the lease duration of a lock (default 30s). Held locks are
	// renewed every LockTTL/3, so this does not limit how long a lock may be
	// held; it bounds how long a lock survives a crashed holder. See Lock.
	LockTTL time.Duration
	// LockRetryInterval is how often lock waiters retry acquisition
	// (default 1s).
	LockRetryInterval time.Duration
}

// Store is a PostgreSQL implementation of store.Store. It is also a
// lock.Locker (see Lock) whose locks are shared by every ax-server replica
// using the same database.
type Store struct {
	pool *pgxpool.Pool
	opts Options
}

var (
	_ store.Store = (*Store)(nil)
	_ lock.Locker = (*Store)(nil)
)

// Open connects to the database at connURL and creates any missing tables.
func Open(ctx context.Context, connURL string, opts Options) (*Store, error) {
	if opts.LockTTL <= 0 {
		opts.LockTTL = 30 * time.Second
	}
	if opts.LockRetryInterval <= 0 {
		opts.LockRetryInterval = time.Second
	}

	cfg, err := pgxpool.ParseConfig(connURL)
	if err != nil {
		return nil, fmt.Errorf("parsing postgres URL: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connecting to postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connecting to postgres: %w", err)
	}
	if err := createSchema(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &Store{pool: pool, opts: opts}, nil
}

// Close closes all connections.
func (s *Store) Close() error {
	s.pool.Close()
	return nil
}

func defaultAtespace(atespace string) string {
	if atespace == "" {
		return "default"
	}
	return atespace
}

// table describes how a resource kind is stored. Table names are constants,
// never user input.
type table string

const (
	tasksTable      table = "tasks"
	workspacesTable table = "workspaces"
	gatewaysTable   table = "gateways"
	modelsTable     table = "models"
	agentsTable     table = "agents"
)

// save upserts a resource. Replacing a resource moves it to the front of lists
// unless keepSavedAt is set.
func (s *Store) save(ctx context.Context, t table, meta *v1alpha1.ObjectMeta, m proto.Message, keepSavedAt bool) error {
	data, err := protojson.Marshal(m)
	if err != nil {
		return fmt.Errorf("marshaling %s: %w", t, err)
	}
	onConflict := `SET data = EXCLUDED.data, saved_at = EXCLUDED.saved_at`
	if keepSavedAt {
		onConflict = `SET data = EXCLUDED.data`
	}
	_, err = s.pool.Exec(ctx, `
		INSERT INTO `+string(t)+` (atespace, name, data, saved_at)
		VALUES ($1, $2, $3, clock_timestamp())
		ON CONFLICT (atespace, name) DO UPDATE
		`+onConflict,
		meta.Atespace, meta.Name, string(data))
	if err != nil {
		return fmt.Errorf("saving %s: %w", t, err)
	}
	return nil
}

// get loads a single resource into m.
func (s *Store) get(ctx context.Context, t table, atespace, name string, m proto.Message) error {
	var data []byte
	err := s.pool.QueryRow(ctx, `SELECT data FROM `+string(t)+` WHERE atespace = $1 AND name = $2`,
		defaultAtespace(atespace), name).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("getting %s: %w", t, err)
	}
	if err := unmarshalOpts.Unmarshal(data, m); err != nil {
		return fmt.Errorf("unmarshaling %s: %w", t, err)
	}
	return nil
}

// list returns resources of one kind, most recently saved first, in atespace
// or across all atespaces when atespace is "" or "*". A limit <= 0 means no
// limit. Records that no longer parse are skipped and logged.
func list[T proto.Message](ctx context.Context, s *Store, t table, atespace string, limit, offset int64, newT func() T) ([]T, error) {
	query := `SELECT data FROM ` + string(t)
	args := []any{}
	if atespace != "" && atespace != "*" {
		query += ` WHERE atespace = $1`
		args = append(args, atespace)
	}
	query += ` ORDER BY saved_at DESC, atespace, name`
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(` LIMIT $%d`, len(args))
	}
	if offset > 0 {
		args = append(args, offset)
		query += fmt.Sprintf(` OFFSET $%d`, len(args))
	}

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", t, err)
	}
	datas, err := pgx.CollectRows(rows, pgx.RowTo[[]byte])
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", t, err)
	}
	out := make([]T, 0, len(datas))
	for _, data := range datas {
		m := newT()
		if err := unmarshalOpts.Unmarshal(data, m); err != nil {
			slog.Warn("skipping unreadable record", "table", t, "error", err)
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func (s *Store) delete(ctx context.Context, t table, atespace, name string) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM `+string(t)+` WHERE atespace = $1 AND name = $2`,
		defaultAtespace(atespace), name); err != nil {
		return fmt.Errorf("deleting %s: %w", t, err)
	}
	return nil
}

// --- Tasks ---

// SaveTask stores or replaces a task. Tasks are immutable, so replacing one
// only changes its metadata (such as delete_time) and keeps its position in
// lists.
func (s *Store) SaveTask(ctx context.Context, task *v1alpha1.Task) error {
	if task.Metadata == nil {
		task.Metadata = &v1alpha1.ObjectMeta{}
	}
	if task.Metadata.Name == "" {
		return errors.New("task name is required")
	}
	task.Metadata.Atespace = defaultAtespace(task.Metadata.Atespace)
	if task.ApiVersion == "" {
		task.ApiVersion = v1alpha1.APIVersion
	}
	if task.Kind == "" {
		task.Kind = v1alpha1.KindTask
	}
	if task.Status == nil {
		task.Status = &v1alpha1.TaskStatus{}
	}
	return s.save(ctx, tasksTable, task.Metadata, task, true)
}

// GetTask retrieves a task by atespace and name.
func (s *Store) GetTask(ctx context.Context, atespace, name string) (*v1alpha1.Task, error) {
	var task v1alpha1.Task
	if err := s.get(ctx, tasksTable, atespace, name, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

// ListTasks lists tasks ordered by most recently created first. A limit <= 0
// defaults to 50.
func (s *Store) ListTasks(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Task, error) {
	if limit <= 0 {
		limit = defaultPageLimit
	}
	return list(ctx, s, tasksTable, atespace, limit, offset, func() *v1alpha1.Task { return &v1alpha1.Task{} })
}

// ListTaskNamesByWorkspace returns the names of tasks in atespace binding
// workspace, newest first. A limit <= 0 returns all matching task names.
func (s *Store) ListTaskNamesByWorkspace(ctx context.Context, atespace, workspace string, limit int64) ([]string, error) {
	return s.listTaskNamesByField(ctx, `(data #>> '{spec,workspace,name}')`, atespace, workspace, limit)
}

// ListTaskNamesByGateway returns the names of tasks in atespace binding
// gateway, newest first. A limit <= 0 returns all matching task names.
func (s *Store) ListTaskNamesByGateway(ctx context.Context, atespace, gateway string, limit int64) ([]string, error) {
	return s.listTaskNamesByField(ctx, `(data #>> '{spec,gateway,name}')`, atespace, gateway, limit)
}

// listTaskNamesByField queries task names in atespace where fieldExpr equals
// value, newest first, without reading or unmarshaling the JSON payload.
// fieldExpr must be a constant SQL expression matching a tasks index.
func (s *Store) listTaskNamesByField(ctx context.Context, fieldExpr, atespace, value string, limit int64) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	query := `SELECT name FROM tasks WHERE atespace = $1 AND ` + fieldExpr + ` = $2 ORDER BY saved_at DESC, name`
	args := []any{defaultAtespace(atespace), value}
	if limit > 0 {
		query += ` LIMIT $3`
		args = append(args, limit)
	}
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing task names: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("listing task names: %w", err)
	}
	return names, nil
}

// UpdateTaskStatus replaces only the status of a task. It does not change the
// task's position in lists.
func (s *Store) UpdateTaskStatus(ctx context.Context, atespace, name string, status *v1alpha1.TaskStatus) error {
	atespace = defaultAtespace(atespace)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var data []byte
		err := tx.QueryRow(ctx, `SELECT data FROM tasks WHERE atespace = $1 AND name = $2 FOR UPDATE`,
			atespace, name).Scan(&data)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("getting task: %w", err)
		}
		var task v1alpha1.Task
		if err := unmarshalOpts.Unmarshal(data, &task); err != nil {
			return fmt.Errorf("unmarshaling task: %w", err)
		}
		task.Status = status
		if data, err = protojson.Marshal(&task); err != nil {
			return fmt.Errorf("marshaling task status: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET data = $3 WHERE atespace = $1 AND name = $2`,
			atespace, name, string(data)); err != nil {
			return fmt.Errorf("updating task status: %w", err)
		}
		return nil
	})
}

// DeleteTask removes a task. Deleting a missing task is not an error.
func (s *Store) DeleteTask(ctx context.Context, atespace, name string) error {
	return s.delete(ctx, tasksTable, atespace, name)
}

// --- Workspaces ---

// SaveWorkspace stores or replaces a workspace.
func (s *Store) SaveWorkspace(ctx context.Context, ws *v1alpha1.Workspace) error {
	if ws.Metadata == nil {
		ws.Metadata = &v1alpha1.ObjectMeta{}
	}
	if ws.Metadata.Name == "" {
		return errors.New("workspace name is required")
	}
	ws.Metadata.Atespace = defaultAtespace(ws.Metadata.Atespace)
	if ws.ApiVersion == "" {
		ws.ApiVersion = v1alpha1.APIVersion
	}
	if ws.Kind == "" {
		ws.Kind = v1alpha1.KindWorkspace
	}
	return s.save(ctx, workspacesTable, ws.Metadata, ws, false)
}

// GetWorkspace retrieves a workspace by atespace and name.
func (s *Store) GetWorkspace(ctx context.Context, atespace, name string) (*v1alpha1.Workspace, error) {
	var ws v1alpha1.Workspace
	if err := s.get(ctx, workspacesTable, atespace, name, &ws); err != nil {
		return nil, err
	}
	return &ws, nil
}

// ListWorkspaces lists workspaces in an atespace, or across all atespaces when
// atespace is "" or "*", most recently saved first. A limit <= 0 defaults to 50.
func (s *Store) ListWorkspaces(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Workspace, error) {
	if limit <= 0 {
		limit = defaultPageLimit
	}
	return list(ctx, s, workspacesTable, atespace, limit, offset, func() *v1alpha1.Workspace { return &v1alpha1.Workspace{} })
}

// UpdateWorkspaceStatus replaces only the status of a workspace without
// changing its saved_at ordering in lists.
func (s *Store) UpdateWorkspaceStatus(ctx context.Context, atespace, name string, status *v1alpha1.WorkspaceStatus) error {
	atespace = defaultAtespace(atespace)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var data []byte
		err := tx.QueryRow(ctx, `SELECT data FROM workspaces WHERE atespace = $1 AND name = $2 FOR UPDATE`,
			atespace, name).Scan(&data)
		if errors.Is(err, pgx.ErrNoRows) {
			return store.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("getting workspace: %w", err)
		}
		var ws v1alpha1.Workspace
		if err := unmarshalOpts.Unmarshal(data, &ws); err != nil {
			return fmt.Errorf("unmarshaling workspace: %w", err)
		}
		ws.Status = status
		if data, err = protojson.Marshal(&ws); err != nil {
			return fmt.Errorf("marshaling workspace status: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE workspaces SET data = $3 WHERE atespace = $1 AND name = $2`,
			atespace, name, string(data)); err != nil {
			return fmt.Errorf("updating workspace status: %w", err)
		}
		return nil
	})
}

// DeleteWorkspace removes a workspace. Deleting a missing workspace is not an error.
func (s *Store) DeleteWorkspace(ctx context.Context, atespace, name string) error {
	return s.delete(ctx, workspacesTable, atespace, name)
}

// --- Gateways ---

// SaveGateway stores or replaces a gateway.
func (s *Store) SaveGateway(ctx context.Context, gw *v1alpha1.Gateway) error {
	if gw.Metadata == nil {
		gw.Metadata = &v1alpha1.ObjectMeta{}
	}
	if gw.Metadata.Name == "" {
		return errors.New("gateway name is required")
	}
	gw.Metadata.Atespace = defaultAtespace(gw.Metadata.Atespace)
	if gw.ApiVersion == "" {
		gw.ApiVersion = v1alpha1.APIVersion
	}
	if gw.Kind == "" {
		gw.Kind = v1alpha1.KindGateway
	}
	return s.save(ctx, gatewaysTable, gw.Metadata, gw, false)
}

// GetGateway retrieves a gateway by atespace and name.
func (s *Store) GetGateway(ctx context.Context, atespace, name string) (*v1alpha1.Gateway, error) {
	var gw v1alpha1.Gateway
	if err := s.get(ctx, gatewaysTable, atespace, name, &gw); err != nil {
		return nil, err
	}
	return &gw, nil
}

// ListGateways lists gateways in an atespace, or across all atespaces when
// atespace is "" or "*", most recently saved first.
func (s *Store) ListGateways(ctx context.Context, atespace string) ([]*v1alpha1.Gateway, error) {
	return list(ctx, s, gatewaysTable, atespace, 0, 0, func() *v1alpha1.Gateway { return &v1alpha1.Gateway{} })
}

// DeleteGateway removes a gateway. Deleting a missing gateway is not an error.
func (s *Store) DeleteGateway(ctx context.Context, atespace, name string) error {
	return s.delete(ctx, gatewaysTable, atespace, name)
}

// --- Agents ---

// SaveAgent stores or replaces an agent.
func (s *Store) SaveAgent(ctx context.Context, agent *v1alpha1.Agent) error {
	if agent.Metadata == nil {
		agent.Metadata = &v1alpha1.ObjectMeta{}
	}
	if agent.Metadata.Name == "" {
		return errors.New("agent name is required")
	}
	agent.Metadata.Atespace = defaultAtespace(agent.Metadata.Atespace)
	if agent.ApiVersion == "" {
		agent.ApiVersion = v1alpha1.APIVersion
	}
	if agent.Kind == "" {
		agent.Kind = v1alpha1.KindAgent
	}
	return s.save(ctx, agentsTable, agent.Metadata, agent, false)
}

// GetAgent retrieves an agent by atespace and name.
func (s *Store) GetAgent(ctx context.Context, atespace, name string) (*v1alpha1.Agent, error) {
	var agent v1alpha1.Agent
	if err := s.get(ctx, agentsTable, atespace, name, &agent); err != nil {
		return nil, err
	}
	return &agent, nil
}

// ListAgents lists agents in an atespace, or across all atespaces when
// atespace is "" or "*", most recently saved first.
func (s *Store) ListAgents(ctx context.Context, atespace string) ([]*v1alpha1.Agent, error) {
	return list(ctx, s, agentsTable, atespace, 0, 0, func() *v1alpha1.Agent { return &v1alpha1.Agent{} })
}

// DeleteAgent removes an agent. Deleting a missing agent is not an error.
func (s *Store) DeleteAgent(ctx context.Context, atespace, name string) error {
	return s.delete(ctx, agentsTable, atespace, name)
}

// --- Models ---

// SaveModel stores or replaces a model.
func (s *Store) SaveModel(ctx context.Context, model *v1alpha1.Model) error {
	if model.Metadata == nil {
		model.Metadata = &v1alpha1.ObjectMeta{}
	}
	if model.Metadata.Name == "" {
		return errors.New("model name is required")
	}
	model.Metadata.Atespace = defaultAtespace(model.Metadata.Atespace)
	if model.ApiVersion == "" {
		model.ApiVersion = v1alpha1.APIVersion
	}
	if model.Kind == "" {
		model.Kind = v1alpha1.KindModel
	}
	return s.save(ctx, modelsTable, model.Metadata, model, false)
}

// GetModel retrieves a model by atespace and name.
func (s *Store) GetModel(ctx context.Context, atespace, name string) (*v1alpha1.Model, error) {
	var m v1alpha1.Model
	if err := s.get(ctx, modelsTable, atespace, name, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// ListModels lists models in an atespace, or across all atespaces when
// atespace is "" or "*", most recently saved first.
func (s *Store) ListModels(ctx context.Context, atespace string) ([]*v1alpha1.Model, error) {
	return list(ctx, s, modelsTable, atespace, 0, 0, func() *v1alpha1.Model { return &v1alpha1.Model{} })
}

// DeleteModel removes a model. It returns store.ErrNotFound if the model
// does not exist.
func (s *Store) DeleteModel(ctx context.Context, atespace, name string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM `+string(modelsTable)+` WHERE atespace = $1 AND name = $2`,
		defaultAtespace(atespace), name)
	if err != nil {
		return fmt.Errorf("deleting %s: %w", modelsTable, err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// --- Sessions ---

// sessionColumns marshals the data, history and events columns of rec.
func sessionColumns(rec *store.SessionRecord) (data, history, events string, err error) {
	d, err := protojson.Marshal(rec.Session)
	if err != nil {
		return "", "", "", fmt.Errorf("marshaling session: %w", err)
	}
	h := []byte("[]")
	if rec.History != nil {
		if h, err = protojson.Marshal(rec.History); err != nil {
			return "", "", "", fmt.Errorf("marshaling session history: %w", err)
		}
	}
	evs := make([]json.RawMessage, 0, len(rec.Events))
	for _, e := range rec.Events {
		b, err := protojson.Marshal(e)
		if err != nil {
			return "", "", "", fmt.Errorf("marshaling session event: %w", err)
		}
		evs = append(evs, b)
	}
	e, err := json.Marshal(evs)
	if err != nil {
		return "", "", "", fmt.Errorf("marshaling session events: %w", err)
	}
	return string(d), string(h), string(e), nil
}

// CreateSession implements store.Store.
func (s *Store) CreateSession(ctx context.Context, rec *store.SessionRecord) error {
	data, history, events, err := sessionColumns(rec)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `
		INSERT INTO sessions (atespace, id, status, version, data, history, events, saved_at)
		VALUES ($1, $2, $3, 1, $4, $5, $6, clock_timestamp())
		ON CONFLICT (atespace, id) DO NOTHING`,
		defaultAtespace(rec.Session.GetAgent().GetAtespace()), rec.Session.GetId(), rec.Session.GetStatus().String(), data, history, events)
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrConflict
	}
	rec.Version = 1
	return nil
}

// GetSession implements store.Store.
func (s *Store) GetSession(ctx context.Context, atespace, id string) (*store.SessionRecord, error) {
	rows, err := s.pool.Query(ctx, `SELECT data, history, events, version FROM sessions WHERE atespace = $1 AND id = $2`,
		defaultAtespace(atespace), id)
	if err != nil {
		return nil, fmt.Errorf("getting session: %w", err)
	}
	recs, err := collectSessions(rows)
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, store.ErrNotFound
	}
	return recs[0], nil
}

// SaveSession implements store.Store.
func (s *Store) SaveSession(ctx context.Context, rec *store.SessionRecord) error {
	data, history, events, err := sessionColumns(rec)
	if err != nil {
		return err
	}
	atespace := defaultAtespace(rec.Session.GetAgent().GetAtespace())
	tag, err := s.pool.Exec(ctx, `
		UPDATE sessions SET data = $1, history = $2, events = $3, status = $4, version = version + 1, saved_at = clock_timestamp()
		WHERE atespace = $5 AND id = $6 AND version = $7`,
		data, history, events, rec.Session.GetStatus().String(), atespace, rec.Session.GetId(), rec.Version)
	if err != nil {
		return fmt.Errorf("saving session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sessions WHERE atespace = $1 AND id = $2)`, atespace, rec.Session.GetId()).Scan(&exists); err != nil {
			return fmt.Errorf("saving session: %w", err)
		}
		if !exists {
			return store.ErrNotFound
		}
		return store.ErrConflict
	}
	rec.Version++
	return nil
}

// DeleteSession implements store.Store.
func (s *Store) DeleteSession(ctx context.Context, atespace, id string) error {
	tag, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE atespace = $1 AND id = $2`, defaultAtespace(atespace), id)
	if err != nil {
		return fmt.Errorf("deleting session: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// ListSessions implements store.Store.
func (s *Store) ListSessions(ctx context.Context, atespace, agentName string, status v1alpha1.Status) ([]*store.SessionRecord, error) {
	var conds []string
	var args []any
	if atespace != "" {
		args = append(args, atespace)
		conds = append(conds, fmt.Sprintf("atespace = $%d", len(args)))
	}
	if agentName != "" {
		args = append(args, agentName)
		conds = append(conds, fmt.Sprintf("COALESCE(data->'agent'->>'name', '') = $%d", len(args)))
	}
	if status != v1alpha1.Status_STATUS_UNSPECIFIED {
		args = append(args, status.String())
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	query := `SELECT data, history, events, version FROM sessions`
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY atespace, id`
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	return collectSessions(rows)
}

// collectSessions reads rows of (data, history, events, version).
func collectSessions(rows pgx.Rows) ([]*store.SessionRecord, error) {
	recs, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*store.SessionRecord, error) {
		var data, history, events []byte
		rec := &store.SessionRecord{Session: &v1alpha1.Session{}, History: &structpb.ListValue{}}
		if err := row.Scan(&data, &history, &events, &rec.Version); err != nil {
			return nil, err
		}
		if err := unmarshalOpts.Unmarshal(data, rec.Session); err != nil {
			return nil, fmt.Errorf("unmarshaling session: %w", err)
		}
		if err := unmarshalOpts.Unmarshal(history, rec.History); err != nil {
			return nil, fmt.Errorf("unmarshaling session history: %w", err)
		}
		var evs []json.RawMessage
		if err := json.Unmarshal(events, &evs); err != nil {
			return nil, fmt.Errorf("unmarshaling session events: %w", err)
		}
		for _, b := range evs {
			e := &v1alpha1.Event{}
			if err := unmarshalOpts.Unmarshal(b, e); err != nil {
				return nil, fmt.Errorf("unmarshaling session event: %w", err)
			}
			rec.Events = append(rec.Events, e)
		}
		return rec, nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading sessions: %w", err)
	}
	return recs, nil
}
