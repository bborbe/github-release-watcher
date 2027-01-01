// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg

import (
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/bradleyfalzon/ghinstallation/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
)

// rateLimitResponse builds a rate-limit response carrying headers and a
// readable body, so the classifier can read the body the caller also reads.
func rateLimitResponse(status int, headers map[string]string, body string) *http.Response {
	h := http.Header{}
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func apiResponse(status int, resource GitHubAPIBucketName) *http.Response {
	h := http.Header{}
	if resource != "" {
		h.Set("X-RateLimit-Resource", string(resource))
	}
	return &http.Response{StatusCode: status, Header: h, Body: http.NoBody}
}

func testLabels() GitHubAPILabels {
	return GitHubAPILabels{
		Service:    GitHubAPIServiceName,
		Credential: "3798945",
		Cluster:    "nuke-prod",
	}
}

func doRequest(tr http.RoundTripper, url string) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	Expect(err).NotTo(HaveOccurred())
	resp, err := tr.RoundTrip(req)
	if err == nil && resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

// metricValue reads a counter series from reg. Reading via Gather rather than
// WithLabelValues avoids creating the series on read and making the assertion
// vacuous.
func metricValue(reg *prometheus.Registry, name string, want map[string]string) float64 {
	families, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range families {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			got := map[string]string{}
			for _, lp := range m.GetLabel() {
				got[lp.GetName()] = lp.GetValue()
			}
			match := true
			for k, v := range want {
				if got[k] != v {
					match = false
					break
				}
			}
			if match {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func callsValue(
	reg *prometheus.Registry,
	labels GitHubAPILabels,
	bucket GitHubAPIBucketName,
	outcome GitHubAPIOutcome,
) float64 {
	return metricValue(reg, "github_api_calls_total", map[string]string{
		"service":    labels.Service,
		"credential": labels.Credential,
		"bucket":     string(bucket),
		"outcome":    string(outcome),
		"cluster":    labels.Cluster,
	})
}

func rateLimitedValue(
	reg *prometheus.Registry,
	labels GitHubAPILabels,
	bucket GitHubAPIBucketName,
	class GitHubAPIClass,
) float64 {
	return metricValue(reg, "github_api_rate_limited_total", map[string]string{
		"service":    labels.Service,
		"credential": labels.Credential,
		"bucket":     string(bucket),
		"class":      string(class),
		"cluster":    labels.Cluster,
	})
}

func loginErrorsValue(reg *prometheus.Registry, labels GitHubAPILabels) float64 {
	return metricValue(reg, "github_login_errors_total", map[string]string{
		"service":    labels.Service,
		"credential": labels.Credential,
		"cluster":    labels.Cluster,
	})
}

var _ = Describe("GitHubAPIBucket", func() {
	DescribeTable(
		"derives the bucket from the request path",
		func(url string, expected GitHubAPIBucketName) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(GitHubAPIBucket(req)).To(Equal(expected))
		},
		Entry("search issues", "https://api.github.com/search/issues?q=x", GitHubAPIBucketSearch),
		Entry("search code", "https://api.github.com/search/code", GitHubAPIBucketSearch),
		Entry("graphql", "https://api.github.com/graphql", GitHubAPIBucketGraphQL),
		Entry("repos", "https://api.github.com/repos/o/r/actions/runs", GitHubAPIBucketCore),
		Entry("rate_limit", "https://api.github.com/rate_limit", GitHubAPIBucketCore),
		Entry(
			"path merely containing search",
			"https://api.github.com/repos/o/search/contents",
			GitHubAPIBucketCore,
		),
		Entry("GHE search", "https://ghe.example.com/api/v3/search/issues", GitHubAPIBucketSearch),
		Entry("GHE graphql", "https://ghe.example.com/api/graphql", GitHubAPIBucketGraphQL),
		Entry("GHE core", "https://ghe.example.com/api/v3/repos/o/r", GitHubAPIBucketCore),
	)
})

var _ = Describe("IsGitHubAPIRequest", func() {
	DescribeTable(
		"counts only requests that spend GitHub quota",
		func(url string, expected bool) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(IsGitHubAPIRequest(req)).To(Equal(expected))
		},
		Entry("api.github.com", "https://api.github.com/repos/o/r", true),
		Entry("GHE v3", "https://ghe.example.com/api/v3/repos/o/r", true),
		Entry(
			"job-log redirect to blob storage",
			"https://pipelines.blob.core.windows.net/logs/1.txt",
			false,
		),
	)
})

var _ = Describe("IsGitHubRateLimited", func() {
	It("treats 429 as rate limited", func() {
		Expect(IsGitHubRateLimited(apiResponse(http.StatusTooManyRequests, "core"))).To(BeTrue())
	})
	It("treats 403 with exhausted quota as rate limited", func() {
		resp := apiResponse(http.StatusForbidden, "core")
		resp.Header.Set("X-RateLimit-Remaining", "0")
		Expect(IsGitHubRateLimited(resp)).To(BeTrue())
	})
	It("treats 403 with Retry-After as rate limited", func() {
		resp := apiResponse(http.StatusForbidden, "core")
		resp.Header.Set("Retry-After", "60")
		Expect(IsGitHubRateLimited(resp)).To(BeTrue())
	})
	It("does not treat a permission 403 as rate limited", func() {
		resp := apiResponse(http.StatusForbidden, "core")
		resp.Header.Set("X-RateLimit-Remaining", "4999")
		Expect(IsGitHubRateLimited(resp)).To(BeFalse())
	})
	It("does not treat 200 as rate limited", func() {
		Expect(IsGitHubRateLimited(apiResponse(http.StatusOK, "core"))).To(BeFalse())
	})
})

var _ = Describe("GitHubAPIRecorder", func() {
	var (
		reg    *prometheus.Registry
		labels GitHubAPILabels
	)

	BeforeEach(func() {
		reg = prometheus.NewRegistry()
		labels = testLabels()
	})

	It("pre-initialises every bucket x outcome and bucket x class at zero", func() {
		NewGitHubAPIRecorder(reg, labels)

		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		counts := map[string]int{}
		for _, mf := range families {
			for _, m := range mf.GetMetric() {
				for _, lp := range m.GetLabel() {
					if lp.GetName() == "service" && lp.GetValue() == labels.Service {
						Expect(m.GetCounter().GetValue()).To(Equal(0.0))
						counts[mf.GetName()]++
					}
				}
			}
		}
		Expect(counts).To(Equal(map[string]int{
			"github_api_calls_total":        6,
			"github_api_rate_limited_total": 9,
			"github_login_errors_total":     1,
		}))
	})

	It("uses the shared github_api_* Help strings verbatim", func() {
		NewGitHubAPIRecorder(reg, labels)

		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		help := map[string]string{}
		for _, mf := range families {
			help[mf.GetName()] = mf.GetHelp()
		}
		Expect(help["github_api_calls_total"]).To(ContainSubstring(
			"Total GitHub API HTTP round trips",
		))
		Expect(help["github_api_rate_limited_total"]).To(ContainSubstring(
			"Total GitHub API responses rejected by rate limiting",
		))
	})

	// The inverse of the recorded defect: a gauge fed by whichever response
	// arrived last. The middle core request's response carries a contradicting
	// X-RateLimit-Resource: search, so a response-derived implementation would
	// report search=3 core=0 and fail; the request-path bucket gives search=2
	// core=1.
	It("labels interleaved search and core calls by request, not by response", func() {
		recorder := NewGitHubAPIRecorder(reg, labels)
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/repos/o/r" {
					return apiResponse(http.StatusOK, GitHubAPIBucketSearch), nil
				}
				return apiResponse(http.StatusOK, GitHubAPIBucket(req)), nil
			}),
			set:      func(int) {},
			recorder: recorder,
		}

		doRequest(tr, "https://api.github.com/search/issues?q=a")
		doRequest(tr, "https://api.github.com/repos/o/r")
		doRequest(tr, "https://api.github.com/search/issues?q=b")

		Expect(callsValue(reg, labels, GitHubAPIBucketSearch, "success")).To(Equal(2.0))
		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "success")).To(Equal(1.0))
		Expect(callsValue(reg, labels, GitHubAPIBucketGraphQL, "success")).To(Equal(0.0))
	})

	It("counts a 429 as an error and a rate-limited event with class unclassified", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusTooManyRequests, "core"), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "error")).To(Equal(1.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassUnclassified),
		).To(Equal(1.0))
	})

	It("labels a primary rate limit with class primary", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return rateLimitResponse(
					http.StatusTooManyRequests,
					map[string]string{"X-RateLimit-Remaining": "0"},
					`{"message":"API rate limit exceeded"}`,
				), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassPrimary),
		).To(Equal(1.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassSecondary),
		).To(Equal(0.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("labels a secondary rate limit with class secondary", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return rateLimitResponse(
					http.StatusTooManyRequests,
					map[string]string{"Retry-After": "1"},
					`{"message":"You have exceeded a secondary rate limit"}`,
				), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassSecondary),
		).To(Equal(1.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassPrimary),
		).To(Equal(0.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("leaves the response body readable for the caller after classifying", func() {
		const body = `{"message":"API rate limit exceeded","documentation_url":"https://docs.github.com/rest"}`
		resp := rateLimitResponse(
			http.StatusTooManyRequests,
			map[string]string{"X-RateLimit-Remaining": "0"},
			body,
		)
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return resp, nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r", nil)
		Expect(err).NotTo(HaveOccurred())
		got, err := tr.RoundTrip(req)
		Expect(err).NotTo(HaveOccurred())
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassPrimary),
		).To(Equal(1.0))

		read, readErr := io.ReadAll(got.Body)
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(read)).To(Equal(body))
	})

	It("counts a transport error as an error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, stderrors.New("connection reset")
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "error")).To(Equal(1.0))
		Expect(
			rateLimitedValue(reg, labels, GitHubAPIBucketCore, GitHubAPIClassUnclassified),
		).To(Equal(0.0))
	})

	It("does not count a redirect hop to a non-GitHub host", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusOK, ""), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://pipelines.blob.core.windows.net/logs/1.txt")

		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "success")).To(Equal(0.0))
	})

	It("tolerates a nil recorder", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusOK, "core"), nil
			}),
			set: func(int) {},
		}
		Expect(func() { doRequest(tr, "https://api.github.com/repos/o/r") }).NotTo(Panic())
	})

	It("pre-initialises github_login_errors_total at zero before the first error", func() {
		NewGitHubAPIRecorder(reg, labels)

		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		found := false
		for _, mf := range families {
			if mf.GetName() != "github_login_errors_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				got := map[string]string{}
				for _, lp := range m.GetLabel() {
					got[lp.GetName()] = lp.GetValue()
				}
				if got["service"] == labels.Service &&
					got["credential"] == labels.Credential &&
					got["cluster"] == labels.Cluster {
					found = true
					Expect(m.GetCounter().GetValue()).To(Equal(0.0))
				}
			}
		}
		Expect(found).To(BeTrue())
		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("counts a 401 response as a login error and a call error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusUnauthorized, "core"), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(1.0))
		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "error")).To(Equal(1.0))
	})

	It("counts a failed App installation token request as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					Response: &http.Response{StatusCode: http.StatusUnauthorized},
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(1.0))
	})

	It("does not count a 500 response as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusInternalServerError, "core"), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
		Expect(callsValue(reg, labels, GitHubAPIBucketCore, "error")).To(Equal(1.0))
	})

	It("does not count an App token HTTPError with a 500 response as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					Response: &http.Response{StatusCode: http.StatusInternalServerError},
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count an App token HTTPError with a 429 response as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					Response: &http.Response{StatusCode: http.StatusTooManyRequests},
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count an App token HTTPError with a nil response as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					RootCause: stderrors.New("connection reset"),
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count a 429 rate-limit rejection as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return apiResponse(http.StatusTooManyRequests, "core"), nil
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count an App token HTTPError with a rate-limited 403 as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				h := http.Header{}
				h.Set("X-RateLimit-Remaining", "0")
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					Response: &http.Response{StatusCode: http.StatusForbidden, Header: h},
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count an App token HTTPError with a Retry-After 403 as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				h := http.Header{}
				h.Set("Retry-After", "60")
				return nil, fmt.Errorf("request installation token: %w", &ghinstallation.HTTPError{
					Response: &http.Response{StatusCode: http.StatusForbidden, Header: h},
				})
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})

	It("does not count a non-token transport error as a login error", func() {
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, stderrors.New("connection reset")
			}),
			set:      func(int) {},
			recorder: NewGitHubAPIRecorder(reg, labels),
		}

		doRequest(tr, "https://api.github.com/repos/o/r")

		Expect(loginErrorsValue(reg, labels)).To(Equal(0.0))
	})
})

