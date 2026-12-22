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

package store

import (
	"context"
	"errors"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

var (
	ErrNotFound = errors.New("resource not found")
	// ErrConflict reports that a resource changed since it was read.
	ErrConflict = errors.New("resource changed since it was read")
)

// SessionRecord holds an AgentService session's metadata and optimistic
// concurrency counters. Events live in an append-only log (ListSessionEvents),
// and agent-private state is stored separately as opaque bytes
// (GetSessionState).
type SessionRecord struct {
	// Session is the session metadata.
	Session *v1alpha1.Session
	// Version is 1 when the session is created and increments on every
	// UpdateSession.
	Version int64
	// LastSeq is the sequence number of the session's last event, or 0 if it
	// has none.
	LastSeq int64
}

// TODO(jbd): Better pagination.

// Store defines the storage interface for AX resources.
type Store interface {
	SaveTask(ctx context.Context, task *v1alpha1.Task) error
	// SaveTaskWithSourceTag stores task together with its internal Substrate
	// snapshot tag (empty for non-forked tasks).
	SaveTaskWithSourceTag(ctx context.Context, task *v1alpha1.Task, sourceTag string) error
	GetTask(ctx context.Context, atespace, name string) (*v1alpha1.Task, error)
	// GetTaskSourceTag returns the internal Substrate snapshot tag for the
	// named task, "" if the task has none, or ErrNotFound if the task does not
	// exist.
	GetTaskSourceTag(ctx context.Context, atespace, name string) (string, error)
	ListTasks(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Task, error)
	// ListTaskNamesByWorkspace returns the names of tasks in atespace binding
	// workspace. A limit <= 0 returns all matching task names.
	ListTaskNamesByWorkspace(ctx context.Context, atespace, workspace string, limit int64) ([]string, error)
	// ListTaskNamesByGateway returns the names of tasks in atespace binding
	// gateway. A limit <= 0 returns all matching task names.
	ListTaskNamesByGateway(ctx context.Context, atespace, gateway string, limit int64) ([]string, error)
	// ListTaskNamesBySourceTag returns the names of tasks in atespace forked
	// from sourceTag. A limit <= 0 returns all matching task names.
	ListTaskNamesBySourceTag(ctx context.Context, atespace, sourceTag string, limit int64) ([]string, error)
	UpdateTaskStatus(ctx context.Context, atespace, name string, status *v1alpha1.TaskStatus) error
	DeleteTask(ctx context.Context, atespace, name string) error

	SaveWorkspace(ctx context.Context, ws *v1alpha1.Workspace) error
	GetWorkspace(ctx context.Context, atespace, name string) (*v1alpha1.Workspace, error)
	ListWorkspaces(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Workspace, error)
	UpdateWorkspaceStatus(ctx context.Context, atespace, name string, status *v1alpha1.WorkspaceStatus) error
	DeleteWorkspace(ctx context.Context, atespace, name string) error

	SaveGateway(ctx context.Context, gw *v1alpha1.Gateway) error
	GetGateway(ctx context.Context, atespace, name string) (*v1alpha1.Gateway, error)
	ListGateways(ctx context.Context, atespace string) ([]*v1alpha1.Gateway, error)
	DeleteGateway(ctx context.Context, atespace, name string) error

	SaveModel(ctx context.Context, model *v1alpha1.Model) error
	GetModel(ctx context.Context, atespace, name string) (*v1alpha1.Model, error)
	ListModels(ctx context.Context, atespace string) ([]*v1alpha1.Model, error)
	// DeleteModel returns ErrNotFound if the model does not exist.
	DeleteModel(ctx context.Context, atespace, name string) error

	// CreateSession stores a new session, keyed by rec.Session's atespace and
	// id, appends events numbered sequentially from 1, and stores state when
	// non-nil. On success it sets rec.Version to 1, rec.LastSeq to len(events),
	// and each event's Seq. It returns ErrConflict if the session exists.
	CreateSession(ctx context.Context, rec *SessionRecord, events []*v1alpha1.Event, state []byte) error
	// GetSession returns the session's metadata, or ErrNotFound if it does not
	// exist.
	GetSession(ctx context.Context, atespace, id string) (*SessionRecord, error)
	// UpdateSession updates rec conditionally when the stored version still
	// equals rec.Version, atomically appending events (numbered sequentially
	// after the stored LastSeq) and replacing state when non-nil (leaving it
	// unchanged when nil). On success it increments rec.Version, updates
	// rec.LastSeq, and sets each appended event's Seq. It returns ErrNotFound
	// if the session does not exist, or ErrConflict if it changed since it was
	// read.
	UpdateSession(ctx context.Context, rec *SessionRecord, events []*v1alpha1.Event, state []byte) error
	// ListSessionEvents returns the session's events with seq greater than
	// sinceSeq, oldest first, or nil if none match.
	ListSessionEvents(ctx context.Context, atespace, id string, sinceSeq int64) ([]*v1alpha1.Event, error)
	// GetSessionState returns the opaque agent state stored for the session, or
	// nil if none has been saved.
	GetSessionState(ctx context.Context, atespace, id string) ([]byte, error)
	// DeleteSession removes the session, its events, and its state. It returns
	// ErrNotFound if the session does not exist.
	DeleteSession(ctx context.Context, atespace, id string) error

	Close() error
}
