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

// Package tasklogs reads the live output of a task's actor from outside its
// sandbox.
//
// Source is the only thing the rest of ax-server sees. It returns normalized
// records, so no caller depends on where the output comes from or on how the
// worker wraps it.
//
// PodLogs is the one implementation. It reads the Kubernetes log of the worker
// pod that hosts the actor, which every actor on that worker shares, and keeps
// the records that the worker labelled with the actor's UID. It is opt-in and
// temporary: a per-actor log API in Substrate
// (https://github.com/agent-substrate/substrate/issues/2043) replaces it
// behind the same interface. Nothing outside this package talks to the
// Kubernetes API.
package tasklogs

import (
	"context"
	"errors"
	"time"
)

// Target names one actor and the worker that hosts it. Two Targets are equal
// only when the same actor is on the same worker pod, so a caller compares
// them to see a move.
type Target struct {
	// Atespace and Actor are the actor's reference in Substrate.
	Atespace string
	Actor    string
	// ActorUID tells this actor apart from an earlier or later one with the
	// same name.
	ActorUID string
	// WorkerNamespace, WorkerPod, and WorkerPodUID are the actor's worker
	// assignment in Substrate.
	WorkerNamespace string
	WorkerPod       string
	WorkerPodUID    string
}

// Record is one line of an actor's output.
type Record struct {
	// Timestamp is when the worker's node received the line. The host sets
	// it. It is not a time that the workload reported.
	Timestamp time.Time
	// Container is the name of the actor's container that wrote the line. The
	// worker sets it outside the sandbox.
	Container string
	// Line is the workload's output with the worker's own fields removed. It
	// is untrusted text: show it, but make no decision from it.
	Line string
}

// Source opens the live output of an actor.
type Source interface {
	// Open starts to follow target's output and returns without waiting for
	// the backend. If the backend cannot be reached or refuses, the Stream
	// ends and its Err says why.
	//
	// A zero after follows output from about the present; no history is
	// read. A non-zero after must be the Position of an earlier Stream for
	// the same Target; the new Stream continues after it.
	//
	// The Stream ends when ctx does.
	Open(ctx context.Context, target Target, after time.Time) Stream
}

// Stream is one connection to an actor's output.
type Stream interface {
	// Records delivers the actor's records in the order the worker wrote
	// them. It is closed when the Stream ends.
	Records() <-chan Record
	// Err says why the Stream ended. It is valid once Records is closed. It
	// is nil after Close, and after ctx ended.
	Err() error
	// Position is the host timestamp of the last line read, from this actor
	// or another. Pass it to Open to continue. It is zero when no line was
	// read.
	Position() time.Time
	// Dropped is the number of lines discarded because they were longer than
	// the Stream accepts.
	Dropped() int64
	// Close stops reading from the backend. Records that were already read
	// are still delivered, and then Records is closed. Close does not wait
	// for that.
	Close()
}

var (
	// ErrNotPermitted means the deployment has not given ax-server access to
	// the target's worker logs. A retry does not help.
	ErrNotPermitted = errors.New("tasklogs: access to the worker's logs is not granted")
	// ErrWorkerGone means the target's worker no longer exists.
	ErrWorkerGone = errors.New("tasklogs: worker not found")
)
