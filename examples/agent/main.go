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

// Command agent sends a prompt to the default agent over AgentService.
//
// It reaches ax-server the way the ax CLI does, through the port-forward of the
// current kubeconfig context. It creates a session, sends -prompt (auto-approving
// tool permission requests), streams events until the session is idle again, and
// deletes the session on exit.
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
	"io"
	"log"
	"os"
	"os/signal"

	"github.com/google/ax/client"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

const defaultPrompt = `Create a Node.js script /workspace/fib.js that prints the first 10 Fibonacci
numbers (comma-separated), add a unit test in /workspace/fib.test.js using
node:test, and run the tests with node --test.`

func main() {
	var (
		atespace  = flag.String("atespace", "default", "session atespace (only default is supported)")
		agent     = flag.String("agent", "", "agent harness to run (agy, claude, or codex; default: agy)")
		model     = flag.String("model", "", "model ID (default: agent's choice)")
		cpu       = flag.String("cpu", "", "session CPU limit (default: 2)")
		memory    = flag.String("memory", "", "session memory limit (default: 4Gi)")
		gateway   = flag.String("gateway", "", "optional Gateway name for the session")
		prompt    = flag.String("prompt", defaultPrompt, "prompt to send to the agent")
		kubeCtx   = flag.String("context", "", "kubeconfig context (default: current context)")
		serverURL = flag.String("server", "", "ax-server address, such as http://127.0.0.1:8080, instead of a port-forward")
	)
	flag.Parse()
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	_, conn, err := client.Dial(ctx, client.Options{ServerURL: *serverURL, Context: *kubeCtx, FromEnv: true})
	if err != nil {
		log.Fatalf("connecting to ax-server: %v", err)
	}
	defer conn.Close()
	agents := v1alpha1.NewAgentServiceClient(conn)

	createReq := &v1alpha1.CreateSessionRequest{
		Atespace: *atespace, Agent: *agent, Model: *model,
		Resources: &v1alpha1.ResourcesSpec{
			Limits: &v1alpha1.ResourceList{Cpu: *cpu, Memory: *memory},
		},
	}
	if *gateway != "" {
		createReq.Gateway = &v1alpha1.GatewayRef{Name: *gateway}
	}
	session, err := agents.CreateSession(ctx, createReq)
	if err != nil {
		log.Fatalf("creating session: %v", err)
	}
	defer func() {
		if _, err := agents.DeleteSession(context.Background(), &v1alpha1.DeleteSessionRequest{
			Atespace:  *atespace,
			SessionId: session.GetId(),
		}); err != nil {
			log.Printf("deleting session %s: %v", session.GetId(), err)
		}
	}()
	if err := send(ctx, agents, *atespace, session.GetId(), *prompt); err != nil {
		log.Printf("error: %v", err)
	}
}

// send sends msg to the session and streams events until the session is idle.
func send(ctx context.Context, client v1alpha1.AgentServiceClient, atespace, sessionID, msg string) error {
	_, err := client.SendEvents(ctx, &v1alpha1.SendEventsRequest{
		Atespace:  atespace,
		SessionId: sessionID,
		Event:     &v1alpha1.SendEventsRequest_Input{Input: &v1alpha1.InputEvent{Text: msg}},
	})
	if err != nil {
		return err
	}

	// Follow the session until it is idle again. The stream itself goes on
	// until the session is deleted, so stop it then.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{
		Atespace:  atespace,
		SessionId: sessionID,
	})
	if err != nil {
		return err
	}
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("the session was closed")
		}
		if err != nil {
			return err
		}
		switch t := ev.GetType().(type) {
		case *v1alpha1.Event_Output:
			fmt.Print(t.Output.GetText())
		case *v1alpha1.Event_ToolUse:
			fmt.Fprintf(os.Stderr, "\n[tool] %s: %s\n", t.ToolUse.GetTool(), t.ToolUse.GetText())
		case *v1alpha1.Event_PermissionRequest:
			req := t.PermissionRequest.GetRequest()
			fmt.Fprintf(os.Stderr, "[approval] %s: %s\n", req.GetTool(), req.GetTitle())
			if _, err := client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{
				Atespace:  atespace,
				SessionId: sessionID,
				Id:        req.GetId(),
				Decision:  v1alpha1.PermissionDecision_PERMISSION_DECISION_ALLOW,
			}); err != nil {
				return fmt.Errorf("answering permission %s: %w", req.GetId(), err)
			}
		case *v1alpha1.Event_State:
			if t.State.GetState() == v1alpha1.SessionState_SESSION_STATE_IDLE {
				fmt.Println()
				if msg := t.State.GetError(); msg != "" {
					return fmt.Errorf("input: %s", msg)
				}
				return nil
			}
		}
	}
}
