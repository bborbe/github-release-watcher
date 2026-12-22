// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bufio"
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/bborbe/errors"
)

// This file decides whether a repo that opted into `changelog: from-commits`
// has something to release. The consumer, github-releaser-agent, makes the same
// decision again in its planning step, so every rule here is a port of its
// behaviour (pkg/githubcommits, pkg/changelog.HasUnreleasedSection and
// pkg/semver.Highest at v0.14.2). A looser rule here would emit tasks the
// releaser closes as nothing_to_release; a stricter one would drop releases.

// changelogFromCommits is the `.maintainer.yaml: changelog` value that makes
// the releaser build the version section from commit subjects.
const changelogFromCommits = "from-commits"

// Reasons a from-commits repo emits no task. They share the
// filter_skipped_total label set with the filter chain.
const (
	// reasonNoReleasableCommits is the healthy "nothing to release" answer.
	reasonNoReleasableCommits = "no_releasable_commits"
	// The remaining reasons are faults. Each is logged as an error on every
	// poll until it is fixed, because the repo cannot release meanwhile.
	reasonChangelogMissing  = "changelog_missing"
	reasonRangeNoTag        = "range_no_tag"
	reasonRangeUnresolvable = "range_unresolvable"
	reasonRangeTruncated    = "range_truncated"
	reasonRangeError        = "range_error"
)

// ErrCommitRangeUnresolvable is returned by GitHubClient.CompareCommits when
// GitHub knows no such range: one end was force-pushed away or
// garbage-collected, or the refs share no history.
var ErrCommitRangeUnresolvable = stderrors.New("commit range unresolvable")

// RangeCommit is one commit of a compared range.
type RangeCommit struct {
	SHA     string
	Message string // full message: subject, body and trailers
	Parents int    // number of parents; two or more is a merge
}

// CommitRange is GitHub's comparison of base...head.
type CommitRange struct {
	BaseSHA      string        // commit the base ref resolves to
	TotalCommits int           // size of the whole range
	Commits      []RangeCommit // returned commits; fewer than TotalCommits means truncated
}

// releasableSubjectRe is the releaser's admission pattern: a closed,
// case-sensitive type set and a mandatory space after the colon.
var releasableSubjectRe = regexp.MustCompile(`^(feat|fix|perf|revert)(\([^)]*\))?!?:\s+.*$`)

// trailerRe matches one Git trailer line.
var trailerRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9-]*):\s*(.*)$`)

// countReleasable returns how many commits the releaser would admit to the
// release section. The releaser's per-PR bucketing only groups and orders the
// bullets and never drops an admitted commit, so it does not matter here.
func countReleasable(commits []RangeCommit) int {
	count := 0
	for _, commit := range commits {
		if commit.Parents >= 2 {
			continue
		}
		subject, _, _ := strings.Cut(commit.Message, "\n")
		if !releasableSubjectRe.MatchString(strings.TrimSuffix(subject, "\r")) {
			continue
		}
		if hasSkipTrailer(commit.Message) {
			continue
		}
		count++
	}
	return count
}

// hasSkipTrailer reports whether message carries a `Changelog:` trailer whose
// comma- or newline-separated values contain "skip". Only the last paragraph
// is a trailer block.
func hasSkipTrailer(message string) bool {
	paragraphs := strings.Split(strings.ReplaceAll(message, "\r\n", "\n"), "\n\n")
	inChangelog := false
	for _, line := range strings.Split(paragraphs[len(paragraphs)-1], "\n") {
		value := line
		if m := trailerRe.FindStringSubmatch(line); m != nil {
			inChangelog = strings.EqualFold(m[1], "changelog")
			value = m[2]
		} else if strings.TrimSpace(line) == "" {
			inChangelog = false
		}
		if !inChangelog {
			continue
		}
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), "skip") {
				return true
			}
		}
	}
	return false
}

// hasUnreleasedHeading reports whether content has a literal `## Unreleased`
// heading (case-insensitive). It is stricter than ParseChangelog, which takes
// any non-version heading: the releaser picks its path with this strict rule,
// and a trailing `## License` must not put an opted-in repo back on the
// hand-written path, where it would be skipped forever.
func hasUnreleasedHeading(content []byte) bool {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		heading, ok := strings.CutPrefix(scanner.Text(), "## ")
		if ok && strings.EqualFold(strings.TrimRight(heading, " \t"), "Unreleased") {
			return true
		}
	}
	return false
}

