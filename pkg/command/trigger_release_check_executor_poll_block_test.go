// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package command_test

import (
	"context"
	"path/filepath"

	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/build"
	"github.com/bborbe/github-release-watcher/pkg/command"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

// A consumed command must never wait for a running poll cycle. On v0.19.3 the
// executor called Watcher.Poll, which blocked on the poll mutex for the whole
// running cycle (66 minutes measured on prod 2026-12-29); the command's
// 5-minute expiry then dropped every command queued behind it — including the
// tag command that had already dispatched. These specs hold the poll lock with
// a real running cycle and assert the command completes and the next one is
// processed.
var _ = Describe("executor does not wait for a running poll cycle", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		cursorPath string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		metrics = new(mocks.Metrics)
		cursorPath = filepath.Join(GinkgoT().TempDir(), "cursor.json")

		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils"}}, nil,
		)
		ghClient.GetMasterSHAReturns("sha1", nil)
		ghClient.GetChangelogContentReturns([]byte("## Unreleased\n\n"), nil)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{}, nil)
	})

	It(
		"dispatches a tag command and processes the next command while a poll cycle holds the lock",
		func() {
			entered := make(chan struct{})
			release := make(chan struct{})
			backstop := new(mocks.TagBackstop)
			backstop.PollStub = func(
				_ context.Context,
				_ pkg.Repo,
				cursor pkg.BackstopCursor,
			) (pkg.BackstopCursor, string, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				<-release
				return cursor, "", nil
			}

			w := pkg.NewWatcher(
				ghClient, publisher, metrics, cursorPath, "bborbe",
				filter.TaskCreationFilters{}, 0, backstop,
			)

			// A poll cycle is running and holds the poll mutex.
			pollDone := make(chan error, 1)
			go func() {
				pollDone <- w.Poll(ctx, false, "")
			}()
			Eventually(entered).Should(BeClosed())

			dispatcher := new(mocks.BuildDispatcher)

			tagCommand := newCommandObject(command.TriggerReleaseCheckCommand{
				Scope: "bborbe/docker-utils",
				Tag:   "v1.2.3",
			})
			first := make(chan error, 1)
			go func() {
				_, _, err := command.RunTriggerReleaseCheck(ctx, nil, tagCommand, w, dispatcher)
				first <- err
			}()
			// Fails on v0.19.3: Poll blocks on the mutex until the running cycle ends.
			Eventually(first).Should(Receive(BeNil()))

			Expect(dispatcher.DispatchCallCount()).To(Equal(1))
			_, req, trigger := dispatcher.DispatchArgsForCall(0)
			Expect(req.Repo).To(Equal("bborbe/docker-utils"))
			Expect(req.Tag).To(Equal("v1.2.3"))
			Expect(trigger).To(Equal(build.TriggerWebhook))
			Expect(backstop.PollCallCount()).To(Equal(1),
				"the command-triggered poll must be skipped while a cycle runs")

			// The next command is processed too: the consumer is not stuck behind
			// the running cycle.
			nextCommand := newCommandObject(command.TriggerReleaseCheckCommand{
				Scope: "bborbe/docker-utils",
			})
			second := make(chan error, 1)
			go func() {
				_, _, err := command.RunTriggerReleaseCheck(ctx, nil, nextCommand, w, dispatcher)
				second <- err
			}()
			Eventually(second).Should(Receive(BeNil()))
			Expect(backstop.PollCallCount()).To(Equal(1),
				"no command-triggered cycle may run while the lock is held")

			close(release)
			Eventually(pollDone).Should(Receive(BeNil()))
		},
	)

	It(
		"records the tag once when the running backstop hits the tag the webhook just dispatched",
		func() {
			entered := make(chan struct{})
			release := make(chan struct{})
			ghClient.ListTagsStub = func(_ context.Context, _ pkg.Repo) ([]string, error) {
				select {
				case <-entered:
				default:
					close(entered)
				}
				<-release
				return []string{"v1.2.3"}, nil
			}
			ghClient.GetCommitEpochReturns(100, nil)

			dispatcher := new(mocks.BuildDispatcher)
			// The real dispatcher answers job-exists for a tag whose Job the
			// webhook dispatch just created (admit matches the active Job by tag).
			dispatcher.DispatchAndReportReturns(
				build.Result{Reason: build.ReasonJobExists}, nil,
			)

			w := pkg.NewWatcher(
				ghClient, publisher, metrics, cursorPath, "bborbe",
				filter.TaskCreationFilters{}, 0,
				pkg.NewTagBackstop(ghClient, dispatcher),
			)

			// The running cycle is blocked inside the backstop's tag list.
			pollDone := make(chan error, 1)
			go func() {
				pollDone <- w.Poll(ctx, false, "")
			}()
			Eventually(entered).Should(BeClosed())

			tagCommand := newCommandObject(command.TriggerReleaseCheckCommand{
				Scope: "bborbe/docker-utils",
				Tag:   "v1.2.3",
			})
			first := make(chan error, 1)
			go func() {
				_, _, err := command.RunTriggerReleaseCheck(ctx, nil, tagCommand, w, dispatcher)
				first <- err
			}()
			Eventually(first).Should(Receive(BeNil()))

			Expect(dispatcher.DispatchCallCount()).To(Equal(1),
				"the webhook path dispatches the tag")
			_, req, trigger := dispatcher.DispatchArgsForCall(0)
			Expect(req.Tag).To(Equal("v1.2.3"))
			Expect(trigger).To(Equal(build.TriggerWebhook))

			// The running cycle's backstop now hits the same tag.
			close(release)
			Eventually(pollDone).Should(Receive(BeNil()))

			Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1),
				"the backstop dispatches the same tag once; job-exists marks it handled")
			_, pollReq, pollTrigger := dispatcher.DispatchAndReportArgsForCall(0)
			Expect(pollReq.Tag).To(Equal("v1.2.3"))
			Expect(pollTrigger).To(Equal(build.TriggerPoll))

			cursor, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(cursor.Repos).To(HaveKey("github.com/bborbe/docker-utils"))
			Expect(cursor.Repos["github.com/bborbe/docker-utils"].DispatchedTags).
				To(ContainElement("v1.2.3"),
					"the backstop must record the tag so the next cycle does not retry it")

			// The next cycle does not dispatch the same tag again.
			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(dispatcher.DispatchAndReportCallCount()).To(Equal(1),
				"a recorded tag must not be dispatched a second time")
		},
	)
})
