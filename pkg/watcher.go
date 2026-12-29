// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	stderrors "errors"
	"strings"
	"sync"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	"github.com/golang/glog"
)

//counterfeiter:generate -o ../mocks/watcher.go --fake-name Watcher . Watcher

// Watcher polls GitHub for repos with something to release — a non-empty
// ## Unreleased, or releasable commits since the last tag for repos that opted
// into `changelog: from-commits` — and publishes CreateTaskCommands to Kafka
// for github-releaser-agent to consume.
type Watcher interface {
	// Poll runs one scan cycle. Safe to call repeatedly on an interval.
	//
	// Concurrent Poll calls on the same watcher are serialised: a second
	// caller waits for the in-flight cycle to finish and then sees the cursor
	// that cycle saved, so a tag already dispatched is not dispatched again.
	//
	// skipSHAUnchanged controls whether the SHA-unchanged dedup gate is
	// composed into this cycle's filter chain. The poll-interval loop
	// always passes false (today's behaviour: repos whose head SHA equals
	// the recorded cursor are silently skipped). The /trigger HTTP path
	// passes true when the operator requested ?force=true (spec 071) so
	// every repo is reconsidered even when the cursor already matches —
	// every other filter (allowlist, empty-unreleased, auto-release)
	// still runs.
	Poll(ctx context.Context, skipSHAUnchanged bool, scope string) error

	// PollIfIdle runs one scan cycle only when no other cycle is in flight,
	// and reports whether it ran. It returns false without running when a
	// cycle already holds the poll mutex, so a caller that must not block —
	// the command consumer — never waits for a running cycle: the running
	// cycle already scans the fleet and its backstop covers a missed tag
	// push. A waiting caller would hold the command consumer past the
	// command's 5-minute expiry, so every later command is skipped as
	// expired (measured 2026-12-29 on prod: the v0.187.9 tag command waited
	// behind a 66-minute poll cycle and never dispatched).
	PollIfIdle(ctx context.Context, skipSHAUnchanged bool, scope string) (bool, error)
}

// NewWatcher wires the watcher's collaborators.
//
// Owner = single GitHub org per watcher instance (multi-org = multiple deployments).
// taskCreationFilter is the cycle-invariant chain (scope + empty_unreleased +
// auto_release + fork); SHAUnchangedFilter is composed in per cycle since it needs a
// fresh CursorReader.
func NewWatcher(
	ghClient GitHubClient,
	publisher TaskPublisher,
	metrics Metrics,
	cursorPath string,
	owner string,
	taskCreationFilter filter.TaskCreationFilter,
	quotaMinRemaining int,
	backstop TagBackstop,
) Watcher {
	if backstop == nil {
		backstop = NoopTagBackstop{}
	}
	return &watcher{
		ghClient:           ghClient,
		publisher:          publisher,
		metrics:            metrics,
		cursorPath:         cursorPath,
		owner:              owner,
		taskCreationFilter: taskCreationFilter,
		quotaMinRemaining:  quotaMinRemaining,
		backstop:           backstop,
	}
}

type watcher struct {
	ghClient           GitHubClient
	publisher          TaskPublisher
	metrics            Metrics
	cursorPath         string
	owner              string
	taskCreationFilter filter.TaskCreationFilter
	// quotaMinRemaining skips the full-fleet scan when the shared App token's
	// primary remaining drops below this threshold. 0 disables the gate.
	quotaMinRemaining int
	// backstop recovers a build whose tag-push webhook never arrived. It runs
	// inside this cycle rather than on its own ticker so it inherits the quota
	// gate and does not double the scan's API cost.
	backstop TagBackstop
	// pollMutex serialises whole Poll cycles on this watcher instance so two
	// overlapping cycles cannot both load the same pre-dispatch cursor and
	// both dispatch the same tag.
	pollMutex sync.Mutex
}

