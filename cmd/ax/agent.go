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

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/protobuf/encoding/protojson"
)

func printAgentRow(w io.Writer, a *v1alpha1.Agent) {
	spec := a.GetSpec()
	gateway := spec.GetGateway().GetName()
	if gateway == "" {
		gateway = "<none>"
	}
	workspace := spec.GetWorkspace().GetName()
	if workspace == "" {
		workspace = "<none>"
	}
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
		a.GetMetadata().GetName(),
		a.GetMetadata().GetAtespace(),
		spec.GetDisplayName(),
		workspace,
		spec.GetModel().GetName(),
		gateway,
	)
}

func describeAgent(out io.Writer, a *v1alpha1.Agent) {
	meta := a.GetMetadata()
	spec := a.GetSpec()

	fmt.Fprintf(out, "Name:         %s\n", meta.GetName())
	fmt.Fprintf(out, "Atespace:     %s\n", meta.GetAtespace())
	if uid := meta.GetUid(); uid != "" {
		fmt.Fprintf(out, "UID:          %s\n", uid)
	}
	if name := spec.GetDisplayName(); name != "" {
		fmt.Fprintf(out, "Display Name: %s\n", name)
	}
	if desc := spec.GetDescription(); desc != "" {
		fmt.Fprintf(out, "Description:  %s\n", desc)
	}
	if proto := spec.GetProtocol(); proto != "" {
		fmt.Fprintf(out, "Protocol:     %s\n", proto)
	}
	if ref := spec.GetWorkspace(); ref != nil {
		path := ref.GetPath()
		if path == "" {
			path = v1alpha1.DefaultWorkspacePath
		}
		fmt.Fprintf(out, "Workspace:    %s  path=%s\n", ref.GetName(), path)
	}
	if ref := spec.GetModel(); ref != nil {
		fmt.Fprintf(out, "Model:        %s\n", ref.GetName())
	}
	if gw := spec.GetGateway().GetName(); gw != "" {
		fmt.Fprintf(out, "Gateway:      %s\n", gw)
	}
	if p := spec.GetProfile(); p != nil {
		if p.GetImage() != "" {
			fmt.Fprintf(out, "Image:        %s\n", p.GetImage())
		}
		if p.GetAteTemplate().GetName() != "" {
			fmt.Fprintf(out, "ATE Template: %s\n", p.GetAteTemplate().GetName())
		}
		if sec := p.GetSecurity(); sec != nil {
			fmt.Fprintf(out, "Security:     dropAllCapabilities=%v runAsNonRoot=%v\n", sec.GetDropAllCapabilities(), sec.GetRunAsNonRoot())
		}
		for _, iv := range p.GetImageVolumes() {
			fmt.Fprintf(out, "Image Volume: %s -> %s (%s)\n", iv.GetName(), iv.GetMountPath(), iv.GetImage())
		}
	}
	if len(spec.GetCommands()) > 0 {
		fmt.Fprintf(out, "Commands:     %s\n", strings.Join(spec.GetCommands(), " "))
	}
	if lim := spec.GetLimits(); lim != nil {
		fmt.Fprintf(out, "Limits:       maxTurns=%d activeDeadlineSeconds=%d\n", lim.GetMaxTurns(), lim.GetActiveDeadlineSeconds())
	}
	if spec.GetAutoSuspend() {
		fmt.Fprintf(out, "Auto Suspend: true\n")
	}
	if len(spec.GetSubAgents()) > 0 {
		names := make([]string, 0, len(spec.GetSubAgents()))
		for _, sa := range spec.GetSubAgents() {
			names = append(names, sa.GetName())
		}
		fmt.Fprintf(out, "Sub-Agents:   %s\n", strings.Join(names, ", "))
	}
}

const sendUsage = `Usage: ax send <agent-name> [flags] <prompt...>

Flags:
  --session <uuid>     Continue an existing session
  --suspend            Suspend the backing sandbox Task after this turn finishes
  --no-wait            Return immediately after Send without streaming events
  --json               Print the final Session object as JSON
  --timeout <dur>      Maximum time to wait for the turn (default: 10m)`

