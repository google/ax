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

// indexKey uniquely identifies a secondary index by resource kind and name.
type indexKey struct {
	kind string
	name string
}

// indexValueKey identifies an index bucket by atespace and indexed field value.
type indexValueKey struct {
	atespace string
	value    string
}

// keySet is a set of primary resource keys ("atespace:name").
type keySet map[string]struct{}

// memIndex stores an in-memory secondary index for one resource kind.
type memIndex struct {
	spec    store.IndexSpec
	entries map[indexValueKey]keySet
}

// MemoryStore is an in-memory implementation of store.Store for testing and single-node setups.
type MemoryStore struct {
	mu         sync.RWMutex
	tasks      map[string]*v1alpha1.Task
	models     map[string]*v1alpha1.Model
	workspaces map[string]*v1alpha1.Workspace
	gateways   map[string]*v1alpha1.Gateway
	indexes    map[indexKey]*memIndex
}

var _ store.Store = (*MemoryStore)(nil)

// NewStore creates a new in-memory Store with the built-in task indexes registered.
func NewStore() *MemoryStore {
	s := &MemoryStore{
		tasks:      make(map[string]*v1alpha1.Task),
		models:     make(map[string]*v1alpha1.Model),
		workspaces: make(map[string]*v1alpha1.Workspace),
		gateways:   make(map[string]*v1alpha1.Gateway),
		indexes:    make(map[indexKey]*memIndex),
	}
	if err := store.AddIndex(context.Background(), s, store.TaskByWorkspaceIndex); err != nil {
		panic(fmt.Sprintf("registering built-in workspace index: %v", err))
	}
	if err := store.AddIndex(context.Background(), s, store.TaskByGatewayIndex); err != nil {
		panic(fmt.Sprintf("registering built-in gateway index: %v", err))
	}
	return s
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
		s.indexDeleteLocked(v1alpha1.KindTask, key, old.Metadata.Atespace, old)
	}
	s.tasks[key] = cp
	s.indexAddLocked(v1alpha1.KindTask, key, cp.Metadata.Atespace, cp)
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
	s.indexDeleteLocked(v1alpha1.KindTask, key, t.Metadata.Atespace, t)
	t.Status = clone(status)
	s.indexAddLocked(v1alpha1.KindTask, key, t.Metadata.Atespace, t)
	return nil
}

func (s *MemoryStore) DeleteTask(ctx context.Context, atespace, name string) error {
	key := taskKey(atespace, name)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.tasks[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindTask, key, old.Metadata.Atespace, old)
		delete(s.tasks, key)
	}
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
	key := metaKey(model.Metadata)
	cp := clone(model)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.models[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindModel, key, old.Metadata.Atespace, old)
	}
	s.models[key] = cp
	s.indexAddLocked(v1alpha1.KindModel, key, cp.Metadata.Atespace, cp)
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
	old, ok := s.models[key]
	if !ok {
		return store.ErrNotFound
	}
	s.indexDeleteLocked(v1alpha1.KindModel, key, old.Metadata.Atespace, old)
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
	key := metaKey(ws.Metadata)
	cp := clone(ws)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.workspaces[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindWorkspace, key, old.Metadata.Atespace, old)
	}
	s.workspaces[key] = cp
	s.indexAddLocked(v1alpha1.KindWorkspace, key, cp.Metadata.Atespace, cp)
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
	s.indexDeleteLocked(v1alpha1.KindWorkspace, key, ws.Metadata.Atespace, ws)
	ws.Status = clone(status)
	s.indexAddLocked(v1alpha1.KindWorkspace, key, ws.Metadata.Atespace, ws)
	return nil
}

func (s *MemoryStore) DeleteWorkspace(ctx context.Context, atespace, name string) error {
	key := taskKey(atespace, name)
	s.mu.Lock()
	defer s.mu.Unlock()

	if old, ok := s.workspaces[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindWorkspace, key, old.Metadata.Atespace, old)
		delete(s.workspaces, key)
	}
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
	key := metaKey(gw.Metadata)
	cp := clone(gw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.gateways[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindGateway, key, old.Metadata.Atespace, old)
	}
	s.gateways[key] = cp
	s.indexAddLocked(v1alpha1.KindGateway, key, cp.Metadata.Atespace, cp)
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
	key := taskKey(atespace, name)
	s.mu.Lock()
	defer s.mu.Unlock()

	if old, ok := s.gateways[key]; ok {
		s.indexDeleteLocked(v1alpha1.KindGateway, key, old.Metadata.Atespace, old)
		delete(s.gateways, key)
	}
	return nil
}

