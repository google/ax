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

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/ax/internal/interactions"
)

// record pairs a stored Interaction with the uniharness session backing it.
type record struct {
	SessionID   string                   `json:"session_id"`
	Head        bool                     `json:"head"`
	Interaction interactions.Interaction `json:"interaction"`
}

// recordStore persists interaction records atomically, one JSON file per
// canonical UUID, inside dir (mode 0700, files 0600).
type recordStore struct {
	dir string
}

func newRecordStore(dir string) (*recordStore, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, err
	}
	return &recordStore{dir: filepath.Clean(abs)}, nil
}

func (st *recordStore) path(id string) (string, error) {
	if !interactions.IsCanonicalUUID(id) {
		return "", fmt.Errorf("invalid interaction id %q", id)
	}
	p := filepath.Join(st.dir, id+".json")
	if !strings.HasPrefix(p, st.dir+string(filepath.Separator)) || filepath.Dir(p) != st.dir {
		return "", fmt.Errorf("interaction path escapes store dir")
	}
	return p, nil
}

func (st *recordStore) save(rec *record) error {
	target, err := st.path(rec.Interaction.ID)
	if err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(st.dir, ".interaction-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (st *recordStore) remove(id string) error {
	target, err := st.path(id)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (st *recordStore) loadAll(warn func(id string, err error)) []*record {
	entries, err := os.ReadDir(st.dir)
	if err != nil {
		warn("", err)
		return nil
	}
	var out []*record
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !interactions.IsCanonicalUUID(id) {
			continue
		}
		p, err := st.path(id)
		if err != nil {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			warn(id, err)
			continue
		}
		var rec record
		if err := json.Unmarshal(data, &rec); err != nil {
			warn(id, err)
			continue
		}
		if rec.Interaction.ID != id {
			warn(id, fmt.Errorf("record has mismatched id %q", rec.Interaction.ID))
			continue
		}
		out = append(out, &rec)
	}
	return out
}
