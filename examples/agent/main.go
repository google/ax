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

// Command agent chats with an Agent over InteractionsService.
//
// It reaches ax-server the way the ax CLI does, through the port-forward of
// the current kubeconfig context, and streams each interaction. Interactions
// are stateless, so it keeps the conversation and sends it with every new
// message.
//
//	kubectl create secret generic gemini-api-secret \
//	  --from-literal=GEMINI_API_KEY="$GEMINI_API_KEY"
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
		agent     = flag.String("agent", "test-agent", "name of the Agent")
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
	interactions := v1alpha1.NewInteractionsServiceClient(conn)

	c := &chat{client: interactions, atespace: *atespace, agent: *agent}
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

// chat is a conversation with one agent.
type chat struct {
	client   v1alpha1.InteractionsServiceClient
	atespace string
	agent    string
	// history is every step so far: user inputs and the agent's steps,
	// including thoughts, whose signatures the model needs to continue.
	history []*v1alpha1.Step
}

// send runs one interaction with msg as the new user input, printing the
// agent's text as it arrives. The conversation is kept only if the
// interaction completes.
func (c *chat) send(ctx context.Context, msg string) error {
	user := &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{
		Content: []*v1alpha1.Content{text(msg)},
	}}}
	inputs := append(append([]*v1alpha1.Step(nil), c.history...), user)

	stream, err := c.client.StreamInteraction(ctx, &v1alpha1.StreamInteractionRequest{
		Request: &v1alpha1.CreateInteractionRequest{
			Atespace: c.atespace,
			Agent:    c.agent,
			Inputs:   inputs,
		},
	})
	if err != nil {
		return err
	}
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("stream ended before the interaction completed")
		}
		if err != nil {
			return err
		}
		switch e := ev.GetEventType().(type) {
		case *v1alpha1.InteractionEvent_InteractionCompleted:
			ix := e.InteractionCompleted.GetInteraction()
			for _, step := range ix.GetSteps() {
				for _, ct := range step.GetModelOutput().GetContent() {
					fmt.Print(ct.GetText().GetText())
				}
			}
			fmt.Println()
			if ix.GetStatus() != v1alpha1.InteractionStatus_INTERACTION_STATUS_COMPLETED {
				if ierr := ix.GetError(); ierr != nil {
					return fmt.Errorf("interaction %s: %s: %s: %s", ix.GetId(), ix.GetStatus(), ierr.GetCode(), ierr.GetMessage())
				}
				return fmt.Errorf("interaction %s: %s", ix.GetId(), ix.GetStatus())
			}
			c.history = append(inputs, ix.GetSteps()...)
			return nil
		case *v1alpha1.InteractionEvent_Error:
			return fmt.Errorf("%s: %s", e.Error.GetError().GetCode(), e.Error.GetError().GetMessage())
		}
	}
}

func text(s string) *v1alpha1.Content {
	return &v1alpha1.Content{Type: &v1alpha1.Content_Text{Text: &v1alpha1.TextContent{Text: s}}}
}
