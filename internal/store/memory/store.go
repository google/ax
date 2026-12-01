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

package memory

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/proto"
)

const defaultPageLimit = 50

// clone returns a deep copy of a protobuf message so stored resources are never
// shared with callers. Copying the struct by value is unsafe: generated messages
// embed internal state, including a mutex.
func clone[T proto.Message](m T) T {
	return proto.Clone(m).(T)
}

// MemoryStore is an in-memory implementation of store.Store for testing and single-node setups.
type MemoryStore struct {
	mu         sync.RWMutex
	tasks      map[string]*v1alpha1.Task
	models     map[string]*v1alpha1.Model
	workspaces map[string]*v1alpha1.Workspace
	gateways   map[string]*v1alpha1.Gateway
	agents     map[string]*v1alpha1.Agent
	executions map[string]*store.ExecutionRecord
}

var _ store.Store = (*MemoryStore)(nil)

// NewStore creates a new in-memory Store.
func NewStore() *MemoryStore {
	return &MemoryStore{
		tasks:      make(map[string]*v1alpha1.Task),
		models:     make(map[string]*v1alpha1.Model),
		workspaces: make(map[string]*v1alpha1.Workspace),
		gateways:   make(map[string]*v1alpha1.Gateway),
		agents:     make(map[string]*v1alpha1.Agent),
		executions: make(map[string]*store.ExecutionRecord),
	}
}

// sortByKey orders resources by atespace and name, so that lists, and pages
// of them, come back in a stable order.
func sortByKey[T interface{ GetMetadata() *v1alpha1.ObjectMeta }](items []T) {
	sort.Slice(items, func(i, j int) bool {
		return metaKey(items[i].GetMetadata()) < metaKey(items[j].GetMetadata())
	})
}

func paginate[T any](items []T, limit, offset int64) []T {
	if offset < 0 {
		offset = 0
	}
	if offset >= int64(len(items)) {
		return []T{}
	}
	if limit <= 0 {
		limit = defaultPageLimit
	}
	remaining := int64(len(items)) - offset
	if limit > remaining {
		limit = remaining
	}
	return items[offset : offset+limit]
}

func metaKey(m *v1alpha1.ObjectMeta) string {
	return taskKey(m.GetAtespace(), m.GetName())
}

func taskKey(atespace, name string) string {
	if atespace == "" {
		atespace = "default"
	}
	return fmt.Sprintf("%s:%s", atespace, name)
}

func (s *MemoryStore) SaveTask(ctx context.Context, task *v1alpha1.Task) error {
	if task.Metadata == nil {
		task.Metadata = &v1alpha1.ObjectMeta{}
	}
	if task.Metadata.Name == "" {
		return errors.New("task name is required")
	}
	if task.Metadata.Atespace == "" {
		task.Metadata.Atespace = "default"
	}
	if task.ApiVersion == "" {
		task.ApiVersion = v1alpha1.APIVersion
	}
	if task.Kind == "" {
		task.Kind = v1alpha1.KindTask
	}
	if task.Status == nil {
		task.Status = &v1alpha1.TaskStatus{}
	}

	key := taskKey(task.Metadata.Atespace, task.Metadata.Name)

	s.mu.Lock()
	s.tasks[key] = clone(task)
	s.mu.Unlock()

	return nil
}

func (s *MemoryStore) GetTask(ctx context.Context, atespace, name string) (*v1alpha1.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	t, ok := s.tasks[taskKey(atespace, name)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return clone(t), nil
}

func (s *MemoryStore) ListTasks(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*v1alpha1.Task
	for _, t := range s.tasks {
		if atespace == "" || atespace == "*" || t.Metadata.Atespace == atespace {
			result = append(result, clone(t))
		}
	}
	sortByKey(result)
	return paginate(result, limit, offset), nil
}

func (s *MemoryStore) UpdateTaskStatus(ctx context.Context, atespace, name string, status *v1alpha1.TaskStatus) error {
	key := taskKey(atespace, name)

	s.mu.Lock()
	defer s.mu.Unlock()

	t, ok := s.tasks[key]
	if !ok {
		return store.ErrNotFound
	}
	t.Status = clone(status)
	return nil
}

func (s *MemoryStore) DeleteTask(ctx context.Context, atespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, taskKey(atespace, name))
	return nil
}

