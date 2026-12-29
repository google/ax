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

package tasklogs

import (
	"bytes"
	"encoding/json"
	"strings"
)

// The names below are Substrate's (internal/actorlog, internal/ateattr and
// internal/ocispec at v1.1.0). A worker wraps each line of an actor's output
// in a JSON object, outside the sandbox, and puts the actor's identity in a
// label group of that object. It removes every "ate." key that the workload
// supplied, so the identity labels are the worker's own.
const (
	labelActorUID  = "ate.actor.uid"
	labelContainer = "ate.actor.container.name"
	// reservedPrefix starts each key that belongs to Substrate.
	reservedPrefix = "ate."
	// sandboxContainer labels the sandbox runtime's diagnostics.
	sandboxContainer = "_sandbox"
	// fieldIOStream says which of stdout and stderr a line came from. Only
	// the microVM worker sets it.
	fieldIOStream = "log.iostream"
	fieldMessage  = "message"
	fieldTime     = "time"
	fieldLabels   = "labels"
)

// labelGroups are the two spellings of the label group. A worker writes the
// second on GCE and the first elsewhere.
var labelGroups = [...]string{fieldLabels, "logging.googleapis.com/labels"}

// uidNeedle returns the bytes that a worker's record for uid must contain: the
// UID as a JSON string. A line without them is not decoded.
func uidNeedle(uid string) []byte {
	// The worker also uses encoding/json, so the two encodings agree.
	needle, _ := json.Marshal(uid)
	return needle
}

// parseRecord returns the container and the line of a worker's record, if the
// record is output of the actor with this UID.
//
// Only the worker's labels decide that. Each label group that names an actor
// UID must name this one, and the groups must agree on the container. A
// record that fails either check is discarded: choosing one of two identities
// could show one actor's output to the reader of another.
//
// Two kinds of record for the actor are also discarded. A record with no
// container is the worker's own lifecycle event, and "_sandbox" is the
// sandbox runtime's diagnostics. Neither is the task's output.
func parseRecord(payload []byte, uid string) (container, line string, ok bool) {
	if uid == "" {
		return "", "", false
	}
	var record map[string]json.RawMessage
	if json.Unmarshal(payload, &record) != nil {
		return "", "", false
	}

	var (
		foundUID       bool
		foundContainer bool
		// workloadLabels are the labels the workload set for itself.
		workloadLabels map[string]json.RawMessage
	)
	for _, group := range labelGroups {
		raw, present := record[group]
		if !present {
			continue
		}
		delete(record, group)
		var labels map[string]json.RawMessage
		if json.Unmarshal(raw, &labels) != nil {
			return "", "", false
		}
		for key, value := range labels {
			switch {
			case key == labelActorUID:
				var got string
				if json.Unmarshal(value, &got) != nil || got != uid {
					return "", "", false
				}
				foundUID = true
			case key == labelContainer:
				var got string
				if json.Unmarshal(value, &got) != nil || (foundContainer && got != container) {
					return "", "", false
				}
				container, foundContainer = got, true
			case strings.HasPrefix(key, reservedPrefix):
			default:
				if workloadLabels == nil {
					workloadLabels = make(map[string]json.RawMessage)
				}
				if _, taken := workloadLabels[key]; !taken {
					workloadLabels[key] = value
				}
			}
		}
	}
	if !foundUID || container == "" || container == sandboxContainer {
		return "", "", false
	}

	// What remains is the workload's. Substrate's fields are removed, so a
	// reader sees the same line from each kind of worker.
	for key := range record {
		if strings.HasPrefix(key, reservedPrefix) || key == fieldIOStream {
			delete(record, key)
		}
	}
	if len(workloadLabels) > 0 {
		encoded, err := encodeJSON(workloadLabels)
		if err != nil {
			return "", "", false
		}
		record[fieldLabels] = encoded
	}

	if text, isText := plainText(record); isText {
		return container, strings.ToValidUTF8(text, "\uFFFD"), true
	}
	encoded, err := encodeJSON(record)
	if err != nil {
		return "", "", false
	}
	return container, strings.ToValidUTF8(string(encoded), "\uFFFD"), true
}

// plainText returns the text of a record that holds nothing but a message. A
// worker writes one for each line that is not a JSON object, with the time it
// read the line. That time is not returned; Record.Timestamp is the host's.
func plainText(record map[string]json.RawMessage) (string, bool) {
	raw, present := record[fieldMessage]
	if !present {
		return "", false
	}
	for key := range record {
		if key != fieldMessage && key != fieldTime {
			return "", false
		}
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

// encodeJSON encodes fields as one line. It leaves <, > and & as they are.
func encodeJSON(fields map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
