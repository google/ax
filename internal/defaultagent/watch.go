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

package defaultagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type watcher struct {
	server     *UniharnessServer
	rec        *store.SessionRecord
	state      harnessState
	cancel     context.CancelFunc
	done       chan struct{}
	dispatched <-chan struct{}
}

func (s *UniharnessServer) startWatcher(rec *store.SessionRecord, state harnessState, dispatched <-chan struct{}) *watcher {
	key := sessionKey(rec.Session.Atespace, rec.Session.Id)
	ctx, cancel := context.WithCancel(context.Background())
	w := &watcher{server: s, rec: rec, state: state, dispatched: dispatched, cancel: cancel, done: make(chan struct{})}
	s.mu.Lock()
	// IDLE may already be visible while the previous watcher is returning.
	if old := s.watchers[key]; old != nil {
		old.cancel()
	}
	s.watchers[key] = w
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer close(w.done)
		defer cancel()
		w.watch(ctx)
		s.mu.Lock()
		if s.watchers[key] == w {
			delete(s.watchers, key)
		}
		s.mu.Unlock()
	}()
	return w
}

func (s *UniharnessServer) stopWatcher(space, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.watchers[sessionKey(space, id)]; w != nil {
		w.cancel()
	}
}

// Retry transport failures with capped backoff. Each attempt first checks
// live Task state: routing an RPC to a suspended actor could wake it up.
func (w *watcher) watch(ctx context.Context) {
	const initial = 200 * time.Millisecond
	delay := initial
	for ctx.Err() == nil {
		before := w.state.Seq
		err := w.follow(ctx)
		if err == nil || ctx.Err() != nil || errors.Is(err, store.ErrNotFound) {
			return
		}
		if w.state.Seq != before {
			delay = initial
		}
		slog.Warn("retrying uniharness stream", "session", w.rec.Session.Id, "since", w.state.Seq, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 5*time.Second)
	}
}

func (w *watcher) follow(ctx context.Context) error {
	s := w.server
	space, id := w.rec.Session.Atespace, w.rec.Session.Id
	// Reload the committed cursor on reconnect. A failed write can have
	// committed, or another replica may have consumed the event first.
	rec, err := s.store.GetSession(ctx, space, id)
	if err != nil {
		return err
	}
	if rec.Version != w.rec.Version {
		if rec.Session.State != v1alpha1.SessionState_SESSION_STATE_RUNNING {
			return nil
		}
		state, err := s.loadState(ctx, rec)
		if err != nil {
			return err
		}
		if state.Run != w.state.Run {
			return nil
		}
		w.state, w.rec = state, rec
	}
	name := SessionTaskName(id)
	task, err := s.tasks.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: space, Name: name})
	if status.Code(err) == codes.NotFound {
		return w.interrupt(ctx, "session task was deleted")
	}
	if err != nil {
		return err
	}
	for _, c := range task.GetStatus().GetConditions() {
		if c.GetType() == v1alpha1.ConditionReady && c.GetReason() == v1alpha1.ReasonActorNotFound {
			return w.interrupt(ctx, "session task actor was removed")
		}
	}
	switch st := task.GetStatus().GetState(); st {
	case v1alpha1.TaskState_TASK_STATE_RUNNING:
	case v1alpha1.TaskState_TASK_STATE_UNSPECIFIED, v1alpha1.TaskState_TASK_STATE_RESUMING:
		return fmt.Errorf("waiting for session task: %s", st)
	default:
		return w.interrupt(ctx, fmt.Sprintf("session task stopped: %s", st))
	}
	client, closeFn, err := s.dial(ctx, space, name)
	if err != nil {
		return err
	}
	defer closeFn()
	for {
		live, err := client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: id})
		if status.Code(err) == codes.NotFound {
			return w.finish(ctx, w.failure("harness session no longer exists"), true)
		}
		if err != nil {
			return err
		}
		if live.State != v1alpha1.SessionState_SESSION_STATE_IDLE || live.LastSeq > w.state.Seq {
			break
		}
		if w.dispatched != nil {
			// An idle snapshot taken before CompactSession reached the
			// sandbox says nothing about whether it accepted the request.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.dispatched:
				w.dispatched = nil
			case <-time.After(200 * time.Millisecond):
			}
			continue
		}
		// Dispatch failed or the harness lost its log. There is no terminal
		// event left to replay, so following the stream would wait forever.
		return w.finish(ctx, w.failure("harness stopped without a terminal event"), true)
	}

	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{SessionId: id, SinceSeq: w.state.Seq})
	if err != nil {
		return err
	}
	for {
		ev, err := stream.Recv()
		if err != nil {
			return err
		}
		if ev.GetSeq() <= w.state.Seq {
			continue
		}
		switch ev.GetState().GetState() {
		case v1alpha1.SessionState_SESSION_STATE_IDLE, v1alpha1.SessionState_SESSION_STATE_CLOSED:
			return w.finish(ctx, ev, ev.GetState().GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE)
		}
		if err := w.persist(ctx, ev); err != nil {
			return err
		}
	}
}

func (w *watcher) failure(message string) *v1alpha1.Event {
	return &v1alpha1.Event{Time: timestamppb.Now(), Type: &v1alpha1.Event_State{State: &v1alpha1.SessionStateEvent{
		State: v1alpha1.SessionState_SESSION_STATE_IDLE, Compaction: w.state.Compaction, Error: message,
	}}}
}

func (w *watcher) interrupt(ctx context.Context, message string) error {
	return w.finish(ctx, w.failure(message), false)
}

func (w *watcher) finish(ctx context.Context, ev *v1alpha1.Event, suspend bool) error {
	s := w.server
	space, id := w.rec.Session.Atespace, w.rec.Session.Id
	unlock, err := s.locker.Lock(ctx, "Session", space, id)
	if err != nil {
		return err
	}
	defer unlock()
	// A second replica may have recovered this run. Never suspend its next
	// turn, even if an old stream delivers a late terminal event.
	current, err := s.store.GetSession(ctx, space, id)
	if err != nil {
		return err
	}
	if current.Version != w.rec.Version {
		return store.ErrConflict
	}
	if suspend {
		s.suspendTask(space, id)
	}
	// A suspended Task can no longer replay the event. Retry this exact
	// commit on a transient store failure.
	for {
		err := w.persist(ctx, ev)
		if err == nil || errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return nil
		}
		slog.Warn("persisting terminal session event", "session", id, "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (w *watcher) persist(ctx context.Context, ev *v1alpha1.Event) error {
	// UpdateSession renumbers ev.Seq. Capture the remote cursor first and
	// commit it atomically with the event. Local errors have no remote seq.
	state := w.state
	if ev.Seq != 0 {
		state.Seq = ev.Seq
	} else {
		state.Interrupted = true
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if st := ev.GetState(); st != nil {
		w.rec.Session.State = st.State
	}
	w.rec.Session.UpdateTime = timestamppb.Now()
	if err := w.server.store.UpdateSession(ctx, w.rec, []*v1alpha1.Event{ev}, data); err != nil {
		return err
	}
	w.state = state
	w.server.notifySubscribers(w.rec.Session.Atespace, w.rec.Session.Id)
	return nil
}
