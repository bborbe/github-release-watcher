// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

var _ = Describe("pkg.Watcher.Poll", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		cursorPath string
		tmpDir     string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-poll-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")

		ghClient = &mocks.GitHubClient{}
		publisher = &mocks.TaskPublisher{}
		metrics = &mocks.Metrics{}
	})

	AfterEach(func() {
		_ = os.RemoveAll(tmpDir) // #nosec G104 -- best-effort temp dir cleanup
	})

	Describe("Poll publishes one task per non-skipped repo and saves cursor", func() {
		var staticFilters filter.TaskCreationFilter

		BeforeEach(func() {
			staticFilters = filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}

			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
				{Owner: "bborbe", Name: "empty-repo", DefaultBranch: "main"},
			}, nil)

			ghClient.GetMasterSHAStub = func(_ context.Context, r pkg.Repo) (string, error) {
				if r.Name == "docker-utils" {
					return "d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil
				}
				return "abc123def456789", nil
			}

			ghClient.GetChangelogContentStub = func(_ context.Context, r pkg.Repo) ([]byte, error) {
				if r.Name == "docker-utils" {
					return []byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"), nil
				}
				// empty-repo: no unreleased entries
				return []byte("## Unreleased\n\n## v0.0.1\n"), nil
			}

			ghClient.GetMaintainerConfigStub = func(_ context.Context, r pkg.Repo) (maintainerconfig.MaintainerConfig, error) {
				return maintainerconfig.MaintainerConfig{
					Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
				}, nil
			}

			publisher.PublishCreateReturns("", true)
		})

		It("Poll publishes one task per non-skipped repo and saves cursor", func() {
			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters, 0, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())

			// Only docker-utils passes through (empty-repo skipped by EmptyUnreleasedFilter)
			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
			_, release := publisher.PublishCreateArgsForCall(0)
			Expect(release.Repo.Name).To(Equal("docker-utils"))
			Expect(release.HeadSHA).To(Equal("d630ef3526cfc57fbdccd9ba53c5c3a02945e407"))
			Expect(release.CurrentVersion).To(Equal("v1.7.7"))
			Expect(release.UnreleasedBullets).To(Equal(1))

			// Cursor file was written
			_, err := os.Stat(cursorPath)
			Expect(err).NotTo(HaveOccurred())

			loaded, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(
				loaded.Repos["github.com/bborbe/docker-utils"].LastSeenMasterSHA,
			).To(Equal("d630ef3526cfc57fbdccd9ba53c5c3a02945e407"))
			// empty-repo was skipped — no cursor entry
			_, exists := loaded.Repos["github.com/bborbe/empty-repo"]
			Expect(exists).To(BeFalse())

			// Metrics
			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("success"))
			Expect(metrics.IncFilterSkippedCallCount()).To(Equal(1))
			Expect(metrics.IncFilterSkippedArgsForCall(0)).To(Equal("empty_unreleased"))
			Expect(metrics.IncReposScannedCallCount()).To(Equal(1))
			Expect(metrics.IncReposScannedArgsForCall(0)).To(Equal(2))
		})
	})

	Describe("Poll fork trust gate", func() {
		var staticFilters filter.TaskCreationFilter

		BeforeEach(func() {
			staticFilters = filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
				filter.NewForkFilter(),
			}

			ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
			ghClient.GetChangelogContentReturns(
				[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"),
				nil,
			)
			publisher.PublishCreateReturns("", true)
		})

		It("publishes a fork's release when AllowFork is true", func() {
			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "a-fork", DefaultBranch: "master", Fork: true},
			}, nil)
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				Release: maintainerconfig.ReleaseConfig{AutoRelease: true, AllowFork: true},
			}, nil)

			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters,
				0, nil,
			)
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
			_, release := publisher.PublishCreateArgsForCall(0)
			Expect(release.Repo.Name).To(Equal("a-fork"))
			Expect(metrics.IncFilterSkippedCallCount()).To(Equal(0))
		})

		It("skips a fork's release with 'fork' label when AllowFork is false", func() {
			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "a-fork", DefaultBranch: "master", Fork: true},
			}, nil)
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				Release: maintainerconfig.ReleaseConfig{AutoRelease: true, AllowFork: false},
			}, nil)

			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters,
				0, nil,
			)
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(publisher.PublishCreateCallCount()).To(Equal(0))
			Expect(metrics.IncFilterSkippedCallCount()).To(Equal(1))
			Expect(metrics.IncFilterSkippedArgsForCall(0)).To(Equal("fork"))
		})

		It("publishes a non-fork's release unchanged regardless of AllowFork", func() {
			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master", Fork: false},
			}, nil)
			ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
				Release: maintainerconfig.ReleaseConfig{AutoRelease: true, AllowFork: false},
			}, nil)

			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters,
				0, nil,
			)
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
			_, release := publisher.PublishCreateArgsForCall(0)
			Expect(release.Repo.Name).To(Equal("docker-utils"))
			Expect(metrics.IncFilterSkippedCallCount()).To(Equal(0))
		})
	})

	Describe("Poll aborts cycle and skips cursor save on ListRepos rate-limit", func() {
		BeforeEach(func() {
			ghClient.ListReposReturns(nil, pkg.ErrRateLimited)
		})

		It("Poll aborts cycle and skips cursor save on ListRepos rate-limit", func() {
			staticFilters := filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}
			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters, 0, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("rate_limited"))
			Expect(publisher.PublishCreateCallCount()).To(Equal(0))

			// Cursor file was NOT written
			_, err := os.Stat(cursorPath)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})
	})

	Describe("Poll aborts cycle and skips cursor save on ListRepos github_error", func() {
		BeforeEach(func() {
			ghClient.ListReposReturns(nil, stderrors.New("500 internal error"))
		})

		It("Poll aborts cycle and skips cursor save on ListRepos github_error", func() {
			staticFilters := filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}
			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters, 0, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("github_error"))
			Expect(publisher.PublishCreateCallCount()).To(Equal(0))

			_, err := os.Stat(cursorPath)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})
	})

	Describe(
		"Poll prunes individual repos with transient GetMasterSHA errors and continues",
		func() {
			BeforeEach(func() {
				ghClient.ListReposReturns([]pkg.Repo{
					{Owner: "bborbe", Name: "failing-repo", DefaultBranch: "master"},
					{Owner: "bborbe", Name: "good-repo", DefaultBranch: "main"},
				}, nil)

				ghClient.GetMasterSHAStub = func(_ context.Context, r pkg.Repo) (string, error) {
					if r.Name == "failing-repo" {
						return "", stderrors.New("transient network error")
					}
					return "abc123def456789", nil
				}

				ghClient.GetChangelogContentStub = func(_ context.Context, r pkg.Repo) ([]byte, error) {
					return []byte("## Unreleased\n\n- fix bug\n\n## v2.0.0\n"), nil
				}

				ghClient.GetMaintainerConfigReturns(
					maintainerconfig.MaintainerConfig{
						Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
					},
					nil,
				)
				publisher.PublishCreateReturns("", true)
			})

			It(
				"Poll prunes individual repos with transient GetMasterSHA errors and continues",
				func() {
					staticFilters := filter.TaskCreationFilters{
						filter.NewRepoAllowlistFilter(nil),
						filter.NewEmptyUnreleasedFilter(),
						filter.NewAutoReleaseFilter(),
					}
					w := pkg.NewWatcher(
						ghClient,
						publisher,
						metrics,
						cursorPath,
						"bborbe",
						staticFilters, 0, nil,
					)

					Expect(w.Poll(ctx, false, "")).To(Succeed())

					Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
					Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("success"))

					// Only good-repo was published
					Expect(publisher.PublishCreateCallCount()).To(Equal(1))
					_, release := publisher.PublishCreateArgsForCall(0)
					Expect(release.Repo.Name).To(Equal("good-repo"))

					// Cursor saved with only good-repo's entry
					loaded, err := pkg.LoadCursor(ctx, cursorPath)
					Expect(err).NotTo(HaveOccurred())
					_, exists := loaded.Repos["github.com/bborbe/good-repo"]
					Expect(exists).To(BeTrue())
					_, exists = loaded.Repos["github.com/bborbe/failing-repo"]
					Expect(exists).To(BeFalse())
				},
			)
		},
	)

	Describe("Poll aborts mid-cycle on per-repo rate-limit during GetChangelogContent", func() {
		BeforeEach(func() {
			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "rate-limited-repo", DefaultBranch: "master"},
				{Owner: "bborbe", Name: "other-repo", DefaultBranch: "main"},
			}, nil)

			ghClient.GetMasterSHAStub = func(_ context.Context, r pkg.Repo) (string, error) {
				if r.Name == "rate-limited-repo" {
					return "sha1abc123", nil
				}
				return "sha2def456", nil
			}

			ghClient.GetChangelogContentStub = func(_ context.Context, r pkg.Repo) ([]byte, error) {
				if r.Name == "rate-limited-repo" {
					return nil, pkg.ErrRateLimited
				}
				return []byte("## Unreleased\n\n- bugfix\n\n## v1.0.0\n"), nil
			}

			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{
					Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
				},
				nil,
			)
		})

		It("Poll aborts mid-cycle on per-repo rate-limit during GetChangelogContent", func() {
			staticFilters := filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}
			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters, 0, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())

			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("rate_limited"))

			// Neither repo published (cycle aborted mid-way)
			Expect(publisher.PublishCreateCallCount()).To(Equal(0))

			// No cursor file
			_, err := os.Stat(cursorPath)
			Expect(os.IsNotExist(err)).To(BeTrue())
		})
	})

	Describe("Poll updates cursor only for repos that successfully publish", func() {
		BeforeEach(func() {
			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
			}, nil)

			ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
			ghClient.GetChangelogContentReturns(
				[]byte("## Unreleased\n\n- entry\n\n## v1.7.7\n"),
				nil,
			)
			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{
					Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
				},
				nil,
			)

			// Simulate Kafka send failure — PublishCreate returns false
			publisher.PublishCreateReturns("", false)
		})

		It("Poll updates cursor only for repos that successfully publish", func() {
			staticFilters := filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}
			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				staticFilters, 0, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())

			// Poll itself succeeds
			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("success"))

			// Cursor file exists (the Poll itself ran to completion)
			_, err := os.Stat(cursorPath)
			Expect(err).NotTo(HaveOccurred())

			// But cursor has no entry for docker-utils (publish failed)
			loaded, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			_, exists := loaded.Repos["github.com/bborbe/docker-utils"]
			Expect(exists).To(BeFalse())
		})
	})

	Describe(
		"Poll(ctx, true) reconsiders repos whose head SHA matches the cursor (spec 071)",
		func() {
			var staticFilters filter.TaskCreationFilter

			BeforeEach(func() {
				staticFilters = filter.TaskCreationFilters{
					filter.NewRepoAllowlistFilter(nil),
					filter.NewEmptyUnreleasedFilter(),
					filter.NewAutoReleaseFilter(),
				}

				ghClient.ListReposReturns([]pkg.Repo{
					{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
				}, nil)

				ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
				ghClient.GetChangelogContentReturns(
					[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"), nil,
				)
				ghClient.GetMaintainerConfigReturns(
					maintainerconfig.MaintainerConfig{
						Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
					}, nil,
				)
				publisher.PublishCreateReturns("", true)

				// Pre-populate cursor so docker-utils' LastSeenMasterSHA == headSHA.
				// The next cycle's SHAUnchangedFilter (when composed) skips this repo.
				Expect(pkg.SaveCursor(ctx, cursorPath, &pkg.Cursor{
					Repos: map[string]*pkg.RepoState{
						"github.com/bborbe/docker-utils": {
							LastSeenMasterSHA: "d630ef3526cfc57fbdccd9ba53c5c3a02945e407",
						},
					},
				})).To(Succeed())
			})

			It("Poll(ctx, false) skips docker-utils via sha_unchanged", func() {
				w := pkg.NewWatcher(
					ghClient, publisher, metrics, cursorPath, "bborbe", staticFilters, 0, nil,
				)

				Expect(w.Poll(ctx, false, "")).To(Succeed())

				Expect(publisher.PublishCreateCallCount()).To(Equal(0))
				Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("success"))

				// At least one filter skip recorded sha_unchanged.
				found := false
				for i := 0; i < metrics.IncFilterSkippedCallCount(); i++ {
					if metrics.IncFilterSkippedArgsForCall(i) == "sha_unchanged" {
						found = true
						break
					}
				}
				Expect(found).To(BeTrue(), "expected sha_unchanged in IncFilterSkipped labels")

				// Cursor file still exists.
				_, err := os.Stat(cursorPath)
				Expect(err).NotTo(HaveOccurred())
			})

			It("Poll(ctx, true) publishes docker-utils despite cursor match", func() {
				w := pkg.NewWatcher(
					ghClient, publisher, metrics, cursorPath, "bborbe", staticFilters, 0, nil,
				)

				Expect(w.Poll(ctx, true, "")).To(Succeed())

				Expect(publisher.PublishCreateCallCount()).To(Equal(1))
				_, release := publisher.PublishCreateArgsForCall(0)
				Expect(release.Repo.Name).To(Equal("docker-utils"))

				// No filter skip recorded sha_unchanged.
				for i := 0; i < metrics.IncFilterSkippedCallCount(); i++ {
					Expect(metrics.IncFilterSkippedArgsForCall(i)).
						NotTo(Equal("sha_unchanged"),
							"sha_unchanged should not appear when forced")
				}

				Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("success"))

				// Cursor save invariant: file still exists and the entry equals
				// the head SHA (cursor save still runs on forced cycles).
				loaded, err := pkg.LoadCursor(ctx, cursorPath)
				Expect(err).NotTo(HaveOccurred())
				Expect(
					loaded.Repos["github.com/bborbe/docker-utils"].LastSeenMasterSHA,
				).To(Equal("d630ef3526cfc57fbdccd9ba53c5c3a02945e407"))
			})
		},
	)

	Describe("Poll filter-chain composition (spec 071)", func() {
		var staticFilters filter.TaskCreationFilter

		BeforeEach(func() {
			staticFilters = filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
			}

			ghClient.ListReposReturns([]pkg.Repo{
				{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
			}, nil)
			ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
			ghClient.GetChangelogContentReturns(
				[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"), nil,
			)
			ghClient.GetMaintainerConfigReturns(
				maintainerconfig.MaintainerConfig{
					Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
				}, nil,
			)
			publisher.PublishCreateReturns("", true)

			Expect(pkg.SaveCursor(ctx, cursorPath, &pkg.Cursor{
				Repos: map[string]*pkg.RepoState{
					"github.com/bborbe/docker-utils": {
						LastSeenMasterSHA: "d630ef3526cfc57fbdccd9ba53c5c3a02945e407",
					},
				},
			})).To(Succeed())
		})

		It("Poll(ctx, false) composes SHAUnchangedFilter into the cycle chain", func() {
			w := pkg.NewWatcher(
				ghClient, publisher, metrics, cursorPath, "bborbe", staticFilters, 0, nil,
			)
			Expect(w.Poll(ctx, false, "")).To(Succeed())

			seen := false
			for i := 0; i < metrics.IncFilterSkippedCallCount(); i++ {
				if metrics.IncFilterSkippedArgsForCall(i) == "sha_unchanged" {
					seen = true
					break
				}
			}
			Expect(seen).To(BeTrue(),
				"sha_unchanged label proves SHAUnchangedFilter ran")
		})

		It("Poll(ctx, true) excludes SHAUnchangedFilter from the cycle chain", func() {
			w := pkg.NewWatcher(
				ghClient, publisher, metrics, cursorPath, "bborbe", staticFilters, 0, nil,
			)
			Expect(w.Poll(ctx, true, "")).To(Succeed())

			for i := 0; i < metrics.IncFilterSkippedCallCount(); i++ {
				Expect(metrics.IncFilterSkippedArgsForCall(i)).
					NotTo(Equal("sha_unchanged"))
			}
		})
	})
})

