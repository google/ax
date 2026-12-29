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

package client

import (
	"context"
	"errors"
	"io"
	"iter"

	"github.com/google/ax/pkg/apis/v1alpha1"
)

// TaskLogs follows the output of a running task with AX/StreamTaskLogs and
// yields each line as ax-server sends it.
//
// The sequence ends without an error when the task stops running: it was
// suspended, it finished, or it was deleted. A stream does not wait for a
// resume; call TaskLogs again to follow the task after one. When the stream
// fails, the last pair holds a nil response and the error, which is a gRPC
// status error:
//
//   - Unimplemented: the ax-server does not serve task logs.
//   - NotFound: there is no such task.
//   - FailedPrecondition: the task is not running, or ax-server may not read
//     the logs of the worker pool that runs it.
//   - ResourceExhausted: the ax-server already serves as many log streams as
//     it allows.
//   - Aborted: the task was replaced by another with the same name.
//
// Following a task never resumes it. Leaving the loop early, or ending ctx,
// closes the stream.
//
//	for line, err := range client.TaskLogs(ctx, ax, "default", "demo") {
//		if err != nil {
//			return err
//		}
//		fmt.Println(line.GetLine())
//	}
func TaskLogs(ctx context.Context, ax v1alpha1.AXClient, atespace, name string) iter.Seq2[*v1alpha1.StreamTaskLogsResponse, error] {
	return func(yield func(*v1alpha1.StreamTaskLogsResponse, error) bool) {
		// Cancelling ends the RPC when the caller leaves the loop.
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		stream, err := ax.StreamTaskLogs(ctx, &v1alpha1.StreamTaskLogsRequest{Atespace: atespace, Name: name})
		if err != nil {
			yield(nil, err)
			return
		}
		for {
			line, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(line, nil) {
				return
			}
		}
	}
}
