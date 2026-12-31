// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package build

import (
	"context"
	stderrors "errors"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
)

// Config is a repo's `dockerBuild` block from `.maintainer.yaml`, plus the
// defaults the watcher applies when the block is silent.
//
// Every field the canonical template needs beyond the release identity lives
// here rather than in watcher code, so a repo can vary its build without a
// watcher release.
type Config struct {
	// AutoBuild is the opt-in. Absent or false means this repo is not built.
	AutoBuild bool
	// Destinations names the registries the image is pushed to. Every declared
	// destination is resolved by Targets; the first is only the primary for
	// legacy ImageRepositoryFor.
	Destinations []string
	// PushSecret names the dockerconfigjson Secret mounted at /docker-config.
	PushSecret string
	// DeadlineSeconds is the Job's activeDeadlineSeconds.
	DeadlineSeconds int
	// Dockerfile is the Dockerfile filename. Empty means DefaultDockerfile.
	Dockerfile string
	// ServicePath is the repo-relative service path. Empty means the repo name.
	ServicePath string
	// ContextPath is the BuildKit context local. Empty derives it from
	// ServicePath.
	ContextPath string
	// DockerfilePath is the BuildKit dockerfile local. Empty mirrors ContextPath.
	DockerfilePath string
	// GitSecret names the generic Secret holding the GitHub App credential
	// (APP_ID, INSTALLATION_ID, PEM_KEY). Empty means DefaultGitSecret.
	GitSecret string
	// MintImage is the mint image, pinned by digest. Empty means DefaultMintImage.
	MintImage string
}

// ErrBuildNotConfigured reports that a repo has no usable `dockerBuild` block.
var ErrBuildNotConfigured = stderrors.New("repo has no dockerBuild config")

//counterfeiter:generate -o ../../mocks/build_config_provider.go --fake-name BuildConfigProvider . ConfigProvider

// ConfigProvider returns a repo's build configuration.
//
// The error return is load-bearing in the same way ImageChecker's is: a config
// that cannot be read must surface as an error, never as a zero Config,
// because a zero value reads as "not opted in" and would silently skip every
// build for a repo that had opted in.
type ConfigProvider interface {
	Config(ctx context.Context, repo string) (Config, error)
}

//counterfeiter:generate -o ../../mocks/build_commit_epoch_provider.go --fake-name BuildCommitEpochProvider . CommitEpochProvider

// CommitEpochProvider resolves the epoch seconds of the commit a ref points at.
//
// This feeds __SOURCE_DATE_EPOCH__, which the build container validates against
// the cloned commit and refuses to run on a mismatch. It must therefore be the
// tagged commit's committer date — not the author date, and not an annotated
// tag's own date.
type CommitEpochProvider interface {
	CommitEpoch(ctx context.Context, repo, ref string) (int64, error)
}

// ActiveJob identifies a non-terminal build Job.
type ActiveJob struct {
	// Name is the Job's name.
	Name string
	// Service is the `build.benjamin-borbe.de/service` annotation value.
	Service string
	// Destination is the `build.benjamin-borbe.de/destination` annotation value.
	// Empty for a Job created before the annotation existed; such a Job matches
	// any destination for dedupe.
	Destination Destination
}

//counterfeiter:generate -o ../../mocks/build_job_lister.go --fake-name BuildJobLister . JobLister

// JobLister reports the non-terminal build Jobs carrying a given tag.
//
// "Non-terminal" is the whole contract: completed Jobs linger until their TTL
// expires (86400s in go-skeleton), so a bare label list would report a day of
// finished builds and suppress every legitimate re-run. Implementations must
// exclude Jobs whose succeeded or failed count is non-zero.
type JobLister interface {
	ActiveByTag(ctx context.Context, tag string) ([]ActiveJob, error)
}

// ErrBuildCapReached reports that the cluster already runs the maximum number of
// concurrent builds.
//
// The cap is a queue, not an error: the tag is not going away, so the dispatcher
// records the deferral and the next poll cycle retries. It is enforced here
// rather than by a ResourceQuota because `count/jobs.batch` counts completed
// Jobs while their objects exist — a quota of 3 with a 24h TTL would lock the
// namespace for a day after three builds, which is an outage rather than a cap.
var ErrBuildCapReached = stderrors.New("build concurrency cap reached")

// DefaultMaxConcurrentBuilds mirrors the reference renderer's
// BUILD_MAX_CONCURRENT default so both entry points queue against the same
// number.
const DefaultMaxConcurrentBuilds = 3

// ParseMaxConcurrent parses a BUILD_MAX_CONCURRENT value. An empty, non-numeric
// or non-positive value falls back to DefaultMaxConcurrentBuilds, so an unset
// or mistyped env keeps the default limit instead of failing startup.
func ParseMaxConcurrent(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return DefaultMaxConcurrentBuilds
	}
	return n
}

// DefaultPushSecret mirrors the reference renderer's BUILD_PUSH_SECRET default
// (`hack/build-cluster.sh` requires the value; the Makefile defaults it).
const DefaultPushSecret = "buildkit-push"