var _ = Describe("pkg.Watcher.Poll with scope (webhook path)", func() {
	var (
		ctx           context.Context
		ghClient      *mocks.GitHubClient
		publisher     *mocks.TaskPublisher
		metrics       *mocks.Metrics
		cursorPath    string
		tmpDir        string
		staticFilters filter.TaskCreationFilter
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-poll-scope-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")

		ghClient = &mocks.GitHubClient{}
		publisher = &mocks.TaskPublisher{}
		metrics = &mocks.Metrics{}
		staticFilters = filter.TaskCreationFilters{
			filter.NewRepoAllowlistFilter(nil),
			filter.NewEmptyUnreleasedFilter(),
			filter.NewAutoReleaseFilter(),
		}

		ghClient.GetMasterSHAStub = func(_ context.Context, r pkg.Repo) (string, error) {
			if r.Name == "obsidian-openclaw" {
				return "d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil
			}
			return "abc123def456789", nil
		}
		ghClient.GetChangelogContentStub = func(_ context.Context, r pkg.Repo) ([]byte, error) {
			if r.Name == "obsidian-openclaw" {
				return []byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"), nil
			}
			return []byte("## Unreleased\n\n## v0.0.1\n"), nil
		}
		ghClient.GetMaintainerConfigStub = func(_ context.Context, r pkg.Repo) (maintainerconfig.MaintainerConfig, error) {
			return maintainerconfig.MaintainerConfig{
				Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
			}, nil
		}
		publisher.PublishCreateReturns("", true)
	})

	AfterEach(func() {
		_ = os.RemoveAll(tmpDir)
	})

	newWatcher := func() pkg.Watcher {
		return pkg.NewWatcher(
			ghClient,
			publisher,
			metrics,
			cursorPath,
			"bborbe",
			staticFilters,
			0,
			nil,
		)
	}

	It("scoped poll scans only the scope repo — no ListRepos, ~3 calls, one publish", func() {
		w := newWatcher()
		Expect(w.Poll(ctx, false, "bborbe/obsidian-openclaw")).To(Succeed())

		Expect(ghClient.ListReposCallCount()).To(Equal(0),
			"scoped poll must not walk the full fleet")
		Expect(ghClient.GetMasterSHACallCount()).To(Equal(1))
		Expect(ghClient.GetChangelogContentCallCount()).To(Equal(1))
		Expect(ghClient.GetMaintainerConfigCallCount()).To(Equal(1))
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
	})

	It("scoped poll outside the watcher owner is a no-op", func() {
		w := newWatcher()
		Expect(w.Poll(ctx, false, "someone-else/obsidian-openclaw")).To(Succeed())

		Expect(ghClient.ListReposCallCount()).To(Equal(0))
		Expect(ghClient.GetMasterSHACallCount()).To(Equal(0))
		Expect(publisher.PublishCreateCallCount()).To(Equal(0))
	})

	It("scoped poll with a malformed scope is a no-op", func() {
		w := newWatcher()
		Expect(w.Poll(ctx, false, "no-slash")).To(Succeed())

		Expect(ghClient.GetMasterSHACallCount()).To(Equal(0))
		Expect(publisher.PublishCreateCallCount()).To(Equal(0))
	})
})

