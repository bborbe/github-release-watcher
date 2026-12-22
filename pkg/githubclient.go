// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/bborbe/errors"
	libhttp "github.com/bborbe/http"
	"github.com/golang/glog"
	gogithub "github.com/google/go-github/v84/github"

	"github.com/bborbe/maintainer/maintainerconfig"
)

// ErrRateLimited is returned when the GitHub API responds with a rate-limit
// or abuse-rate-limit error.
var ErrRateLimited = stderrors.New("github rate limited")

// githubAPIInflightBound caps the concurrent GitHub API requests this watcher
// issues. GitHub's secondary rate limit is a concurrency heuristic, so a retry
// that fires more requests in parallel makes it worse; four keeps the poll
// fan-out under the heuristic while leaving room to make progress.
const githubAPIInflightBound = 4

//counterfeiter:generate -o ../mocks/github_client.go --fake-name GitHubClient . GitHubClient

// GitHubClient is the upstream-source surface for the release watcher.
// All methods are scoped to a single owner; the watcher iterates per-owner.
//
// Reference: watcher/github-pr/pkg/githubclient.go (uses SearchPRs + GetPRDetails);
// watcher/github-build/pkg/githubclient.go (uses ListWorkflowRuns + GetJobInfoForRun).
type GitHubClient interface {
	// ListRepos returns the non-archived repositories owned by owner that the
	// authenticated GitHub App installation can access — public AND private.
	// Forks are INCLUDED here (Repo.Fork carries the flag); whether a fork is
	// actually eligible for auto-release is decided downstream by the
	// filter.NewForkFilter trust gate on `.maintainer.yaml: release.allowFork`,
	// not by this listing step. Dropping forks at listing time (the pre-v0.48.0
	// behaviour) meant a fork with autoRelease: true never released and never
	// logged why — see filter.NewForkFilter doc for the incident.
	// It enumerates the installation grant via
	// GET /installation/repositories (Apps.ListRepos), NOT GET /users/{u}/repos:
	// the latter silently omits private repos under an installation token (no
	// error, no filter drop), which is why private auto-release repos never fired.
	// Results are filtered to owner (an installation is scoped to one account, so
	// this is defensive). Pagination is internal; the returned slice is the full set.
	ListRepos(ctx context.Context, owner string) ([]Repo, error)

	// GetMasterSHA returns the full HEAD SHA of repo's default branch.
	GetMasterSHA(ctx context.Context, repo Repo) (string, error)

	// GetChangelogContent returns the raw bytes of CHANGELOG.md at HEAD of repo's
	// default branch. Returns (nil, nil) if the file does not exist (404).
	// Other errors propagate.
	GetChangelogContent(ctx context.Context, repo Repo) ([]byte, error)

	// GetLatestReleaseTag returns the tag name of the repo's latest GitHub
	// release, or "" when the repo has published none.
	//
	// NOT the poll backstop's input — see ListTags below. It reads the Releases
	// API, and a repo that tags without publishing a Release object answers 404,
	// which is indistinguishable from "nothing to recover". It is retained only
	// because removing it is out of scope for the change that stopped using it;
	// nothing in this package calls it, so it is a deletion candidate.
	GetLatestReleaseTag(ctx context.Context, repo Repo) (string, error)

	// ListTags returns the repo's tag names, one page of up to 100, in the
	// order GitHub returns them — newest first in practice, but NOT guaranteed
	// by the API. The response carries no commit dates, so a caller that needs
	// recency must resolve it with GetCommitEpoch.
	//
	// This is the poll backstop's input. GetLatestReleaseTag cannot serve that
	// purpose: a repo that tags without publishing a GitHub Release object
	// answers 404 on every cycle, which the backstop cannot distinguish from a
	// healthy "nothing to recover" — a silent dead path rather than a failure.
	ListTags(ctx context.Context, repo Repo) ([]string, error)

	// CommitsSinceLastTag returns the commits from the repo's highest vX.Y.Z
	// tag to head, oldest first. It reads every tag page, because the highest
	// version is not guaranteed to be on the first one, and then compares with
	// one unpaginated request: GitHub caps that at 250 commits, which shows as
	// TotalCommits > len(Commits).
	//
	// Returns ErrNoSemverTag without such a tag and ErrCommitRangeUnresolvable
	// when GitHub answers 404 for the range. BaseTag is set whenever it is known,
	// also on error.
	CommitsSinceLastTag(ctx context.Context, repo Repo, head string) (CommitRange, error)

	// GetCommitEpoch returns the committer date, in Unix seconds, of the commit
	// the given ref resolves to.
	//
	// It feeds the build template's __SOURCE_DATE_EPOCH__, which the build
	// container compares against the cloned commit and refuses to run on a
	// mismatch. Committer date, not author date — an amended or rebased commit
	// carries an author date that can differ from the object's own timestamp.
	// A ref that is an annotated tag resolves through to its commit, matching
	// `git log -1 --format=%ct <ref>`.
	GetCommitEpoch(ctx context.Context, repo Repo, ref string) (int64, error)

	// GetFileContent returns the raw bytes of path at ref. An empty ref means
	// the repo's default branch.
	//
	// Returns (nil, nil) when the file does not exist (404) — absence is a
	// normal answer for the optional files this watcher reads (`.maintainer.yaml`
	// is the common case: most repos have none).
	//
	// Returns ErrRateLimited on primary or abuse rate-limit responses, and a
	// wrapped error on every other failure including network errors, 5xx,
	// oversize files (>1 MiB) and base64 decode failures. A caller that cannot
	// tell "absent" from "unreachable" must not treat the error as absence —
	// the build dispatch path fails closed on exactly this distinction.
	GetFileContent(ctx context.Context, repo Repo, path, ref string) ([]byte, error)

	// GetMaintainerConfig returns the parsed `.maintainer.yaml` document at
	// HEAD of repo's default branch. The file is the trust gate for maintainer
	// bots; a repo without it is treated as "not opted in" (zero-value config,
	// nil error). This is the common case — the file is rare.
	//
	// Returns:
	//   - (parsed config, nil) on a valid YAML document (including empty input
	//     and documents with the `release:` key absent — both yield zero-value).
	//   - (zero-value maintainerconfig.MaintainerConfig, nil) on HTTP 404 (file absent).
	//   - (zero-value maintainerconfig.MaintainerConfig, ErrRateLimited) on primary or abuse
	//     rate-limit responses.
	//   - (zero-value maintainerconfig.MaintainerConfig, wrapped error) on every other failure
	//     including network errors, 5xx responses, oversize files (>1 MiB),
	//     base64 decode failures, and YAML parse failures. Malformed YAML
	//     must NOT be silently treated as `autoRelease: false`.
	//
	// The 1 MiB cap is enforced via the API-reported Size before decoding
	// (cheap upstream rejection). A post-decode re-check is not added because
	// base64 encoding can only inflate, never deflate — a Size under 1 MiB
	// cannot decode to over 1 MiB.
	GetMaintainerConfig(ctx context.Context, repo Repo) (maintainerconfig.MaintainerConfig, error)

	// RateLimitRemaining returns the requests remaining in the current primary
	// rate-limit window, as reported by the last API response's
	// X-RateLimit-Remaining header (go-github surfaces it via
	// client.RateLimit()). Zero until the first request populates it. Both
	// watchers share the same App installation token, so either watcher's
	// reading reflects the shared 12,500/hour budget — the metric built from
	// this is the alert surface that catches quota exhaustion BEFORE the
	// fleet-wide 403 stall (2026-08-23 incident).
	RateLimitRemaining() int

	// SetCachePath points the client at a persistent cache file and loads any
	// cache a previous process left there, so a fresh process (a RUN_ONCE
	// CronJob) reuses the content and ETag caches across cycles instead of
	// starting cold and re-fetching every repo.
	SetCachePath(path string)

	// SaveCache persists the content, head and ETag caches so the next process
	// reuses them. Best-effort; the caller logs a write error but does not fail
	// the cycle.
	SaveCache(ctx context.Context) error
}

