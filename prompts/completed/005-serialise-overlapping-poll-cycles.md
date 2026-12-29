---
status: completed
summary: Serialised Watcher.Poll per watcher instance with pollMutex, added a regression test proving overlapping cycles dispatch a tag once, updated the Cursor concurrency comment and added an Unreleased changelog entry.
execution_id: github-release-watcher-poll-serialise-exec-005-serialise-overlapping-poll-cycles
dark-factory-version: v0.201.8
created: "2026-12-29T12:00:00Z"
queued: "2026-12-29T12:12:44Z"
started: "2026-12-29T12:15:13Z"
completed: "2026-12-29T12:23:03Z"
---

<summary>
- Two poll cycles that overlap on the same watcher can no longer dispatch the same tag twice.
- Concurrent poll cycles run one at a time; the waiting cycle starts after the first cycle has persisted its cursor.
- The poll-interval loop's immediate startup cycle and the Kafka command consumer's offset-triggered cycle share one watcher and now serialise.
- Single-cycle behaviour, run-once mode, filters and the backstop cursor format are unchanged.
- Two concurrent poll cycles against one watcher dispatch a tag once; a regression test fails without the fix and passes with it.
- The changelog records the fix under an Unreleased heading.
</summary>

<objective>
Serialise `Watcher.Poll` cycles per watcher instance so two overlapping poll cycles cannot both read the same pre-dispatch cursor and both dispatch the same build tag — the race observed on nuke dev on 2026-11-02 (two `build dispatched … trigger=poll` lines 0.5 s apart for `refs/tags/v0.0.11-backstop-probe`).
</objective>

<context>
Read these before changing anything:
- `pkg/watcher.go` — the `Watcher` interface (`Poll(ctx, skipSHAUnchanged, scope) error`), `NewWatcher`, the unexported `watcher` struct, and `Poll` (loads the cursor at the start, runs `processRepos`/`runBackstop`, saves the cursor at the end).
- `pkg/cursor.go` — the `Cursor` type and its `// Concurrency: …` comment (currently claims a single goroutine).
- `main.go` — server mode (`RUN_ONCE=false`) wires `pollLoop` (which fires `poll(ctx)` immediately on start) and the command consumer (`factory.CreateCommandConsumer`) as concurrent `run.Func`s sharing the same watcher `w`; the consumer's offset trigger (`github.com/bborbe/kafka` `kafka_message-handler-offset-trigger.go`) invokes `watcher.Poll` through `pkg/command/trigger_release_check_executor.go`. In run-once mode only one `poll(ctx)` runs, so the fix must not alter that path.
- `pkg/watcher_test.go` — existing Ginkgo v2 / Gomega tests; see the `Describe("pkg.Watcher.Poll tag backstop", …)` block near the end for the `mocks.TagBackstop` + `pkg.NewWatcher` wiring pattern and the `ghClient` stubs it uses.
- `mocks/` — Counterfeiter mocks; `mocks.TagBackstop` exposes `PollStub`, `PollReturns` and `PollCallCount`.
- `CHANGELOG.md` — currently starts with the preamble and then `## v0.19.2`; there is no `## Unreleased` section yet.
- `docs/dod.md`, `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` and `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md` — project DoD, changelog rules, and Ginkgo/Gomega test conventions.
</context>

<requirements>
1. In `pkg/watcher.go`, serialise `Poll` per watcher instance:
   - Add an unexported `pollMutex sync.Mutex` field to the `watcher` struct (add the `"sync"` import).
   - At the top of `(w *watcher) Poll`, acquire `w.pollMutex.Lock()` and `defer w.pollMutex.Unlock()` so the whole cycle — `LoadCursor`, `processRepos`/`runBackstop`, `SaveCursor` — is atomic with respect to another `Poll` call on the same watcher. A waiting caller must then load the cursor the first cycle saved.
   - Extend the `Watcher` interface `Poll` doc comment to state that concurrent `Poll` calls on the same watcher are serialised: a second caller waits for the in-flight cycle to finish and then sees the cursor it saved, so a tag already dispatched is not dispatched again.
   - Update the stale concurrency comment on `Cursor` in `pkg/cursor.go` (the `// Concurrency: … (single goroutine).` line) so it no longer claims a single goroutine: state that `Poll` access is serialised per watcher instance by `pollMutex`, and `Cursor` itself is still not safe for concurrent use.
   - Do not change single-caller behaviour, the cursor format, the backstop logic, or `main.go` wiring. Do not add locking outside `watcher.Poll`.

