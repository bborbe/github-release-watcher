// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"io"
	"net/http"
	"strings"

	"github.com/bborbe/github-release-watcher/pkg"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

var _ = Describe("NewGitHubClient transport chain", func() {
	It("retries a rate-limit response instead of returning it", func() {
		var calls int
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return &http.Response{
						StatusCode: http.StatusTooManyRequests,
						Header:     http.Header{"Retry-After": []string{"0"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader("[]")),
					Request:    req,
				}, nil
			}),
		}

		pkg.NewGitHubClient(httpClient, "", nil, nil)

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/users/o/repos", nil)
		Expect(err).To(BeNil())
		resp, err := httpClient.Transport.RoundTrip(req)
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(calls).To(Equal(2))
	})

	It("routes API calls through the configured base URL", func() {
		var gotHost string
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				gotHost = req.URL.Host
				return &http.Response{
					StatusCode: http.StatusOK,
					Body: io.NopCloser(
						strings.NewReader(`{"total_count":0,"repositories":[]}`),
					),
					Header:  http.Header{},
					Request: req,
				}, nil
			}),
		}

		ghClient := pkg.NewGitHubClient(httpClient, "http://stub.invalid/", nil, nil)

		_, err := ghClient.ListRepos(context.Background(), "o")
		Expect(err).To(BeNil())
		Expect(gotHost).To(Equal("stub.invalid"))
	})
})

type recordingRateLimitMetrics struct {
	remaining []int
}

func (r *recordingRateLimitMetrics) SetRateLimitRemaining(remaining int) {
	r.remaining = append(r.remaining, remaining)
}

var _ = Describe("NewGitHubClient rate-limit gauge publishing", func() {
	It("publishes each response's X-RateLimit-Remaining as it arrives", func() {
		var calls int
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				remaining := "7342"
				if calls == 2 {
					remaining = "6120"
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"X-Ratelimit-Remaining": []string{remaining},
						"X-Ratelimit-Resource":  []string{"core"},
					},
					Body:    io.NopCloser(strings.NewReader("[]")),
					Request: req,
				}, nil
			}),
		}
		observer := &recordingRateLimitMetrics{}
		ghClient := pkg.NewGitHubClient(httpClient, "", nil, observer)

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/users/o/repos", nil)
		Expect(err).To(BeNil())
		for i := 0; i < 2; i++ {
			resp, err := httpClient.Transport.RoundTrip(req)
			Expect(err).To(BeNil())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
		}

		Expect(observer.remaining).To(Equal([]int{7342, 6120}))
		Expect(ghClient.RateLimitRemaining()).To(Equal(6120))
	})

	It("does not publish a non-core (search) bucket response", func() {
		httpClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"X-Ratelimit-Remaining": []string{"29"},
						"X-Ratelimit-Resource":  []string{"search"},
					},
					Body:    io.NopCloser(strings.NewReader("[]")),
					Request: req,
				}, nil
			}),
		}
		observer := &recordingRateLimitMetrics{}
		pkg.NewGitHubClient(httpClient, "", nil, observer)

		req, err := http.NewRequest(http.MethodGet, "https://api.github.com/search/issues", nil)
		Expect(err).To(BeNil())
		resp, err := httpClient.Transport.RoundTrip(req)
		Expect(err).To(BeNil())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))

		Expect(observer.remaining).To(BeEmpty())
	})
})