// RateLimitMetrics is the narrow metrics surface the GitHub client publishes
// to as each API response arrives: the shared-token primary rate-limit
// remaining. Publishing on every response (rather than only at poll exit)
// keeps github_release_watcher_rate_limit_remaining live for the whole
// run-once cycle, so RateLimitRemainingCritical evaluates on the real value
// instead of the zero value the gauge holds until the poll returns.
type RateLimitMetrics interface {
	SetRateLimitRemaining(remaining int)
}

// NewGitHubClient returns the production GitHubClient backed by the given HTTP client
// (typically authenticated via GitHub App installation token). The client's
// transport is wrapped to observe X-RateLimit-Remaining on every response, so
// RateLimitRemaining() reflects the shared App token's live quota and
// rateLimitMetrics (when non-nil) publishes that value to the gauge as each
// response arrives. Every round trip is also counted by recorder (per-caller
// github_api_calls_total / github_api_rate_limited_total); a nil recorder
// disables counting.
func NewGitHubClient(
	httpClient *http.Client,
	apiBaseURL string,
	recorder GitHubAPIRecorder,
	rateLimitMetrics RateLimitMetrics,
) GitHubClient {
	c := &githubClient{
		content:          map[contentKey]contentEntry{},
		heads:            map[string]string{},
		etags:            map[string]string{},
		rateLimitMetrics: rateLimitMetrics,
	}
	inner := httpClient.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	// Chain, outermost first: retry → capture → limit → network. The retry sits
	// outside the capture so every attempt is counted and logged; the limiter is
	// innermost so it bounds actual requests, and a retry re-acquires a slot
	// rather than holding one across the wait.
	httpClient.Transport = libhttp.NewRoundTripperRetryWithBackoff(
		&rateCapturingTransport{
			inner: libhttp.NewRoundTripperLimitConcurrency(
				inner,
				githubAPIInflightBound,
				nil,
			),
			set:      c.setRateRemaining,
			log:      logNon2xxV2,
			recorder: recorder,
		},
		libhttp.RetryBackoffOptions{},
	)
	c.client = gogithub.NewClient(httpClient)
	applyAPIBaseURL(c.client, apiBaseURL)
	return c
}

