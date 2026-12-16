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

package session

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/google/ax/internal/uniharness/harness"
)

// MaxHandoffBytes bounds the transcript given to an agent that takes over a
// session. Agents may receive the prompt as a command-line argument, which
// Linux limits to 128 KiB, so the transcript stays well below that.
const MaxHandoffBytes = 64 << 10

// agentSwitch is a validated request to move a session to another agent.
type agentSwitch struct {
	h     harness.Harness
	model string
}

// handoffPrompt returns the prompt for the first input an agent handles
// after taking over a session: the session's conversation so far, taken from
// its event log, followed by the input. Without earlier inputs in the log it
// returns the input unchanged.
func handoffPrompt(events []StreamEvent, input string) string {
	t := transcript(events, MaxHandoffBytes)
	if t == "" {
		return input
	}
	return "You are taking over a conversation the user had with another coding agent in this working directory. " +
		"The transcript so far is below. Changes made through tools are already on disk. " +
		"Use the transcript as context, do not repeat work that is done, and answer the user's next message.\n\n" +
		"<transcript>\n" + t + "</transcript>\n\n" +
		"The user's next message:\n\n" + input
}

// transcript renders the inputs in events as text, oldest first: each
// input, the tools the agent used and its answer. When the result would
// exceed max bytes, the oldest inputs are left out.
func transcript(events []StreamEvent, max int) string {
	var turns []string
	var b, text strings.Builder
	var agent string
	open := false
	flush := func() {
		if open {
			turns = append(turns, b.String())
		}
		b.Reset()
		text.Reset()
		agent = ""
		open = false
	}
	for _, e := range events {
		switch {
		case e.Type == EventStatus && e.Status == string(StatusRunning) && e.Compaction:
			flush() // a compaction is not part of the conversation
		case e.Type == EventStatus && e.Status == string(StatusRunning):
			flush()
			open = true
			agent = e.Agent
		case !open:
			// Events of an input whose start is no longer retained.
		case e.Type == EventInput:
			fmt.Fprintf(&b, "User: %s\n\n", e.Text)
			if agent != "" {
				fmt.Fprintf(&b, "Assistant (%s):\n", agent)
			} else {
				b.WriteString("Assistant:\n")
			}
		case e.Type == harness.EventToolUse:
			fmt.Fprintf(&b, "[tool %s]\n", clip(strings.TrimSpace(e.Tool+" "+e.Text), 200))
		case e.Type == harness.EventText:
			text.WriteString(e.Text)
		case e.Type == EventStatus && e.Status == string(StatusIdle):
			if out := strings.TrimSpace(text.String()); out != "" {
				b.WriteString(out + "\n")
			}
			switch e.Error {
			case "":
			case "canceled":
				b.WriteString("[canceled by the user]\n")
			default:
				fmt.Fprintf(&b, "[failed: %s]\n", clip(e.Error, 200))
			}
			b.WriteString("\n")
			flush()
		}
	}
	flush()

	// Keep the most recent inputs that fit.
	size, first := 0, len(turns)
	for first > 0 && size+len(turns[first-1]) <= max {
		first--
		size += len(turns[first])
	}
	if first == len(turns) && len(turns) > 0 {
		// The last input alone is too long: keep its end.
		last := turns[len(turns)-1]
		cut := len(last) - max
		for cut < len(last) && !utf8.RuneStart(last[cut]) {
			cut++
		}
		return "[earlier conversation omitted]\n\n" + last[cut:]
	}
	out := strings.Join(turns[first:], "")
	if first > 0 {
		out = "[earlier conversation omitted]\n\n" + out
	}
	return out
}

// clip shortens s to at most n bytes on one line.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
