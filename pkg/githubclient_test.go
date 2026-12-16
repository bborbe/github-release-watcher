// Copyright (c) 2026 Benjamin Borbe All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package pkg_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/bborbe/github-release-watcher/pkg"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/bborbe/maintainer/maintainerconfig"
)

var _ = Describe("pkg.GitHubClient", func() {
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)

	BeforeEach(func() {
		ctx, cancel = context.WithCancel(context.Background())
	})

	AfterEach(func() {
		cancel()
	})

	Describe("ListRepos", func() {
		Context("installation listing with pagination", func() {
			It(
				"hits /installation/repositories, paginates, filters archived, and keeps forks",
				func() {
					var serverURL string
					var requestCount int
					server := httptest.NewServer(
						http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							requestCount++
							switch r.URL.Path {
							case "/installation/repositories":
								page := r.URL.Query().Get("page")
								w.Header().Set("Content-Type", "application/json")
								if page == "" || page == "1" {
									w.Header().
										Set("Link", "<"+serverURL+"/installation/repositories?page=2>; rel=\"next\"")
									fmt.Fprintf(
										w,
										`{"total_count":3,"repositories":[{"name":"docker-utils","default_branch":"master","archived":false,"fork":false,"private":false,"owner":{"login":"bborbe"}},{"name":"old-stuff","default_branch":"master","archived":true,"fork":false,"private":false,"owner":{"login":"bborbe"}},{"name":"a-fork","default_branch":"main","archived":false,"fork":true,"private":false,"owner":{"login":"bborbe"}}]}`,
									)
								} else {
									fmt.Fprintf(w, `{"total_count":1,"repositories":[{"name":"disk-status","default_branch":"main","archived":false,"fork":false,"private":false,"owner":{"login":"bborbe"}}]}`)
								}
							default:
								w.WriteHeader(http.StatusNotFound)
								fmt.Fprintf(w, "unexpected route: %s", r.URL.Path)
							}
						}),
					)
					defer server.Close()
					serverURL = server.URL

					client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
					err := pkg.SetBaseURL(client, server.URL+"/")
					Expect(err).NotTo(HaveOccurred())

					repos, err := client.ListRepos(ctx, "bborbe")
					Expect(err).NotTo(HaveOccurred())
					Expect(repos).To(HaveLen(3))
					Expect(repos[0].Name).To(Equal("docker-utils"))
					Expect(repos[0].DefaultBranch).To(Equal("master"))
					Expect(repos[0].Fork).To(BeFalse())
					Expect(repos[1].Name).To(Equal("a-fork"))
					Expect(repos[1].DefaultBranch).To(Equal("main"))
					Expect(repos[1].Fork).To(BeTrue())
					Expect(repos[2].Name).To(Equal("disk-status"))
					Expect(repos[2].DefaultBranch).To(Equal("main"))
					Expect(repos[2].Fork).To(BeFalse())
					// "old-stuff" (archived) is still dropped at listing.
					// 2 requests: page1 + page2 (no separate user-type lookup)
					Expect(requestCount).To(Equal(2))
				},
			)
		})

		Context("private repos", func() {
			It(
				"includes private repos the installation can access (regression: ListByUser omitted them)",
				func() {
					server := httptest.NewServer(
						http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							Expect(r.URL.Path).To(Equal("/installation/repositories"))
							w.Header().Set("Content-Type", "application/json")
							fmt.Fprintf(
								w,
								`{"total_count":2,"repositories":[{"name":"vault-cli","default_branch":"master","archived":false,"fork":false,"private":false,"owner":{"login":"bborbe"}},{"name":"jira-task-creator","default_branch":"master","archived":false,"fork":false,"private":true,"owner":{"login":"bborbe"}}]}`,
							)
						}),
					)
					defer server.Close()

					client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
					err := pkg.SetBaseURL(client, server.URL+"/")
					Expect(err).NotTo(HaveOccurred())

					repos, err := client.ListRepos(ctx, "bborbe")
					Expect(err).NotTo(HaveOccurred())
					names := []string{repos[0].Name, repos[1].Name}
					Expect(names).To(ContainElement("jira-task-creator"))
					Expect(names).To(ContainElement("vault-cli"))
				},
			)
		})

		Context("foreign owner", func() {
			It("drops repos not owned by the requested owner", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/installation/repositories"))
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"total_count":2,"repositories":[{"name":"mine","default_branch":"master","archived":false,"fork":false,"private":false,"owner":{"login":"bborbe"}},{"name":"theirs","default_branch":"master","archived":false,"fork":false,"private":false,"owner":{"login":"someone-else"}}]}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				repos, err := client.ListRepos(ctx, "bborbe")
				Expect(err).NotTo(HaveOccurred())
				Expect(repos).To(HaveLen(1))
				Expect(repos[0].Name).To(Equal("mine"))
			})
		})

		Context("rate limited", func() {
			It("returns ErrRateLimited on 403 + X-RateLimit-Remaining: 0", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", "9999999999")
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(
							w,
							`{"message":"API rate limit exceeded","documentation_url":"https://docs.github.com/rest/overview/rate-limiting-for-the-rest-api"}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				_, err = client.ListRepos(ctx, "bborbe")
				Expect(err).To(MatchError(pkg.ErrRateLimited))
			})
		})
	})

	Describe("GetMasterSHA", func() {
		Context("happy path", func() {
			It("returns the branch HEAD commit SHA", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/repos/bborbe/docker-utils/branches/master"))
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"master","commit":{"sha":"d630ef3526cfc57fbdccd9ba53c5c3a02945e407"}}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				sha, err := client.GetMasterSHA(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "docker-utils", DefaultBranch: "master"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(sha).To(Equal("d630ef3526cfc57fbdccd9ba53c5c3a02945e407"))
			})
		})

		Context("empty DefaultBranch", func() {
			It("resolves the default branch via the repo endpoint before fetching the SHA", func() {
				var requestPaths []string
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						requestPaths = append(requestPaths, r.URL.Path)
						w.Header().Set("Content-Type", "application/json")
						switch r.URL.Path {
						case "/repos/x/y":
							fmt.Fprint(w, `{"default_branch":"master"}`)
						case "/repos/x/y/branches/master":
							fmt.Fprint(w, `{"commit":{"sha":"abc123"}}`)
						default:
							w.WriteHeader(http.StatusNotFound)
						}
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				sha, err := client.GetMasterSHA(
					ctx,
					pkg.Repo{Owner: "x", Name: "y", DefaultBranch: ""},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(sha).To(Equal("abc123"))
				Expect(requestPaths).To(ContainElement("/repos/x/y"))
			})
		})
	})

	Describe("ListTags", func() {
		Context("happy path", func() {
			It("returns the tag names in API order and asks for one page of 100", func() {
				var gotPerPage string
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/repos/bborbe/docker-utils/tags"))
						gotPerPage = r.URL.Query().Get("per_page")
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(
							w,
							`[{"name":"v1.3.0"},{"name":"v1.2.3"},{"name":"probe-version"}]`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				tags, err := client.ListTags(ctx, pkg.Repo{Owner: "bborbe", Name: "docker-utils"})
				Expect(err).NotTo(HaveOccurred())
				Expect(tags).To(Equal([]string{"v1.3.0", "v1.2.3", "probe-version"}))
				Expect(gotPerPage).To(Equal("100"))
			})
		})

		Context("repo not found (404)", func() {
			It("returns (nil, nil)", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				tags, err := client.ListTags(ctx, pkg.Repo{Owner: "bborbe", Name: "gone"})
				Expect(err).NotTo(HaveOccurred())
				Expect(tags).To(BeNil())
			})
		})

		Context("rate limited", func() {
			It("returns ErrRateLimited on 403 + X-RateLimit-Remaining: 0", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", "9999999999")
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(
							w,
							`{"message":"API rate limit exceeded","documentation_url":"https://docs.github.com/rest/overview/rate-limiting-for-the-rest-api"}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				_, err = client.ListTags(ctx, pkg.Repo{Owner: "bborbe", Name: "docker-utils"})
				Expect(err).To(MatchError(pkg.ErrRateLimited))
			})
		})

		Context("server error (500)", func() {
			It("wraps the error instead of reporting an empty repo", func() {
				// A 5xx must not read as "no tags" — that is the silent-dead-path
				// shape this client's 404 handling is deliberately narrow about.
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusInternalServerError)
						fmt.Fprintf(w, `{"message":"Server Error"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				tags, err := client.ListTags(ctx, pkg.Repo{Owner: "bborbe", Name: "docker-utils"})
				Expect(err).To(HaveOccurred())
				Expect(tags).To(BeNil())
			})
		})
	})

	Describe("GetChangelogContent", func() {
		Context("file not found (404)", func() {
			It("returns (nil, nil)", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/repos/bborbe/x/contents/CHANGELOG.md"))
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				content, err := client.GetChangelogContent(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "x", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(content).To(BeNil())
			})
		})

		Context("file exists (200)", func() {
			It("returns decoded bytes", func() {
				fixture := "## Unreleased\n\n- new\n"
				encoded := base64.StdEncoding.EncodeToString([]byte(fixture))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/repos/bborbe/repo/contents/CHANGELOG.md"))
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"CHANGELOG.md","path":"CHANGELOG.md","size":%d,"encoding":"base64","content":"%s"}`,
							len(fixture),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				content, err := client.GetChangelogContent(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(content).NotTo(BeNil())
				Expect(string(content)).To(Equal(fixture))
			})
		})

		Context("file larger than 1 MiB", func() {
			It("rejects files larger than 1 MiB before decoding", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						// size > 1 MiB, content empty to avoid unnecessary bytes
						fmt.Fprintf(
							w,
							`{"name":"CHANGELOG.md","path":"CHANGELOG.md","size":2000000,"encoding":"base64","content":""}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				content, err := client.GetChangelogContent(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("too large"))
				Expect(content).To(BeNil())
			})
		})

		Context("rate limited", func() {
			It("returns ErrRateLimited on rate limit error", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", "9999999999")
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(w, `{"message":"API rate limit exceeded"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				content, err := client.GetChangelogContent(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(MatchError(pkg.ErrRateLimited))
				Expect(content).To(BeNil())
			})
		})
	})

	Describe("GetMaintainerConfig", func() {
		Context("file not found (404)", func() {
			It("returns zero-value config and nil error on HTTP 404", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						Expect(r.URL.Path).To(Equal("/repos/bborbe/x/contents/.maintainer.yaml"))
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "x", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})

		Context("file is empty", func() {
			It("returns zero-value config and nil error when file is empty", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":0,"encoding":"base64","content":""}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})

		Context("release key absent", func() {
			It("returns zero-value Release.AutoRelease when release key is absent", func() {
				yamlContent := "pr-reviewer:\n  enabled: true\n"
				encoded := base64.StdEncoding.EncodeToString([]byte(yamlContent))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":%d,"encoding":"base64","content":"%s"}`,
							len(yamlContent),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg.Release.AutoRelease).To(BeFalse())
			})
		})

		Context("release.autoRelease: false", func() {
			It("returns AutoRelease=false when release.autoRelease is explicitly false", func() {
				yamlContent := "release:\n  autoRelease: false\n"
				encoded := base64.StdEncoding.EncodeToString([]byte(yamlContent))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":%d,"encoding":"base64","content":"%s"}`,
							len(yamlContent),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg.Release.AutoRelease).To(BeFalse())
			})
		})

		Context("release.autoRelease: true", func() {
			It("returns AutoRelease=true when release.autoRelease is true", func() {
				yamlContent := "release:\n  autoRelease: true\n"
				encoded := base64.StdEncoding.EncodeToString([]byte(yamlContent))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":%d,"encoding":"base64","content":"%s"}`,
							len(yamlContent),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg.Release.AutoRelease).To(BeTrue())
			})
		})

		Context("malformed YAML", func() {
			It("surfaces wrapped error on malformed YAML", func() {
				invalidYAML := "{invalid"
				encoded := base64.StdEncoding.EncodeToString([]byte(invalidYAML))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":%d,"encoding":"base64","content":"%s"}`,
							len(invalidYAML),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("parse .maintainer.yaml"))
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})

		Context("unknown top-level keys", func() {
			It("ignores unknown top-level keys", func() {
				yamlContent := "pr-reviewer:\n  enabled: true\nbuild-fix:\n  channel: stable\nrelease:\n  autoRelease: true\n"
				encoded := base64.StdEncoding.EncodeToString([]byte(yamlContent))

				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":%d,"encoding":"base64","content":"%s"}`,
							len(yamlContent),
							encoded,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).NotTo(HaveOccurred())
				Expect(cfg.Release.AutoRelease).To(BeTrue())
			})
		})

		Context("rate limited", func() {
			It("returns ErrRateLimited on rate-limit response", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.Header().Set("X-RateLimit-Remaining", "0")
						w.Header().Set("X-RateLimit-Reset", "9999999999")
						w.WriteHeader(http.StatusForbidden)
						fmt.Fprintf(w, `{"message":"API rate limit exceeded"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(MatchError(pkg.ErrRateLimited))
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})

		Context("HTTP 500", func() {
			It("returns wrapped error on HTTP 500 response", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusInternalServerError)
						fmt.Fprintf(w, `{"message":"server error"}`)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("get .maintainer.yaml"))
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})

		Context("oversize file", func() {
			It("returns wrapped error on oversize response", func() {
				server := httptest.NewServer(
					http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprintf(
							w,
							`{"name":"maintainer.yaml","path":".maintainer.yaml","size":2000000,"encoding":"base64","content":""}`,
						)
					}),
				)
				defer server.Close()

				client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
				err := pkg.SetBaseURL(client, server.URL+"/")
				Expect(err).NotTo(HaveOccurred())

				cfg, err := client.GetMaintainerConfig(
					ctx,
					pkg.Repo{Owner: "bborbe", Name: "repo", DefaultBranch: "main"},
				)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("too large"))
				Expect(cfg).To(Equal(maintainerconfig.MaintainerConfig{}))
			})
		})
	})

	Describe("content cache", func() {
		It("skips the file read while the branch head is unchanged", func() {
			contentsCalls := 0
			sha := "sha-one"
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/repos/bborbe/cached/branches/main":
						fmt.Fprintf(w, `{"name":"main","commit":{"sha":%q}}`, sha)
					case "/repos/bborbe/cached/contents/CHANGELOG.md":
						contentsCalls++
						fmt.Fprintf(
							w,
							`{"name":"CHANGELOG.md","path":"CHANGELOG.md","size":3,"encoding":"base64","content":%q}`,
							base64.StdEncoding.EncodeToString([]byte("abc")),
						)
					default:
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
					}
				}),
			)
			defer server.Close()

			client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
			Expect(pkg.SetBaseURL(client, server.URL+"/")).NotTo(HaveOccurred())
			repo := pkg.Repo{Owner: "bborbe", Name: "cached", DefaultBranch: "main"}

			_, err := client.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())

			first, err := client.GetChangelogContent(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			second, err := client.GetChangelogContent(ctx, repo)
			Expect(err).NotTo(HaveOccurred())

			Expect(string(first)).To(Equal("abc"))
			Expect(string(second)).To(Equal("abc"))
			Expect(contentsCalls).To(Equal(1))
		})

		It("re-reads after the branch head moves", func() {
			contentsCalls := 0
			sha := "sha-one"
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/repos/bborbe/moved/branches/main":
						fmt.Fprintf(w, `{"name":"main","commit":{"sha":%q}}`, sha)
					case "/repos/bborbe/moved/contents/CHANGELOG.md":
						contentsCalls++
						fmt.Fprintf(
							w,
							`{"name":"CHANGELOG.md","path":"CHANGELOG.md","size":3,"encoding":"base64","content":%q}`,
							base64.StdEncoding.EncodeToString(
								[]byte(fmt.Sprintf("v%d", contentsCalls)),
							),
						)
					default:
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
					}
				}),
			)
			defer server.Close()

			client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
			Expect(pkg.SetBaseURL(client, server.URL+"/")).NotTo(HaveOccurred())
			repo := pkg.Repo{Owner: "bborbe", Name: "moved", DefaultBranch: "main"}

			_, err := client.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			first, err := client.GetChangelogContent(ctx, repo)
			Expect(err).NotTo(HaveOccurred())

			sha = "sha-two"
			_, err = client.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			second, err := client.GetChangelogContent(ctx, repo)
			Expect(err).NotTo(HaveOccurred())

			Expect(string(first)).To(Equal("v1"))
			Expect(string(second)).To(Equal("v2"))
			Expect(contentsCalls).To(Equal(2))
		})
	})

	Describe("GetMasterSHA conditional request", func() {
		It("reuses the cached head on a 304 and issues no fresh GetBranch", func() {
			// The lever that reaches the ≤948 burn bar: an unchanged branch
			// answers 304, which GitHub does not bill against the primary rate
			// limit. The first call has no ETag and must fetch unconditionally;
			// the second must send If-None-Match and take the 304 path without a
			// second unconditional request.
			var branchCalls int
			var conditionalHits int
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/repos/bborbe/example/branches/master" {
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
						return
					}
					branchCalls++
					if r.Header.Get("If-None-Match") == `"etag-1"` {
						conditionalHits++
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("ETag", `"etag-1"`)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"name":"master","commit":{"sha":"abc123"}}`)
				}),
			)
			defer server.Close()

			client := pkg.NewGitHubClient(server.Client(), "", nil, nil)
			Expect(pkg.SetBaseURL(client, server.URL+"/")).NotTo(HaveOccurred())
			repo := pkg.Repo{Owner: "bborbe", Name: "example", DefaultBranch: "master"}

			first, err := client.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			Expect(first).To(Equal("abc123"))
			Expect(conditionalHits).To(Equal(0), "the first call has no ETag yet")

			second, err := client.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			Expect(second).To(Equal("abc123"))
			Expect(conditionalHits).To(Equal(1),
				"the second call must send If-None-Match and take the 304 path")
			Expect(branchCalls).To(Equal(2),
				"one unconditional + one conditional request; no fallback")
		})
	})

	Describe("cache persistence across processes (RUN_ONCE)", func() {
		It("reloads the ETag cache so a fresh client sends If-None-Match", func() {
			// RUN_ONCE runs the watcher as a CronJob — a fresh process each
			// cycle. Without persistence the ETag cache starts empty every job
			// and the 304 saving never fires. This drives two clients through the
			// same cache file and asserts the second reuses the first's ETag.
			cachePath := GinkgoT().TempDir() + "/cache.json"
			var branchCalls int
			var conditionalHits int
			server := httptest.NewServer(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/repos/bborbe/example/branches/master" {
						w.WriteHeader(http.StatusNotFound)
						fmt.Fprintf(w, `{"message":"Not Found"}`)
						return
					}
					branchCalls++
					if r.Header.Get("If-None-Match") == `"etag-1"` {
						conditionalHits++
						w.WriteHeader(http.StatusNotModified)
						return
					}
					w.Header().Set("ETag", `"etag-1"`)
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"name":"master","commit":{"sha":"abc123"}}`)
				}),
			)
			defer server.Close()
			repo := pkg.Repo{Owner: "bborbe", Name: "example", DefaultBranch: "master"}

			// First process: unconditional fetch, then persist the cache.
			c1 := pkg.NewGitHubClient(server.Client(), "", nil, nil)
			Expect(pkg.SetBaseURL(c1, server.URL+"/")).NotTo(HaveOccurred())
			c1.SetCachePath(cachePath)
			sha1, err := c1.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha1).To(Equal("abc123"))
			Expect(conditionalHits).To(Equal(0))
			Expect(c1.SaveCache(ctx)).To(Succeed())

			// Second process: reloads the cache and sends If-None-Match.
			c2 := pkg.NewGitHubClient(server.Client(), "", nil, nil)
			Expect(pkg.SetBaseURL(c2, server.URL+"/")).NotTo(HaveOccurred())
			c2.SetCachePath(cachePath)
			sha2, err := c2.GetMasterSHA(ctx, repo)
			Expect(err).NotTo(HaveOccurred())
			Expect(sha2).To(Equal("abc123"))
			Expect(conditionalHits).To(Equal(1),
				"the reloaded client must reuse the persisted ETag")
		})
	})
})
