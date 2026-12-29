// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/bborbe/errors"
	"github.com/golang/glog"
)

// DefaultCursorPath is the default cursor persistence location.
// k8s mounts /data as a PVC; main.go binds CURSOR_PATH=DefaultCursorPath.
const DefaultCursorPath = "/data/cursor.json"

// CachePathFor returns the GitHub content/ETag cache path next to a cursor path
// — same directory, cache.json — so both persistence files live on the same PVC.
// RUN_ONCE restarts the process every cycle, so the caches must be persisted to
// survive it, exactly as the cursor is.
func CachePathFor(cursorPath string) string {
	return filepath.Join(filepath.Dir(cursorPath), "cache.json")
}

// Cursor is the per-repo head-SHA dedup state.
//
// Shape rationale (vs watcher/github-pr's time-based cursor):
//   - Release watcher only emits a task when master HEAD advances on a repo
//     with non-empty ## Unreleased. The relevant "last seen" is per-repo master SHA.
//   - No PR-update-time scan (no upstream "since" filter for repo head moves).
//   - Per-repo map mirrors watcher/github-build's shape.
//
// Concurrency: Poll access is serialised per watcher instance by pollMutex;
// Cursor itself is still not safe for concurrent use.
type Cursor struct {
	Repos map[string]*RepoState `json:"repos"` // key: "owner/repo"
}

// RepoState is the cursor entry per repo.
type RepoState struct {
	LastSeenMasterSHA string `json:"last_seen_master_sha"`
	// LastBuiltTag is the legacy single-tag cursor: the newest release tag the
	// poll backstop had dispatched before the dispatched-tag set replaced it.
	// It is read once to seed DispatchedTags and is no longer written. Omitted
	// when empty, so an existing cursor file loads unchanged.
	//
	// Deprecated: use DispatchedTags.
	LastBuiltTag string `json:"last_built_tag,omitempty"`
	// DispatchedTags are the tag names the poll backstop has already
	// dispatched a build for. The set — not a single newest tag — is what
	// answers "has this tag been built?", so a tag tied on the same commit or
	// cut on an older commit is dispatched when it is not in the set. Omitted
	// when empty.
	DispatchedTags []string `json:"dispatched_tags,omitempty"`
	// FloorEpoch is the committer epoch of the newest tag at the cycle that
	// seeded DispatchedTags (see BackstopCursor.FloorEpoch). Zero on a cursor
	// not seeded yet — cold, legacy, or from before the floor existed — and
	// the next cycle seeds it: every page tag older than the newest is
	// recorded as dispatched and the floor is set. Omitted when zero.
	FloorEpoch int64 `json:"floor_epoch,omitempty"`
	// NoReleasableSHA is the head SHA whose commit range held nothing to
	// release. While the head stays there the range is not read again. It is
	// separate from LastSeenMasterSHA, which means "a task was published". A
	// range that could not be read is never recorded, so it is retried.
	NoReleasableSHA string `json:"no_releasable_sha,omitempty"`
	// PendingSHA is the head SHA of a CreateTaskCommand that was published but
	// whose task file is not yet known to exist. While it is set,
	// LastSeenMasterSHA is NOT advanced, so the repo is re-emitted on the next
	// poll instead of being skipped as sha-unchanged. Cleared when the
	// create-task result arrives (record-after-success).
	PendingSHA string `json:"pending_sha,omitempty"`
	// PendingRequestID is the CQRS request id of the published
	// CreateTaskCommand; the result topic's result for this id tells the
	// watcher whether the task file exists.
	PendingRequestID string `json:"pending_request_id,omitempty"`
}

// LoadCursor reads cursor state from path.
// Missing file → fresh empty cursor (cold start is valid).
// Corrupt file → error (caller should refuse to proceed; mirrors github-build policy).
//
// Reference: watcher/github-pr/pkg/cursor.go LoadCursor (time-based variant),
// watcher/github-build/pkg/cursor.go LoadCursor (per-repo state-machine variant).
func LoadCursor(ctx context.Context, path string) (*Cursor, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- path is config-controlled
	if err != nil {
		if os.IsNotExist(err) {
			glog.V(2).Infof("cursor file not found, cold-start path=%s", path)
			return &Cursor{Repos: make(map[string]*RepoState)}, nil
		}
		return nil, errors.Wrapf(ctx, err, "read cursor file path=%s", path)
	}
	var c Cursor
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, errors.Wrapf(ctx, err, "unmarshal cursor file path=%s", path)
	}
	if c.Repos == nil {
		c.Repos = make(map[string]*RepoState)
	}
	return &c, nil
}

// SaveCursor persists cursor state to path atomically via temp file + rename.
func SaveCursor(ctx context.Context, path string, c *Cursor) error {
	data, err := json.Marshal(c)
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal cursor state path=%s", path)
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil { // #nosec G306 -- intentional 0600
		return errors.Wrapf(ctx, err, "write cursor tmp path=%s", path)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return errors.Wrapf(ctx, err, "rename cursor tmp path=%s", path)
	}
	return nil
}
