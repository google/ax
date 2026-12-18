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
	"slices"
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

// bindingKey identifies a bound Workspace or Gateway within an atespace.
type bindingKey struct {
	atespace string
	name     string
}

// nameSet is a set of task names.
type nameSet map[string]struct{}

// MemoryStore is an in-memory implementation of store.Store for testing and single-node setups.
type MemoryStore struct {
	mu               sync.RWMutex
	tasks            map[string]*v1alpha1.Task
	taskSourceTags   map[string]string
	tasksByWorkspace map[bindingKey]nameSet
	tasksByGateway   map[bindingKey]nameSet
	tasksBySourceTag map[bindingKey]nameSet
	models           map[string]*v1alpha1.Model
	workspaces       map[string]*v1alpha1.Workspace
	gateways         map[string]*v1alpha1.Gateway
	sessions         map[string]*storedSession
}

type storedSession struct {
	rec    store.SessionRecord
	events []*v1alpha1.Event
	state  []byte
}

var _ store.Store = (*MemoryStore)(nil)

// NewStore creates a new in-memory Store.
func NewStore() *MemoryStore {
	return &MemoryStore{
		tasks:            make(map[string]*v1alpha1.Task),
		taskSourceTags:   make(map[string]string),
		tasksByWorkspace: make(map[bindingKey]nameSet),
		tasksByGateway:   make(map[bindingKey]nameSet),
		tasksBySourceTag: make(map[bindingKey]nameSet),
		models:           make(map[string]*v1alpha1.Model),
		workspaces:       make(map[string]*v1alpha1.Workspace),
		gateways:         make(map[string]*v1alpha1.Gateway),
		sessions:         make(map[string]*storedSession),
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
	cp := clone(task)

	s.mu.Lock()
	if old, ok := s.tasks[key]; ok {
		s.unindexTaskLocked(old)
	}
	s.tasks[key] = cp
	s.indexTaskLocked(cp)
	s.mu.Unlock()

	return nil
}

// SaveTaskWithSourceTag stores task together with its internal Substrate
// snapshot tag.
func (s *MemoryStore) SaveTaskWithSourceTag(ctx context.Context, task *v1alpha1.Task, sourceTag string) error {
	if err := s.SaveTask(ctx, task); err != nil {
		return err
	}
	key := taskKey(task.Metadata.Atespace, task.Metadata.Name)
	s.mu.Lock()
	if prev := s.taskSourceTags[key]; prev != "" {
		removeBinding(s.tasksBySourceTag, task.Metadata.Atespace, prev, task.Metadata.Name)
	}
	if sourceTag != "" {
		s.taskSourceTags[key] = sourceTag
		addBinding(s.tasksBySourceTag, task.Metadata.Atespace, sourceTag, task.Metadata.Name)
	} else {
		delete(s.taskSourceTags, key)
	}
	s.mu.Unlock()
	return nil
}

func (s *MemoryStore) GetTaskSourceTag(_ context.Context, atespace, name string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	key := taskKey(atespace, name)
	if _, ok := s.tasks[key]; !ok {
		return "", store.ErrNotFound
	}
	return s.taskSourceTags[key], nil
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
	s.unindexTaskLocked(t)
	t.Status = clone(status)
	s.indexTaskLocked(t)
	return nil
}

func (s *MemoryStore) DeleteTask(ctx context.Context, atespace, name string) error {
	key := taskKey(atespace, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.tasks[key]; ok {
		s.unindexTaskLocked(old)
		if prev := s.taskSourceTags[key]; prev != "" {
			removeBinding(s.tasksBySourceTag, old.Metadata.Atespace, prev, old.Metadata.Name)
			delete(s.taskSourceTags, key)
		}
		delete(s.tasks, key)
	}
	return nil
}

// ListTaskNamesByWorkspace returns the names of tasks in atespace binding
// workspace, sorted by name. A limit <= 0 returns all matching task names.
func (s *MemoryStore) ListTaskNamesByWorkspace(_ context.Context, atespace, workspace string, limit int64) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return listTaskNames(s.tasksByWorkspace, atespace, workspace, limit), nil
}

// ListTaskNamesByGateway returns the names of tasks in atespace binding
// gateway, sorted by name. A limit <= 0 returns all matching task names.
func (s *MemoryStore) ListTaskNamesByGateway(_ context.Context, atespace, gateway string, limit int64) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return listTaskNames(s.tasksByGateway, atespace, gateway, limit), nil
}

// ListTaskNamesBySourceTag returns the names of tasks in atespace forked from
// sourceTag, sorted by name. A limit <= 0 returns all matching task names.
func (s *MemoryStore) ListTaskNamesBySourceTag(_ context.Context, atespace, sourceTag string, limit int64) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return listTaskNames(s.tasksBySourceTag, atespace, sourceTag, limit), nil
}

// indexTaskLocked records task's Workspace and Gateway bindings. Caller must hold s.mu.Lock.
func (s *MemoryStore) indexTaskLocked(task *v1alpha1.Task) {
	atespace, name := task.Metadata.Atespace, task.Metadata.Name
	addBinding(s.tasksByWorkspace, atespace, task.GetSpec().GetWorkspace().GetName(), name)
	addBinding(s.tasksByGateway, atespace, task.GetSpec().GetGateway().GetName(), name)
}