// highestSemverTag returns the highest vX.Y.Z / X.Y.Z tag, or "" when there is
// none. Other tags (prereleases, probe tags) are ignored.
func highestSemverTag(tags []string) string {
	best := ""
	var bestVersion [3]int
	for _, tag := range tags {
		version, ok := parseSemverTag(tag)
		if !ok {
			continue
		}
		if best == "" || versionLess(bestVersion, version) {
			best, bestVersion = tag, version
		}
	}
	return best
}

func parseSemverTag(tag string) ([3]int, bool) {
	var version [3]int
	if _, ok := isVersionHeader("## " + tag); !ok {
		return version, false
	}
	for i, part := range strings.Split(strings.TrimPrefix(tag, "v"), ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return version, false
		}
		version[i] = n
	}
	return version, true
}

func versionLess(a, b [3]int) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// rangeResult is the verdict on one repo's commit range.
type rangeResult struct {
	reason     string // "" = releasable, otherwise the skip or fault reason
	from       string // base commit SHA; the tag name while the SHA is unknown
	to         string
	releasable int
}

// readCommitRange compares the repo's highest semver tag with its head.
//
// A non-nil error means the range could not be read; the result then carries
// the fault reason and as much of the range as is known. A repo without any
// semver tag is such a fault: the releaser falls back to the CHANGELOG version,
// asks GitHub to compare a tag that does not exist, and fails the task.
//
// A truncated range is a fault as well. The releaser would cut a release from
// the commits it got, with an incomplete section.
func readCommitRange(
	ctx context.Context,
	ghClient GitHubClient,
	release Release,
) (rangeResult, error) {
	result := rangeResult{to: release.HeadSHA}
	if release.ChangelogMissing {
		result.reason = reasonChangelogMissing
		return result, errors.Errorf(ctx, "CHANGELOG.md not found")
	}
	tags, err := ghClient.ListAllTags(ctx, release.Repo)
	if err != nil {
		result.reason = reasonRangeError
		return result, errors.Wrap(ctx, err, "list tags")
	}
	tag := highestSemverTag(tags)
	if tag == "" {
		result.reason = reasonRangeNoTag
		return result, errors.Errorf(ctx, "no semver tag among %d tags", len(tags))
	}
	result.from = tag
	commitRange, err := ghClient.CompareCommits(ctx, release.Repo, tag, release.HeadSHA)
	if err != nil {
		result.reason = reasonRangeError
		if stderrors.Is(err, ErrCommitRangeUnresolvable) {
			result.reason = reasonRangeUnresolvable
		}
		return result, errors.Wrapf(ctx, err, "compare %s...%s", tag, release.HeadSHA)
	}
	if commitRange.BaseSHA == "" {
		result.reason = reasonRangeUnresolvable
		return result, errors.Errorf(ctx, "compare has no base commit for tag %s", tag)
	}
	result.from = commitRange.BaseSHA
	if commitRange.TotalCommits > len(commitRange.Commits) {
		result.reason = reasonRangeTruncated
		return result, errors.Errorf(
			ctx, "got %d of %d commits", len(commitRange.Commits), commitRange.TotalCommits,
		)
	}
	result.releasable = countReleasable(commitRange.Commits)
	if result.releasable == 0 {
		result.reason = reasonNoReleasableCommits
	}
	return result, nil
}

// rangeEmittedMessage formats the log line for a task emitted from a range.
func rangeEmittedMessage(repoKey string, r rangeResult) string {
	return fmt.Sprintf(
		"github-release-watcher emitted release task repo=%s range=%s..%s releasable=%d",
		repoKey, r.from, r.to, r.releasable,
	)
}

// rangeFaultMessage formats the error line for a range that cannot be read.
func rangeFaultMessage(repoKey string, r rangeResult, err error) string {
	return fmt.Sprintf(
		"github-release-watcher cannot read commit range repo=%s reason=%s range=%s..%s err=%v",
		repoKey, r.reason, r.from, r.to, err,
	)
}
