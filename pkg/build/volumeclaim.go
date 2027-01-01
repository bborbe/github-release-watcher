// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build

import "context"

// BuildkitdClaimName returns the PersistentVolumeClaim name that holds the
// buildkitd state for one build Job.
func BuildkitdClaimName(jobName string) string {
	return jobName + "-buildkitd"
}

// BuildkitdVolumeClaimManager creates and cleans up the per-Job
// PersistentVolumeClaims that hold the buildkitd state on the data volume.
//
// The state used to live in an emptyDir on the node's root disk. A large
// build's in-use working set (up to ~17 GiB measured on nuke-k3s-prod-worker-0
// 2026-12-31 16:41Z) cannot be pruned by buildkitd's GC and fills the root
// disk; the claim moves it onto the data volume.
type BuildkitdVolumeClaimManager interface {
	// Ensure creates the claim when it does not exist. An existing claim is a
	// no-op, so a re-dispatch of the same Job name reuses it.
	Ensure(ctx context.Context, namespace, name string) error
	// DeleteOrphans deletes claims whose build Job no longer exists or is
	// terminal (Succeeded or Failed), so a claim never outlives its build.
	DeleteOrphans(ctx context.Context, namespace string) error
}
