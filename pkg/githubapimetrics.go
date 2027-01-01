// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	"bytes"
	stderrors "errors"
	"io"
	"net/http"
	"strings"

	libhttp "github.com/bborbe/http"
	"github.com/bradleyfalzon/ghinstallation/v2"
	"github.com/prometheus/client_golang/prometheus"
)

// GitHubAPIServiceName identifies this watcher as the origin of the shared
// github_api_* counters. The service label carries it; the metric names are
// deliberately unprefixed so one PromQL query splits the shared App's quota
// across every spender.
const GitHubAPIServiceName = "github-release-watcher"

// GitHubAPIBucketName is the closed set of GitHub rate-limit buckets. Each is
// an independent quota: core is the installation token's hourly budget, search
// is 30/min, graphql is metered in points.
type GitHubAPIBucketName string

// Recognised GitHubAPIBucketName values. AvailableGitHubAPIBuckets mirrors
// this set — keep both in sync.
const (
	GitHubAPIBucketCore    GitHubAPIBucketName = "core"
	GitHubAPIBucketSearch  GitHubAPIBucketName = "search"
	GitHubAPIBucketGraphQL GitHubAPIBucketName = "graphql"
)

// GitHubAPIBuckets is a collection of GitHubAPIBucketName values.
type GitHubAPIBuckets []GitHubAPIBucketName

// AvailableGitHubAPIBuckets lists every GitHubAPIBucketName value the system
// accepts. Pre-initialisation and tests iterate it.
var AvailableGitHubAPIBuckets = GitHubAPIBuckets{
	GitHubAPIBucketCore,
	GitHubAPIBucketSearch,
	GitHubAPIBucketGraphQL,
}

// GitHubAPIClass is the closed set of rate-limit classes reported on
// github_api_rate_limited_total.
type GitHubAPIClass string

// Recognised GitHubAPIClass values. The class is read from the response with
// the shared bborbe/http classifier; unclassified is the fallback when the
// response carries no recognizable limit signal.
const (
	GitHubAPIClassPrimary      GitHubAPIClass = "primary"
	GitHubAPIClassSecondary    GitHubAPIClass = "secondary"
	GitHubAPIClassUnclassified GitHubAPIClass = "unclassified"
)

// GitHubAPIClasses is a collection of GitHubAPIClass values.
type GitHubAPIClasses []GitHubAPIClass

// AvailableGitHubAPIClasses lists every GitHubAPIClass value the system
// accepts.
var AvailableGitHubAPIClasses = GitHubAPIClasses{
	GitHubAPIClassPrimary,
	GitHubAPIClassSecondary,
	GitHubAPIClassUnclassified,
}

// GitHubAPIOutcome is the closed set of outcomes reported on
// github_api_calls_total.
type GitHubAPIOutcome string

// Recognised GitHubAPIOutcome values. AvailableGitHubAPIOutcomes mirrors this
// set — keep both in sync.
const (
	GitHubAPIOutcomeSuccess GitHubAPIOutcome = "success"
	GitHubAPIOutcomeError   GitHubAPIOutcome = "error"
)

// GitHubAPIOutcomes is a collection of GitHubAPIOutcome values.
type GitHubAPIOutcomes []GitHubAPIOutcome

// AvailableGitHubAPIOutcomes lists every GitHubAPIOutcome value the system
// accepts.
var AvailableGitHubAPIOutcomes = GitHubAPIOutcomes{
	GitHubAPIOutcomeSuccess,
	GitHubAPIOutcomeError,
}

// GitHubAPILabels are the per-process label values stamped on every GitHub
// API counter. Credential carries the App id, never a token.
type GitHubAPILabels struct {
	Service    string
	Credential string
	Cluster    string
}

//counterfeiter:generate -o ../mocks/github_api_recorder.go --fake-name GitHubAPIRecorder . GitHubAPIRecorder

// GitHubAPIRecorder counts one GitHub API round trip.
type GitHubAPIRecorder interface {
	// Record counts the round trip of req. resp is nil and err non-nil on a
	// transport error.
	Record(req *http.Request, resp *http.Response, err error)
}

// NewGitHubAPIRecorder returns a recorder that stamps labels on every count.
// The collectors are registered against registerer (nil means
// prometheus.DefaultRegisterer) and every bounded label combination is
// pre-initialised to zero so rate() and absent() queries see the series before
// the first call of that kind. The Help strings match the other services'
// github_api_* definitions verbatim: a shared metric name scraped from several
// targets must carry one description.
func NewGitHubAPIRecorder(
	registerer prometheus.Registerer,
	labels GitHubAPILabels,
) GitHubAPIRecorder {
	if registerer == nil {
		registerer = prometheus.DefaultRegisterer
	}
	callsTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_calls_total",
		Help: "Total GitHub API HTTP round trips, counted once per call at the transport including transport errors, by service, credential, rate-limit bucket, outcome and cluster. The bucket is derived from the request path (search, graphql or core), never from a response header; outcome is success for a status below 400 and error otherwise.",
	}, []string{"service", "credential", "bucket", "outcome", "cluster"})
	rateLimitedTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_api_rate_limited_total",
		Help: "Total GitHub API responses rejected by rate limiting, by service, credential, request-path bucket, class and cluster. Counted when the status is 429, or 403 with X-RateLimit-Remaining: 0 or a Retry-After header; class is primary, secondary or unclassified from the shared bborbe/http classifier.",
	}, []string{"service", "credential", "bucket", "class", "cluster"})
	loginErrorsTotal := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "github_login_errors_total",
		Help: "Total GitHub login errors, by service, credential and cluster. Counted on a 401 response from the GitHub API and on a failed GitHub App installation token request; a rate-limit rejection and a 5xx response are not login errors.",
	}, []string{"service", "credential", "cluster"})
	registerer.MustRegister(callsTotal, rateLimitedTotal, loginErrorsTotal)
	loginErrorsTotal.WithLabelValues(
		labels.Service,
		labels.Credential,
		labels.Cluster,
	).Add(0)
	for _, bucket := range AvailableGitHubAPIBuckets {
		for _, outcome := range AvailableGitHubAPIOutcomes {
			callsTotal.WithLabelValues(
				labels.Service,
				labels.Credential,
				string(bucket),
				string(outcome),
				labels.Cluster,
			).Add(0)
		}
		for _, class := range AvailableGitHubAPIClasses {
			rateLimitedTotal.WithLabelValues(
				labels.Service,
				labels.Credential,
				string(bucket),
				string(class),
				labels.Cluster,
			).Add(0)
		}
	}
	return &githubAPIRecorder{
		labels:           labels,
		callsTotal:       callsTotal,
		rateLimitedTotal: rateLimitedTotal,
		loginErrorsTotal: loginErrorsTotal,
	}
}

