// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/bborbe/cqrs/base"
	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

var _ = Describe("pkg.Watcher record-after-success", func() {
	const headSHA = "d630ef3526cfc57fbdccd9ba53c5c3a02945e407"

	var (
		ctx           context.Context
		ghClient      *mocks.GitHubClient
		publisher     *mocks.TaskPublisher
		metrics       *mocks.Metrics
		awaiter       *mocks.PublishResultAwaiter
		cursorPath    string
		tmpDir        string
		staticFilters filter.TaskCreationFilter
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-record-after-success-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")

		ghClient = &mocks.GitHubClient{}
		publisher = &mocks.TaskPublisher{}
		metrics = &mocks.Metrics{}
		awaiter = &mocks.PublishResultAwaiter{}

		staticFilters = filter.TaskCreationFilters{
			filter.NewRepoAllowlistFilter(nil),
			filter.NewEmptyUnreleasedFilter(),
			filter.NewAutoReleaseFilter(),
		}
		ghClient.ListReposReturns([]pkg.Repo{
			{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
		}, nil)
		ghClient.GetMasterSHAReturns(headSHA, nil)
		ghClient.GetChangelogContentReturns(
			[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"), nil,
		)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
			Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
		}, nil)
	})

	AfterEach(func() {
		_ = os.RemoveAll(tmpDir) // #nosec G104 -- best-effort temp dir cleanup
	})

	newWatcher := func() pkg.Watcher {
		return pkg.NewWatcherWithResultAwaiter(
			ghClient,
			publisher,
			metrics,
			cursorPath,
			"bborbe",
			staticFilters,
			0,
			nil,
			awaiter,
			50*time.Millisecond,
		)
	}

	It(
		"re-emits on the next poll when the first create-task result failed (regression: was skipped as sha_unchanged)",
		func() {
			publisher.PublishCreateReturnsOnCall(0, "req-failed", true)
			publisher.PublishCreateReturnsOnCall(1, "req-ok", true)
			awaiter.AwaitReturns(map[base.RequestID]base.Result{
				"req-failed": {
					RequestID: "req-failed",
					Success:   false,
					Message:   "create-task failed: unexpected status 502",
				},
				"req-ok": {
					RequestID: "req-ok",
					Success:   true,
				},
			})

			w := newWatcher()
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			// The failed create-task must NOT advance the cursor.
			loaded, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			state := loaded.Repos["github.com/bborbe/docker-utils"]
			Expect(state).NotTo(BeNil())
			Expect(state.LastSeenMasterSHA).To(BeEmpty())
			Expect(state.PendingSHA).To(Equal(headSHA))
			// The consumed failure request id is cleared so the next poll
			// re-emits immediately instead of re-awaiting it for the timeout.
			Expect(state.PendingRequestID).To(BeEmpty())

			// Second poll at the same head SHA must re-emit, not skip, and must
			// not re-await the consumed failure request id.
			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(publisher.PublishCreateCallCount()).To(Equal(2))
			_, secondRelease := publisher.PublishCreateArgsForCall(1)
			Expect(secondRelease.HeadSHA).To(Equal(headSHA))
			_, awaited := awaiter.AwaitArgsForCall(1)
			Expect(awaited).To(ConsistOf(base.RequestID("req-ok")))

			// The successful result advances the cursor and clears pending.
			loaded, err = pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			state = loaded.Repos["github.com/bborbe/docker-utils"]
			Expect(state.LastSeenMasterSHA).To(Equal(headSHA))
			Expect(state.PendingSHA).To(BeEmpty())
			Expect(state.PendingRequestID).To(BeEmpty())

			// Third poll at the same head SHA skips as sha_unchanged.
			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(publisher.PublishCreateCallCount()).To(Equal(2))
		},
	)

	It("advances the cursor on a success result and skips the next poll", func() {
		publisher.PublishCreateReturns("req-ok", true)
		awaiter.AwaitReturns(map[base.RequestID]base.Result{
			"req-ok": {RequestID: "req-ok", Success: true},
		})

		w := newWatcher()
		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))

		loaded, err := pkg.LoadCursor(ctx, cursorPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(
			loaded.Repos["github.com/bborbe/docker-utils"].LastSeenMasterSHA,
		).To(Equal(headSHA))

		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
	})

	It(
		"leaves the repo pending and re-emits when no result arrives within the wait timeout",
		func() {
			publisher.PublishCreateReturnsOnCall(0, "req-missing", true)
			publisher.PublishCreateReturnsOnCall(1, "req-ok", true)
			awaiter.AwaitReturns(map[base.RequestID]base.Result{
				"req-ok": {RequestID: "req-ok", Success: true},
			})

			w := newWatcher()
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			loaded, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			state := loaded.Repos["github.com/bborbe/docker-utils"]
			Expect(state.LastSeenMasterSHA).To(BeEmpty())
			Expect(state.PendingSHA).To(Equal(headSHA))

			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(publisher.PublishCreateCallCount()).To(Equal(2))
			loaded, err = pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(
				loaded.Repos["github.com/bborbe/docker-utils"].LastSeenMasterSHA,
			).To(Equal(headSHA))
		},
	)

	It(
		"treats the controller's benign ErrTaskAlreadyExists failure as success (task file exists)",
		func() {
			publisher.PublishCreateReturns("req-exists", true)
			awaiter.AwaitReturns(map[base.RequestID]base.Result{
				"req-exists": {
					RequestID: "req-exists",
					Success:   false,
					Message:   `title "Release bborbe-docker-utils d630ef3" occupied for task abc: task file already exists at title path`,
				},
			})

			w := newWatcher()
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			loaded, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			state := loaded.Repos["github.com/bborbe/docker-utils"]
			Expect(state.LastSeenMasterSHA).To(Equal(headSHA))
			Expect(state.PendingSHA).To(BeEmpty())

			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		},
	)

	It("settles a late success at the start of the next poll without re-emitting", func() {
		publisher.PublishCreateReturns("req-late", true)
		awaiter.AwaitReturnsOnCall(0, nil)
		awaiter.AwaitReturnsOnCall(1, map[base.RequestID]base.Result{
			"req-late": {RequestID: "req-late", Success: true},
		})

		w := newWatcher()
		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(w.Poll(ctx, false, "")).To(Succeed())

		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		_, awaited := awaiter.AwaitArgsForCall(1)
		Expect(awaited).To(ConsistOf(base.RequestID("req-late")))
		loaded, err := pkg.LoadCursor(ctx, cursorPath)
		Expect(err).NotTo(HaveOccurred())
		state := loaded.Repos["github.com/bborbe/docker-utils"]
		Expect(state.LastSeenMasterSHA).To(Equal(headSHA))
		Expect(state.PendingRequestID).To(BeEmpty())
	})
})