// DefaultBuildkitdGCKeepStorage is the buildkitd GC policy the dispatcher
// appends to every rendered build Job's BUILDKITD_FLAGS, in the
// --oci-worker-gc-keepstorage "Reserved,Free,Maximum" MB format.
//
// buildkitd's own default is derived from the node's root disk (80% of 76.4 GiB
// ≈ 61 GB max, 20% ≈ 15 GB min free on nuke-k3s-prod-worker-0), so it never
// prunes during a build and each build writes up to ~7 GB of cache into the
// root-disk emptyDir (measured 2026-12-31: build-pod ephemeral data is
// 97.5 GiB/day, 56.7% of the root disk growth). 1 GB reserved, prune when root
// free < 16 GB (19.5%, above the 10% eviction line at 7.7 GB), max 6 GB used.
const DefaultBuildkitdGCKeepStorage = "1024,16384,6144"

// ParseBuildkitdGCKeepStorage returns the --oci-worker-gc-keepstorage value to
// render. An empty value means DefaultBuildkitdGCKeepStorage, so an unset env
// keeps the default policy instead of leaving the cache unbounded.
func ParseBuildkitdGCKeepStorage(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" {
		return DefaultBuildkitdGCKeepStorage
	}
	return v
}

// DefaultDeadlineSeconds mirrors the reference renderer's BUILD_TIMEOUT default.
const DefaultDeadlineSeconds = 3600

// Validate rejects a config that cannot produce a Job.
func (c Config) Validate(ctx context.Context) error {
	if len(c.Destinations) == 0 {
		return errors.Wrapf(ctx, ErrBuildNotConfigured, "dockerBuild.destinations is empty")
	}
	// Every destination is checked, not only the one this arm builds to: a
	// second entry naming a class the fleet cannot resolve is the same
	// configuration fault, and validating it here surfaces the typo once
	// instead of the day the second destination is wired.
	seen := make(map[Destination]struct{}, len(c.Destinations))
	for _, raw := range c.Destinations {
		dest := Destination(raw)
		if !ValidateDestination(dest) {
			return errors.Wrapf(
				ctx, ErrUnknownDestination,
				"dockerBuild.destinations contains %q (known: dockerhub, ghcr, internal)",
				raw,
			)
		}
		// A repeated class would dispatch two Jobs for the same destination
		// and tag: reject it as a configuration fault rather than building
		// the same image twice.
		if _, ok := seen[dest]; ok {
			return errors.Wrapf(
				ctx, ErrBuildNotConfigured,
				"dockerBuild.destinations contains %q more than once", raw,
			)
		}
		seen[dest] = struct{}{}
	}
	return nil
}

// ResolvedTarget is one declared destination resolved to the image repository
// and push secret the dispatcher uses for that destination's Job and pre-flight.
type ResolvedTarget struct {
	// Destination is the declared destination class.
	Destination Destination
	// ImageRepository is the registry-host-qualified image repository, without tag.
	ImageRepository string
	// PushSecret is the dockerconfigjson Secret name mounted at /docker-config.
	PushSecret string
}

// Targets resolves every declared destination to its image repository and push
// secret. A multi-destination config with no scalar PushSecret uses each class's
// default; a single-destination config uses its configured PushSecret (which
// ParseBuildConfig has already defaulted from the class, or left empty for a
// caller that deliberately probes anonymously).
func (c Config) Targets(ctx context.Context, repo string) ([]ResolvedTarget, error) {
	if len(c.Destinations) == 0 {
		return nil, errors.Wrapf(ctx, ErrBuildNotConfigured, "dockerBuild.destinations is empty")
	}
	targets := make([]ResolvedTarget, 0, len(c.Destinations))
	seen := make(map[Destination]struct{}, len(c.Destinations))
	for _, raw := range c.Destinations {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrapf(ctx, err, "resolve destinations repo=%s", repo)
		}
		dest := Destination(raw)
		if _, ok := seen[dest]; ok {
			return nil, errors.Wrapf(
				ctx, ErrBuildNotConfigured,
				"dockerBuild.destinations contains %q more than once", raw,
			)
		}
		seen[dest] = struct{}{}
		imageRepo, err := ImageRepository(ctx, dest, repo)
		if err != nil {
			return nil, errors.Wrapf(
				ctx, err, "resolve image destination=%s repo=%s", dest, repo,
			)
		}
		secret := c.PushSecret
		if secret == "" && len(c.Destinations) > 1 {
			secret, err = DefaultPushSecretFor(ctx, dest)
			if err != nil {
				return nil, errors.Wrapf(
					ctx, err, "resolve push secret destination=%s", dest,
				)
			}
		}
		targets = append(targets, ResolvedTarget{
			Destination:     dest,
			ImageRepository: imageRepo,
			PushSecret:      secret,
		})
	}
	return targets, nil
}

// ImageRepositoryFor resolves this config's primary destination (the first
// entry) to the image repository the build pushes to.
func (c Config) ImageRepositoryFor(ctx context.Context, repo string) (string, error) {
	if len(c.Destinations) == 0 {
		return "", errors.Wrapf(ctx, ErrBuildNotConfigured, "dockerBuild.destinations is empty")
	}
	return ImageRepository(ctx, Destination(c.Destinations[0]), repo)
}
