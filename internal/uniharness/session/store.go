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
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/google/ax/internal/uniharness/harness"
)

// store persists sessions on disk, one directory per session:
//
//	<dir>/<session id>/session.json   configuration and state
//	<dir>/<session id>/events.jsonl   the event log, one event per line
//
// Directories are created with mode 0700 and files with 0600, since a
// session's env and MCP configuration may contain secrets.
//
// TODO(security): secrets in env and mcp_servers are stored in plain text,
// protected only by file permissions. Use the OS keychain or a secret
// manager for deployments that need more.
type store struct {
	dir string
}

// persisted is the on-disk form of a session.
type persisted struct {
	ID             string                       `json:"id"`
	Agent          string                       `json:"agent"`
	WorkDir        string                       `json:"workdir"`
	Model          string                       `json:"model,omitempty"`
	PermissionMode harness.PermissionMode       `json:"permission_mode"`
	MCPServers     map[string]harness.MCPServer `json:"mcp_servers,omitempty"`
	Env            map[string]string            `json:"env,omitempty"`
	NativeID       string                       `json:"native_session_id,omitempty"`
	Handoff        bool                         `json:"handoff,omitempty"`
	Running        bool                         `json:"running,omitempty"`
	CreatedAt      time.Time                    `json:"created_at"`
	UpdatedAt      time.Time                    `json:"updated_at"`
}

func newStore(dir string) (*store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &store{dir: dir}, nil
}

// sessionDir returns the directory of a session. ids are validated (validID)
// before they reach the store, so they cannot contain path separators or
// start with a dot.
func (st *store) sessionDir(id string) string { return filepath.Join(st.dir, id) }

// save writes session.json atomically.
func (st *store) save(p persisted) error {
	dir := st.sessionDir(p.ID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-*.json") // mode 0600
	if err != nil {
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, "session.json"))
}

// openEvents opens a session's event log for appending.
func (st *store) openEvents(id string) (*os.File, error) {
	if err := os.MkdirAll(st.sessionDir(id), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(filepath.Join(st.sessionDir(id), "events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

// remove deletes a session's directory.
func (st *store) remove(id string) error {
	if !validID(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	return os.RemoveAll(st.sessionDir(id))
}

// loaded is a session read back from disk.
type loaded struct {
	persisted
	events []StreamEvent // the last maxEvents events
	seq    int64         // highest event seq in the log
}

// loadAll reads every session in the store. Unreadable sessions are
// reported through warn and skipped; their files are left in place.
func (st *store) loadAll(maxEvents int, warn func(id string, err error)) []loaded {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		warn("", err)
		return nil
	}
	var out []loaded
	for _, e := range entries {
		id := e.Name()
		if !e.IsDir() || !validID(id) {
			continue
		}
		l, err := st.load(id, maxEvents)
		if err != nil {
			warn(id, err)
			continue
		}
		out = append(out, l)
	}
	return out
}

func (st *store) load(id string, maxEvents int) (loaded, error) {
	var l loaded
	data, err := os.ReadFile(filepath.Join(st.sessionDir(id), "session.json"))
	if err != nil {
		return l, err
	}
	if err := json.Unmarshal(data, &l.persisted); err != nil {
		return l, fmt.Errorf("session.json: %w", err)
	}
	if l.ID != id {
		return l, fmt.Errorf("session.json has id %q", l.ID)
	}
	f, err := os.Open(filepath.Join(st.sessionDir(id), "events.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return l, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 32<<20)
	for sc.Scan() {
		var ev StreamEvent
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue // a torn last line after a crash
		}
		if ev.Seq > l.seq {
			l.seq = ev.Seq
		}
		l.events = append(l.events, ev)
		if len(l.events) > maxEvents {
			l.events = l.events[len(l.events)-maxEvents:]
		}
	}
	return l, sc.Err()
}