2. Add a Ginkgo v2 / Gomega test in `pkg/watcher_test.go` — a new `Describe("pkg.Watcher.Poll serialises overlapping cycles", …)` holding a single `It` (the verification below asserts `1 Passed` for that focus) — that proves the race is closed:
   - Stub `ghClient` as the existing `pkg.Watcher.Poll tag backstop` block does (`ListReposReturns` exactly one repo — `{Owner: "bborbe", Name: "docker-utils"}` — plus `GetMasterSHA`/`GetChangelogContent`/`GetMaintainerConfig`), so each cycle enters the backstop exactly once.
   - Build ONE watcher with `pkg.NewWatcher(ghClient, publisher, metrics, cursorPath, "bborbe", filter.TaskCreationFilters{}, 0, backstop)` and a `mocks.TagBackstop` whose `PollStub` simulates a slow dispatch:
     - first invocation: signal an `entered` channel, block on a `release` channel, then return `pkg.BackstopCursor{DispatchedTags: []string{"v1.2.3"}}, "v1.2.3", nil`;
     - any later invocation: if the incoming `cursor.DispatchedTags` already contains `"v1.2.3"` return `cursor, "", nil` (no dispatch); otherwise return `cursor, "v1.2.3", nil` (a duplicate dispatch the test must not observe);
     - count dispatches with a `sync/atomic` (or mutex-protected) counter inside the stub: every call that returns a non-empty tag increments it — the first invocation included — so the counter reads 1 with the mutex and 2 without it.
   - Goroutine A calls `w.Poll(ctx, false, "")`; wait for `entered`; goroutine B calls `w.Poll(ctx, false, "")`; assert B has not entered the backstop while A is blocked (`Consistently(backstop.PollCallCount, 100*time.Millisecond).Should(Equal(1))`); close `release`; wait for both calls and assert both returned nil error.
   - Assert `backstop.PollCallCount() == 2`, the dispatch counter is exactly 1, and the cursor passed to the second backstop call already contains `"v1.2.3"`.
   - The test must fail without the mutex (both cycles enter the backstop with an empty dispatched set and the dispatch counter reaches 2) and pass with it. Prove it: temporarily comment out the `Lock`/`Unlock` lines, run the focused test, confirm it fails, then restore them. Keep it deterministic and clean under `-race` (use channels, not sleeps, as the synchronisation).

3. `CHANGELOG.md`: insert a `## Unreleased` section immediately after the frozen preamble (after the "Semantic Versioning" line and before `## v0.19.2`) with exactly one flat `- fix:` bullet that names overlapping poll cycles and the duplicate dispatch, for example:
   ```markdown
   ## Unreleased

   - fix: serialise poll cycles per watcher so two overlapping cycles — the poll loop's immediate startup cycle and the command consumer's offset-triggered cycle — cannot both dispatch the same build tag; a waiting cycle reloads the cursor the first cycle saved
   ```
   Keep the preamble block above the first `##` heading untouched; no `### Added` / `### Fixed` subheadings.

4. Do not modify `README.md` (no flag, env var or endpoint changes). Do not touch `main.go`.
</requirements>

<constraints>
- Errors are wrapped with `github.com/bborbe/errors` (existing paths unchanged).
- Tests use Ginkgo v2 / Gomega; mocks come from Counterfeiter (`mocks/`) — do not hand-write mocks.
- No `//nolint` without explanation.
- Existing tests must pass unchanged; do not relax any pre-existing assertion or `It` description.
- `CHANGELOG.md` keeps the frozen preamble byte-identical and gains one flat bullet under `## Unreleased` directly above the highest released version section.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- `test "$(awk '/^## /{sec=$0} /overlapping/{print sec}' CHANGELOG.md | head -1)" = "## Unreleased"` — exits 0.
- `grep -q 'pollMutex sync.Mutex' pkg/watcher.go && grep -q 'w.pollMutex.Lock()' pkg/watcher.go && grep -q 'defer w.pollMutex.Unlock()' pkg/watcher.go` — exits 0 (field + Lock + deferred Unlock present).
- `GOFLAGS=-buildvcs=false go test -race -v ./pkg/... -args -ginkgo.v -ginkgo.no-color -ginkgo.focus='serialises overlapping cycles'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -race ./pkg/...` — exits 0.

Before finishing, re-run every check above and confirm each passes; walk each requirement above against the change.
</verification>
