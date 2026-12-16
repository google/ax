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
	"encoding/json"
	"errors"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

var (
	ErrNotFound = errors.New("resource not found")
	// ErrConflict reports that a resource changed since it was read.
	ErrConflict = errors.New("resource changed since it was read")
)

// InteractionRecord holds a stored Interactions API interaction and the
// metadata linking it to its backing conversation Task.
type InteractionRecord struct {
	Atespace string
	ID       string
	// SessionID identifies the conversation and its backing Task
	// (session-<SessionID>). Interactions chained via PreviousInteractionID
	// share one SessionID.
	SessionID string
	// PreviousInteractionID is the preceding interaction in the chain, or
	// empty for the first interaction of a conversation.
	PreviousInteractionID string
	// Head reports whether this interaction is the latest turn in its session.
	// Because the sandbox and harness session are mutable, only the head may
	// be continued; deleting the head does not promote an earlier interaction.
	Head bool
	// Data is the JSON-encoded Interaction resource.
	Data json.RawMessage
}

// TODO(jbd): Better pagination.

// Store defines the storage interface for AX resources.
type Store interface {
	SaveTask(ctx context.Context, task *v1alpha1.Task) error
	GetTask(ctx context.Context, atespace, name string) (*v1alpha1.Task, error)
	ListTasks(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Task, error)
	// ListTaskNamesByWorkspace returns the names of tasks in atespace binding
	// workspace. A limit <= 0 returns all matching task names.
	ListTaskNamesByWorkspace(ctx context.Context, atespace, workspace string, limit int64) ([]string, error)
	// ListTaskNamesByGateway returns the names of tasks in atespace binding
	// gateway. A limit <= 0 returns all matching task names.
	ListTaskNamesByGateway(ctx context.Context, atespace, gateway string, limit int64) ([]string, error)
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

	// CreateInteraction stores a new interaction as the head of its session.
	// When rec.PreviousInteractionID is non-empty, it atomically verifies that
	// the previous interaction exists in the same atespace and session and is
	// currently the head, clearing its Head flag; it returns ErrNotFound if the
	// previous interaction does not exist, or ErrConflict if it is not the head
	// or belongs to another session. It also returns ErrConflict if rec.ID
	// already exists or the session already has a head. On success rec.Head is
	// set to true.
	CreateInteraction(ctx context.Context, rec *InteractionRecord) error
	// GetInteraction returns the stored interaction, or ErrNotFound if it does
	// not exist.
	GetInteraction(ctx context.Context, atespace, id string) (*InteractionRecord, error)
	// GetSessionHeadInteraction returns the current head interaction for
	// sessionID in atespace, or ErrNotFound if the session has no head.
	GetSessionHeadInteraction(ctx context.Context, atespace, sessionID string) (*InteractionRecord, error)
	// CountInteractionsBySession returns the number of stored interactions for
	// sessionID in atespace.
	CountInteractionsBySession(ctx context.Context, atespace, sessionID string) (int64, error)
	// UpdateInteraction replaces the stored Data of an existing interaction. It
	// returns ErrNotFound if the interaction does not exist.
	UpdateInteraction(ctx context.Context, atespace, id string, data json.RawMessage) error
	// DeleteInteraction removes the interaction without promoting an earlier
	// interaction to head. It returns ErrNotFound if the interaction does not
	// exist.
	DeleteInteraction(ctx context.Context, atespace, id string) error

	Close() error
}