// applyAPIBaseURL points the go-github client at an override base URL. An empty
// value keeps https://api.github.com. The path gets a trailing slash because
// go-github resolves request paths against it as a directory.
func applyAPIBaseURL(client *gogithub.Client, apiBaseURL string) {
	if apiBaseURL == "" {
		return
	}
	u, err := url.Parse(apiBaseURL)
	if err != nil {
		glog.Warningf("invalid GITHUB_API_BASE_URL %q, keeping the default: %v", apiBaseURL, err)
		return
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	client.BaseURL = u
}

type githubClient struct {
	client           *gogithub.Client
	mu               sync.Mutex
	rateRemaining    int
	rateLimitMetrics RateLimitMetrics

	// content caches one file read per repo+path, keyed to the commit SHA it
	// was read at. A file at a given commit is immutable, so an entry whose SHA
	// still matches the branch head is served without a request. This is the
	// only lever that removes calls rather than spreading them: the per-repo
	// quartet is GetBranch + 2×GetContents + ListTags, and the two GetContents
	// calls are the only ones that are safe to skip while the head is unchanged.
	contentMu sync.Mutex
	content   map[contentKey]contentEntry
	heads     map[string]string // owner/name -> head SHA of the default branch
	etags     map[string]string // owner/name -> ETag of the default branch's GetBranch response
	// cachePath, when set, is where the content/head/ETag caches are persisted
	// and reloaded. RUN_ONCE runs the watcher as a CronJob — a fresh process
	// every cycle — so without persistence the caches start empty each job and
	// every repo is re-fetched, re-inflating the burn the caches exist to cut.
	cachePath string
}

// persistedCache is the on-disk form of the in-memory caches. The content map is
// flattened to a string key ("owner\x00name\x00path") because a struct cannot be
// a JSON object key, and entries use an exported mirror because encoding/json
// cannot marshal contentEntry's unexported fields.
type persistedCache struct {
	Content map[string]persistedContentEntry `json:"content"`
	Heads   map[string]string                `json:"heads"`
	Etags   map[string]string                `json:"etags"`
}

// persistedContentEntry is the exported, JSON-serialisable mirror of contentEntry.
type persistedContentEntry struct {
	SHA     string `json:"sha"`
	Present bool   `json:"present"`
	Decoded []byte `json:"decoded"`
}

func (k contentKey) persistKey() string { return k.owner + "\x00" + k.name + "\x00" + k.path }

func parseContentKey(s string) (contentKey, bool) {
	parts := strings.SplitN(s, "\x00", 3)
	if len(parts) != 3 {
		return contentKey{}, false
	}
	return contentKey{owner: parts[0], name: parts[1], path: parts[2]}, true
}

// SetCachePath points the client at a persistent cache file and loads whatever a
// previous process left there. A missing or unreadable file is a cold start, not
// an error — the first RUN_ONCE job after a deploy simply pays full price once.
func (c *githubClient) SetCachePath(path string) {
	c.contentMu.Lock()
	c.cachePath = path
	c.contentMu.Unlock()
	c.loadCache()
}

func (c *githubClient) loadCache() {
	c.contentMu.Lock()
	path := c.cachePath
	c.contentMu.Unlock()
	if path == "" {
		return
	}
	data, err := os.ReadFile(path) // #nosec G304 -- operator-controlled cache path
	if err != nil {
		if !os.IsNotExist(err) {
			glog.Warningf("load cache failed path=%s err=%v", path, err)
		}
		return
	}
	var pc persistedCache
	if err := json.Unmarshal(data, &pc); err != nil {
		glog.Warningf("parse cache failed path=%s err=%v", path, err)
		return
	}
	c.contentMu.Lock()
	for k, v := range pc.Content {
		if key, ok := parseContentKey(k); ok {
			c.content[key] = contentEntry{sha: v.SHA, present: v.Present, decoded: v.Decoded}
		}
	}
	for k, v := range pc.Heads {
		c.heads[k] = v
	}
	for k, v := range pc.Etags {
		c.etags[k] = v
	}
	c.contentMu.Unlock()
	glog.V(2).Infof(
		"loaded cache path=%s content=%d heads=%d etags=%d",
		path, len(pc.Content), len(pc.Heads), len(pc.Etags),
	)
}

// SaveCache persists the content, head and ETag caches so the next RUN_ONCE job
// reuses them. Best-effort: a write error is returned for the caller to log,
// never fatal — the cycle already ran; the next cycle just pays full price.
func (c *githubClient) SaveCache(ctx context.Context) error {
	c.contentMu.Lock()
	path := c.cachePath
	pc := persistedCache{
		Content: make(map[string]persistedContentEntry, len(c.content)),
		Heads:   make(map[string]string, len(c.heads)),
		Etags:   make(map[string]string, len(c.etags)),
	}
	for k, v := range c.content {
		pc.Content[k.persistKey()] = persistedContentEntry{
			SHA: v.sha, Present: v.present, Decoded: v.decoded,
		}
	}
	for k, v := range c.heads {
		pc.Heads[k] = v
	}
	for k, v := range c.etags {
		pc.Etags[k] = v
	}
	c.contentMu.Unlock()
	if path == "" {
		return nil
	}
	data, err := json.Marshal(pc)
	if err != nil {
		return errors.Wrapf(ctx, err, "marshal cache path=%s", path)
	}
	if err := os.WriteFile(path+".tmp", data, 0600); err != nil {
		return errors.Wrapf(ctx, err, "write cache tmp path=%s", path)
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return errors.Wrapf(ctx, err, "rename cache path=%s", path)
	}
	return nil
}

type contentKey struct {
	owner, name, path string
}

// contentEntry is one cached file read. sha is the head SHA the read was taken
// at; present distinguishes "file absent" (404) from "file has content".
type contentEntry struct {
	sha     string
	present bool
	decoded []byte
}

func (c *githubClient) setRateRemaining(n int) {
	c.mu.Lock()
	c.rateRemaining = n
	c.mu.Unlock()
	if c.rateLimitMetrics != nil {
		c.rateLimitMetrics.SetRateLimitRemaining(n)
	}
}

func (c *githubClient) RateLimitRemaining() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rateRemaining
}

