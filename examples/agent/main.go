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

// Command agent sends a prompt to the default agent using the Go GenAI
// Interactions SDK (google.golang.org/genai/interactions).
//
// It reaches ax-server the way the ax CLI does, through the port-forward of the
// current kubeconfig context. It streams the interaction's SSE events, prints
// tool calls and model output, and deletes the interaction (along with its
// backing Task) on exit.
//
// The default agent needs only the API key, in a labeled Secret in the default namespace:
//
//	kubectl create secret generic gemini-api-secret \
//	  --from-literal=GEMINI_API_KEY="$GEMINI_API_KEY"
//	kubectl label secret gemini-api-secret ax.io/credential=true
//	go run ./examples/agent -prompt "List the files in /workspace"
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/google/ax/client"
	"google.golang.org/genai/interactions"
	"google.golang.org/genai/interactions/models/apierrors"
	models "google.golang.org/genai/interactions/models/interactions"
	"google.golang.org/genai/interactions/models/operations"
	"google.golang.org/genai/interactions/retry"
)

const defaultPrompt = `Create a Node.js script /workspace/fib.js that prints the first 10 Fibonacci
numbers (comma-separated), add a unit test in /workspace/fib.test.js using
node:test, and run the tests with node --test.`

func main() {
	var (
		agent     = flag.String("agent", "agy", "agent harness to run (agy, claude, or codex)")
		model     = flag.String("model", "", "model ID (default: agent's choice)")
		cpu       = flag.String("cpu", "", "sandbox CPU limit (default: 2)")
		memory    = flag.String("memory", "", "sandbox memory limit (default: 4Gi)")
		gateway   = flag.String("gateway", "", "optional Gateway name for the conversation")
		prompt    = flag.String("prompt", defaultPrompt, "prompt to send to the agent")
		kubeCtx   = flag.String("context", "", "kubeconfig context (default: current context)")
		serverURL = flag.String("server", "", "ax-server address, such as http://127.0.0.1:8080, instead of a port-forward")
	)
	flag.Parse()
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	baseURL, err := client.ServerURL(ctx, client.Options{ServerURL: *serverURL, Context: *kubeCtx, FromEnv: true})
	if err != nil {
		log.Fatalf("connecting to ax-server: %v", err)
	}

	// Use the interactions package directly so no API key is required or read
	// from the local environment; the cluster Gateway injects model credentials.
	sdk := interactions.New(
		interactions.WithServerURL(strings.TrimRight(baseURL, "/")),
		interactions.WithAPIVersion("v1beta"),
	)

	req := models.CreateAgentInteraction{
		Agent:  models.AgentOption(*agent),
		Input:  interactions.Pointer(models.NewInteractionsInput(*prompt)),
		Stream: interactions.Bool(true),
	}
	if *model != "" || *gateway != "" || *cpu != "" || *memory != "" {
		props := map[string]any{}
		if *model != "" {
			props["model"] = *model
		}
		if *gateway != "" {
			props["gateway"] = map[string]string{"name": *gateway}
		}
		if *cpu != "" || *memory != "" {
			limits := map[string]string{}
			if *cpu != "" {
				limits["cpu"] = *cpu
			}
			if *memory != "" {
				limits["memory"] = *memory
			}
			props["resources"] = map[string]any{"limits": limits}
		}
		req.AgentConfig = interactions.Pointer(models.NewCreateAgentInteractionAgentConfig(
			models.DynamicAgentConfig{AdditionalProperties: props},
		))
	}

	id, err := runInteraction(ctx, sdk.Interactions, req)
	if id != "" {
		delCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if derr := deleteInteraction(delCtx, sdk.Interactions, id); derr != nil {
			log.Printf("deleting interaction %s: %v", id, derr)
		}
		cancel()
	}
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func runInteraction(ctx context.Context, ic *interactions.Interactions, req models.CreateAgentInteraction) (string, error) {
	res, err := ic.Create(
		ctx,
		operations.CreateInteractionRequest{
			Body: operations.NewCreateInteractionRequestBody(req),
		},
		// Avoid retrying non-idempotent Task creation on transient 409/5xx errors.
		operations.WithRetries(retry.Config{Strategy: "none"}),
	)
	if err != nil {
		return "", err
	}
	stream := res.InteractionSSEStreamEvent
	if stream == nil {
		return "", errors.New("server did not return an event stream")
	}
	defer func() { _ = stream.Close() }()

	var (
		id      string
		lastErr string
		status  models.InteractionSseEventInteractionStatus
	)
	for stream.Next() {
		ev := stream.Value()
		if ev == nil {
			continue
		}
		if created := ev.GetDataInteractionCreated(); created != nil {
			id = created.Interaction.ID
		} else if start := ev.GetDataStepStart(); start != nil {
			if call := start.GetStepFunctionCall(); call != nil {
				summary, _ := call.Arguments["summary"].(string)
				fmt.Fprintf(os.Stderr, "\n[tool] %s: %s\n", call.Name, summary)
			}
		} else if delta := ev.GetDataStepDelta(); delta != nil {
			if text := delta.GetDeltaText(); text != nil {
				fmt.Print(text.Text)
			}
		} else if errEv := ev.GetDataError(); errEv != nil {
			if msg := errEv.GetError().GetMessage(); msg != nil {
				lastErr = *msg
			}
		} else if done := ev.GetDataInteractionCompleted(); done != nil {
			status = done.Interaction.Status
		}
	}
	if err := stream.Err(); err != nil {
		return id, err
	}
	fmt.Println()
	if status != models.InteractionSseEventInteractionStatusCompleted {
		if lastErr != "" {
			return id, fmt.Errorf("interaction %s: %s", status, lastErr)
		}
		if status == "" {
			return id, errors.New("stream ended before interaction.completed")
		}
		return id, fmt.Errorf("interaction ended with status %q", status)
	}
	return id, nil
}

func deleteInteraction(ctx context.Context, ic *interactions.Interactions, id string) error {
	_, err := ic.Delete(ctx, operations.DeleteInteractionRequest{ID: id})
	var clientErr *apierrors.DeleteInteractionClientError
	if errors.As(err, &clientErr) && clientErr.HTTPMeta.Response != nil && clientErr.HTTPMeta.Response.StatusCode == http.StatusNotFound {
		return nil
	}
	return err
}
