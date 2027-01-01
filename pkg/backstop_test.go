// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"

	"github.com/bborbe/errors"
	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// exampleRepo is the production shape: a host-qualified key (Repo.Key()) is
// what the cursor is stored under, and the struct is what Poll now takes.
var exampleRepo = pkg.Repo{Owner: "bborbe", Name: "example"}

// cursorOf builds a seeded backstop cursor whose dispatched set holds tags and
// whose floor is set — the steady state after the first cycle. A cursor with no
// floor is seeded on its next Poll (see the floor specs below).
func cursorOf(tags ...string) pkg.BackstopCursor {
	return pkg.BackstopCursor{DispatchedTags: tags, FloorEpoch: 1}
}

var _ = Describe("TagBackstop", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		dispatcher *mocks.BuildDispatcher
		backstop   pkg.TagBackstop
	)

	// epochs wires GetCommitEpoch to a fixed tag→committer-date table, so a
	// test can make API order and true recency disagree on purpose. An unknown
	// ref FAILS the test rather than defaulting to 0: a silent zero would stand
	// in for a wrong-ref lookup and let a broken comparison pass.
	epochs := func(table map[string]int64) {
		ghClient.GetCommitEpochStub = func(_ context.Context, _ pkg.Repo, ref string) (int64, error) {
			epoch, ok := table[ref]
			Expect(ok).To(BeTrue(), "unexpected GetCommitEpoch ref %q", ref)
			return epoch, nil
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		dispatcher = new(mocks.BuildDispatcher)
		backstop = pkg.NewTagBackstop(ghClient, dispatcher)
		// Default: the dispatch created a Job, so the tag is handled. Tests
		// that care about a skip or a defer override this.
		dispatcher.DispatchAndReportReturns(
			build.Result{JobName: "build-example-v1-2-3-20260101-000000-abcd"}, nil,
		)
	})

	It("dispatches the newest tag with the poll trigger on a cold cursor", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3", "v1.2.2"}, nil)
		epochs(map[string]int64{"v1.2.3": 200, "v1.2.2": 100})

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.3"))
		Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2"),
			"the older page tags are seeded on a cold cursor, not backfilled later")

		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
		_, req, trigger := dispatcher.DispatchAndReportArgsForCall(0)
		Expect(req.Repo).To(Equal("bborbe/example"))
		Expect(req.Tag).To(Equal("v1.2.3"))
		Expect(trigger).To(Equal(build.TriggerPoll),
			"the backstop must be distinguishable from the webhook path in logs")
	})

	It("passes the Repo through and dispatches the bare owner/name", func() {
		// Regression, found live on dev at v0.12.1 and not by these specs: the
		// backstop used to take repo.Key() and re-split it with repoFromKey,
		// which cuts on the FIRST "/". "github.com/bborbe/go-skeleton" therefore
		// parsed as Owner="github.com", Name="bborbe/go-skeleton", every GitHub
		// call asked for /repos/github.com/bborbe/go-skeleton/... , the 404 was
		// mapped to an empty tag list, and the backstop reported "nothing to do"
		// every cycle — the silent dead path this whole change exists to remove.
		// Both halves are asserted: the client sees the struct untouched, and the
		// build pipeline sees the bare form its own repoFromKey expects.
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 200})

		_, _, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())

		_, listed := ghClient.ListTagsArgsForCall(0)
		Expect(listed).To(Equal(exampleRepo),
			"the Repo must reach the client intact, never round-tripped through a string")

		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
		_, req, _ := dispatcher.DispatchAndReportArgsForCall(0)
		Expect(req.Repo).To(Equal("bborbe/example"),
			"build.Request.Repo is re-split by repoFromKey and must be the bare owner/name")
	})

	It("seeds older page tags on a cold cursor so the page is not backfilled", func() {
		// A repo with no backstop history must not dispatch its whole page one
		// tag per cycle after the first run.
		ghClient.ListTagsReturns([]string{"v1.2.3", "v1.2.2", "v1.2.1"}, nil)
		epochs(map[string]int64{"v1.2.3": 200, "v1.2.2": 100, "v1.2.1": 50})

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.3"))
		Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2", "v1.2.1"))

		_, secondTag, err := backstop.Poll(ctx, exampleRepo, next)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(BeEmpty())
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
	})

	It("stays silent when every tag on the page is already dispatched", func() {
		// Without this the backstop would re-dispatch every repo's tag on every
		// cycle and inflate filter_skipped_total{reason="image_exists"}.
		ghClient.ListTagsReturns([]string{"v1.2.3", "v1.2.2"}, nil)

		next, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3", "v1.2.2"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty())
		Expect(next.DispatchedTags).To(Equal([]string{"v1.2.3", "v1.2.2"}))
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
		Expect(ghClient.GetCommitEpochCallCount()).To(Equal(0),
			"the steady state must not pay for an epoch call")
	})

	It("dispatches both tags tied on one commit across successive poll cycles", func() {
		// Two tag names on one commit resolve to the same epoch. A single-tag
		// cursor dispatched the first and then masked the second forever.
		ghClient.ListTagsReturns([]string{"v1.2.5", "v1.2.4", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.5": 100, "v1.2.4": 100, "v1.2.3": 100})

		first, firstTag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(firstTag).To(Equal("v1.2.5"))
		Expect(first.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.5"))

		second, secondTag, err := backstop.Poll(ctx, exampleRepo, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(Equal("v1.2.4"))
		Expect(second.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.5", "v1.2.4"))

		_, thirdTag, err := backstop.Poll(ctx, exampleRepo, second)
		Expect(err).NotTo(HaveOccurred())
		Expect(thirdTag).To(BeEmpty())
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(2))
	})

	It("dispatches a backported tag cut on a commit older than the dispatched set", func() {
		// A hotfix cut on an old commit was dropped by the epoch filter and was
		// never recoverable. The dispatched set, not an epoch baseline, decides.
		ghClient.ListTagsReturns([]string{"v1.2.3", "v1.2.2"}, nil)
		epochs(map[string]int64{"v1.2.3": 100, "v1.2.2": 50})

		next, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.2"))
		Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2"))
	})

	It("migrates a legacy single-tag cursor without re-dispatching the page", func() {
		// The legacy cursor meant "everything up to v1.2.3 is done". Seeding the
		// dispatched set with every page tag at or older than it preserves that
		// meaning; only the genuinely new tag is dispatched.
		ghClient.ListTagsReturns([]string{"v1.3.0", "v1.2.3", "v1.2.2", "v1.2.1"}, nil)
		epochs(map[string]int64{"v1.3.0": 200, "v1.2.3": 100, "v1.2.2": 50, "v1.2.1": 40})

		next, tag, err := backstop.Poll(
			ctx, exampleRepo, pkg.BackstopCursor{LastBuiltTag: "v1.2.3"},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.3.0"))
		Expect(next.LastBuiltTag).To(BeEmpty(), "the legacy field is migrated once")
		Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2", "v1.2.1", "v1.3.0"))

		_, secondTag, err := backstop.Poll(ctx, exampleRepo, next)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(BeEmpty(),
			"the older page tags were seeded, not re-dispatched on the next cycle")
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
	})

	It("prunes dispatched tags that are no longer on the page", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 100})

		next, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3", "v0.1.0"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty())
		Expect(next.DispatchedTags).To(Equal([]string{"v1.2.3"}))
	})

	It("dispatches a tag whose commit is newer than the dispatched set", func() {
		ghClient.ListTagsReturns([]string{"v1.3.0", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.3.0": 200, "v1.2.3": 100})

		_, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.3.0"))
	})

	It("falls back to a later entry when API order and true recency disagree", func() {
		// The ordering decision's core fixture: GitHub returned an older tag
		// first and the newest one deeper in the page, so taking the first
		// entry would have dispatched a stale build.
		ghClient.ListTagsReturns([]string{"v1.2.2", "v1.3.0", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.2": 50, "v1.3.0": 200, "v1.2.3": 100})

		_, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.3.0"),
			"the first entry is a candidate, not an answer")
	})

	It("dispatches the tag with the greatest epoch, not the first undispatched one", func() {
		// Two entries are both undispatched. Dispatching the first would let a
		// smaller-epoch tag win and delay the newest build.
		ghClient.ListTagsReturns([]string{"v1.2.4", "v1.3.0", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.4": 100, "v1.3.0": 200, "v1.2.3": 100})

		_, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.3.0"))
	})

	It("scans past a dispatched first entry when a newer tag sits deeper", func() {
		// The old index-0 shortcut trusted API order; set membership is now
		// checked per entry, so a reordered page is scanned for the newest tag.
		ghClient.ListTagsReturns([]string{"v1.2.3", "v1.3.0"}, nil)
		epochs(map[string]int64{"v1.2.3": 100, "v1.3.0": 200})

		_, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.3.0"))
	})

	It("dispatches a new tag name on an already-built commit", func() {
		// The image is keyed by tag name, so v1.2.4 on v1.2.3's commit has no
		// image yet and must build.
		ghClient.ListTagsReturns([]string{"v1.2.4", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.4": 100, "v1.2.3": 100})

		_, tag, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.4"))
		Expect(ghClient.GetCommitEpochCallCount()).To(BeNumerically(">", 0),
			"the tie must be decided by comparing epochs, not by an early return")
	})

	It("stops the scan between entries when the context is cancelled mid-scan", func() {
		// Cancelling on entry proves nothing about the loop; this cancels after
		// the first candidate resolves and asserts the remaining tags are never
		// looked up.
		scanCtx, cancel := context.WithCancel(context.Background())
		ghClient.ListTagsReturns([]string{"v1.2.2", "v1.2.1", "v1.2.3"}, nil)
		candidateCalls := 0
		ghClient.GetCommitEpochStub = func(_ context.Context, _ pkg.Repo, ref string) (int64, error) {
			if ref == "v1.2.3" {
				return 100, nil
			}
			candidateCalls++
			if candidateCalls == 1 {
				cancel()
			}
			return 50, nil
		}

		_, _, err := backstop.Poll(scanCtx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("cancelled"))
		Expect(candidateCalls).To(Equal(1),
			"the scan must stop before resolving the remaining entries")
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It("stops the scan when the context is already cancelled", func() {
		// The scan is the only path that can spend a whole page of API calls, so
		// a cancelled cycle must stop there rather than keep going.
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		ghClient.ListTagsReturns([]string{"v1.2.2", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.2": 50, "v1.2.3": 100})

		_, _, err := backstop.Poll(cancelled, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).To(HaveOccurred())
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It(
		"dispatches the newest tag when the legacy cursor names a tag that no longer exists",
		func() {
			// A deleted or rewound tag must not wedge the backstop forever.
			ghClient.ListTagsReturns([]string{"v1.2.3", "v1.2.2"}, nil)
			epochs(map[string]int64{"v1.2.3": 200, "v1.2.2": 100})

			next, tag, err := backstop.Poll(
				ctx, exampleRepo, pkg.BackstopCursor{LastBuiltTag: "v1.1.0"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(tag).To(Equal("v1.2.3"))
			Expect(next.LastBuiltTag).To(BeEmpty())
			Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2"))
		},
	)

	It("stays silent when the repo has no tags", func() {
		ghClient.ListTagsReturns(nil, nil)

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty())
		Expect(next).To(Equal(pkg.BackstopCursor{}))
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It("propagates a dispatch failure without recording the tag", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 200})
		dispatcher.DispatchAndReportReturns(
			build.Result{}, errors.Errorf(ctx, "cluster unreachable"),
		)

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).To(HaveOccurred())
		Expect(tag).To(BeEmpty(), "a failed dispatch must not be recorded as handled")
		Expect(next.DispatchedTags).NotTo(ContainElement("v1.2.3"))
	})

	It("propagates a tag-listing failure", func() {
		ghClient.ListTagsReturns(nil, errors.Errorf(ctx, "rate limited"))

		_, _, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).To(HaveOccurred())
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It("propagates a failure resolving a seed tag's epoch on a legacy cursor", func() {
		ghClient.ListTagsReturns([]string{"v1.3.0", "v1.2.3"}, nil)
		ghClient.GetCommitEpochReturns(0, errors.Errorf(ctx, "boom"))

		_, _, err := backstop.Poll(
			ctx, exampleRepo, pkg.BackstopCursor{LastBuiltTag: "v1.2.3"},
		)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("epoch seed tag="))
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It("propagates a failure resolving a candidate tag's epoch", func() {
		// Distinct from the legacy-cursor failure above: the two wrap different
		// messages, and only one of them means the cursor is unusable.
		ghClient.ListTagsReturns([]string{"v1.3.0", "v1.2.3"}, nil)
		ghClient.GetCommitEpochStub = func(_ context.Context, _ pkg.Repo, ref string) (int64, error) {
			if ref == "v1.2.3" {
				return 100, nil
			}
			return 0, errors.Errorf(ctx, "boom")
		}

		_, _, err := backstop.Poll(ctx, exampleRepo, cursorOf("v1.2.3"))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("epoch candidate tag="))
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	// Regression, 2026-12: a dispatch that skipped was a nil error, so Poll
	// could not tell it from a build and returned the tag as handled — the
	// cursor advanced and the tag was never retried. Six release tags on
	// bborbe/agent-sentry-issue-analyzer were lost this way.
	It("does not record a tag whose dispatch skipped for a fault", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 200})
		dispatcher.DispatchAndReportReturns(
			build.Result{Reason: build.ReasonUnrenderedToken}, nil,
		)

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty(),
			"a fault skip must leave the dispatched set alone so the next cycle retries")
		Expect(next.DispatchedTags).NotTo(ContainElement("v1.2.3"))
	})

	It("does not record a tag the build cap deferred", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 200})
		dispatcher.DispatchAndReportReturns(
			build.Result{Reason: build.ReasonBuildCapReached}, nil,
		)

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty(),
			"a deferral is a queue, not a finished build")
		Expect(next.DispatchedTags).NotTo(ContainElement("v1.2.3"))
	})

	It("records a tag whose image is already published", func() {
		ghClient.ListTagsReturns([]string{"v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.3": 200})
		dispatcher.DispatchAndReportReturns(
			build.Result{Reason: build.ReasonImageExists}, nil,
		)

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.3"),
			"an existing image is settled — retrying it every cycle is the spam this avoids")
		Expect(next.DispatchedTags).To(Equal([]string{"v1.2.3"}))
	})
})

var _ = Describe("NewTagBackstop", func() {
	It("returns a no-op backstop when there is no dispatcher", func() {
		backstop := pkg.NewTagBackstop(new(mocks.GitHubClient), nil)

		next, tag, err := backstop.Poll(context.Background(), exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty())
		Expect(next).To(Equal(pkg.BackstopCursor{}))
	})
})

// The floor bounds the first seeding: a cursor without a floor — cold, legacy
// LastBuiltTag, or half-way through a walk — records every page tag older than
// the newest as dispatched and can dispatch at most the newest tag. A tag tied
// with the floor or cut later on an older commit is not in the set and is
// still built.
var _ = Describe("TagBackstop floor", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		dispatcher *mocks.BuildDispatcher
		backstop   pkg.TagBackstop
	)

	epochs := func(table map[string]int64) {
		ghClient.GetCommitEpochStub = func(_ context.Context, _ pkg.Repo, ref string) (int64, error) {
			epoch, ok := table[ref]
			Expect(ok).To(BeTrue(), "unexpected GetCommitEpoch ref %q", ref)
			return epoch, nil
		}
	}

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		dispatcher = new(mocks.BuildDispatcher)
		backstop = pkg.NewTagBackstop(ghClient, dispatcher)
		dispatcher.DispatchAndReportReturns(
			build.Result{JobName: "build-example-v1-2-3-20260101-000000-abcd"}, nil,
		)
	})

	It("dispatches at most the newest tag on a cold cursor and records the floor", func() {
		ghClient.ListTagsReturns([]string{"v0.31.4", "v0.31.3", "v0.31.2", "v0.31.1"}, nil)
		epochs(map[string]int64{"v0.31.4": 400, "v0.31.3": 300, "v0.31.2": 200, "v0.31.1": 100})

		next, tag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v0.31.4"))
		Expect(next.FloorEpoch).To(Equal(int64(400)))
		Expect(next.DispatchedTags).To(ConsistOf("v0.31.4", "v0.31.3", "v0.31.2", "v0.31.1"))

		_, secondTag, err := backstop.Poll(ctx, exampleRepo, next)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(BeEmpty(), "the seeded page must not walk back through old tags")
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
	})

	It(
		"stops a legacy cursor with an old LastBuiltTag from walking back through every newer tag",
		func() {
			// The prod shape: the restored StatefulSet cursor carried a
			// LastBuiltTag from weeks before; the legacy baseline seeded only tags
			// at or older than it, so every tag released since was undispatched
			// and the backstop rebuilt them newest-first, one per cycle.
			ghClient.ListTagsReturns([]string{"v0.31.4", "v0.31.3", "v0.31.2", "v0.30.0"}, nil)
			epochs(map[string]int64{"v0.31.4": 400, "v0.31.3": 300, "v0.31.2": 200, "v0.30.0": 100})

			next, tag, err := backstop.Poll(
				ctx, exampleRepo, pkg.BackstopCursor{LastBuiltTag: "v0.30.0"},
			)
			Expect(err).NotTo(HaveOccurred())
			Expect(tag).To(Equal("v0.31.4"), "only the newest tag may be dispatched")
			Expect(next.FloorEpoch).To(Equal(int64(400)))
			Expect(next.LastBuiltTag).To(BeEmpty())
			Expect(next.DispatchedTags).To(ConsistOf("v0.31.4", "v0.31.3", "v0.31.2", "v0.30.0"))

			_, secondTag, err := backstop.Poll(ctx, exampleRepo, next)
			Expect(err).NotTo(HaveOccurred())
			Expect(secondTag).To(BeEmpty(), "no walk back to v0.31.3, v0.31.2 or v0.30.0")
			Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1))
		},
	)

	It("stops a half-walked cursor (dispatched set, no floor) without dispatching", func() {
		// datadir-github-release-watcher-0 at 2026-12-29: a non-empty
		// DispatchedTags from the walk (v0.31.4, v0.31.3) and no floor.
		ghClient.ListTagsReturns(
			[]string{"v0.31.4", "v0.31.3", "v0.31.2", "v0.31.1", "v0.30.0"}, nil,
		)
		epochs(map[string]int64{
			"v0.31.4": 400, "v0.31.3": 300, "v0.31.2": 200, "v0.31.1": 100, "v0.30.0": 50,
		})

		next, tag, err := backstop.Poll(
			ctx, exampleRepo,
			pkg.BackstopCursor{DispatchedTags: []string{"v0.31.4", "v0.31.3"}},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(BeEmpty(), "the newest tag is already dispatched — the walk must stop")
		Expect(next.FloorEpoch).To(Equal(int64(400)))
		Expect(next.DispatchedTags).To(
			ConsistOf("v0.31.4", "v0.31.3", "v0.31.2", "v0.31.1", "v0.30.0"),
		)

		_, secondTag, err := backstop.Poll(ctx, exampleRepo, next)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(BeEmpty())
		Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(0))
	})

	It("dispatches a backported tag cut after the floor on an older commit", func() {
		// The floor is a seeding marker, not an epoch filter: a hotfix tag
		// cut on an old commit after the floor is not in the set and must build.
		ghClient.ListTagsReturns([]string{"v1.2.4-hotfix", "v1.2.3", "v1.2.2"}, nil)
		epochs(map[string]int64{"v1.2.4-hotfix": 50, "v1.2.3": 100, "v1.2.2": 50})

		next, tag, err := backstop.Poll(
			ctx, exampleRepo,
			pkg.BackstopCursor{DispatchedTags: []string{"v1.2.3", "v1.2.2"}, FloorEpoch: 100},
		)
		Expect(err).NotTo(HaveOccurred())
		Expect(tag).To(Equal("v1.2.4-hotfix"))
		Expect(next.DispatchedTags).To(ConsistOf("v1.2.3", "v1.2.2", "v1.2.4-hotfix"))
		Expect(next.FloorEpoch).To(Equal(int64(100)))
	})

	It("keeps a tied pair on the floor's commit both dispatched", func() {
		ghClient.ListTagsReturns([]string{"v1.2.4", "v1.2.3"}, nil)
		epochs(map[string]int64{"v1.2.4": 100, "v1.2.3": 100})

		first, firstTag, err := backstop.Poll(ctx, exampleRepo, pkg.BackstopCursor{})
		Expect(err).NotTo(HaveOccurred())
		Expect(firstTag).To(Equal("v1.2.4"))
		Expect(first.FloorEpoch).To(Equal(int64(100)))

		second, secondTag, err := backstop.Poll(ctx, exampleRepo, first)
		Expect(err).NotTo(HaveOccurred())
		Expect(secondTag).To(Equal("v1.2.3"),
			"the tied tag shares the floor epoch and is still built")
		Expect(second.DispatchedTags).To(ConsistOf("v1.2.4", "v1.2.3"))
	})
})