func repoKey(repo Repo) string { return repo.Owner + "/" + repo.Name }

// setHead records the default branch's head SHA for repo. File reads taken at
// that branch are cached against it, so a cycle that sees an unchanged head
// spends no GetContents calls at all.
func (c *githubClient) setHead(repo Repo, sha string) {
	c.contentMu.Lock()
	c.heads[repoKey(repo)] = sha
	c.contentMu.Unlock()
}

func (c *githubClient) head(repo Repo) (string, bool) {
	c.contentMu.Lock()
	defer c.contentMu.Unlock()
	sha, ok := c.heads[repoKey(repo)]
	return sha, ok
}

// cachedContent returns the entry for key when it was read at sha. A different
// sha is a miss: the file may have changed, so it must be re-read.
func (c *githubClient) cachedContent(key contentKey, sha string) (contentEntry, bool) {
	c.contentMu.Lock()
	defer c.contentMu.Unlock()
	entry, ok := c.content[key]
	if !ok || entry.sha != sha {
		return contentEntry{}, false
	}
	return entry, true
}

func (c *githubClient) storeContent(key contentKey, entry contentEntry) {
	c.contentMu.Lock()
	c.content[key] = entry
	c.contentMu.Unlock()
}

// rateCapturingTransport wraps an http.RoundTripper and records the primary
// rate-limit remaining from each response's X-RateLimit-Remaining header. One
// capture point covers every API call (success, pagination, and error
// responses that carry the header), so the watcher can expose the shared
// token's remaining quota without touching each method.
//
// GitHub scopes that header to the bucket named by X-RateLimit-Resource:
// "core" is the shared 12,500/hour token budget, but Search API responses
// report their own 30/min "search" bucket. Only the "core" bucket is captured;
// responses without the header (non-GitHub or legacy) are captured
// defensively.
//
// The same capture point logs one line per non-2xx response (status, rate-limit
// bucket, remaining, Retry-After, body snippet) via log — the only record of
// whether a 429/403 is primary-quota exhaustion or secondary rate limiting.
// go-github does not log at its HTTP boundary, so without this line that
// evidence is lost. A nil log disables it.
//
// It also counts every round trip via recorder, transport errors included.
// A nil recorder disables counting.
type rateCapturingTransport struct {
	inner    http.RoundTripper
	set      func(int)
	log      func(string)
	recorder GitHubAPIRecorder
}

