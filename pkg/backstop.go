// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"slices"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/pkg/build"
	"github.com/golang/glog"
)

//counterfeiter:generate -o ../mocks/tag_backstop.go --fake-name TagBackstop . TagBackstop

// BackstopCursor is the per-repo cursor state the poll backstop owns: the tag
// names it has already dispatched a build for, the floor that bounds the
// initial seeding, and the legacy single-tag field that is migrated into the
// set on the first cycle.
type BackstopCursor struct {
	// DispatchedTags are the tag names the backstop has already dispatched a
	// build for. A tag in this set is never dispatched again.
	DispatchedTags []string
	// LastBuiltTag is the legacy single-tag cursor. It is read once: the first
	// cycle seeds DispatchedTags with every page tag older than the newest and
	// returns LastBuiltTag empty. Empty for any cursor already migrated.
	LastBuiltTag string
	// FloorEpoch is the committer epoch of the newest tag on the page at the
	// cycle that seeded DispatchedTags — the floor below which the seeding
	// recorded every page tag as dispatched. Zero means the cursor has not
	// been seeded yet; the next cycle seeds it (see Poll). A non-zero floor
	// never excludes a candidate by epoch: a tag tied with the floor or cut
	// later on an older commit is not in the set and is still dispatched.
	FloorEpoch int64
}

// TagBackstop recovers a build whose tag-push webhook never arrived.
//
// It runs inside the existing poll cycle rather than as a second ticker beside
// POLL_INTERVAL: the cycle already carries the quota gate (QUOTA_MIN_REMAINING)
// and the per-repo loop, and a parallel loop would double the scan's GitHub API
// cost — which is precisely what the design record prices option C as
// ("Low-med … costs GitHub API quota").
type TagBackstop interface {
	// Poll dispatches a build for repo's newest tag that is not already in
	// cursor.DispatchedTags. A tag need not carry a GitHub Release — the newest
	// is chosen by committer epoch, not by the Releases API. It returns the
	// cursor to persist and the tag it dispatched ("" when nothing was
	// dispatched). The returned cursor is always safe to persist: it carries
	// the migrated and page-pruned dispatched set even when nothing was
	// dispatched.
	//
	// "" covers two distinct cases, and both leave the dispatched set alone:
	// nothing new to do, and a dispatch that skipped for a fault reason
	// (unrendered_token, no_build_manifest, no_build_config,
	// unknown_destination, registry_unreachable) or deferred for the build cap.
	// Those tags are still owed a build, so they are retried next cycle rather
	// than recorded as done — see build.Result.Handled.
	//
	// It takes the Repo itself, not a key string. An earlier signature took
	// repo.Key() and re-split it with repoFromKey, which cuts on the FIRST "/" —
	// so the host-qualified key "github.com/bborbe/go-skeleton" parsed as
	// Owner="github.com", Name="bborbe/go-skeleton" and every GitHub call asked
	// for /repos/github.com/bborbe/go-skeleton/... . GitHub answered 404, the
	// 404 mapped to an empty tag list, and the backstop reported "nothing to do"
	// on every cycle — the exact silent dead path this type exists to remove,
	// reintroduced by a lossy round-trip through a string. Passing the struct
	// makes the mistake unrepresentable.
	Poll(ctx context.Context, repo Repo, cursor BackstopCursor) (BackstopCursor, string, error)
}

// NewTagBackstop wires the backstop. A nil dispatcher yields a backstop that
// does nothing, which is what run-once (no cluster, no Job API) needs — the
// alternative, a nil check at every call site, hides a real wiring mistake
// behind the same silence.
func NewTagBackstop(ghClient GitHubClient, dispatcher build.Dispatcher) TagBackstop {
	if dispatcher == nil {
		return NoopTagBackstop{}
	}
	return &tagBackstop{ghClient: ghClient, dispatcher: dispatcher}
}

// NoopTagBackstop dispatches nothing. Used where no cluster is reachable.
type NoopTagBackstop struct{}

// Poll implements TagBackstop and always reports nothing to do.
func (NoopTagBackstop) Poll(
	_ context.Context, _ Repo, cursor BackstopCursor,
) (BackstopCursor, string, error) {
	return cursor, "", nil
}

