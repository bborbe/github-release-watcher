---
status: completed
summary: Added the github_login_errors_total counter and IsGitHubLoginError predicate to the GitHub API recorder, with tests and a changelog entry
execution_id: github-release-watcher-login-errors-exec-006-login-error-counter
dark-factory-version: v0.201.10
created: "2027-01-01T22:39:24Z"
queued: "2027-01-01T22:39:24Z"
started: "2027-01-01T22:44:09Z"
completed: "2027-01-01T22:47:39Z"
---

<summary>
- The release watcher counts GitHub login errors in a new counter `github_login_errors_total`, separate from `github_api_calls_total`.
- The counter carries the same `service`, `credential` and `cluster` labels as the other GitHub counters and exists with value 0 before the first error.
- A 401 response from the GitHub API counts as a login error.
- A failed GitHub App installation token request (a 4xx from the token endpoint) counts as a login error.
- A 500 response, a rate-limit rejection and any other transport error do not count.
- Unit tests cover each of these cases.
- The changelog records the new metric under an Unreleased heading.
</summary>

<objective>
Count GitHub login errors of the release watcher in a dedicated Prometheus counter `github_login_errors_total`, so an expired or rejected credential is visible on its own and an alert rule can fire on it.
</objective>

<context>
Read these before changing anything:
- `pkg/githubapimetrics.go` — `GitHubAPILabels`, `GitHubAPIRecorder`, `NewGitHubAPIRecorder` (registers `github_api_calls_total` and `github_api_rate_limited_total` and pre-initialises every bounded label combination with `.Add(0)`), `(*githubAPIRecorder).Record(req, resp, err)` (called once per round trip through the transport; counts only `IsGitHubAPIRequest(req)`), and `IsGitHubRateLimited(resp)`.
- `pkg/githubclient.go` — `NewGitHubClient` wraps the transport as retry → `rateCapturingTransport` → limit → inner; `rateCapturingTransport.RoundTrip` calls `recorder.Record(req, resp, err)`. On a failed App token request the inner transport returns a nil response and a non-nil error.
- `pkg/auth/auth.go` — `ResolveGitHubClient` uses `githubapp.NewClient` from `github.com/bborbe/maintainer/githubapp`; in the module cache, `githubapp/githubapp_transport.go` (`newResponseSurfacingTransport`) shows the error shape: a failed App token request is a `*ghinstallation.HTTPError` (`github.com/bradleyfalzon/ghinstallation/v2`), wrapped with `fmt.Errorf`'s `%w` (`ghinstallation/v2/transport.go` `Token`); a rate-limited token mint is surfaced as a response instead.
- `pkg/githubapimetrics_test.go` — Ginkgo v2 / Gomega tests; see the `Describe("GitHubAPIRecorder", …)` block for the `rateCapturingTransport` + `roundTripFunc` wiring and the `callsValue` / `rateLimitedValue` / `metricValue` helpers.
- `go.mod` — `github.com/bradleyfalzon/ghinstallation/v2` is already required (currently `// indirect`); `go mod tidy` promotes it to a direct requirement once it is imported.
- `CHANGELOG.md` — currently starts with the preamble and then `## v0.22.3`; there is no `## Unreleased` section yet.
- `docs/dod.md` and the coding guides in `/home/node/.claude/plugins/marketplaces/coding/docs/` (`go-prometheus-metrics-guide.md`, `go-testing-guide.md`, `go-error-wrapping-guide.md`, `changelog-guide.md`) — project DoD, metrics conventions, error-wrapping rules and changelog rules.
</context>