// Poll implements Watcher. When skipSHAUnchanged is true the cycle filter
// chain omits SHAUnchangedFilter; every other filter is unaffected (spec 071).
// When scope is non-empty ("owner/repo"), only that repo is scanned — the
// webhook-triggered release-check path — skipping the full ListRepos walk so a
// single push costs ~3 API calls, not one full-fleet scan. Empty scope runs
// the canonical full cycle.
// One cycle:
//  1. Load cursor (cold-start safe)
//  2. ListRepos(owner) — abort cycle on rate_limited / github_error (no cursor save)
//     (skipped when scope != "")
//  3. For each repo (sequential):
//     a. GetMasterSHA — abort cycle on rate_limited; prune on transient error
//     b. GetChangelogContent → ParseChangelog → ChangelogSummary
//     c. GetMaintainerConfig
//     d. Build Release struct
//     e. taskCreationFilter.Skip(release) — bump filter metric on returned label
//     f. from-commits repos only: read the commit range since the last tag
//     g. publisher.PublishCreate(release) — update cursor on true return
//  4. SaveCursor (skip on abort)
//  5. IncPollCycle("success")
func (w *watcher) Poll(ctx context.Context, skipSHAUnchanged bool, scope string) error {
	w.pollMutex.Lock()
	defer w.pollMutex.Unlock()
	return w.pollLocked(ctx, skipSHAUnchanged, scope)
}

// PollIfIdle implements Watcher. It tries the poll mutex without waiting: a
// cycle that is already running owns the fleet scan, so this caller returns
// false and the running cycle (or its next tick) covers the scope. This is
// what keeps a consumed command from holding the command consumer past the
// command's expiry.
func (w *watcher) PollIfIdle(
	ctx context.Context,
	skipSHAUnchanged bool,
	scope string,
) (bool, error) {
	if !w.pollMutex.TryLock() {
		return false, nil
	}
	defer w.pollMutex.Unlock()
	return true, w.pollLocked(ctx, skipSHAUnchanged, scope)
}

// pollLocked runs one cycle. The caller holds pollMutex.
func (w *watcher) pollLocked(ctx context.Context, skipSHAUnchanged bool, scope string) error {
	cursorState, err := LoadCursor(ctx, w.cursorPath)
	if err != nil {
		return errors.Wrapf(ctx, err, "load cursor path=%s", w.cursorPath)
	}
	// Quota gate (spec 081): when the shared App token's primary remaining is
	// below quotaMinRemaining, skip the full-fleet scan to preserve the budget
	// for webhook-triggered scoped checks and the pr/build watchers sharing the
	// token. Only gates the full scan (scope == ""); scoped webhook checks are
	// ~3 API calls and stay eligible. remaining==0 (gauge not yet populated on
	// cold start) never gates — only a known positive low value does.
	if scope == "" && w.quotaMinRemaining > 0 {
		if remaining := w.ghClient.RateLimitRemaining(); remaining > 0 &&
			remaining < w.quotaMinRemaining {
			glog.Warningf(
				"poll cycle deferred: shared-token remaining=%d below quota-min=%d scope=%s",
				remaining,
				w.quotaMinRemaining,
				scope,
			)
			w.metrics.IncPollCycle("quota_low")
			return nil
		}
	}

	repos, ok := w.resolveRepos(ctx, scope)
	if !ok {
		return nil
	}
	w.metrics.IncReposScanned(len(repos))

	// Compose cycle-specific SHAUnchangedFilter into the chain unless the
	// caller forced the cycle (spec 071). All other filters in
	// w.taskCreationFilter are unaffected on both code paths.
	cycleFilter := filter.TaskCreationFilters{w.taskCreationFilter}
	if !skipSHAUnchanged {
		cycleFilter = append(
			cycleFilter,
			filter.NewSHAUnchangedFilter(NewCursorReader(cursorState)),
		)
	}

	abortReason := w.processRepos(ctx, cursorState, repos, cycleFilter, skipSHAUnchanged)
	if abortReason != "" {
		w.metrics.IncPollCycle(abortReason)
		// Do NOT save cursor on abort — next cycle resumes from same state.
		return nil
	}

	if err := SaveCursor(ctx, w.cursorPath, cursorState); err != nil {
		// Per spec failure-modes: cursor save error post-publish is best-effort.
		// Tasks were already published; controller dedup absorbs re-emit next cycle.
		glog.Warningf("save cursor failed path=%s err=%v", w.cursorPath, err)
	}
	// Persist the content/ETag caches so the next RUN_ONCE job reuses them
	// instead of starting cold and re-fetching every repo. Best-effort: the
	// cycle already ran, so a write error is logged, not fatal.
	if err := w.ghClient.SaveCache(ctx); err != nil {
		glog.Warningf("save cache failed err=%v", err)
	}
	w.metrics.IncPollCycle("success")
	return nil
}

