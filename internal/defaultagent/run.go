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
	"time"

	"github.com/google/ax/internal/store"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// harnessState lives in the store's private session state. Seq belongs to the
// sandbox, whose event log can diverge from AX's log after an interruption.
type harnessState struct {
	Model       string
	Seq         int64
	Compaction  bool
	Interrupted bool
	Run         int64
}

func (s *UniharnessServer) loadState(ctx context.Context, rec *store.SessionRecord) (harnessState, error) {
	data, err := s.store.GetSessionState(ctx, rec.Session.Atespace, rec.Session.Id)
	if err != nil {
		return harnessState{}, err
	}
	if len(data) == 0 {
		// Older sessions mirrored the harness log one-for-one.
		return harnessState{Seq: rec.LastSeq}, nil
	}
	var state harnessState
	err = json.Unmarshal(data, &state)
	return state, err
}

// run serializes resume and dispatch with recovery and suspension. Both RPCs
// own the session until the watcher commits the terminal event.
func (s *UniharnessServer) run(ctx context.Context, space, id string, compact bool, dispatch func(v1alpha1.AgentServiceClient, int64) error) (*watcher, error) {
	rec, err := s.store.GetSession(ctx, space, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, status.Errorf(codes.NotFound, "session %q not found in atespace %q", id, space)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "getting session: %v", err)
	}
	if rec.Session.State != v1alpha1.SessionState_SESSION_STATE_IDLE {
		return nil, status.Errorf(codes.FailedPrecondition, "session %q is already running", id)
	}
	unlock, err := s.locker.Lock(ctx, "Session", space, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	current, err := s.store.GetSession(ctx, space, id)
	if err != nil {
		return nil, err
	}
	if current.Version != rec.Version {
		return nil, status.Errorf(codes.FailedPrecondition, "session %q changed while starting", id)
	}
	state, err := s.loadState(ctx, rec)
	if err != nil {
		return nil, err
	}
	name := SessionTaskName(id)
	if _, err = s.tasks.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: space, Name: name}); err != nil {
		return nil, fmt.Errorf("resuming task for session %s: %w", id, err)
	}
	// Until dispatch, this call owns cleanup of the newly resumed Task.
	suspendOnError := true
	defer func() {
		if suspendOnError {
			s.suspendTask(space, id)
		}
	}()
	client, closeFn, err := s.dial(ctx, space, name)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	remote, err := s.ensureRemoteSession(ctx, client, id, state)
	if err != nil {
		return nil, err
	}

	if remote.State == v1alpha1.SessionState_SESSION_STATE_RUNNING {
		suspendOnError = false
		return nil, status.Errorf(codes.FailedPrecondition, "session %q is already running in the harness", id)
	}

	// A restored sandbox may have emitted an IDLE for a previously interrupted
	// turn, or reverted to an older snapshot. Start at its actual log tail.
	state.Seq = remote.LastSeq
	state.Interrupted = false
	state.Run = rec.Version + 1
	state.Compaction = compact
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	rec.Session.State = v1alpha1.SessionState_SESSION_STATE_RUNNING
	rec.Session.UpdateTime = timestamppb.Now()
	if err = s.store.UpdateSession(ctx, rec, nil, data); err != nil {
		return nil, err
	}
	s.notifySubscribers(space, id)

	// CompactSession is synchronous and may itself request permissions.
	// Follow its events while the RPC is pending. The session lock keeps
	// suspension from racing the RPC response.
	seq := rec.LastSeq
	var w *watcher
	dispatched := make(chan struct{})
	if compact {
		w = s.startWatcher(rec, state, dispatched)
	}
	err = dispatch(client, seq)
	close(dispatched)
	if status.Code(err) == codes.InvalidArgument {
		// A rejected operation produced no events. Release the reservation
		// before returning so the caller can correct and retry immediately.
		if w != nil {
			w.cancel()
			<-w.done
		}
		rec.Session.State = v1alpha1.SessionState_SESSION_STATE_IDLE
		rec.Session.UpdateTime = timestamppb.Now()
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.startupTimeout)
		defer cancel()
		if e := s.store.UpdateSession(rollback, rec, nil, nil); e == nil {
			s.notifySubscribers(space, id)
			return nil, err
		}
		w = nil
	}
	// A transport failure does not tell us whether the harness accepted the
	// request. Reconcile its log even if the caller went away.
	suspendOnError = false
	if w == nil {
		w = s.startWatcher(rec, state, nil)
	}
	return w, err
}

func (s *UniharnessServer) ensureRemoteSession(ctx context.Context, client v1alpha1.AgentServiceClient, id string, state harnessState) (*v1alpha1.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, s.startupTimeout)
	defer cancel()
	for {
		remote, err := client.CreateSession(ctx, &v1alpha1.CreateSessionRequest{SessionId: id, Model: state.Model})
		if status.Code(err) == codes.AlreadyExists {
			remote, err = client.GetSession(ctx, &v1alpha1.GetSessionRequest{SessionId: id})
		}
		if err == nil {
			if remote.State != v1alpha1.SessionState_SESSION_STATE_RUNNING || !state.Interrupted {
				return remote, nil
			}
			// A memory snapshot can restore the interrupted operation itself.
			// The control plane has already ended it, so stop it before reuse.
			_, err = client.CancelSession(ctx, &v1alpha1.CancelSessionRequest{SessionId: id})
			if status.Code(err) == codes.FailedPrecondition {
				err = nil
			}
		}
		if err != nil && status.Code(err) != codes.Unavailable {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, status.FromContextError(ctx.Err()).Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
