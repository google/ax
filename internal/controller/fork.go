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

package controller

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/google/ax/pkg/apis/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ForkTagName returns a deterministic RFC 1123 Substrate Tag name keyed off
// the source task's UID and snapshot generation:
//
//	ax-fsnap-<16hex(sha256(sourceTaskUID))>-g<generation>
//
// Multiple forks created against the same suspended generation of a source task
// share a single Substrate Tag. Maximum length is 38 characters (for int32),
// well within the 63-character RFC 1123 label limit.
func ForkTagName(sourceTaskUID string, generation int32) string {
	sum := sha256.Sum256([]byte(sourceTaskUID))
	return fmt.Sprintf("ax-fsnap-%x-g%d", sum[:8], generation)
}

// EnsureForkTag ensures a completed Substrate snapshot Tag named tagName exists
// for sourceActorName. If a COMPLETED tag already exists it is reused; if an
// incomplete tag was stranded (e.g. in PENDING state), it is deleted and
// recreated. Callers must hold the exclusive "fork-tag" lock for tagName.
func (m *TaskManager) EnsureForkTag(ctx context.Context, atespace, sourceActorName, tagName string) error {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	existing, err := m.client.GetTag(ctx, atespace, tagName)
	if err != nil && status.Code(err) != codes.NotFound {
		return fmt.Errorf("checking fork tag %s/%s: %w", atespace, tagName, err)
	}
	if err == nil {
		if isTagCompleted(existing) {
			return nil
		}
		if delErr := m.client.DeleteTag(ctx, atespace, tagName); delErr != nil {
			return fmt.Errorf("deleting incomplete fork tag %s/%s: %w", atespace, tagName, delErr)
		}
	}

	if _, err := m.client.CreateTag(ctx, atespace, tagName, sourceActorName); err != nil {
		if status.Code(err) == codes.AlreadyExists {
			// A stranded tag appeared between GetTag and CreateTag; reuse if
			// completed, otherwise delete and retry once.
			if tag, getErr := m.client.GetTag(ctx, atespace, tagName); getErr == nil && isTagCompleted(tag) {
				return nil
			}
			if delErr := m.client.DeleteTag(ctx, atespace, tagName); delErr != nil {
				return fmt.Errorf("deleting incomplete fork tag %s/%s: %w", atespace, tagName, delErr)
			}
			if _, err = m.client.CreateTag(ctx, atespace, tagName, sourceActorName); err == nil {
				return nil
			}
		}
		return fmt.Errorf("creating fork tag %s/%s from actor %q: %w", atespace, tagName, sourceActorName, err)
	}
	return nil
}

// DeleteForkTag removes a Substrate snapshot Tag created for forked tasks.
// Deleting a missing Tag is not an error.
func (m *TaskManager) DeleteForkTag(ctx context.Context, atespace, tagName string) error {
	if atespace == "" {
		atespace = v1alpha1.DefaultAtespace
	}
	if tagName == "" {
		return nil
	}
	return m.client.DeleteTag(ctx, atespace, tagName)
}
