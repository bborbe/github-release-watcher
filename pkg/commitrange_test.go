// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"

	"github.com/bborbe/github-release-watcher/mocks"
	"github.com/bborbe/github-release-watcher/pkg"
	"github.com/bborbe/github-release-watcher/pkg/filter"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	fromCommitsConfig = "changelog: from-commits\nrelease:\n  autoRelease: true\n"
	versionsOnly      = "# Changelog\n\n## v0.13.1\n\n- a\n\n## v0.13.0\n\n- b\n"
	tagSHA            = "42ec4dd5ddadfd3b63de19ef0bd07c5434011263"
	fixSHA            = "ec5143c94952ab368562dcf918354f9a05d656d4"
	mergeSHA          = "5f49dd97da1ff3e6b1f73df2d5b41baf3f053dc0"
	releaseSHA        = "9999999999999999999999999999999999999999"
)

// stubRepo is what the fake GitHub serves for one repo.
type stubRepo struct {
	head          string
	changelog     string // "" = 404
	config        string // "" = 404
	tagPages      [][]string
	tagsStatus    int // 0 = 200
	compareStatus int // 0 = 200
	compareBase   string
	compareTotal  int // 0 = len(commits)
	commits       []pkg.RangeCommit
}

// stubGitHub is a fake GitHub API that records the calls it got.
type stubGitHub struct {
	repos map[string]*stubRepo
	calls []string
	url   string
}

func (s *stubGitHub) count(part string) int {
	n := 0
	for _, call := range s.calls {
		if strings.Contains(call, part) {
			n++
		}
	}
	return n
}

func (s *stubGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.calls = append(s.calls, r.URL.Path)
	w.Header().Set("Content-Type", "application/json")
	reply := func(status int, body any) {
		w.WriteHeader(status)
		Expect(json.NewEncoder(w).Encode(body)).To(Succeed())
	}
	if r.URL.Path == "/installation/repositories" {
		var repos []map[string]any
		for _, name := range []string{"go-skeleton", "zz-other"} {
			if s.repos[name] != nil {
				repos = append(repos, map[string]any{
					"name": name, "default_branch": "master",
					"owner": map[string]string{"login": "bborbe"},
				})
			}
		}
		reply(200, map[string]any{"total_count": len(repos), "repositories": repos})
		return
	}
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/repos/bborbe/"), "/")
	repo := s.repos[name]
	file := func(content string) {
		if content == "" {
			reply(404, map[string]string{"message": "Not Found"})
			return
		}
		reply(200, map[string]any{
			"type": "file", "encoding": "base64", "size": len(content),
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
		})
	}
	switch {
	case rest == "":
		reply(200, map[string]string{"name": name, "default_branch": "master"})
	case rest == "branches/master":
		reply(200, map[string]any{"commit": map[string]string{"sha": repo.head}})
	case rest == "contents/CHANGELOG.md":
		file(repo.changelog)
	case rest == "contents/.maintainer.yaml":
		file(repo.config)
	case rest == "tags":
		s.serveTags(w, r, repo, name, reply)
	case strings.HasPrefix(rest, "compare/"):
		if repo.compareStatus != 0 {
			if repo.compareStatus == http.StatusForbidden {
				w.Header().Set("X-RateLimit-Remaining", "0")
				w.Header().Set("X-RateLimit-Reset", "9999999999")
			}
			reply(repo.compareStatus, map[string]string{"message": "nope"})
			return
		}
		reply(200, compareBody(repo))
	default:
		reply(404, map[string]string{"message": "unexpected " + r.URL.Path})
	}
}

func (s *stubGitHub) serveTags(
	w http.ResponseWriter, r *http.Request, repo *stubRepo, name string,
	reply func(int, any),
) {
	if repo.tagsStatus != 0 {
		reply(repo.tagsStatus, map[string]string{"message": "nope"})
		return
	}
	page := 1
	_, _ = fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
	if page < len(repo.tagPages) {
		w.Header().Set("Link", fmt.Sprintf(
			`<%s/repos/bborbe/%s/tags?page=%d>; rel="next"`, s.url, name, page+1,
		))
	}
	tags := []map[string]string{}
	if page <= len(repo.tagPages) {
		for _, tag := range repo.tagPages[page-1] {
			tags = append(tags, map[string]string{"name": tag})
		}
	}
	reply(200, tags)
}