// AddIndex registers a secondary index and backfills it from existing resources
// of the same kind. Re-registering an identical index is a no-op; re-registering
// the same kind and name with a different field path returns an error.
func (s *MemoryStore) AddIndex(_ context.Context, spec store.IndexSpec) error {
	if err := store.ValidateIndexSpec(spec); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	k := indexKey{kind: spec.Kind, name: spec.Name}
	if existing, ok := s.indexes[k]; ok {
		if slices.Equal(existing.spec.FieldPath, spec.FieldPath) {
			return nil
		}
		return fmt.Errorf("index %s/%s already registered with field path %v", spec.Kind, spec.Name, existing.spec.FieldPath)
	}
	idx := &memIndex{
		spec:    spec,
		entries: make(map[indexValueKey]keySet),
	}
	s.indexes[k] = idx
	s.backfillIndexLocked(idx)
	return nil
}

// ListByIndex returns cloned resources matching a registered secondary index,
// ordered by atespace and name. When atespace is "" or "*", all atespaces are
// matched. A limit <= 0 returns all matching resources.
func (s *MemoryStore) ListByIndex(_ context.Context, kind, indexName, atespace, value string, limit int64) ([]proto.Message, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	idx := s.indexes[indexKey{kind: kind, name: indexName}]
	if idx == nil {
		return nil, fmt.Errorf("index %q not registered for kind %q", indexName, kind)
	}
	if value == "" {
		return nil, nil
	}

	var keys []string
	if atespace == "" || atespace == "*" {
		for vk, bucket := range idx.entries {
			if vk.value != value {
				continue
			}
			for k := range bucket {
				keys = append(keys, k)
			}
		}
	} else {
		for k := range idx.entries[indexValueKey{atespace: atespace, value: value}] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	if limit > 0 && int64(len(keys)) > limit {
		keys = keys[:limit]
	}

	result := make([]proto.Message, 0, len(keys))
	for _, k := range keys {
		if msg, ok := s.getLocked(kind, k); ok {
			result = append(result, msg)
		}
	}
	return result, nil
}

// indexAddLocked inserts key into every secondary index registered for kind.
// Caller must hold s.mu.Lock.
func (s *MemoryStore) indexAddLocked(kind, key, atespace string, msg proto.Message) {
	for _, idx := range s.indexes {
		if idx.spec.Kind == kind {
			idx.add(key, atespace, msg)
		}
	}
}

// indexDeleteLocked removes key from every secondary index registered for kind.
// Caller must hold s.mu.Lock.
func (s *MemoryStore) indexDeleteLocked(kind, key, atespace string, msg proto.Message) {
	for _, idx := range s.indexes {
		if idx.spec.Kind == kind {
			idx.remove(key, atespace, msg)
		}
	}
}

// add inserts a resource key into the index if its extracted value is non-empty.
func (idx *memIndex) add(key, atespace string, msg proto.Message) {
	val := idx.spec.Key(msg)
	if val == "" {
		return
	}
	vk := indexValueKey{atespace: atespace, value: val}
	bucket := idx.entries[vk]
	if bucket == nil {
		bucket = make(keySet)
		idx.entries[vk] = bucket
	}
	bucket[key] = struct{}{}
}

// remove deletes a resource key from the index and prunes empty buckets.
func (idx *memIndex) remove(key, atespace string, msg proto.Message) {
	val := idx.spec.Key(msg)
	if val == "" {
		return
	}
	vk := indexValueKey{atespace: atespace, value: val}
	bucket := idx.entries[vk]
	delete(bucket, key)
	if len(bucket) == 0 {
		delete(idx.entries, vk)
	}
}

// backfillIndexLocked populates a newly registered index from all currently
// stored resources of its kind. Caller must hold s.mu.Lock.
func (s *MemoryStore) backfillIndexLocked(idx *memIndex) {
	switch idx.spec.Kind {
	case v1alpha1.KindTask:
		for k, v := range s.tasks {
			idx.add(k, v.Metadata.Atespace, v)
		}
	case v1alpha1.KindWorkspace:
		for k, v := range s.workspaces {
			idx.add(k, v.Metadata.Atespace, v)
		}
	case v1alpha1.KindGateway:
		for k, v := range s.gateways {
			idx.add(k, v.Metadata.Atespace, v)
		}
	case v1alpha1.KindModel:
		for k, v := range s.models {
			idx.add(k, v.Metadata.Atespace, v)
		}
	}
}

// getLocked returns a deep copy of the stored resource for kind and primary key.
// Caller must hold s.mu.RLock or s.mu.Lock.
func (s *MemoryStore) getLocked(kind, key string) (proto.Message, bool) {
	switch kind {
	case v1alpha1.KindTask:
		if v, ok := s.tasks[key]; ok {
			return clone(v), true
		}
	case v1alpha1.KindWorkspace:
		if v, ok := s.workspaces[key]; ok {
			return clone(v), true
		}
	case v1alpha1.KindGateway:
		if v, ok := s.gateways[key]; ok {
			return clone(v), true
		}
	case v1alpha1.KindModel:
		if v, ok := s.models[key]; ok {
			return clone(v), true
		}
	}
	return nil, false
}

func (s *MemoryStore) Close() error {
	return nil
}