var _ = Describe("pkg.Watcher.Poll quota gate", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		cursorPath string
		tmpDir     string
	)

	BeforeEach(func() {
		ctx = context.Background()
		var err error
		tmpDir, err = os.MkdirTemp("", "watcher-quota-*")
		Expect(err).NotTo(HaveOccurred())
		cursorPath = filepath.Join(tmpDir, "cursor.json")

		ghClient = &mocks.GitHubClient{}
		publisher = &mocks.TaskPublisher{}
		metrics = &mocks.Metrics{}
	})

	AfterEach(func() {
		_ = os.RemoveAll(tmpDir)
	})

	It(
		"defers the full-fleet scan when remaining is below the quota gate and records quota_low",
		func() {
			ghClient.RateLimitRemainingReturns(500)
			ghClient.ListReposReturns(
				[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"}},
				nil,
			)

			w := pkg.NewWatcher(
				ghClient,
				publisher,
				metrics,
				cursorPath,
				"bborbe",
				filter.TaskCreationFilters{}, 2000, nil,
			)

			Expect(w.Poll(ctx, false, "")).To(Succeed())
			Expect(ghClient.ListReposCallCount()).To(Equal(0))
			Expect(publisher.PublishCreateCallCount()).To(Equal(0))
			Expect(metrics.IncPollCycleCallCount()).To(Equal(1))
			Expect(metrics.IncPollCycleArgsForCall(0)).To(Equal("quota_low"))
		},
	)

	It("runs the full scan when remaining is above the quota gate", func() {
		ghClient.RateLimitRemainingReturns(9000)
		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"}},
			nil,
		)
		ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
		ghClient.GetChangelogContentReturns(
			[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"),
			nil,
		)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
			Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
		}, nil)
		publisher.PublishCreateReturns("", true)

		w := pkg.NewWatcher(
			ghClient,
			publisher,
			metrics,
			cursorPath,
			"bborbe",
			filter.TaskCreationFilters{}, 2000, nil,
		)

		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(ghClient.ListReposCallCount()).To(Equal(1))
	})

	It("does not gate scoped (webhook) checks when remaining is low", func() {
		ghClient.RateLimitRemainingReturns(500)
		ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
		ghClient.GetChangelogContentReturns(
			[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"),
			nil,
		)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
			Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
		}, nil)
		publisher.PublishCreateReturns("", true)

		w := pkg.NewWatcher(
			ghClient,
			publisher,
			metrics,
			cursorPath,
			"bborbe",
			filter.TaskCreationFilters{}, 2000, nil,
		)

		Expect(w.Poll(ctx, false, "bborbe/docker-utils")).To(Succeed())
		Expect(ghClient.ListReposCallCount()).To(Equal(0)) // scoped path never calls ListRepos
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
	})

	It("does not gate when the gate is disabled (0)", func() {
		ghClient.RateLimitRemainingReturns(100)
		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"}},
			nil,
		)
		ghClient.GetMasterSHAReturns("d630ef3526cfc57fbdccd9ba53c5c3a02945e407", nil)
		ghClient.GetChangelogContentReturns(
			[]byte("## Unreleased\n\n- entry one\n\n## v1.7.7\n"),
			nil,
		)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{
			Release: maintainerconfig.ReleaseConfig{AutoRelease: true},
		}, nil)
		publisher.PublishCreateReturns("", true)

		w := pkg.NewWatcher(
			ghClient,
			publisher,
			metrics,
			cursorPath,
			"bborbe",
			filter.TaskCreationFilters{}, 0, nil,
		)

		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(ghClient.ListReposCallCount()).To(Equal(1))
	})
})