func compareBody(repo *stubRepo) map[string]any {
	commits := make([]map[string]any, 0, len(repo.commits))
	for _, c := range repo.commits {
		parents := make([]map[string]string, c.Parents)
		for i := range parents {
			parents[i] = map[string]string{"sha": tagSHA}
		}
		commits = append(commits, map[string]any{
			"sha": c.SHA, "parents": parents, "commit": map[string]string{"message": c.Message},
		})
	}
	total := repo.compareTotal
	if total == 0 {
		total = len(commits)
	}
	return map[string]any{
		"base_commit": map[string]string{"sha": repo.compareBase}, "total_commits": total,
		"commits": commits,
	}
}

var _ = Describe("Poll with changelog: from-commits", func() {
	const key = "github.com/bborbe/go-skeleton"
	var (
		ctx        context.Context
		github     *stubGitHub
		repo       *stubRepo
		publisher  *mocks.TaskPublisher
		metrics    *mocks.Metrics
		cursorPath string
	)

	// poll runs one cycle in a fresh client and watcher, as a RUN_ONCE job does.
	poll := func(force bool, scope string) {
		server := httptest.NewServer(github)
		defer server.Close()
		github.url = server.URL
		github.calls = nil
		client := pkg.NewGitHubClient(server.Client(), server.URL, nil, nil)
		client.SetCachePath(pkg.CachePathFor(cursorPath))
		Expect(pkg.NewWatcher(client, publisher, metrics, cursorPath, "bborbe",
			filter.TaskCreationFilters{
				filter.NewRepoAllowlistFilter(nil),
				filter.NewEmptyUnreleasedFilter(),
				filter.NewAutoReleaseFilter(),
				filter.NewForkFilter(),
			}, 0, nil).Poll(ctx, force, scope)).To(Succeed())
	}
	lastSkip := func() string {
		n := metrics.IncFilterSkippedCallCount()
		Expect(n).To(BeNumerically(">", 0))
		return metrics.IncFilterSkippedArgsForCall(n - 1)
	}
	lastCycle := func() string {
		return metrics.IncPollCycleArgsForCall(metrics.IncPollCycleCallCount() - 1)
	}

	BeforeEach(func() {
		ctx = context.Background()
		dir, err := os.MkdirTemp("", "commitrange-*")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(os.RemoveAll, dir)
		cursorPath = filepath.Join(dir, "cursor.json")
		publisher = &mocks.TaskPublisher{}
		publisher.PublishCreateReturns("", true)
		metrics = &mocks.Metrics{}
		// The live state of bborbe/go-skeleton on 2026-12-22.
		repo = &stubRepo{
			head:        mergeSHA,
			changelog:   versionsOnly,
			config:      fromCommitsConfig,
			tagPages:    [][]string{{"v0.13.1", "v0.13.0"}},
			compareBase: tagSHA,
			commits: []pkg.RangeCommit{
				{SHA: fixSHA, Parents: 1, Message: "fix: make the k8s deploy templates render"},
				{SHA: mergeSHA, Parents: 2, Message: "Merge pull request #197 from bborbe/fix/x"},
			},
		}
		github = &stubGitHub{repos: map[string]*stubRepo{"go-skeleton": repo}}
	})

	for _, tc := range []struct {
		name, scope string
		force       bool
	}{{name: "poll"}, {name: "forced trigger", force: true}, {name: "webhook scope", scope: "bborbe/go-skeleton"}} {
		It("emits one task for the go-skeleton case via "+tc.name, func() {
			poll(tc.force, tc.scope)

			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
			_, release := publisher.PublishCreateArgsForCall(0)
			command := pkg.BuildCreateCommand(release, pkg.TaskConfig{Stage: "dev"})
			Expect(command.Frontmatter).To(HaveKeyWithValue("ref", mergeSHA))
			Expect(command.Frontmatter).To(HaveKeyWithValue("current_version", "v0.13.1"))
			Expect(command.Frontmatter).To(HaveKeyWithValue("repo", "bborbe/go-skeleton"))
			Expect(command.Frontmatter).To(HaveLen(11))
			Expect(string(command.TaskIdentifier)).To(
				Equal(pkg.DeriveTaskID("bborbe", "go-skeleton", mergeSHA).String()))
			Expect(github.count("compare/v0.13.1..." + mergeSHA)).To(Equal(1))
		})
	}

	It("reads the range once per head and stops after the release", func() {
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))

		By("an unchanged head")
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		Expect(lastSkip()).To(Equal("sha_unchanged"))
		Expect(github.count("compare/") + github.count("/tags")).To(BeZero())

		By("the release commit and its tag")
		repo.head = releaseSHA
		repo.changelog = "## v0.13.2\n\n- **fix** x\n\n" + versionsOnly
		repo.tagPages = [][]string{{"v0.13.2", "v0.13.1"}}
		repo.compareBase = releaseSHA
		repo.commits = nil
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		Expect(lastSkip()).To(Equal("no_releasable_commits"))
		Expect(github.count("compare/v0.13.2...")).To(Equal(1))

		By("the release commit again")
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
		Expect(lastSkip()).To(Equal("no_releasable_commits"))
		Expect(github.count("compare/") + github.count("/tags")).To(BeZero())
	})

	It("skips a range without releasable commits with its own reason", func() {
		repo.commits[0].Message = "chore: bump deps"
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(BeZero())
		Expect(lastSkip()).To(Equal("no_releasable_commits"))

		By("force reads the range again")
		poll(true, "")
		Expect(github.count("compare/")).To(Equal(1))
	})

	It("retries the publish when it failed", func() {
		publisher.PublishCreateReturns("", false)
		poll(false, "")
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(2))
	})

	It("compares against the highest semver tag of all pages", func() {
		repo.tagPages = [][]string{{"v0.9.0", "v0.13.0"}, {"v0.13.1", "v0.14.0-rc1", "probe"}}
		poll(false, "")
		Expect(github.count("compare/v0.13.1...")).To(Equal(1))
	})

	DescribeTable("a range that cannot be read is a named fault, retried, and isolated",
		func(breakRepo func(), reason string) {
			github.repos["zz-other"] = &stubRepo{
				head: "abc", config: "release:\n  autoRelease: true\n",
				changelog: "## Unreleased\n\n- feat: x\n\n## v1.0.0\n",
			}
			healthy := *repo
			breakRepo()

			poll(false, "")
			Expect(publisher.PublishCreateCallCount()).To(Equal(1))
			_, release := publisher.PublishCreateArgsForCall(0)
			Expect(release.Repo.Name).To(Equal("zz-other"))
			Expect(metrics.IncFilterSkippedCallCount()).To(Equal(1))
			Expect(lastSkip()).To(Equal(reason))
			Expect(lastCycle()).To(Equal("success"))
			cursor, err := pkg.LoadCursor(ctx, cursorPath)
			Expect(err).NotTo(HaveOccurred())
			Expect(cursor.Repos).NotTo(HaveKey(key))

			By("the next poll at the same head succeeds once the fault is gone")
			if reason == "changelog_missing" {
				return // adding the file moves the head
			}
			*repo = healthy
			poll(false, "")
			Expect(publisher.PublishCreateCallCount()).To(Equal(2))
		},
		Entry("from-SHA gone", func() { repo.compareStatus = 404 }, "range_unresolvable"),
		Entry("no base commit", func() { repo.compareBase = "" }, "range_unresolvable"),
		Entry("truncated compare", func() { repo.compareTotal = 251 }, "range_truncated"),
		Entry("compare API error", func() { repo.compareStatus = 500 }, "range_error"),
		Entry("tags API error", func() { repo.tagsStatus = 500 }, "range_error"),
		Entry("tags not visible", func() { repo.tagsStatus = 404 }, "range_error"),
		Entry("no tag yet", func() { repo.tagPages = nil }, "range_no_tag"),
		Entry("no semver tag", func() { repo.tagPages = [][]string{{"probe"}} }, "range_no_tag"),
		Entry("no CHANGELOG.md", func() { repo.changelog = "" }, "changelog_missing"),
	)

	It("aborts the cycle without saving the cursor on a rate limit", func() {
		repo.compareStatus = http.StatusForbidden
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(BeZero())
		Expect(lastCycle()).To(Equal("rate_limited"))
		Expect(cursorPath).NotTo(BeAnExistingFile())
	})

	DescribeTable("every other repo keeps its behaviour and costs no extra call",
		func(config, changelog, reason string) {
			repo.config = config
			repo.changelog = changelog
			poll(false, "")
			Expect(github.count("compare/") + github.count("/tags")).To(BeZero())
			if reason == "" {
				Expect(publisher.PublishCreateCallCount()).To(Equal(1))
				return
			}
			Expect(publisher.PublishCreateCallCount()).To(BeZero())
			Expect(lastSkip()).To(Equal(reason))
		},
		Entry("no opt-in, no heading",
			"release:\n  autoRelease: true\n", versionsOnly, "empty_unreleased"),
		Entry("hand-written, no heading",
			"changelog: hand-written\nrelease:\n  autoRelease: true\n",
			versionsOnly, "empty_unreleased"),
		Entry("opt-in, heading with bullets",
			fromCommitsConfig, "## Unreleased\n\n- x\n\n"+versionsOnly, ""),
		Entry("opt-in, empty heading",
			fromCommitsConfig, "## Unreleased\n\n"+versionsOnly, "empty_unreleased"),
		Entry("opt-in, autoRelease false",
			"changelog: from-commits\nrelease:\n  autoRelease: false\n",
			versionsOnly, "auto_release"),
		Entry("no .maintainer.yaml", "", versionsOnly, "empty_unreleased"),
		Entry("no .maintainer.yaml, heading with bullets",
			"", "## Unreleased\n\n- x\n", "auto_release"),
	)

	It("ignores an unrelated trailing heading, as the releaser does", func() {
		repo.changelog = versionsOnly + "\n## License\n\nBSD\n"
		poll(false, "")
		Expect(publisher.PublishCreateCallCount()).To(Equal(1))
	})
})