func (t *rateCapturingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.inner.RoundTrip(req)
	if t.recorder != nil {
		t.recorder.Record(req, resp, err)
	}
	if err != nil || resp == nil {
		return resp, err
	}
	t.captureRemaining(resp)
	if t.log != nil {
		logNon2xxResponse(req, resp, t.log)
	}
	return resp, err
}

// captureRemaining records the response's remaining quota when it belongs to
// the core rate-limit bucket.
func (t *rateCapturingTransport) captureRemaining(resp *http.Response) {
	if resource := resp.Header.Get("X-RateLimit-Resource"); resource != "" && resource != "core" {
		return
	}
	if v := resp.Header.Get("X-RateLimit-Remaining"); v != "" {
		if n, parseErr := strconv.Atoi(v); parseErr == nil {
			t.set(n)
		}
	}
}

// isNotFound reports whether err is a GitHub 404 response — the file is absent
// at that ref (or the repo is unreadable to this token, which GitHub also
// answers with 404).
func isNotFound(err error) bool {
	var ghErr *gogithub.ErrorResponse
	return stderrors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound
}

// isRateLimitError reports whether err is a GitHub API rate-limit signal
// (primary or secondary/abuse). Used by every API-surface method to map
// upstream rate-limit responses to ErrRateLimited so callers can abort the
// cycle uniformly.
func isRateLimitError(err error) bool {
	var rl *gogithub.RateLimitError
	var arl *gogithub.AbuseRateLimitError
	return stderrors.As(err, &rl) || stderrors.As(err, &arl)
}

func (c *githubClient) ListRepos(ctx context.Context, owner string) ([]Repo, error) {
	repos := make([]Repo, 0, 32)
	var total, private int
	opts := &gogithub.ListOptions{PerPage: 100}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		result, resp, err := c.client.Apps.ListRepos(ctx, opts)
		if err != nil {
			return nil, c.wrapRateLimitErr(
				ctx, err, "list installation repos for %s page=%d", owner, opts.Page,
			)
		}
		for _, repo := range result.Repositories {
			total++
			if repo.GetPrivate() {
				private++
			}
		}
		repos = append(repos, mapGitHubRepos(result.Repositories, owner)...)
		if resp == nil || resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	var forks int
	for _, repo := range repos {
		if repo.Fork {
			forks++
		}
	}
	// Per-poll listing count so a silent shrink (e.g. an installation-scope change
	// dropping repos) is observable in logs even before it drops a release task.
	// forks= is now included in in_scope (as of the fork trust-gate change) —
	// eligibility for those is decided downstream by filter.NewForkFilter, see
	// its skip-reason log line for the per-repo verdict.
	glog.Infof(
		"github-release-watcher listed installation repos owner=%s total=%d private=%d forks=%d in_scope=%d",
		owner,
		total,
		private,
		forks,
		len(repos),
	)
	return repos, nil
}

// mapGitHubRepos maps an API repo page into our domain Repo slice, keeping only
// repos owned by owner and dropping archived and empty-name entries. Forks are
// KEPT (with Fork: true set) — the fork-vs-not-fork decision belongs to
// filter.NewForkFilter downstream, not to this listing step; see that filter's
// doc comment for why forks used to be dropped here and what broke.
// The owner filter is defensive: a GitHub App installation is scoped to a single
// account, so every returned repo already shares owner — but filtering keeps the
// per-owner contract honest if that ever changes.
func mapGitHubRepos(repos []*gogithub.Repository, owner string) []Repo {
	var result []Repo
	for _, repo := range repos {
		if repo.GetArchived() {
			continue
		}
		if repo.GetOwner().GetLogin() != owner {
			continue
		}
		name := repo.GetName()
		if name == "" {
			continue
		}
		result = append(result, Repo{
			Owner:         repo.GetOwner().GetLogin(),
			Name:          name,
			DefaultBranch: repo.GetDefaultBranch(),
			Fork:          repo.GetFork(),
		})
	}
	return result
}

func (c *githubClient) wrapRateLimitErr(
	ctx context.Context,
	err error,
	msg string,
	args ...interface{},
) error {
	if isRateLimitError(err) {
		return ErrRateLimited
	}
	return errors.Wrapf(ctx, err, msg, args...)
}

func (c *githubClient) GetMasterSHA(ctx context.Context, repo Repo) (string, error) {
	if repo.DefaultBranch == "" {
		// Scoped-poll path (webhook release-check): the Repo is built from the
		// scope alone, so DefaultBranch is unknown — resolve it once before
		// fetching the branch SHA. Without this the scoped check drops every
		// repo and the webhook-triggered release never fires (the periodic
		// scan was the only working path).
		ghRepo, _, err := c.client.Repositories.Get(ctx, repo.Owner, repo.Name)
		if err != nil {
			return "", c.wrapRateLimitErr(
				ctx,
				err,
				"get repo %s/%s for default branch",
				repo.Owner,
				repo.Name,
			)
		}
		repo.DefaultBranch = ghRepo.GetDefaultBranch()
	}
	if repo.DefaultBranch == "" {
		return "", errors.Errorf(
			ctx,
			"repo %s/%s has empty DefaultBranch — cannot fetch HEAD SHA",
			repo.Owner,
			repo.Name,
		)
	}
	sha, err := c.branchHead(ctx, repo)
	if err != nil {
		return "", err
	}
	c.setHead(repo, sha)
	return sha, nil
}