func runSend(serverURL, atespace string, args []string) error {
	var (
		sessionID string
		suspend   bool
		noWait    bool
		asJSON    bool
		timeout   = 10 * time.Minute
		pos       []string
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		switch {
		case arg == "-h" || arg == "--help":
			fmt.Println(sendUsage)
			return nil
		case arg == "--session" || arg == "-s":
			if i+1 >= len(args) {
				return fmt.Errorf("--session requires a UUID")
			}
			i++
			sessionID = args[i]
		case strings.HasPrefix(arg, "--session="):
			sessionID = strings.TrimPrefix(arg, "--session=")
		case arg == "--suspend":
			suspend = true
		case arg == "--no-wait":
			noWait = true
		case arg == "--json":
			asJSON = true
		case arg == "--timeout":
			if i+1 >= len(args) {
				return fmt.Errorf("--timeout requires a duration")
			}
			i++
			d, err := time.ParseDuration(args[i])
			if err != nil {
				return fmt.Errorf("invalid --timeout %q: %w", args[i], err)
			}
			timeout = d
		case strings.HasPrefix(arg, "--timeout="):
			d, err := time.ParseDuration(strings.TrimPrefix(arg, "--timeout="))
			if err != nil {
				return fmt.Errorf("invalid --timeout: %w", err)
			}
			timeout = d
		default:
			pos = append(pos, arg)
		}
	}
	if len(pos) < 2 {
		return fmt.Errorf("%s", sendUsage)
	}
	agentName := pos[0]
	prompt := strings.Join(pos[1:], " ")

	_, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	agentClient := v1alpha1.NewAgentServiceClient(conn)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	sess, err := agentClient.Send(ctx, &v1alpha1.SendRequest{
		Agent:            &v1alpha1.AgentRef{Name: agentName, Atespace: atespace},
		SessionId:        sessionID,
		Input:            &v1alpha1.InputEvent{Text: prompt},
		PermissionMode:   v1alpha1.PermissionMode_PERMISSION_MODE_BYPASS,
		SuspendAfterTurn: suspend,
	})
	if err != nil {
		return fmt.Errorf("sending prompt to agent %q: %w", agentName, err)
	}

	if noWait {
		if asJSON {
			b, _ := protojson.MarshalOptions{Indent: "  "}.Marshal(sess)
			fmt.Println(string(b))
		} else {
			fmt.Fprintf(os.Stdout, "session=%s status=%s", sess.GetId(), sess.GetStatus())
			if sess.GetTaskName() != "" {
				fmt.Fprintf(os.Stdout, " task=%s", sess.GetTaskName())
			}
			fmt.Fprintln(os.Stdout)
		}
		return nil
	}

	if !asJSON {
		fmt.Fprintf(os.Stderr, "session=%s agent=%s", sess.GetId(), agentName)
		if sess.GetTaskName() != "" {
			fmt.Fprintf(os.Stderr, " task=%s", sess.GetTaskName())
		}
		fmt.Fprintln(os.Stderr)
	}

	startTime := sess.GetLastResult().GetStartTime().AsTime()
	stream, err := agentClient.StreamEvents(ctx, &v1alpha1.StreamEventsRequest{
		Atespace:  atespace,
		SessionId: sess.GetId(),
	})
	if err != nil {
		return fmt.Errorf("streaming session events: %w", err)
	}

	inCurrentTurn := false
	var turnErr string
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("reading event stream: %w", err)
		}
		if !inCurrentTurn {
			if ev.GetTime() != nil && !ev.GetTime().AsTime().Before(startTime) {
				inCurrentTurn = true
			} else {
				continue
			}
		}
		switch t := ev.GetType().(type) {
		case *v1alpha1.Event_Thinking:
			if !asJSON {
				fmt.Fprintf(os.Stderr, "[thinking] %s\n", t.Thinking.GetText())
			}
		case *v1alpha1.Event_ToolUse:
			if !asJSON {
				fmt.Fprintf(os.Stderr, "[tool_use] %s %s\n", t.ToolUse.GetTool(), t.ToolUse.GetText())
			}
		case *v1alpha1.Event_ToolResult:
			if !asJSON {
				fmt.Fprintf(os.Stderr, "[tool_result] %s\n", t.ToolResult.GetTool())
			}
		case *v1alpha1.Event_Output:
			if !asJSON {
				fmt.Fprint(os.Stdout, t.Output.GetText())
				if !strings.HasSuffix(t.Output.GetText(), "\n") {
					fmt.Fprintln(os.Stdout)
				}
			}
		case *v1alpha1.Event_Error:
			if !asJSON {
				fmt.Fprintf(os.Stderr, "[error] %s\n", t.Error.GetText())
			}
		case *v1alpha1.Event_Status:
			st := t.Status.GetStatus()
			switch st {
			case v1alpha1.Status_STATUS_COMPLETED:
				if !asJSON && t.Status.GetUsage() != nil {
					u := t.Status.GetUsage()
					fmt.Fprintf(os.Stderr, "[usage] input=%d output=%d cached=%d total=%d\n",
						u.GetInputTokens(), u.GetOutputTokens(), u.GetCachedTokens(), u.GetTotalTokens())
				}
				goto done
			case v1alpha1.Status_STATUS_FAILED, v1alpha1.Status_STATUS_CANCELED:
				turnErr = t.Status.GetError()
				if turnErr == "" {
					turnErr = st.String()
				}
				goto done
			case v1alpha1.Status_STATUS_CLOSED:
				goto done
			}
		}
	}