var _ = Describe("commit range rules", func() {
	// The vectors are the releaser's own (pkg/githubcommits, v0.14.2).
	DescribeTable("CountReleasable",
		func(message string, parents, expected int) {
			Expect(pkg.CountReleasable([]pkg.RangeCommit{
				{Message: message, Parents: parents},
			})).To(Equal(expected))
		},
		Entry("scoped feat", "feat(scope): x", 1, 1),
		Entry("breaking fix", "fix!: y", 1, 1),
		Entry("scoped breaking feat", "feat(scope)!: z", 1, 1),
		Entry("perf", "perf: p", 1, 1),
		Entry("revert", "revert: r", 1, 1),
		Entry("CRLF message", "fix: x\r\n\r\nbody", 1, 1),
		Entry("chore", "chore: z", 1, 0),
		Entry("capitalised type", "Feat: z", 1, 0),
		Entry("no space after colon", "feat:x", 1, 0),
		Entry("release commit", "release v1.2.3", 1, 0),
		Entry("merge with a conventional subject", "feat: x", 2, 0),
		Entry("skip trailer", "fix: x\n\nChangelog: skip", 1, 0),
		Entry("skip in a comma list", "fix: x\n\nChangelog: docs, skip", 1, 0),
		Entry("uppercase skip", "fix: x\n\nChangelog: SKIP", 1, 0),
		Entry("lowercase key", "fix: x\n\nchangelog: skip", 1, 0),
		Entry("newline-separated skip", "fix: x\n\nChangelog:\nskip", 1, 0),
		Entry("skip in the body", "fix: x\n\nskip", 1, 1),
		Entry("other changelog value", "fix: x\n\nChangelog: docs", 1, 1),
		Entry("skipping is not skip", "fix: x\n\nChangelog: skipping", 1, 1),
		Entry("other trailer after", "fix: x\n\nChangelog: docs\nReviewed-by: y", 1, 1),
		Entry("skip of another trailer", "fix: x\n\nChangelog: docs\nCi: skip", 1, 1),
	)

	It("HighestSemverTag compares numerically and ignores other tags", func() {
		Expect(pkg.HighestSemverTag([]string{"v0.9.0", "v0.10.0", "v1.0.0-rc1", "x"})).
			To(Equal("v0.10.0"))
		Expect(pkg.HighestSemverTag([]string{"1.2.3", "v1.2.2"})).To(Equal("1.2.3"))
		Expect(pkg.HighestSemverTag([]string{"probe"})).To(BeEmpty())
	})

	It("HasUnreleasedHeading matches only a literal Unreleased heading", func() {
		Expect(pkg.HasUnreleasedHeading([]byte("## unreleased \n"))).To(BeTrue())
		Expect(pkg.HasUnreleasedHeading([]byte("## WIP\n### Unreleased\n"))).To(BeFalse())
		Expect(pkg.HasUnreleasedHeading(nil)).To(BeFalse())
	})

	It("names repo and range in the emitted line and the fault line", func() {
		Expect(pkg.RangeEmittedMessage("github.com/bborbe/x", tagSHA, mergeSHA, 1)).To(And(
			ContainSubstring("repo=github.com/bborbe/x"),
			ContainSubstring("range="+tagSHA+".."+mergeSHA),
		))
		Expect(pkg.RangeFaultMessage(
			"github.com/bborbe/x", "range_unresolvable", "v1.0.0", mergeSHA,
			stderrors.New("boom"),
		)).To(And(
			ContainSubstring("repo=github.com/bborbe/x"),
			ContainSubstring("reason=range_unresolvable"),
			ContainSubstring("range=v1.0.0.."+mergeSHA),
			ContainSubstring("err=boom"),
		))
	})
})