var _ = Describe("pkg.Watcher filter-skip log line", func() {
	// Before this, a skip bumped IncFilterSkipped and wrote no log line, so a
	// dedup-engaged cycle was indistinguishable from "nothing to release" —
	// the 2026-09-24 diagnosis cost three operator actions and the cause was
	// only findable by reading the source. The message is asserted through
	// this shared formatter because the repo has no glog-capture
	// infrastructure (same seam as the executor's force=%t formatter).
	It("names the repo and the filter reason for every skip label", func() {
		for _, reason := range []string{
			"scope",
			"empty_unreleased",
			"auto_release",
			"sha_unchanged",
		} {
			msg := pkg.FilterSkipMessage("github.com/bborbe/docker-utils", reason)
			Expect(msg).To(ContainSubstring("github.com/bborbe/docker-utils"))
			Expect(msg).To(ContainSubstring("reason=" + reason))
		}
	})

	It("keeps the fork detail a fork behind a missing allowFork needs", func() {
		msg := pkg.FilterSkipMessage("github.com/bborbe/docker-utils", "fork")
		Expect(msg).To(ContainSubstring("github.com/bborbe/docker-utils"))
		Expect(msg).To(ContainSubstring("reason=fork"))
		Expect(msg).To(ContainSubstring("allowFork-not-set"))
	})
})