// branchHead returns the head SHA of repo's default branch. When a previous
// response left an ETag, it issues a conditional GET (If-None-Match): an
// unchanged branch answers 304, which GitHub does not charge against the
// primary rate limit, so a steady-state cycle spends no GetBranch calls at all.
// Any error on the conditional path — including a 304 with no cached head —
// falls back to the unconditional typed call, so a broken ETag path degrades to
// today's behaviour instead of failing the cycle.
func (c *githubClient) branchHead(ctx context.Context, repo Repo) (string, error) {
	if etag, ok := c.etag(repo); ok && etag != "" {
		if sha, err := c.conditionalBranchHead(ctx, repo, etag); err == nil {
			return sha, nil
		}
	}
	branch, resp, err := c.client.Repositories.GetBranch(
		ctx,
		repo.Owner,
		repo.Name,
		repo.DefaultBranch,
		1, // follow one redirect — GitHub returns 301 for renamed default branches
	)
	if err != nil {
		return "", c.wrapRateLimitErr(
			ctx,
			err,
			"get branch %s/%s@%s",
			repo.Owner,
			repo.Name,
			repo.DefaultBranch,
		)
	}
	c.setETag(repo, resp.Header.Get("ETag"))
	return branch.GetCommit().GetSHA(), nil
}

// conditionalBranchHead issues GetBranch with If-None-Match. It returns the
// cached head on 304 and the fresh head (persisting the new ETag) on 200. The
// caller falls back to the unconditional typed call on any error, so a
// misbehaving conditional path never breaks a cycle.
func (c *githubClient) conditionalBranchHead(
	ctx context.Context,
	repo Repo,
	etag string,
) (string, error) {
	req, err := c.client.NewRequest(
		http.MethodGet,
		"repos/"+repo.Owner+"/"+repo.Name+"/branches/"+repo.DefaultBranch,
		nil,
	)
	if err != nil {
		return "", errors.Wrapf(
			ctx,
			err,
			"build conditional branch request %s/%s@%s",
			repo.Owner,
			repo.Name,
			repo.DefaultBranch,
		)
	}
	req.Header.Set("If-None-Match", etag)
	var branch gogithub.Branch
	resp, err := c.client.Do(ctx, req, &branch)
	if resp != nil && resp.StatusCode == http.StatusNotModified {
		if sha, ok := c.head(repo); ok {
			return sha, nil
		}
		return "", errors.Errorf(
			ctx,
			"304 without cached head %s/%s@%s",
			repo.Owner,
			repo.Name,
			repo.DefaultBranch,
		)
	}
	if err != nil {
		return "", err
	}
	c.setETag(repo, resp.Header.Get("ETag"))
	return branch.GetCommit().GetSHA(), nil
}

func (c *githubClient) setETag(repo Repo, etag string) {
	c.contentMu.Lock()
	c.etags[repoKey(repo)] = etag
	c.contentMu.Unlock()
}

func (c *githubClient) etag(repo Repo) (string, bool) {
	c.contentMu.Lock()
	defer c.contentMu.Unlock()
	etag, ok := c.etags[repoKey(repo)]
	return etag, ok
}

func (c *githubClient) GetLatestReleaseTag(ctx context.Context, repo Repo) (string, error) {
	release, _, err := c.client.Repositories.GetLatestRelease(ctx, repo.Owner, repo.Name)
	if err != nil {
		var ghErr *gogithub.ErrorResponse
		if stderrors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound {
			// No releases published (or none tagged) — nothing to back-fill.
			return "", nil
		}
		if isRateLimitError(err) {
			return "", ErrRateLimited
		}
		return "", errors.Wrapf(
			ctx, err, "get latest release %s/%s", repo.Owner, repo.Name,
		)
	}
	return release.GetTagName(), nil
}