type tagBackstop struct {
	ghClient   GitHubClient
	dispatcher build.Dispatcher
}

func (b *tagBackstop) Poll(
	ctx context.Context,
	repo Repo,
	cursor BackstopCursor,
) (BackstopCursor, string, error) {
	tags, err := b.ghClient.ListTags(ctx, repo)
	if err != nil {
		return cursor, "", errors.Wrapf(ctx, err, "resolve newest tag repo=%s", repo.Key())
	}
	if len(tags) == 0 {
		return cursor, "", nil
	}
	dispatched := cursor.DispatchedTags
	floor := cursor.FloorEpoch
	if floor == 0 {
		// First run for a cursor without a floor: a cold cursor, a legacy
		// LastBuiltTag cursor, or a cursor from before the floor existed —
		// including one already half-way through a walk back through old tags
		// (measured on prod 2026-12-29: a restored StatefulSet cursor with a
		// 2026-12-02 baseline rebuilt agent-claude v0.31.4, .3, .2, .1 one per
		// cycle, filling the build node). Record every page tag older than
		// the newest as dispatched and remember the newest tag's epoch as the
		// floor: only the newest tag — or a tag tied with it, or one cut
		// later on an older commit — can be a candidate.
		seeded, newestEpoch, err := b.seedOlderThanNewest(ctx, repo, tags)
		if err != nil {
			return cursor, "", err
		}
		dispatched = unionTags(dispatched, seeded)
		floor = newestEpoch
		cursor.LastBuiltTag = ""
	}
	next := BackstopCursor{
		DispatchedTags: pruneToPage(dispatched, tags),
		FloorEpoch:     floor,
	}
	tag, err := b.dispatchNewestUndispatched(ctx, repo, tags, next.DispatchedTags)
	if err != nil {
		return cursor, "", err
	}
	if tag != "" {
		next.DispatchedTags = append(next.DispatchedTags, tag)
	}
	return next, tag, nil
}

// seedOlderThanNewest seeds every page tag on a commit strictly older than
// the newest tag on the page and returns the newest tag's epoch as the floor.
//
// This is the only seeding rule, for every cursor without a floor: a cold
// cursor, a legacy LastBuiltTag cursor, and a cursor from before the floor
// existed (possibly half-way through a walk back through old tags). The
// legacy single-tag baseline is deliberately not used as a "done up to here"
// cutoff: a baseline from weeks ago leaves every tag released since then a
// candidate, and the backstop then rebuilds them newest-first, one per cycle
// (measured on prod 2026-12-29). Tags tied with the newest share its epoch
// and are not seeded, so a tied pair is still both dispatched; a tag cut
// later on an older commit is not in the set and is still dispatched.
func (b *tagBackstop) seedOlderThanNewest(
	ctx context.Context,
	repo Repo,
	tags []string,
) ([]string, int64, error) {
	epochs := make(map[string]int64, len(tags))
	newestEpoch := int64(-1)
	for _, tag := range tags {
		select {
		case <-ctx.Done():
			return nil, 0, errors.Wrapf(ctx, ctx.Err(), "seed tags cancelled")
		default:
		}
		epoch, err := b.ghClient.GetCommitEpoch(ctx, repo, tag)
		if err != nil {
			return nil, 0, errors.Wrapf(ctx, err, "epoch seed tag=%s", tag)
		}
		epochs[tag] = epoch
		if epoch > newestEpoch {
			newestEpoch = epoch
		}
	}
	seeded := make([]string, 0, len(tags))
	for _, tag := range tags {
		if epochs[tag] < newestEpoch {
			seeded = append(seeded, tag)
		}
	}
	return seeded, newestEpoch, nil
}