var _ = Describe("rateCapturingTransport gauge gate", func() {
	It("ignores a non-core X-RateLimit-Resource response", func() {
		var captured int
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				resp := apiResponse(http.StatusOK, GitHubAPIBucketSearch)
				resp.Header.Set("X-RateLimit-Remaining", "29")
				return resp, nil
			}),
			set: func(n int) { captured = n },
		}

		doRequest(tr, "https://api.github.com/search/issues?q=a")

		Expect(captured).To(Equal(0))
	})

	It("still captures the core bucket and responses without the resource header", func() {
		var captured int
		tr := &rateCapturingTransport{
			inner: roundTripFunc(func(*http.Request) (*http.Response, error) {
				resp := apiResponse(http.StatusOK, GitHubAPIBucketCore)
				resp.Header.Set("X-RateLimit-Remaining", "7342")
				return resp, nil
			}),
			set: func(n int) { captured = n },
		}

		doRequest(tr, "https://api.github.com/repos/o/r")
		Expect(captured).To(Equal(7342))

		captured = 0
		tr.inner = roundTripFunc(func(*http.Request) (*http.Response, error) {
			resp := apiResponse(http.StatusOK, "")
			resp.Header.Set("X-RateLimit-Remaining", "5000")
			return resp, nil
		})
		doRequest(tr, "https://api.github.com/repos/o/r")
		Expect(captured).To(Equal(5000))
	})
})
