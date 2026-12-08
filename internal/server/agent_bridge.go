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

package server

import (
	"context"
	"fmt"

	"github.com/google/ax/internal/controller"
	"github.com/google/ax/internal/runnerexec"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AgentTaskBridge implements defaultagent.TaskLifecycle by routing task
// lifecycle operations through Server's CreateTask/ResumeTask/SuspendTask/DeleteTask
// (preserving locking, store indexing, and Gateway egress fan-out) and executing
// turns via TaskManager.ExecActor.
type AgentTaskBridge struct {
	srv *Server
}

// AgentTaskLifecycle returns a bridge allowing AgentService to manage backing
// sandboxed Tasks on Agent Substrate.
func (s *Server) AgentTaskLifecycle() *AgentTaskBridge {
	return &AgentTaskBridge{srv: s}
}

// EnsureAndResumeTask ensures the backing Task exists and is resumed with its
// runner pushed and workspace ready (avoiding raw router wakeups and the
// AwaitPush 503 trap).
func (b *AgentTaskBridge) EnsureAndResumeTask(ctx context.Context, task *v1alpha1.Task) error {
	atespace := atespaceOrDefault(task.GetMetadata().GetAtespace())
	name := task.GetMetadata().GetName()

	existing, err := b.srv.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: atespace, Name: name})
	if status.Code(err) == codes.NotFound {
		existing, err = b.srv.CreateTask(ctx, &v1alpha1.CreateTaskRequest{Task: task})
		if err != nil {
			return fmt.Errorf("creating backing task %s/%s: %w", atespace, name, err)
		}
	} else if err != nil {
		return fmt.Errorf("getting backing task %s/%s: %w", atespace, name, err)
	}

	// Always resume through Server.ResumeTask when not already running & ready
	// so TaskManager pushes the Task spec to ax-runner and waits for /readyz?check=workspace.
	if existing.GetStatus().GetState() != v1alpha1.TaskState_TASK_STATE_RUNNING || !isTaskReady(existing) {
		if _, err := b.srv.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: name}); err != nil {
			return fmt.Errorf("resuming backing task %s/%s: %w", atespace, name, err)
		}
	}
	return nil
}

// SuspendTask suspends the backing Task so idle compute drops to zero.
func (b *AgentTaskBridge) SuspendTask(ctx context.Context, atespace, name string) error {
	_, err := b.srv.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{
		Atespace: atespaceOrDefault(atespace),
		Name:     name,
	})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

// DeleteTask deletes the backing Task and its Substrate actor.
func (b *AgentTaskBridge) DeleteTask(ctx context.Context, atespace, name string) error {
	_, err := b.srv.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{
		Atespace: atespaceOrDefault(atespace),
		Name:     name,
	})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

// ExecInTask invokes POST /runner/v1alpha1/exec inside the running task container.
func (b *AgentTaskBridge) ExecInTask(ctx context.Context, atespace, name string, req *runnerexec.Request, onChunk func(runnerexec.Chunk)) (*controller.ExecResult, error) {
	return b.srv.taskManager.ExecActor(ctx, atespaceOrDefault(atespace), name, req, onChunk)
}

func isTaskReady(task *v1alpha1.Task) bool {
	for _, c := range task.GetStatus().GetConditions() {
		if c.GetType() == v1alpha1.ConditionReady {
			return c.GetStatus() == "True"
		}
	}
	return false
}
