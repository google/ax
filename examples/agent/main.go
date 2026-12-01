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
// It reaches ax-server the way the ax CLI does, through the port-forward of
// the current kubeconfig context. The first message creates a run, and each
// later message continues it with SubmitInputSteps; after each, it polls the
// run and prints the agent's text as steps are added.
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
	"flag"
	"fmt"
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

// chat is a conversation with one agent, held in one run.
type chat struct {
	client   v1alpha1.AgentServiceClient
	atespace string
	agent    string
	// runID is the conversation's run, once the first message created it.
	runID string
	// seen is the number of the run's steps already printed.
	seen int
}

// send adds msg to the conversation and prints the agent's text as its steps
// are added. The first message creates the run; later ones continue it.
func (c *chat) send(ctx context.Context, msg string) error {
	user := &v1alpha1.Step{Type: &v1alpha1.Step_UserInput{UserInput: &v1alpha1.UserInputStep{
		Content: []*v1alpha1.Content{{Type: &v1alpha1.Content_Text{Text: msg}}},
	}}}
	var run *v1alpha1.Run
	var err error
	if c.runID == "" {
		run, err = c.client.CreateRun(ctx, &v1alpha1.CreateRunRequest{
			Atespace: c.atespace,
			Agent:    c.agent,
			Steps:    []*v1alpha1.Step{user},
		})
	} else {
		run, err = c.client.SubmitInputSteps(ctx, &v1alpha1.SubmitInputStepsRequest{
			Atespace: c.atespace,
			Id:       c.runID,
			Steps:    []*v1alpha1.Step{user},
		})
	}
	if err != nil {
		return err
	}
	c.runID = run.GetId()
	// Create and submit return every step; skip those already printed.
	steps := run.GetSteps()[min(c.seen, len(run.GetSteps())):]

	// Poll for the steps the agent adds until the run stops.
	for {
		for _, step := range steps {
			for _, ct := range step.GetModelOutput().GetContent() {
				fmt.Print(ct.GetText())
			}
		}
		c.seen += len(steps)
		if run.GetState() != v1alpha1.RunState_RUN_STATE_RUNNING {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
		run, err = c.client.GetRun(ctx, &v1alpha1.GetRunRequest{
			Atespace:   c.atespace,
			Id:         c.runID,
			StepOffset: int32(c.seen),
		})
		if err != nil {
			return err
		}
		steps = run.GetSteps()
	}
	fmt.Println()
	switch run.GetState() {
	case v1alpha1.RunState_RUN_STATE_COMPLETED:
		return nil
	case v1alpha1.RunState_RUN_STATE_FAILED:
		// A failed run cannot be continued; the next message starts over.
		c.runID, c.seen = "", 0
		return fmt.Errorf("run failed, starting a new conversation: %s", run.GetError())
	default:
		return fmt.Errorf("run %s stopped: %s", c.runID, run.GetState())
	}
}

// pollInterval is how often send polls a running run.
const pollInterval = 500 * time.Millisecond
