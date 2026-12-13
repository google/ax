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

// Command agent chats with the default agent over AgentService.
//
// It reaches ax-server the way the ax CLI does, through the port-forward of the
// current kubeconfig context. It creates a session, and each message is sent
// to that session; after each Send, it follows the
// session with StreamEvents and prints the agent's text events until the
// session is idle again.
//
// The default agent needs only the API key, in a Secret of the atespace:
//
//	kubectl create secret generic gemini-api-secret \
//	  --from-literal=GEMINI_API_KEY="$GEMINI_API_KEY"
//	go run ./examples/agent
//
// Type a message and press Enter; an empty line or EOF (Ctrl-D) quits.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/google/ax/client"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

func main() {
	var (
		atespace  = flag.String("atespace", "default", "atespace of the session")
		agent     = flag.String("agent", "", "agent harness to run (agy, claude, or codex; default: agy)")
		gateway   = flag.String("gateway", "", "optional Gateway name for the session")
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

	createReq := &v1alpha1.CreateSessionRequest{Atespace: *atespace, Agent: *agent}
	if *gateway != "" {
		createReq.Gateway = &v1alpha1.GatewayRef{Name: *gateway}
	}
	session, err := agents.CreateSession(ctx, createReq)
	if err != nil {
		log.Fatalf("creating session: %v", err)
	}
	defer func() {
		delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if _, err := agents.DeleteSession(delCtx, &v1alpha1.DeleteSessionRequest{
			Atespace:  *atespace,
			SessionId: session.GetId(),
		}); err != nil {
			log.Printf("deleting session %s: %v", session.GetId(), err)
		}
	}()
	in := bufio.NewScanner(os.Stdin)
	c := &chat{
		client:    agents,
		atespace:  *atespace,
		sessionID: session.GetId(),
	}
	for {
		fmt.Print("> ")
		if !in.Scan() {
			break
		}
		msg := strings.TrimSpace(in.Text())
		if msg == "" {
			break
		}
		if err := c.send(ctx, msg); err != nil {
			log.Printf("error: %v", err)
		}
		if ctx.Err() != nil {
			break
		}
	}
	if err := in.Err(); err != nil {
		log.Fatal(err)
	}
}

// chat is a conversation with the default agent, held in one session.
type chat struct {
	client   v1alpha1.AgentServiceClient
	atespace string
	// sessionID is the conversation's session.
	sessionID string
	// seq is the seq of the last event of the session already handled.
	seq int64
}

// send sends msg to the session and prints the agent's text as its events
// are published.
func (c *chat) send(ctx context.Context, msg string) error {
	_, err := c.client.Send(ctx, &v1alpha1.SendRequest{
		Atespace:  c.atespace,
		SessionId: c.sessionID,
		Input:     &v1alpha1.InputEvent{Text: msg},
	})
	if err != nil {
		return err
	}

	// Follow the session until it is idle again. The stream itself goes on
	// until the session is deleted, so stop it then.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.client.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{
		Atespace:  c.atespace,
		SessionId: c.sessionID,
		SinceSeq:  c.seq,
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
		c.seq = ev.GetSeq()
		switch t := ev.GetType().(type) {
		case *v1alpha1.Event_Output:
			fmt.Print(t.Output.GetText())
		case *v1alpha1.Event_ToolUse:
			fmt.Fprintf(os.Stderr, "\n[tool] %s: %s\n", t.ToolUse.GetTool(), t.ToolUse.GetText())
		case *v1alpha1.Event_PermissionRequest:
			req := t.PermissionRequest.GetRequest()
			fmt.Fprintf(os.Stderr, "[approve] %s: %s\n", req.GetTool(), req.GetTitle())
			if _, err := c.client.AnswerPermission(ctx, &v1alpha1.AnswerPermissionRequest{
				Atespace:  c.atespace,
				SessionId: c.sessionID,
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