// unionTags returns the tags of a followed by the tags of b, without
// duplicates, keeping first-seen order.
func unionTags(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, tag := range a {
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	for _, tag := range b {
		if _, ok := seen[tag]; ok {
			continue
		}
		seen[tag] = struct{}{}
		out = append(out, tag)
	}
	return out
}

// pruneToPage drops dispatched tags that are no longer on the scanned page.
// They can never be dispatched again (the backstop scans one page), so keeping
// them would only grow the cursor.
func pruneToPage(dispatched []string, tags []string) []string {
	if len(dispatched) == 0 {
		return nil
	}
	kept := make([]string, 0, len(dispatched))
	for _, tag := range dispatched {
		if slices.Contains(tags, tag) {
			kept = append(kept, tag)
		}
	}
	return kept
}

// dispatchNewestUndispatched resolves the newest undispatched tag and
// dispatches a build for it. It returns the tag it handled, or "" when there
// was nothing to dispatch or the dispatch was not settled.
func (b *tagBackstop) dispatchNewestUndispatched(
	ctx context.Context,
	repo Repo,
	tags []string,
	dispatched []string,
) (string, error) {
	tag, err := b.newestUndispatchedTag(ctx, repo, tags, dispatched)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "resolve newest tag repo=%s", repo.Key())
	}
	if tag == "" {
		return "", nil
	}
	// Repo.String() is the bare "owner/name" form the build pipeline expects:
	// build.Request.Repo is re-split by repoFromKey and read by the manifest
	// loader and file fetcher, all of which cut on the first "/". The
	// host-qualified Repo.Key() is the wrong form here and silently produces
	// /repos/github.com/owner/name/... paths.
	result, err := b.dispatcher.DispatchAndReport(
		ctx,
		build.Request{Repo: repo.String(), Tag: tag},
		build.TriggerPoll,
	)
	if err != nil {
		return "", errors.Wrapf(ctx, err, "backstop dispatch repo=%s tag=%s", repo.Key(), tag)
	}
	if !result.Handled() {
		// A skip that is not "handled" means the tag should have built and did
		// not. Returning "" leaves the dispatched set alone so the next cycle
		// retries; logging it as handled is what made a skipped tag
		// indistinguishable from a built one and lost six releases on
		// agent-sentry-issue-analyzer.
		//
		// Deliberately loud, not deduped: a fault skip is an operator-actionable
		// state, and it repeats every cycle until someone fixes the manifest or
		// the config. Silence would be the bug.
		glog.V(2).Infof(
			"github-release-watcher backstop skipped repo=%s ref=%s reason=%s",
			repo.Key(), build.TagRefPrefix+tag, result.Reason,
		)
		return "", nil
	}
	glog.V(2).Infof(
		"github-release-watcher backstop handled repo=%s ref=%s",
		repo.Key(), build.TagRefPrefix+tag,
	)
	return tag, nil
}

// newestUndispatchedTag returns the tag with the greatest committer epoch that
// is not already in dispatched, or "" when every page tag is dispatched.
//
// The ordering rule is the whole decision here. GitHub returns ListTags
// newest-first in practice but guarantees nothing, so the first undispatched
// entry is a candidate, not an answer: the scan takes the maximum epoch across
// the page. Semver sorting is deliberately NOT used — it drops non-semver tags
// (this fleet carries "probe-version") and ranks a prerelease below its own
// release, so a re-cut vX.Y.Z-rc1 would sort under vX.Y.Z and never dispatch.
//
// Two tags on one commit share an epoch: the first in list order is dispatched
// this cycle and the second is the max-epoch undispatched tag on the next,
// because only the dispatched tag is added to the set. A tag on a commit older
// than the rest of the page is a candidate like any other — the set, not an
// epoch baseline, decides what is already done.
//
// Steady-state cost is zero epoch calls: membership is checked before any
// GetCommitEpoch call, so a page whose every tag is dispatched returns without
// touching the API.
func (b *tagBackstop) newestUndispatchedTag(
	ctx context.Context,
	repo Repo,
	tags []string,
	dispatched []string,
) (string, error) {
	best := ""
	var bestEpoch int64
	for _, tag := range tags {
		select {
		case <-ctx.Done():
			return "", errors.Wrapf(ctx, ctx.Err(), "scan tags cancelled")
		default:
		}
		if slices.Contains(dispatched, tag) {
			continue
		}
		epoch, err := b.ghClient.GetCommitEpoch(ctx, repo, tag)
		if err != nil {
			return "", errors.Wrapf(ctx, err, "epoch candidate tag=%s", tag)
		}
		if best == "" || epoch > bestEpoch {
			best, bestEpoch = tag, epoch
		}
	}
	return best, nil
}