// ListTags returns one page of the repo's tag names.
//
// One page, not a paginated walk: GitHub returns tags newest-first in practice,
// so the newest tag is on the first page whatever the repo size. A caller that
// needs a guarantee rather than the practice confirms with GetCommitEpoch —
// which is what the backstop does.
func (c *githubClient) ListTags(ctx context.Context, repo Repo) ([]string, error) {
	tags, _, err := c.client.Repositories.ListTags(
		ctx, repo.Owner, repo.Name, &gogithub.ListOptions{PerPage: 100},
	)
	if err != nil {
		var ghErr *gogithub.ErrorResponse
		if stderrors.As(err, &ghErr) && ghErr.Response.StatusCode == http.StatusNotFound {
			// Repo gone, renamed past redirect, or outside the installation —
			// nothing to list. Logged because the backstop cannot otherwise tell
			// this apart from a healthy repo with no tags, and this PR exists to
			// remove exactly that kind of silent dead path.
			glog.V(2).Infof("list tags %s/%s: repo not visible (404)", repo.Owner, repo.Name)
			return nil, nil
		}
		if isRateLimitError(err) {
			return nil, ErrRateLimited
		}
		return nil, errors.Wrapf(ctx, err, "list tags %s/%s", repo.Owner, repo.Name)
	}
	names := make([]string, 0, len(tags))
	for _, tag := range tags {
		names = append(names, tag.GetName())
	}
	return names, nil
}

// allTags returns every tag name of the repo. Unlike ListTags, a repo that is
// not visible (404) is an error here, not an empty list.
func (c *githubClient) allTags(ctx context.Context, repo Repo) ([]string, error) {
	names := make([]string, 0, 100)
	opts := &gogithub.ListOptions{PerPage: 100}
	for {
		select {
		case <-ctx.Done():
			return nil, errors.Wrap(ctx, ctx.Err(), "list all tags cancelled")
		default:
		}
		tags, resp, err := c.client.Repositories.ListTags(ctx, repo.Owner, repo.Name, opts)
		if err != nil {
			return nil, c.wrapRateLimitErr(
				ctx, err, "list all tags %s/%s page=%d", repo.Owner, repo.Name, opts.Page,
			)
		}
		for _, tag := range tags {
			names = append(names, tag.GetName())
		}
		if resp == nil || resp.NextPage == 0 {
			return names, nil
		}
		opts.Page = resp.NextPage
	}
}

// CommitsSinceLastTag implements GitHubClient.
func (c *githubClient) CommitsSinceLastTag(
	ctx context.Context,
	repo Repo,
	head string,
) (CommitRange, error) {
	tags, err := c.allTags(ctx, repo)
	if err != nil {
		return CommitRange{}, err
	}
	result := CommitRange{BaseTag: highestSemverTag(tags)}
	if result.BaseTag == "" {
		return result, ErrNoSemverTag
	}
	comparison, _, err := c.client.Repositories.CompareCommits(
		ctx, repo.Owner, repo.Name, result.BaseTag, head, nil,
	)
	if err != nil {
		if isNotFound(err) {
			return result, ErrCommitRangeUnresolvable
		}
		return result, c.wrapRateLimitErr(
			ctx, err, "compare %s/%s %s...%s", repo.Owner, repo.Name, result.BaseTag, head,
		)
	}
	result.BaseSHA = comparison.GetBaseCommit().GetSHA()
	if result.BaseSHA == "" {
		return result, ErrCommitRangeUnresolvable
	}
	result.TotalCommits = comparison.GetTotalCommits()
	result.Commits = make([]RangeCommit, 0, len(comparison.Commits))
	for _, commit := range comparison.Commits {
		result.Commits = append(result.Commits, RangeCommit{
			SHA:     commit.GetSHA(),
			Message: commit.GetCommit().GetMessage(),
			Parents: len(commit.Parents),
		})
	}
	return result, nil
}

// GetCommitEpoch returns the committer date of the commit ref resolves to.
func (c *githubClient) GetCommitEpoch(
	ctx context.Context,
	repo Repo,
	ref string,
) (int64, error) {
	commit, _, err := c.client.Repositories.GetCommit(ctx, repo.Owner, repo.Name, ref, nil)
	if err != nil {
		if isRateLimitError(err) {
			return 0, ErrRateLimited
		}
		return 0, errors.Wrapf(
			ctx, err, "get commit %s/%s@%s", repo.Owner, repo.Name, ref,
		)
	}
	if commit.GetCommit().GetCommitter().GetDate().IsZero() {
		return 0, errors.Errorf(
			ctx, "commit %s/%s@%s has no committer date", repo.Owner, repo.Name, ref,
		)
	}
	return commit.GetCommit().GetCommitter().GetDate().Unix(), nil
}