func (s *MemoryStore) SaveModel(ctx context.Context, model *v1alpha1.Model) error {
	if model.Metadata == nil {
		model.Metadata = &v1alpha1.ObjectMeta{}
	}
	if model.Metadata.Name == "" {
		return errors.New("model name is required")
	}
	if model.Metadata.Atespace == "" {
		model.Metadata.Atespace = "default"
	}
	if model.ApiVersion == "" {
		model.ApiVersion = v1alpha1.APIVersion
	}
	if model.Kind == "" {
		model.Kind = v1alpha1.KindModel
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := clone(model)
	s.models[metaKey(model.Metadata)] = cp
	return nil
}

func (s *MemoryStore) GetModel(ctx context.Context, atespace, name string) (*v1alpha1.Model, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	m, ok := s.models[taskKey(atespace, name)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := clone(m)
	return cp, nil
}

func (s *MemoryStore) ListModels(ctx context.Context, atespace string) ([]*v1alpha1.Model, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*v1alpha1.Model
	for _, m := range s.models {
		if atespace == "" || atespace == "*" || m.Metadata.Atespace == atespace {
			cp := clone(m)
			result = append(result, cp)
		}
	}
	sortByKey(result)
	return result, nil
}

func (s *MemoryStore) DeleteModel(ctx context.Context, atespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := taskKey(atespace, name)
	if _, ok := s.models[key]; !ok {
		return store.ErrNotFound
	}
	delete(s.models, key)
	return nil
}

func (s *MemoryStore) SaveWorkspace(ctx context.Context, ws *v1alpha1.Workspace) error {
	if ws.Metadata == nil {
		ws.Metadata = &v1alpha1.ObjectMeta{}
	}
	if ws.Metadata.Name == "" {
		return errors.New("workspace name is required")
	}
	if ws.Metadata.Atespace == "" {
		ws.Metadata.Atespace = "default"
	}
	if ws.ApiVersion == "" {
		ws.ApiVersion = v1alpha1.APIVersion
	}
	if ws.Kind == "" {
		ws.Kind = v1alpha1.KindWorkspace
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := clone(ws)
	s.workspaces[metaKey(ws.Metadata)] = cp
	return nil
}

func (s *MemoryStore) GetWorkspace(ctx context.Context, atespace, name string) (*v1alpha1.Workspace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	ws, ok := s.workspaces[taskKey(atespace, name)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := clone(ws)
	return cp, nil
}

func (s *MemoryStore) ListWorkspaces(ctx context.Context, atespace string, limit, offset int64) ([]*v1alpha1.Workspace, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*v1alpha1.Workspace
	for _, w := range s.workspaces {
		if atespace == "" || atespace == "*" || w.Metadata.Atespace == atespace {
			cp := clone(w)
			result = append(result, cp)
		}
	}
	sortByKey(result)
	return paginate(result, limit, offset), nil
}

func (s *MemoryStore) UpdateWorkspaceStatus(ctx context.Context, atespace, name string, status *v1alpha1.WorkspaceStatus) error {
	key := taskKey(atespace, name)

	s.mu.Lock()
	defer s.mu.Unlock()

	ws, ok := s.workspaces[key]
	if !ok {
		return store.ErrNotFound
	}
	ws.Status = clone(status)
	return nil
}

func (s *MemoryStore) DeleteWorkspace(ctx context.Context, atespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.workspaces, taskKey(atespace, name))
	return nil
}

func (s *MemoryStore) SaveGateway(ctx context.Context, gw *v1alpha1.Gateway) error {
	if gw.Metadata == nil {
		gw.Metadata = &v1alpha1.ObjectMeta{}
	}
	if gw.Metadata.Name == "" {
		return errors.New("gateway name is required")
	}
	if gw.Metadata.Atespace == "" {
		gw.Metadata.Atespace = "default"
	}
	if gw.ApiVersion == "" {
		gw.ApiVersion = v1alpha1.APIVersion
	}
	if gw.Kind == "" {
		gw.Kind = v1alpha1.KindGateway
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := clone(gw)
	s.gateways[metaKey(gw.Metadata)] = cp
	return nil
}

func (s *MemoryStore) GetGateway(ctx context.Context, atespace, name string) (*v1alpha1.Gateway, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	gw, ok := s.gateways[taskKey(atespace, name)]
	if !ok {
		return nil, store.ErrNotFound
	}
	cp := clone(gw)
	return cp, nil
}

func (s *MemoryStore) ListGateways(ctx context.Context, atespace string) ([]*v1alpha1.Gateway, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*v1alpha1.Gateway
	for _, gw := range s.gateways {
		if atespace == "" || atespace == "*" || gw.Metadata.Atespace == atespace {
			cp := clone(gw)
			result = append(result, cp)
		}
	}
	sortByKey(result)
	return result, nil
}

func (s *MemoryStore) DeleteGateway(ctx context.Context, atespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.gateways, taskKey(atespace, name))
	return nil
}

func (s *MemoryStore) SaveAgent(ctx context.Context, agent *v1alpha1.Agent) error {
	if agent.Metadata == nil {
		agent.Metadata = &v1alpha1.ObjectMeta{}
	}
	if agent.Metadata.Name == "" {
		return errors.New("agent name is required")
	}
	if agent.Metadata.Atespace == "" {
		agent.Metadata.Atespace = "default"
	}
	if agent.ApiVersion == "" {
		agent.ApiVersion = v1alpha1.APIVersion
	}
	if agent.Kind == "" {
		agent.Kind = v1alpha1.KindAgent
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.agents[metaKey(agent.Metadata)] = clone(agent)
	return nil
}

func (s *MemoryStore) GetAgent(ctx context.Context, atespace, name string) (*v1alpha1.Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	agent, ok := s.agents[taskKey(atespace, name)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return clone(agent), nil
}

func (s *MemoryStore) ListAgents(ctx context.Context, atespace string) ([]*v1alpha1.Agent, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var result []*v1alpha1.Agent
	for _, agent := range s.agents {
		if atespace == "" || atespace == "*" || agent.Metadata.Atespace == atespace {
			result = append(result, clone(agent))
		}
	}
	sortByKey(result)
	return result, nil
}

func (s *MemoryStore) DeleteAgent(ctx context.Context, atespace, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.agents, taskKey(atespace, name))
	return nil
}

func (s *MemoryStore) Close() error {
	return nil
}

func executionKey(atespace, id string) string {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	return atespace + "/" + id
}

func cloneExecution(rec *store.ExecutionRecord) *store.ExecutionRecord {
	return &store.ExecutionRecord{Request: clone(rec.Request), Execution: clone(rec.Execution), Version: rec.Version}
}

// CreateExecution implements store.Store.
func (s *MemoryStore) CreateExecution(ctx context.Context, rec *store.ExecutionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := executionKey(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
	if _, ok := s.executions[key]; ok {
		return fmt.Errorf("execution %s already exists", key)
	}
	rec.Version = 1
	s.executions[key] = cloneExecution(rec)
	return nil
}

// GetExecution implements store.Store.
func (s *MemoryStore) GetExecution(ctx context.Context, atespace, id string) (*store.ExecutionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.executions[executionKey(atespace, id)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return cloneExecution(rec), nil
}

// UpdateExecution implements store.Store.
func (s *MemoryStore) UpdateExecution(ctx context.Context, rec *store.ExecutionRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := executionKey(rec.Execution.GetAgent().GetAtespace(), rec.Execution.GetId())
	cur, ok := s.executions[key]
	if !ok {
		return store.ErrNotFound
	}
	if cur.Version != rec.Version {
		return store.ErrConflict
	}
	rec.Version++
	s.executions[key] = cloneExecution(rec)
	return nil
}

// ListExecutions implements store.Store.
func (s *MemoryStore) ListExecutions(ctx context.Context, state v1alpha1.ExecutionState) ([]*store.ExecutionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*store.ExecutionRecord
	for _, rec := range s.executions {
		if rec.Execution.GetState() == state {
			out = append(out, cloneExecution(rec))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return executionKey(out[i].Execution.GetAgent().GetAtespace(), out[i].Execution.GetId()) < executionKey(out[j].Execution.GetAgent().GetAtespace(), out[j].Execution.GetId())
	})
	return out, nil
}

// DeleteExecution implements store.Store.
func (s *MemoryStore) DeleteExecution(ctx context.Context, atespace, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := executionKey(atespace, id)
	if _, ok := s.executions[key]; !ok {
		return store.ErrNotFound
	}
	delete(s.executions, key)
	return nil
}