var _ = Describe("pkg.Watcher.Poll tag backstop", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		backstop   *mocks.TagBackstop
		cursorPath string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		metrics = new(mocks.Metrics)
		backstop = new(mocks.TagBackstop)
		cursorPath = filepath.Join(GinkgoT().TempDir(), "cursor.json")

		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils"}}, nil,
		)
		ghClient.GetMasterSHAReturns("sha1", nil)
		ghClient.GetChangelogContentReturns([]byte("## Unreleased\n\n"), nil)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{}, nil)
	})

	It("runs the backstop per repo and persists the cursor it returns", func() {
		backstop.PollReturns(
			pkg.BackstopCursor{DispatchedTags: []string{"v1.2.3"}}, "v1.2.3", nil,
		)

		w := pkg.NewWatcher(
			ghClient, publisher, metrics, cursorPath, "bborbe",
			filter.TaskCreationFilters{}, 0, backstop,
		)
		Expect(w.Poll(ctx, false, "")).To(Succeed())

		Expect(backstop.PollCallCount()).To(Equal(1))
		_, polledRepo, polledCursor := backstop.PollArgsForCall(0)
		// The Repo struct, not its key: re-splitting "github.com/owner/name"
		// downstream produced Owner="github.com" and a 404 on every call.
		Expect(polledRepo.Owner).To(Equal("bborbe"))
		Expect(polledRepo.Name).To(Equal("docker-utils"))
		Expect(polledCursor).To(Equal(pkg.BackstopCursor{}),
			"the first cycle has nothing recorded yet")

		cursor, err := pkg.LoadCursor(ctx, cursorPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(
			cursor.Repos["github.com/bborbe/docker-utils"].DispatchedTags,
		).To(Equal([]string{"v1.2.3"}))
	})

	It("hands the dispatched set back on the next cycle so the backstop stays silent", func() {
		backstop.PollReturns(
			pkg.BackstopCursor{DispatchedTags: []string{"v1.2.3"}}, "v1.2.3", nil,
		)

		w := pkg.NewWatcher(
			ghClient, publisher, metrics, cursorPath, "bborbe",
			filter.TaskCreationFilters{}, 0, backstop,
		)
		Expect(w.Poll(ctx, false, "")).To(Succeed())
		Expect(w.Poll(ctx, false, "")).To(Succeed())

		Expect(backstop.PollCallCount()).To(Equal(2))
		_, _, secondCursor := backstop.PollArgsForCall(1)
		Expect(secondCursor.DispatchedTags).To(Equal([]string{"v1.2.3"}),
			"a tag already dispatched must be reported back so it is not re-dispatched")
	})

	It("does not create a cursor entry when the backstop handled nothing", func() {
		backstop.PollReturns(pkg.BackstopCursor{}, "", nil)

		w := pkg.NewWatcher(
			ghClient, publisher, metrics, cursorPath, "bborbe",
			filter.TaskCreationFilters{}, 0, backstop,
		)
		Expect(w.Poll(ctx, false, "")).To(Succeed())

		cursor, err := pkg.LoadCursor(ctx, cursorPath)
		Expect(err).NotTo(HaveOccurred())
		Expect(cursor.Repos).NotTo(HaveKey("github.com/bborbe/docker-utils"))
	})
})