type githubAPIRecorder struct {
	labels           GitHubAPILabels
	callsTotal       *prometheus.CounterVec
	rateLimitedTotal *prometheus.CounterVec
	loginErrorsTotal *prometheus.CounterVec
}

func (r *githubAPIRecorder) Record(req *http.Request, resp *http.Response, err error) {
	if !IsGitHubAPIRequest(req) {
		return
	}
	bucket := GitHubAPIBucket(req)
	outcome := GitHubAPIOutcomeSuccess
	if err != nil || resp == nil || resp.StatusCode >= http.StatusBadRequest {
		outcome = GitHubAPIOutcomeError
	}
	r.callsTotal.WithLabelValues(
		r.labels.Service,
		r.labels.Credential,
		string(bucket),
		string(outcome),
		r.labels.Cluster,
	).Inc()
	if err == nil && IsGitHubRateLimited(resp) {
		r.rateLimitedTotal.WithLabelValues(
			r.labels.Service,
			r.labels.Credential,
			string(bucket),
			string(rateLimitClass(resp)),
			r.labels.Cluster,
		).Inc()
	}
	if IsGitHubLoginError(resp, err) {
		r.loginErrorsTotal.WithLabelValues(
			r.labels.Service,
			r.labels.Credential,
			r.labels.Cluster,
		).Inc()
	}
}

// rateLimitClass classifies resp with the shared GitHub rate-limit rule
// (bborbe/http ClassifyRateLimitResponse). The response body is read into a
// copy and restored so the caller still reads the full body.
func rateLimitClass(resp *http.Response) GitHubAPIClass {
	switch libhttp.ClassifyRateLimitResponse(resp, readAndRestoreBody(resp)) {
	case libhttp.RateLimitClassPrimary:
		return GitHubAPIClassPrimary
	case libhttp.RateLimitClassSecondary:
		return GitHubAPIClassSecondary
	default:
		return GitHubAPIClassUnclassified
	}
}

// readAndRestoreBody reads resp.Body to EOF and replaces it with a fresh
// reader over the same bytes, so the caller still reads the full body.
func readAndRestoreBody(resp *http.Response) []byte {
	if resp == nil || resp.Body == nil {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return nil
	}
	return body
}

// IsGitHubAPIRequest reports whether req targets the GitHub API and so spends
// quota. Redirect hops to other hosts (e.g. job logs served from Azure blob
// storage) share the transport but spend no GitHub quota and are not counted.
func IsGitHubAPIRequest(req *http.Request) bool {
	if req == nil || req.URL == nil {
		return false
	}
	if req.URL.Hostname() == "api.github.com" {
		return true
	}
	// GitHub Enterprise Server serves the API under /api/v3 and /api/graphql.
	return strings.HasPrefix(req.URL.Path, "/api/v3/") || req.URL.Path == "/api/graphql"
}

// GitHubAPIBucket derives the rate-limit bucket from the request path. It never
// reads a response: the response's X-RateLimit headers describe whichever
// bucket answered, which is how a search response once masqueraded as core.
func GitHubAPIBucket(req *http.Request) GitHubAPIBucketName {
	if req == nil || req.URL == nil {
		return GitHubAPIBucketCore
	}
	path := strings.TrimPrefix(req.URL.Path, "/api/v3")
	switch {
	case strings.HasPrefix(path, "/search/"):
		return GitHubAPIBucketSearch
	case path == "/graphql" || req.URL.Path == "/api/graphql":
		return GitHubAPIBucketGraphQL
	default:
		return GitHubAPIBucketCore
	}
}

// IsGitHubLoginError reports whether the round trip failed to authenticate: a
// 401 response from the GitHub API, or a failed GitHub App installation token
// request whose 4xx response is not a rate-limit rejection. A 5xx response, a
// rate-limit rejection and any other transport error are not login errors.
func IsGitHubLoginError(resp *http.Response, err error) bool {
	if err == nil && resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return true
	}
	var httpErr *ghinstallation.HTTPError
	if !stderrors.As(err, &httpErr) || httpErr.Response == nil {
		return false
	}
	if httpErr.Response.StatusCode >= http.StatusInternalServerError {
		return false
	}
	return !IsGitHubRateLimited(httpErr.Response)
}

// IsGitHubRateLimited reports whether resp is a rate-limit rejection: a 429,
// or a 403 carrying an exhausted X-RateLimit-Remaining or a Retry-After.
func IsGitHubRateLimited(resp *http.Response) bool {
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return resp.Header.Get("X-RateLimit-Remaining") == "0" ||
			resp.Header.Get("Retry-After") != ""
	default:
		return false
	}
}