<requirements>
1. In `pkg/githubapimetrics.go`, add the login-error counter:
   - In `NewGitHubAPIRecorder`, register a new `prometheus.CounterVec` named `github_login_errors_total` with labels `service`, `credential`, `cluster` and a Help string stating that it counts GitHub login errors — a 401 response from the GitHub API and a failed GitHub App installation token request — and that a rate-limit rejection and a 5xx response are not login errors (this is the canonical shared definition for the unprefixed name — keep it verbatim across services, per the file comment).
   - Pre-initialise the series to 0 for the given `labels` (`service`, `credential`, `cluster`) with `.Add(0)`, so it exists before the first error.
   - Store the counter on the `githubAPIRecorder` struct and increment it in `Record` when the round trip is a login error.
   - Add an exported predicate `IsGitHubLoginError(resp *http.Response, err error) bool` next to `IsGitHubRateLimited`, with a doc comment: true when `err == nil` and `resp != nil` with status 401, or when `err` wraps a `*ghinstallation.HTTPError` whose `Response` is non-nil with a status below 500 and `IsGitHubRateLimited(httpErr.Response)` is false (use `errors.As` from stdlib `errors`, imported as `stderrors` per repo convention; in production a rate-limited token mint arrives as a response, not an error, because `githubapp.newResponseSurfacingTransport` surfaces it). False for a 5xx response, a rate-limit response (403/429), an `*ghinstallation.HTTPError` whose `Response` is nil (a token-mint network error — ghinstallation sets `RootCause` and leaves `Response` nil), and any other transport error.
   - Do not change the existing `github_api_calls_total` / `github_api_rate_limited_total` counting, their Help strings, or `Record`'s early return for non-GitHub requests.

2. In `pkg/githubapimetrics_test.go`, add tests inside the `GitHubAPIRecorder` Describe block, plus a `loginErrorsValue(reg *prometheus.Registry, labels GitHubAPILabels) float64` helper in the style of `callsValue` / `rateLimitedValue`:
   - update the existing pre-initialisation test so it expects one `github_login_errors_total` series at 0 for the test labels;
   - the series exists with value 0 before the first error (assert presence via `reg.Gather()`, not only `loginErrorsValue` — `metricValue` returns 0 for an absent series);
   - a 401 response is counted as a login error (and still counts as an error in `github_api_calls_total`);
   - a failed App token request — a `fmt.Errorf("…: %w", &ghinstallation.HTTPError{Response: &http.Response{StatusCode: 401}})` returned as the round-trip error (keep `fmt.Errorf` here: it mirrors ghinstallation's own wrapping, not repo error-wrapping style) — is counted;
   - a 500 response is not counted (still counted as a call error), and an `*ghinstallation.HTTPError` carrying a 500 response, a 429 response or a nil `Response` is not counted either;
   - a rate-limit rejection (429) is not counted, nor an `*ghinstallation.HTTPError` carrying a 403 response with `X-RateLimit-Remaining: 0` or a `Retry-After` header;
   - a non-token transport error (e.g. `stderrors.New("connection reset")`) is not counted.
   Follow the existing Ginkgo v2 / Gomega style: one `It` per behaviour, no table-driven `t.Run`, no bare error calls.

3. `CHANGELOG.md`: insert a `## Unreleased` section immediately after the preamble (before `## v0.22.3`) with exactly one flat `- feat:` bullet naming `github_login_errors_total` and the login errors it counts. Keep the preamble untouched; no subheadings.

4. Do not modify `main.go`, `cmd/run-once/main.go`, `pkg/githubclient.go` or `README.md` — the counter is wired through the existing `NewGitHubAPIRecorder` call sites.
</requirements>

<constraints>
- Errors are wrapped with `github.com/bborbe/errors` where an error is returned; the predicate returns a bool.
- Tests use Ginkgo v2 / Gomega.
- No `//nolint` without explanation.
- Existing tests must pass unchanged apart from the pre-initialisation count assertion named in requirement 2; do not relax any other pre-existing assertion.
- `CHANGELOG.md` keeps the frozen preamble byte-identical and gains one flat bullet under `## Unreleased` directly above the highest released version section.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- `test "$(awk '/^## /{sec=$0} /github_login_errors_total/{print sec}' CHANGELOG.md | head -1)" = "## Unreleased"` — exits 0.
- `grep -q 'github_login_errors_total' pkg/githubapimetrics.go && grep -q 'IsGitHubLoginError' pkg/githubapimetrics.go` — exits 0.
- `GINKGO_NO_COLOR=1 GOFLAGS=-buildvcs=false go test -v ./pkg/ -run TestPkg 2>&1 | tee /tmp/pkg-test.log | grep -E 'SUCCESS! -- [1-9][0-9]* Passed' && ! grep -qE 'FAIL!|\[FAIL\]' /tmp/pkg-test.log` — exits 0 (the whole pkg suite ran and passed, no failing spec).
- `GOFLAGS=-buildvcs=false go test -race ./pkg/...` — exits 0.

Before finishing, re-run every check above and confirm each passes; walk each requirement above against the change.
</verification>
