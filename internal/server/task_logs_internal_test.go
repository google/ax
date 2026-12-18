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
	"testing"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// TestUntraced checks that a call made while a stream polls adds no span to
// the trace of the stream's caller.
func TestUntraced(t *testing.T) {
	spans := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.AlwaysSample())), sdktrace.WithSpanProcessor(spans))
	tracer := tp.Tracer("test")

	ctx, rpc := tracer.Start(context.Background(), "StreamTaskLogs")
	_, admission := tracer.Start(ctx, "GetActor at admission")
	admission.End()
	_, poll := tracer.Start(untraced(ctx), "GetActor in a poll")
	poll.End()
	rpc.End()

	if poll.SpanContext().IsSampled() {
		t.Error("the poll's span is sampled, so Substrate would record it too")
	}
	if got, want := poll.SpanContext().TraceID(), rpc.SpanContext().TraceID(); got != want {
		t.Errorf("the poll has trace ID %s, want the caller's %s", got, want)
	}
	for _, span := range spans.Ended() {
		if span.Name() == "GetActor in a poll" {
			t.Error("the poll recorded a span")
		}
	}
	if got := len(spans.Ended()); got != 2 {
		t.Errorf("recorded %d spans, want the RPC and its admission call", got)
	}

	if plain := context.Background(); untraced(plain) != plain {
		t.Error("untraced changed a context that has no sampled span")
	}
}
