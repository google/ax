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
// current kubeconfig context. The first message creates an execution, and each
// later message continues it with SubmitInputs; after each, it follows the
// execution with StreamExecution and prints the agent's text as steps are
// added.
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

// chat is a conversation with one agent, held in one execution.
type chat struct {
	client   v1alpha1.AgentServiceClient
	atespace string
	agent    string
	// executionID is the conversation's execution, once the first message created it.
	executionID string
	// seen is the number of the execution's steps already printed.
	seen int
}

// send adds msg to the conversation and prints the agent's text as its steps
// are added. The first message creates the execution; later ones continue it.
func (c *chat) send(ctx context.Context, msg string) error {
	user := &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: msg}}},
	}}}
	if c.executionID == "" {
		created, err := c.client.CreateExecution(ctx, &v1alpha1.CreateExecutionRequest{
			Agent: &v1alpha1.AgentRef{Name: c.agent, Atespace: c.atespace},
			Steps: []*v1alpha1.Step{user},
		})
		if err != nil {
			return err
		}
		c.executionID = created.GetId()
	} else if _, err := c.client.SubmitInputs(ctx, &v1alpha1.SubmitInputsRequest{
		Atespace: c.atespace,
		Id:       c.executionID,
		Steps:    []*v1alpha1.Step{user},
	}); err != nil {
		return err
	}

	// Follow the execution until it stops, printing the agent's text as steps
	// are added.
	stream, err := c.client.StreamExecution(ctx, &v1alpha1.StreamExecutionRequest{
		Atespace:   c.atespace,
		Id:         c.executionID,
		StepOffset: int32(c.seen),
	})
	if err != nil {
		return err
	}
	var execution *v1alpha1.Execution
	for {
		next, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		execution = next
		for _, step := range execution.GetSteps() {
			for _, ct := range step.GetModelOutput().GetContent() {
				fmt.Print(ct.GetText())
			}
		}
		c.seen += len(execution.GetSteps())
	}
	fmt.Println()
	switch execution.GetState() {
	case v1alpha1.ExecutionState_EXECUTION_STATE_COMPLETED:
		return nil
	case v1alpha1.ExecutionState_EXECUTION_STATE_FAILED:
		// A failed execution cannot be continued; the next message starts over.
		c.executionID, c.seen = "", 0
		return fmt.Errorf("execution failed, starting a new conversation: %s", execution.GetError())
	default:
		return fmt.Errorf("execution %s stopped: %s", c.executionID, execution.GetState())
	}
}