// processRepos iterates repos sequentially (spec § Non-goals: per-repo parallelism is agent territory).
// Returns "" on success, "github_error" or "rate_limited" if the cycle should abort and skip cursor save.
//
// Per-repo error policy (spec failure-modes):
//   - Cycle-aborting (return early): rate_limited at any layer; 5xx during ListRepos (handled in Poll above).
//   - Per-repo prune (continue loop): GetMasterSHA / GetChangelogContent / GetMaintainerConfig transient
//     non-rate-limit error — log via glog.V(2).Infof so operator can grep "repo dropped from cycle".
func (w *watcher) processRepos(
	ctx context.Context,
	cursorState *Cursor,
	repos []Repo,
	cycleFilter filter.TaskCreationFilter,
	skipSHAUnchanged bool,
) string {
	for _, repo := range repos {
		select {
		case <-ctx.Done():
			glog.V(2).Infof("poll cancelled during processRepos at repo=%s", repo.Key())
			return ""
		default:
		}

		// The backstop runs before the release filters: a missed tag push has
		// nothing to do with whether the repo currently has unreleased bullets,
		// so gating it behind those filters would let exactly the case it
		// exists for slip through.
		w.runBackstop(ctx, repo, cursorState)

		release, abortReason, dropped := w.gatherRelease(ctx, repo)
		if abortReason != "" {
			return abortReason
		}
		if dropped {
			continue
		}

		filterInput := filter.Release{
			RepoKey:           repo.Key(),
			HeadSHA:           release.HeadSHA,
			UnreleasedBullets: release.UnreleasedBullets,
			AutoRelease:       release.AutoRelease,
			Fork:              repo.Fork,
			AllowFork:         release.AllowFork,
			FromCommits:       release.FromCommits,
		}
		if reason := cycleFilter.Skip(filterInput); reason != "" {
			w.metrics.IncFilterSkipped(reason)
			// EVERY skip is logged, not just the fork drop. The fork drop used
			// to happen silently at ListRepos time (before forks reached any
			// filter) and naming its repo+reason is what made it debuggable
			// from logs alone; the same is true of every other label. A skip
			// that only bumps a metric is invisible without a metric query
			// nobody runs, so a dedup-engaged cycle reads exactly like "nothing
			// to release" — 2026-09-24: three operator actions spent, and the
			// cause was findable only by reading the source.
			// V(2) matches the per-repo convention above (see the "repo dropped
			// from cycle" note) and is the level all three deployed stages run
			// (-v=2), so the line is visible with no log-level change.
			glog.V(2).Info(filterSkipMessage(repo.Key(), reason))
			continue
		}

		if abortReason := w.publish(ctx, cursorState, release, skipSHAUnchanged); abortReason != "" {
			return abortReason
		}
	}
	return ""
}

// publish emits the task for a release that passed every filter and records
// its head in the cursor. A from-commits release is judged on its commit range
// first: here rather than earlier, because that is the only step that costs
// extra GitHub calls. A non-empty return aborts the cycle.
func (w *watcher) publish(
	ctx context.Context,
	cursorState *Cursor,
	release Release,
	force bool,
) string {
	key := release.Repo.Key()
	var commitRange rangeResult
	if release.FromCommits {
		var abortReason string
		commitRange, abortReason = w.checkCommitRange(ctx, cursorState, release, force)
		if abortReason != "" || commitRange.reason != "" {
			return abortReason
		}
	}
	if !w.publisher.PublishCreate(ctx, release) {
		return ""
	}
	if release.FromCommits {
		glog.V(2).Info(rangeEmittedMessage(
			key, commitRange.from, commitRange.to, commitRange.releasable,
		))
	}
	// Update the existing entry rather than replacing it — the backstop
	// already wrote LastBuiltTag into the same struct, and a fresh
	// &RepoState{} here would silently erase it, making the backstop
	// re-dispatch the same tag every cycle.
	w.repoState(cursorState, key).LastSeenMasterSHA = release.HeadSHA
	return ""
}