var _ = Describe("pkg.Watcher.Poll serialises overlapping cycles", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		backstop   *mocks.TagBackstop
		cursorPath string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		metrics = new(mocks.Metrics)
		backstop = new(mocks.TagBackstop)
		cursorPath = filepath.Join(GinkgoT().TempDir(), "cursor.json")

		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils"}}, nil,
		)
		ghClient.GetMasterSHAReturns("sha1", nil)
		ghClient.GetChangelogContentReturns([]byte("## Unreleased\n\n"), nil)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{}, nil)
	})

	It("dispatches a tag once when two poll cycles overlap", func() {
		entered := make(chan struct{})
		release := make(chan struct{})
		var calls int32
		var dispatches int32

		backstop.PollStub = func(
			_ context.Context,
			_ pkg.Repo,
			cursor pkg.BackstopCursor,
		) (pkg.BackstopCursor, string, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				close(entered)
				<-release
				atomic.AddInt32(&dispatches, 1)
				return pkg.BackstopCursor{DispatchedTags: []string{"v1.2.3"}}, "v1.2.3", nil
			}
			for _, tag := range cursor.DispatchedTags {
				if tag == "v1.2.3" {
					return cursor, "", nil
				}
			}
			atomic.AddInt32(&dispatches, 1)
			return cursor, "v1.2.3", nil
		}

		w := pkg.NewWatcher(
			ghClient, publisher, metrics, cursorPath, "bborbe",
			filter.TaskCreationFilters{}, 0, backstop,
		)

		errCh := make(chan error, 2)
		go func() {
			errCh <- w.Poll(ctx, false, "")
		}()
		Eventually(entered).Should(BeClosed())

		go func() {
			errCh <- w.Poll(ctx, false, "")
		}()
		Consistently(backstop.PollCallCount, 100*time.Millisecond).Should(Equal(1))

		close(release)

		Eventually(errCh).Should(Receive(BeNil()))
		Eventually(errCh).Should(Receive(BeNil()))

		Expect(backstop.PollCallCount()).To(Equal(2))
		Expect(atomic.LoadInt32(&dispatches)).To(Equal(int32(1)),
			"the overlapping cycle must not dispatch the same tag a second time")
		_, _, secondCursor := backstop.PollArgsForCall(1)
		Expect(secondCursor.DispatchedTags).To(ContainElement("v1.2.3"),
			"the waiting cycle must reload the cursor the first cycle saved")
	})
})