done:
	finalSess, getErr := agentClient.GetSession(ctx, &v1alpha1.GetSessionRequest{
		Atespace:  atespace,
		SessionId: sess.GetId(),
	})
	if asJSON {
		if getErr == nil && finalSess != nil {
			b, _ := protojson.MarshalOptions{Indent: "  "}.Marshal(finalSess)
			fmt.Println(string(b))
		} else {
			b, _ := json.MarshalIndent(map[string]any{"session_id": sess.GetId(), "error": turnErr}, "", "  ")
			fmt.Println(string(b))
		}
	}
	if turnErr != "" {
		return fmt.Errorf("agent turn failed: %s", turnErr)
	}
	return nil
}

func runGetSession(serverURL, atespace, id string) error {
	_, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	sess, err := v1alpha1.NewAgentServiceClient(conn).GetSession(ctx, &v1alpha1.GetSessionRequest{
		Atespace:  atespace,
		SessionId: id,
	})
	if err != nil {
		return fmt.Errorf("getting session %q: %w", id, err)
	}
	b, err := protojson.MarshalOptions{Indent: "  "}.Marshal(sess)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func runSuspendSession(serverURL, atespace, id string) error {
	_, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), lifecycleRPCTimeout)
	defer cancel()

	if _, err := v1alpha1.NewAgentServiceClient(conn).SuspendSession(ctx, &v1alpha1.SuspendSessionRequest{
		Atespace:  atespace,
		SessionId: id,
	}); err != nil {
		return fmt.Errorf("suspending session %q: %w", id, err)
	}
	fmt.Printf("session.ax.io/%s suspended\n", id)
	return nil
}

func runDeleteSession(serverURL, atespace, id string) error {
	_, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), lifecycleRPCTimeout)
	defer cancel()

	if _, err := v1alpha1.NewAgentServiceClient(conn).DeleteSession(ctx, &v1alpha1.DeleteSessionRequest{
		Atespace:  atespace,
		SessionId: id,
	}); err != nil {
		return fmt.Errorf("deleting session %q: %w", id, err)
	}
	fmt.Printf("session.ax.io/%s deleted\n", id)
	return nil
}