// checkCommitRange judges a from-commits release on its commit range. A
// non-empty result.reason means skip this repo; the skip is already counted and
// logged. A non-empty abort reason ends the cycle, as for every other rate
// limit. A fault only skips this repo and leaves the cursor alone, so the next
// poll retries it.
func (w *watcher) checkCommitRange(
	ctx context.Context,
	cursorState *Cursor,
	release Release,
	force bool,
) (rangeResult, string) {
	key := release.Repo.Key()
	state := cursorState.Repos[key]
	if !force && state != nil && state.NoReleasableSHA == release.HeadSHA {
		return w.skipNoReleasable(key), ""
	}
	result, err := readCommitRange(ctx, w.ghClient, release)
	if err != nil {
		glog.Error(rangeFaultMessage(key, result.reason, result.from, result.to, err))
		if stderrors.Is(err, ErrRateLimited) {
			return result, "rate_limited"
		}
		w.metrics.IncFilterSkipped(result.reason)
		return result, ""
	}
	if result.reason != "" {
		w.repoState(cursorState, key).NoReleasableSHA = release.HeadSHA
		return w.skipNoReleasable(key), ""
	}
	return result, ""
}

// skipNoReleasable counts and logs a from-commits repo with nothing to release.
func (w *watcher) skipNoReleasable(repoKey string) rangeResult {
	w.metrics.IncFilterSkipped(reasonNoReleasableCommits)
	glog.V(2).Info(filterSkipMessage(repoKey, reasonNoReleasableCommits))
	return rangeResult{reason: reasonNoReleasableCommits}
}

// runBackstop lets the tag backstop recover a missed webhook delivery for one
// repo, persisting the cursor it returns so the next cycle stays silent.
func (w *watcher) runBackstop(ctx context.Context, repo Repo, cursorState *Cursor) {
	// Read without creating: a repo with nothing to record must not gain a
	// cursor entry, or the cursor grows to the whole fleet every cycle.
	state := cursorState.Repos[repo.Key()]
	var cursor BackstopCursor
	if state != nil {
		cursor = BackstopCursor{
			DispatchedTags: state.DispatchedTags,
			LastBuiltTag:   state.LastBuiltTag,
			FloorEpoch:     state.FloorEpoch,
		}
	}
	next, tag, err := w.backstop.Poll(ctx, repo, cursor)
	if err != nil {
		// Best-effort: a backstop failure must not abort a cycle that is also
		// doing the release scan. The next cycle retries.
		glog.V(2).Infof("tag backstop failed repo=%s err=%v", repo.Key(), err)
		return
	}
	if state == nil && tag == "" && len(next.DispatchedTags) == 0 &&
		next.LastBuiltTag == "" && next.FloorEpoch == 0 {
		return
	}
	state = w.repoState(cursorState, repo.Key())
	state.DispatchedTags = next.DispatchedTags
	state.LastBuiltTag = next.LastBuiltTag
	state.FloorEpoch = next.FloorEpoch
}

// repoState returns the cursor entry for key, creating it on first use.
func (w *watcher) repoState(cursorState *Cursor, key string) *RepoState {
	if cursorState.Repos == nil {
		cursorState.Repos = make(map[string]*RepoState)
	}
	state := cursorState.Repos[key]
	if state == nil {
		state = &RepoState{}
		cursorState.Repos[key] = state
	}
	return state
}

// filterSkipMessage formats the per-repo filter-skip log line: the repo and
// the metric label the chain returned. Extracted from processRepos so the
// repo+reason contract is assertable without glog-capture infrastructure the
// repo does not have (the same seam as the executor's `force=%t` formatter).
// The fork label carries an extra detail because a fork stuck behind a
// missing/typo'd `allowFork` is otherwise undebuggable from logs alone.
func filterSkipMessage(repoKey, reason string) string {
	if reason == "fork" {
		return "github-release-watcher skipping repo=" + repoKey +
			" reason=" + reason + " detail=allowFork-not-set"
	}
	return "github-release-watcher skipping repo=" + repoKey + " reason=" + reason
}

// resolveRepos returns the repos to scan this cycle: the full fleet for an
// empty scope, or the single repo named by a non-empty scope (the webhook
// path). Returns ok=false when the cycle should end without saving the cursor:
// a rate-limit / GitHub error during ListRepos, or a scope outside the
// watcher's owner (defensive — the webhook only delivers for installed repos).
func (w *watcher) resolveRepos(ctx context.Context, scope string) ([]Repo, bool) {
	if scope != "" {
		return w.resolveScopedRepo(scope)
	}
	return w.resolveFleetRepos(ctx)
}

