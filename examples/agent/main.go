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

// Command agent chats with an agent over AgentService.
//
// It reaches ax-server the way the ax CLI does, through the port-forward of the
// current kubeconfig context. The first message creates a session, and each
// later message is sent to the same session; after each Send, it follows the
// session with StreamEvents and prints the agent's text events until the
// session is idle again.
//
// Without -agent, it chats with the default agent, which needs only the API
// key:
//
//	kubectl create secret generic gemini-api-secret \
//	  --from-literal=GEMINI_API_KEY="$GEMINI_API_KEY"
//	go run ./examples/agent
//
// To chat with the Agent in agent.yaml instead:
//
//	ax apply -f examples/agent/agent.yaml
//	go run ./examples/agent -agent test-agent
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

	"github.com/google/ax/client"
	"github.com/google/ax/pkg/apis/v1alpha1"
)

func main() {
	var (
		agent     = flag.String("agent", "", "name of the Agent (default: the default agent)")
		atespace  = flag.String("atespace", "default", "atespace of the Agent")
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

	c := &chat{client: agents, atespace: *atespace, agent: *agent}
	in := bufio.NewScanner(os.Stdin)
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

// chat is a conversation with one agent, held in one session.
type chat struct {
	client   v1alpha1.AgentServiceClient
	atespace string
	agent    string
	// sessionID is the conversation's session, once the first message created it.
	sessionID string
	// seq is the seq of the last event of the session already handled.
	seq int64
}

// send sends msg to the session and prints the agent's text as its events
// are published. The first message creates the session.
func (c *chat) send(ctx context.Context, msg string) error {
	session, err := c.client.Send(ctx, &v1alpha1.SendRequest{
		Agent:     &v1alpha1.AgentRef{Name: c.agent, Atespace: c.atespace},
		SessionId: c.sessionID,
		Input:     &v1alpha1.InputEvent{Text: msg},
	})
	if err != nil {
		return err
	}
	c.sessionID = session.GetId()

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
	var failure error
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
		case *v1alpha1.Event_Status:
			switch t.Status.GetStatus() {
			case v1alpha1.Status_STATUS_FAILED, v1alpha1.Status_STATUS_CANCELED:
				failure = fmt.Errorf("input %s: %s", strings.ToLower(strings.TrimPrefix(t.Status.GetStatus().String(), "STATUS_")), t.Status.GetError())
			case v1alpha1.Status_STATUS_IDLE:
				fmt.Println()
				return failure
			}
		}
	}
}