// unindexTaskLocked removes task's Workspace and Gateway bindings. Caller must hold s.mu.Lock.
func (s *MemoryStore) unindexTaskLocked(task *v1alpha1.Task) {
	atespace, name := task.Metadata.Atespace, task.Metadata.Name
	removeBinding(s.tasksByWorkspace, atespace, task.GetSpec().GetWorkspace().GetName(), name)
	removeBinding(s.tasksByGateway, atespace, task.GetSpec().GetGateway().GetName(), name)
}

// addBinding inserts taskName into index under (atespace, target) when target is non-empty.
func addBinding(index map[bindingKey]nameSet, atespace, target, taskName string) {
	if target == "" {
		return
	}
	k := bindingKey{atespace: atespace, name: target}
	names := index[k]
	if names == nil {
		names = make(nameSet)
		index[k] = names
	}
	names[taskName] = struct{}{}
}

// removeBinding deletes taskName from index under (atespace, target) and prunes empty sets.
func removeBinding(index map[bindingKey]nameSet, atespace, target, taskName string) {
	if target == "" {
		return
	}
	k := bindingKey{atespace: atespace, name: target}
	names := index[k]
	delete(names, taskName)
	if len(names) == 0 {
		delete(index, k)
	}
}

// listTaskNames returns sorted task names bound to target in atespace, capped at limit when limit > 0.
func listTaskNames(index map[bindingKey]nameSet, atespace, target string, limit int64) []string {
	if target == "" {
		return nil
	}
	if atespace == "" {
		atespace = "default"
	}
	names := index[bindingKey{atespace: atespace, name: target}]
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	for n := range names {
		out = append(out, n)
	}
	slices.Sort(out)
	if limit > 0 && int64(len(out)) > limit {
		out = out[:limit]
	}
	return out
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

func (s *MemoryStore) Close() error {
	return nil
}

func sessionKey(atespace, id string) string {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	return atespace + "/" + id
}

func recordKey(rec *store.SessionRecord) string {
	return sessionKey(rec.Session.GetAtespace(), rec.Session.GetId())
}

func cloneSessionRecord(rec *store.SessionRecord) *store.SessionRecord {
	return &store.SessionRecord{
		Session: clone(rec.Session),
		Version: rec.Version,
		LastSeq: rec.LastSeq,
	}
}

func appendClonedEvents(dst []*v1alpha1.Event, baseSeq int64, events []*v1alpha1.Event) []*v1alpha1.Event {
	for i, e := range events {
		e.Seq = baseSeq + int64(i) + 1
		dst = append(dst, clone(e))
	}
	return dst
}

// CreateSession implements store.Store.
func (s *MemoryStore) CreateSession(ctx context.Context, rec *store.SessionRecord, events []*v1alpha1.Event, state []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := recordKey(rec)
	if _, ok := s.sessions[key]; ok {
		return store.ErrConflict
	}
	rec.Version = 1
	rec.LastSeq = int64(len(events))
	stored := &storedSession{
		rec:    *cloneSessionRecord(rec),
		events: appendClonedEvents(nil, 0, events),
		state:  slices.Clone(state),
	}
	s.sessions[key] = stored
	return nil
}

// GetSession implements store.Store.
func (s *MemoryStore) GetSession(ctx context.Context, atespace, id string) (*store.SessionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.sessions[sessionKey(atespace, id)]
	if !ok {
		return nil, store.ErrNotFound
	}
	return cloneSessionRecord(&stored.rec), nil
}

// UpdateSession implements store.Store.
func (s *MemoryStore) UpdateSession(ctx context.Context, rec *store.SessionRecord, events []*v1alpha1.Event, state []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := recordKey(rec)
	cur, ok := s.sessions[key]
	if !ok {
		return store.ErrNotFound
	}
	if cur.rec.Version != rec.Version {
		return store.ErrConflict
	}
	baseSeq := cur.rec.LastSeq
	rec.Version++
	rec.LastSeq = baseSeq + int64(len(events))
	cur.rec = *cloneSessionRecord(rec)
	cur.events = appendClonedEvents(cur.events, baseSeq, events)
	if state != nil {
		cur.state = slices.Clone(state)
	}
	return nil
}

// ListSessionEvents implements store.Store.
func (s *MemoryStore) ListSessionEvents(ctx context.Context, atespace, id string, sinceSeq int64) ([]*v1alpha1.Event, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.sessions[sessionKey(atespace, id)]
	if !ok {
		return nil, nil
	}
	start := max(sinceSeq, 0)
	if start >= int64(len(stored.events)) {
		return nil, nil
	}
	tail := stored.events[int(start):]
	out := make([]*v1alpha1.Event, len(tail))
	for i, e := range tail {
		out[i] = clone(e)
	}
	return out, nil
}

// GetSessionState implements store.Store.
func (s *MemoryStore) GetSessionState(ctx context.Context, atespace, id string) ([]byte, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	stored, ok := s.sessions[sessionKey(atespace, id)]
	if !ok {
		return nil, nil
	}
	return slices.Clone(stored.state), nil
}

// DeleteSession implements store.Store.
func (s *MemoryStore) DeleteSession(ctx context.Context, atespace, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessionKey(atespace, id)
	if _, ok := s.sessions[key]; !ok {
		return store.ErrNotFound
	}
	delete(s.sessions, key)
	return nil
}