// resolveScopedRepo builds the single Repo named by a webhook scope.
func (w *watcher) resolveScopedRepo(scope string) ([]Repo, bool) {
	repo, ok := scopeRepo(scope, w.owner)
	if !ok {
		glog.V(2).Infof("poll cycle scope=%q outside owner=%s — no-op", scope, w.owner)
		return nil, false
	}
	return []Repo{repo}, true
}

// resolveFleetRepos lists the full fleet for a periodic /trigger poll cycle.
func (w *watcher) resolveFleetRepos(ctx context.Context) ([]Repo, bool) {
	repos, err := w.ghClient.ListRepos(ctx, w.owner)
	if err != nil {
		if stderrors.Is(err, ErrRateLimited) {
			w.metrics.IncPollCycle("rate_limited")
			glog.Warningf("poll cycle aborted: rate limited during ListRepos owner=%s", w.owner)
		} else {
			w.metrics.IncPollCycle("github_error")
			glog.Warningf("poll cycle aborted: ListRepos owner=%s err=%v", w.owner, err)
		}
		return nil, false
	}
	return repos, true
}

// scopeRepo parses a "owner/name" scope into a Repo, returning false when the
// owner does not match the watcher's owner (out of scope for this instance).
func scopeRepo(scope, owner string) (Repo, bool) {
	parts := strings.Split(scope, "/")
	if len(parts) != 2 || parts[0] != owner || parts[1] == "" {
		return Repo{}, false
	}
	return Repo{Owner: parts[0], Name: parts[1]}, true
}

// gatherRelease fetches HeadSHA, ChangelogContent, MaintainerConfig for one repo.
// Returns (release, "", false) on success.
// Returns ({}, "rate_limited"|"github_error", false) when the whole cycle should abort.
// Returns ({}, "", true) when this repo should be silently pruned from the cycle.
func (w *watcher) gatherRelease(ctx context.Context, repo Repo) (Release, string, bool) {
	headSHA, err := w.ghClient.GetMasterSHA(ctx, repo)
	if err != nil {
		if stderrors.Is(err, ErrRateLimited) {
			return Release{}, "rate_limited", false
		}
		glog.V(2).
			Infof("repo dropped from cycle: owner=%s repo=%s err=%v", repo.Owner, repo.Name, err)
		return Release{}, "", true
	}
	content, err := w.ghClient.GetChangelogContent(ctx, repo)
	if err != nil {
		if stderrors.Is(err, ErrRateLimited) {
			return Release{}, "rate_limited", false
		}
		glog.V(2).
			Infof("repo dropped from cycle: owner=%s repo=%s err=%v", repo.Owner, repo.Name, err)
		return Release{}, "", true
	}
	maintainerCfg, err := w.ghClient.GetMaintainerConfig(ctx, repo)
	if err != nil {
		if stderrors.Is(err, ErrRateLimited) {
			return Release{}, "rate_limited", false
		}
		glog.V(2).
			Infof("repo dropped from cycle: owner=%s repo=%s err=%v", repo.Owner, repo.Name, err)
		return Release{}, "", true
	}
	summary := ParseChangelog(content)
	currentVersion := summary.LatestVersion
	if currentVersion == "" {
		currentVersion = "v0.0.0"
	}
	return Release{
		Repo:              repo,
		HeadSHA:           headSHA,
		CurrentVersion:    currentVersion,
		UnreleasedBullets: summary.UnreleasedBullets,
		AutoRelease:       maintainerCfg.Release.AutoRelease,
		AllowFork:         maintainerCfg.Release.AllowFork,
		FromCommits: maintainerCfg.Changelog == changelogFromCommits &&
			!hasUnreleasedHeading(content),
		ChangelogMissing: content == nil,
	}, "", false
}

// CursorReader adapter — wraps *Cursor to satisfy filter.CursorReader without
// introducing the import cycle (filter cannot import pkg).
type cursorReader struct{ c *Cursor }

// NewCursorReader exposes a filter-compatible read view over a Cursor.
func NewCursorReader(c *Cursor) filter.CursorReader {
	return &cursorReader{c: c}
}

func (r *cursorReader) LastSeenSHA(repoKey string) string {
	if r.c == nil || r.c.Repos == nil {
		return ""
	}
	if state, ok := r.c.Repos[repoKey]; ok && state != nil {
		return state.LastSeenMasterSHA
	}
	return ""
}