// fileContent fetches one file's decoded bytes at ref, mapping 404 to
// (nil, nil) and rate limits to ErrRateLimited.
//
// Every file read goes through here so the size cap, the 404 rule and the
// rate-limit mapping cannot drift between callers: the build dispatch path
// fails closed on the difference between "absent" and "could not read", and
// that difference is decided exactly once, here.
func (c *githubClient) fileContent(
	ctx context.Context,
	repo Repo,
	path, ref string,
) ([]byte, error) {
	opts := &gogithub.RepositoryContentGetOptions{Ref: ref}
	// Serve from cache when the default branch head has not moved since the last
	// read. Content at a commit SHA is immutable, so the answer cannot have
	// changed — and skipping the call is the only thing that reduces the burn
	// rather than spreading it over a longer interval.
	cacheKey, cacheSHA, cacheable := c.contentCacheKey(repo, path, ref)
	if content, hit := c.cachedFile(cacheKey, cacheSHA, cacheable); hit {
		return content, nil
	}
	fileContent, _, _, err := c.client.Repositories.GetContents(
		ctx,
		repo.Owner,
		repo.Name,
		path,
		opts,
	)
	if err != nil {
		if isNotFound(err) {
			c.storeFile(cacheKey, cacheable, contentEntry{sha: cacheSHA})
			return nil, nil
		}
		if isRateLimitError(err) {
			return nil, ErrRateLimited
		}
		return nil, errors.Wrapf(
			ctx,
			err,
			"get %s %s/%s@%s",
			path,
			repo.Owner,
			repo.Name,
			ref,
		)
	}
	if fileContent == nil {
		return nil, nil
	}
	if fileContent.GetSize() > 1024*1024 {
		return nil, errors.Errorf(
			ctx,
			"%s %s/%s too large: %d bytes (max 1 MiB)",
			path,
			repo.Owner,
			repo.Name,
			fileContent.GetSize(),
		)
	}
	decoded, err := fileContent.GetContent()
	if err != nil {
		return nil, errors.Wrapf(ctx, err, "decode %s %s/%s", path, repo.Owner, repo.Name)
	}
	// Enforce the limit on actual decoded content — API-reported Size is upstream metadata.
	if len(decoded) > 1024*1024 {
		return nil, errors.Errorf(
			ctx,
			"%s %s/%s decoded content too large: %d bytes (max 1 MiB)",
			path,
			repo.Owner,
			repo.Name,
			len(decoded),
		)
	}
	c.storeFile(
		cacheKey,
		cacheable,
		contentEntry{sha: cacheSHA, present: true, decoded: []byte(decoded)},
	)
	return []byte(decoded), nil
}

// cachedFile returns a cached file read when one exists for key at sha. hit
// reports whether the cache answered; an absent file is a hit with nil content.
func (c *githubClient) cachedFile(key contentKey, sha string, cacheable bool) ([]byte, bool) {
	if !cacheable {
		return nil, false
	}
	entry, ok := c.cachedContent(key, sha)
	if !ok {
		return nil, false
	}
	if !entry.present {
		return nil, true
	}
	return entry.decoded, true
}

func (c *githubClient) storeFile(key contentKey, cacheable bool, entry contentEntry) {
	if !cacheable {
		return
	}
	c.storeContent(key, entry)
}

// contentCacheKey reports whether a read of path at ref may be cached, and the
// key and head SHA it would be cached under. Only reads at the default branch
// are cacheable, and only once the branch head is known — a tag or explicit SHA
// ref has no head to invalidate against, so it always goes to the API.
func (c *githubClient) contentCacheKey(repo Repo, path, ref string) (contentKey, string, bool) {
	if repo.DefaultBranch == "" || ref != repo.DefaultBranch {
		return contentKey{}, "", false
	}
	sha, ok := c.head(repo)
	if !ok || sha == "" {
		return contentKey{}, "", false
	}
	return contentKey{owner: repo.Owner, name: repo.Name, path: path}, sha, true
}

func (c *githubClient) GetFileContent(
	ctx context.Context,
	repo Repo,
	path, ref string,
) ([]byte, error) {
	if ref == "" {
		ref = repo.DefaultBranch
	}
	return c.fileContent(ctx, repo, path, ref)
}

func (c *githubClient) GetChangelogContent(ctx context.Context, repo Repo) ([]byte, error) {
	return c.fileContent(ctx, repo, "CHANGELOG.md", repo.DefaultBranch)
}

func (c *githubClient) GetMaintainerConfig(
	ctx context.Context,
	repo Repo,
) (maintainerconfig.MaintainerConfig, error) {
	decoded, err := c.fileContent(ctx, repo, ".maintainer.yaml", repo.DefaultBranch)
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, err
	}
	if decoded == nil {
		return maintainerconfig.MaintainerConfig{}, nil
	}
	cfg, err := maintainerconfig.Parse(ctx, decoded)
	if err != nil {
		return maintainerconfig.MaintainerConfig{}, errors.Wrapf(
			ctx,
			err,
			"parse .maintainer.yaml %s/%s",
			repo.Owner,
			repo.Name,
		)
	}
	return cfg, nil
}