var _ = Describe("pkg.Watcher.PollIfIdle", func() {
	var (
		ctx        context.Context
		ghClient   *mocks.GitHubClient
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		backstop   *mocks.TagBackstop
		cursorPath string
	)

	BeforeEach(func() {
		ctx = context.Background()
		ghClient = new(mocks.GitHubClient)
		publisher = new(mocks.TaskPublisher)
		metrics = new(mocks.Metrics)
		backstop = new(mocks.TagBackstop)
		cursorPath = filepath.Join(GinkgoT().TempDir(), "cursor.json")

		ghClient.ListReposReturns(
			[]pkg.Repo{{Owner: "bborbe", Name: "docker-utils"}}, nil,
		)
		ghClient.GetMasterSHAReturns("sha1", nil)
		ghClient.GetChangelogContentReturns([]byte("## Unreleased\n\n"), nil)
		ghClient.GetMaintainerConfigReturns(maintainerconfig.MaintainerConfig{}, nil)
	})

	It("returns false without running while a cycle holds the lock, and runs when idle", func() {
		entered := make(chan struct{})
		release := make(chan struct{})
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

		pollDone := make(chan error, 1)
		go func() {
			pollDone <- w.Poll(ctx, false, "")
		}()
		Eventually(entered).Should(BeClosed())

		ran, err := w.PollIfIdle(ctx, false, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ran).To(BeFalse(), "a running cycle must make PollIfIdle skip, not wait")
		Expect(backstop.PollCallCount()).To(Equal(1))

		close(release)
		Eventually(pollDone).Should(Receive(BeNil()))

		ran, err = w.PollIfIdle(ctx, false, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(ran).To(BeTrue(), "an idle watcher must run the cycle")
		Expect(backstop.PollCallCount()).To(Equal(2))
	})
})
