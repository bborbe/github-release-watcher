# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## Unreleased

- feat: `BUILDKITD_STATE_PVC=true` moves the buildkitd state off the node's root-disk emptyDir onto a per-Job local-path PersistentVolumeClaim on the data volume — the dispatcher creates the claim before the Job, sets `fsGroup: 1000` on the pod so the rootless build container can write it, and sweeps claims whose Job is gone or terminal; a build's in-use working set (up to ~17 GiB measured on nuke-k3s-prod-worker-0 2026-12-31 16:41Z) cannot be pruned by buildkitd's GC and fills the root disk

## v0.22.3

- fix: document the `TARGET_VAULT` environment variable in the README environment table

## v0.22.2

- fix: document the `RESULT_WAIT_TIMEOUT` environment variable in the README environment table — the record-after-success fix added the env var and left it undocumented

## v0.22.1

- chore: update github.com/bborbe/cqrs to v0.6.21, github.com/bborbe/errors to v1.7.5, github.com/bborbe/http to v1.29.3, github.com/bborbe/kafka to v1.31.1, github.com/bborbe/log to v1.7.13, github.com/bborbe/maintainer to v0.56.2, github.com/bborbe/run to v1.13.3, github.com/bborbe/sentry to v1.11.5, github.com/bborbe/service to v1.12.6, github.com/onsi/ginkgo/v2 to v2.41.1, github.com/onsi/gomega to v1.47.7

## v0.22.0

- feat: append `--oci-worker-gc-keepstorage` to every rendered build Job's `BUILDKITD_FLAGS` (`BUILDKITD_GC_KEEPSTORAGE`, default `1024,16384,6144` = 1 GB reserved, prune when root free < 16 GB, 6 GB max used) so the buildkitd cache on the root-disk emptyDir is bounded — buildkitd's own default is derived from the node's root disk (80% of 76.4 GiB ≈ 61 GB max, 20% ≈ 15 GB min free on `nuke-k3s-prod-worker-0`), so it never pruned during a build and each build wrote up to ~7 GB into the root disk (measured 2026-12-31: build-pod ephemeral data 97.5 GiB/day, 56.7% of the root disk growth); a manifest that already carries the flag keeps its own value

## v0.21.1

- fix: start the run-once result consumer at the result topic's current high-water mark instead of `OffsetOldest` — run-once mode creates a fresh in-memory offset store each run, so the consumer replayed the ~1.1M-message result topic before reaching the result of the command it published and the 30s await window always expired pending; the offset store is now seeded with each partition's high-water mark before the poll publishes, so every result for a command published in the run has an offset at or above the snapshot and is consumed

## v0.21.0

- feat: label `github_api_rate_limited_total` with the rate-limit class returned by the shared `bborbe/http` classifier (`primary`, `secondary` or `unclassified`) instead of hard-coding `unclassified`, reading and restoring the response body so the caller still reads it

## v0.20.1

- fix: advance the repo's cursor only once the create-task result confirms the task file exists (record-after-success) — the watcher publishes each CreateTaskCommand with its own request id, records a pending SHA instead of `last_seen_master_sha`, and waits up to `RESULT_WAIT_TIMEOUT` (default 30s) for the result on `agent-task-v1-result`; a failed or missing result leaves the repo pending; the next poll first settles a late result and otherwise re-emits instead of skipping it as sha-unchanged, and a benign `ErrTaskAlreadyExists` failure counts as materialised

## v0.20.0

- feat: read `BUILD_MAX_CONCURRENT` and pass it to `build.Deps.MaxConcurrent` so the per-tag build concurrency cap is configurable — an unset, non-numeric or non-positive value keeps the default of 3, so the default behaviour is unchanged
- fix: a consumed `TriggerReleaseCheckCommand` no longer waits for a running poll cycle — the executor calls the new `Watcher.PollIfIdle`, which skips the command-triggered poll while a cycle holds the poll mutex and logs `trigger executor: poll skipped repo=… tag=… reason=poll_cycle_running`; the `refs/tags/*` build dispatch still runs before it. Previously the command consumer blocked on the mutex for the whole running cycle (66 min measured on prod) and the command's 5-minute expiry dropped every command queued behind it, including the tag that had already dispatched. The running cycle's backstop still records a webhook-dispatched tag as handled (`job-exists`) so the tag is dispatched once
- fix: the poll backstop records a floor in the cursor (the newest tag's committer epoch at the first seeding) and, on any cursor without one — cold, legacy `LastBuiltTag`, or already half-way through a walk — seeds every page tag older than the newest as dispatched, so it can dispatch at most the newest tag; a restored cursor can no longer rebuild every tag since its legacy baseline one per cycle. The dispatched set still decides candidates: a tag tied with the floor or a backported tag cut later on an older commit is still built

## v0.19.3

- fix: serialise poll cycles per watcher so two overlapping cycles — the poll loop's immediate startup cycle and the command consumer's offset-triggered cycle — cannot both dispatch the same build tag; a waiting cycle reloads the cursor the first cycle saved

## v0.19.2

- fix: record the poll backstop's dispatched tags as a set in the cursor (`dispatched_tags`) instead of one `last_built_tag`, so two tags tied on one commit are both dispatched across successive poll cycles and a tag cut on a commit older than the cursor is dispatched when it was never dispatched before; a legacy single-tag cursor seeds the set with every page tag at or older than it on the first cycle, and dispatched entries are pruned to the scanned page

## v0.19.1

- chore: bump github.com/bborbe/agent to v0.159.1 so github.com/bborbe/vault-cli is no longer in go.mod (agent uses github.com/bborbe/vault)

## v0.19.0

- feat: render the mint-token build design's four tokens (`__GIT_SECRET__`, `__MINT_IMAGE__`, `__GIT_APP_ID__`, `__GIT_APP_INSTALLATION_ID__`) with defaults and config (`dockerBuild.gitSecret`, `dockerBuild.mintImage`; the App ids come from the watcher's own `APP_ID`/`INSTALLATION_ID`), so a mint-template repo no longer skips with `reason=unrendered_token`; a missing App id leaves its token unreplaced and fails closed, and the default mint image is pinned to the resolvable `sha256:0478f9d8…` digest

## v0.18.0

- feat: honour every declared `dockerBuild` destination in multi-destination builds — one Job per destination class with its own image repository, push secret, pre-flight probe and dedupe, so a repo declaring `[dockerhub, internal]` publishes to both from one release tag
- feat: probe each build destination independently in the dispatcher so an already-published image skips only that destination and an unreachable registry fails closed for that destination while the others still build, reporting an aggregate `Result` that is handled only when every `DestinationOutcome` is settled
- feat: label each build Job with its destination class via the `build.benjamin-borbe.de/destination` annotation, surface it through the active-job lister, and dispatch one Job per declared `dockerBuild.destinations` class with dedupe per destination (a pre-change Job without the annotation still matches any destination for its tag)
- feat: resolve every declared `dockerBuild.destinations` class to its own image repository and push secret via `Config.Targets`, and default the push secret from the destination class (`dockerhub`/`ghcr` → `buildkit-push`, `internal` → `docker`) for single-destination configs while multi-destination configs leave the scalar secret empty and resolve each class default per target

## v0.17.1

- fix: bound the `hack/build-cluster.sh` vendor-image rewrite to the `vendor` init container's own `image:` line (a non-golang vendor image no longer leaks the flag into later containers) and keep an `@sha256:` digest pin attached
- fix: derive the build Job's `vendor` init container Go image from the `go.mod` `go` directive at the tag being built (`golang:<directive>`) in the release dispatcher and in `hack/build-cluster.sh` instead of trusting the template's literal pin, so a Go bump that moves `go.mod` no longer leaves the build job behind and fails the release build with `go.mod requires go`

## v0.17.0

- feat: trigger a release from the commit range since the last tag for repos that set `changelog: from-commits` and have no `## Unreleased` heading. Such a repo was skipped as `empty_unreleased` on every poll, so it never released. A commit counts under the same rules `github-releaser-agent` uses; a range with none is skipped as `no_releasable_commits`, and a range that cannot be read logs an error naming the repo and reason and is retried on the next poll. All other repos behave as before and cost no extra API calls. Updates `github.com/bborbe/maintainer` to v0.56.0 for the `changelog` key

## v0.16.2

- fix: publish `github_release_watcher_rate_limit_remaining` from the GitHub client transport as each API response arrives instead of only in the poll-exit `defer` in `Watcher.Poll`. The run-once CronJob runs a single poll cycle, so the gauge read 0 for the whole cycle (the one mid-cycle scrape per pod read 0 while the pod log showed `remaining=9804`) and `RateLimitRemainingCritical` fired on every run for a healthy token. The transport already captures `X-RateLimit-Remaining` on every response; it now pushes that value to the gauge, and `NewGitHubClient` takes a `RateLimitMetrics` observer (the `Metrics` implementation)

## v0.16.1

- fix: serve `/healthz`, `/readiness` and `/metrics` while `RUN_ONCE` runs its single poll cycle. The chart annotates the CronJob pod `prometheus.io/scrape=true` on port 9090, but run-once mode returned after `poll()` without starting the HTTP server, so Prometheus got connection refused for the pod's lifetime and the per-caller `github_api_*` counters (and every other watcher metric) were never scraped. The server is now started alongside the poll and stopped when the cycle ends; `/trigger` and `/webhook/github-release` are registered only when their handlers are wired

## v0.16.0

- feat: emit the per-caller `github_api_calls_total` and `github_api_rate_limited_total` counters (service, credential, bucket, outcome/class, cluster) from the HTTP transport, deriving the rate-limit bucket from the request path and pre-initialising every bounded label combination; the gauge read now ignores non-core `X-RateLimit-Resource` responses so a search response cannot overwrite the core remaining value. Adds the `CLUSTER` flag (env `CLUSTER`, default `nuke`; run-once defaults to `local`)
- chore: update `golang.org/x/net` to v0.64.0 (GO-2026-7051, GO-2026-7052) and `golang.org/x/crypto` to v0.60.0; bump Go to 1.27.5 (stdlib advisories GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049) in `go.mod`, `Dockerfile` and `hack/build-job.yaml`

## v0.15.4

- fix: persist the content, head and ETag caches to the cursor PVC so RUN_ONCE reuses them across jobs. RUN_ONCE runs the watcher as a CronJob — a **fresh process every cycle** — so the in-memory content cache (`v0.14.1`) and ETag cache (`v0.15.1`) started empty each job and every repo was re-fetched: the prod job showed **230 `GetContents` 404s in one cycle** vs 58 non-2xx in **2 h** on the long-running StatefulSet, and the per-cycle burn rose instead of falling. `SetCachePath` loads the cache at startup and `SaveCache` writes it at cycle end, to `cache.json` beside the cursor — so the two cache levers survive the process restart

## v0.15.3

- fix: render `__DOCKER_REGISTRY__` and `__NAMESPACE__` — the two tokens the reference renderer (`hack/build-cluster.sh`) substitutes and this one did not. A repo whose `hack/build-job.yaml` carried either token skipped with `reason=unrendered_token` and never published an image; `bborbe/agent-sentry-issue-analyzer` and `bborbe/agent-pi` were both unbuildable this way. `DOCKER_REGISTRY` defaults to `docker.io` (the reference renderer's default) and is the base-image source, not the push target; `__NAMESPACE__` defaults to the build namespace
- fix: a skipped dispatch is no longer reported as handled by the tag backstop. `Dispatcher.DispatchAndReport` reports the outcome, so `TagBackstop.Poll` logs `backstop skipped … reason=<reason>` and returns "" for a fault skip (`unrendered_token`, `no_build_manifest`, `no_build_config`, `unknown_destination`, `registry_unreachable`) or a `build_cap_reached` deferral, leaving the cursor alone so the next cycle retries. Previously every skip was a nil error, so the backstop logged `backstop handled` and advanced `LastBuiltTag`, and the tag was never retried — six release tags on `bborbe/agent-sentry-issue-analyzer` were lost this way

## v0.15.2

- chore: update github.com/bborbe/agent to v0.150.0, github.com/bborbe/cqrs to v0.6.19, github.com/bborbe/http to v1.28.3, github.com/bborbe/k8s to v1.17.0, github.com/bborbe/kafka to v1.30.5, github.com/bborbe/kv to v1.21.32, github.com/bborbe/log to v1.7.11, github.com/bborbe/maintainer to v0.52.2, github.com/bborbe/parse to v1.12.10, github.com/bborbe/time to v1.27.31, github.com/onsi/ginkgo/v2 to v2.35.0

## v0.15.1

- fix: cache the default-branch head with a conditional (`If-None-Match`) request, so an unchanged branch answers 304 — which GitHub does not bill against the primary rate limit — and a steady-state cycle spends no `GetBranch` call. `GetBranch` was the one per-repo call the head-SHA content cache could not skip, so this is the lever that cuts the per-cycle GitHub API burn back under the bar. A conditional-request failure falls back to the unconditional typed call, and 304 responses are no longer logged as non-2xx (they are the expected, benign conditional outcome, not an error)

## v0.15.0

- feat: add `RUN_ONCE` — the service runs exactly one poll cycle and returns, so `service.Run`'s `CancelOnFirstFinishWait` tears the process down and it exits 0; lets the component run as a Kubernetes Job instead of holding a pod around the clock. A failure is reported to Sentry and returned, so the Job fails with its reason recorded rather than only an exit code

## v0.14.4

- chore: update github.com/IBM/sarama to v1.62.0, github.com/bborbe/agent to v0.149.0, github.com/bborbe/cqrs to v0.6.18, github.com/bborbe/errors to v1.7.1, github.com/bborbe/http to v1.28.1, github.com/bborbe/k8s to v1.16.2, github.com/bborbe/kafka to v1.30.4, github.com/bborbe/kv to v1.21.31, github.com/bborbe/log to v1.7.10, github.com/bborbe/maintainer to v0.52.1, github.com/bborbe/parse to v1.12.9, github.com/bborbe/run to v1.13.0, github.com/bborbe/sentry to v1.11.1, github.com/bborbe/service to v1.12.2, github.com/bborbe/time to v1.27.30, k8s.io/api to v0.38.0-beta.0, k8s.io/apimachinery to v0.38.0-beta.0, k8s.io/client-go to v0.38.0-beta.0

## v0.14.3

- fix: a GitHub rate-limit response is now retried with a bounded, header-aware wait (`Retry-After`, then `X-RateLimit-Reset`) instead of failing the request, and a wait longer than five minutes is deferred to the next poll cycle rather than slept. Concurrent GitHub requests are capped at four. The chain is retry → capture → limit → network, so every attempt is still counted and logged. `GITHUB_API_BASE_URL` overrides the API base URL for a stub probe.

## v0.14.2

- chore: remove 23 stale vulnerability ignore IDs
- ci: install Trivy from a pinned, checksum-verified release tarball so the test job stops failing on the removed `apt-key` helper

## v0.14.1

- fix(build): run the sun build job on `golang:1.27.4` — `go.mod` requires 1.27.4, so the pinned `golang:1.27.3` builder fails with `go.mod requires go >= 1.27.4 (running go 1.27.3; GOTOOLCHAIN=local)` and no release image can be built
- fix: serve `CHANGELOG.md` and `.maintainer.yaml` from a head-SHA-keyed content cache, so a cycle that sees an unchanged branch spends no `GetContents` calls — two of the four per-repo calls, including the ones that always 404

## v0.14.0

- feat: add a `check-task-link` gate that fails a PR whose body carries no `Task: <task_identifier>` line, and install a pinned, checksum-verified Trivy release so `test` stops failing on the retired keyring helper

## v0.13.1

- chore: update Go to 1.27.4

## v0.13.0

- feat: `make build` resolves `BUILD_TARGET` from a bounded sun probe - sun when reachable, local docker as the fallback. An explicit `BUILD_TARGET` always wins, and the decision prints at parse time so it is visible under `make -n`

## v0.12.3

- chore: restate the do-not-merge contract in the gate workflow

## v0.12.2

- fix: make the poll backstop actually reach GitHub. v0.12.1 switched the backstop to `Repositories.ListTags` but passed it `repo.Key()` and re-split that with `repoFromKey`, which cuts on the FIRST `/` — so the host-qualified `github.com/bborbe/go-skeleton` parsed as `Owner="github.com"`, `Name="bborbe/go-skeleton"` and every call asked for `/repos/github.com/bborbe/go-skeleton/tags`. GitHub answered 404, the 404 mapped to an empty tag list, and the backstop reported "nothing to do" on every cycle: the same silent dead path v0.12.1 was meant to remove, reintroduced by a lossy round-trip through a string. Measured on nuke dev at v0.12.1 — `github non-2xx … path=/repos/github.com/bborbe/go-skeleton/tags status=404` followed by `list tags …: repo not visible (404)`. `TagBackstop.Poll` now takes the `Repo` struct instead of a key, so the mistake is unrepresentable, and the dispatched `build.Request.Repo` carries the bare `owner/name` form that `repoFromKey`, the manifest loader and the file fetcher all expect. The unit specs could not have caught it: they called `Poll` with `"bborbe/example"`, the form the production caller never passes

## v0.12.1

- fix: make the poll backstop able to recover a dropped tag-push webhook at all. It asked `Repositories.GetLatestRelease`, and every repo in this fleet tags without publishing a GitHub Release object, so the call 404'd on every cycle and `tagBackstop.Poll` returned "nothing to do" — a dead recovery path indistinguishable in the logs from a healthy idle one. The backstop now reads `Repositories.ListTags` (one page, 100 entries) and treats the page as unordered: when the cursor names a tag on the page, it resolves that tag's committer epoch and then every other entry's, and dispatches the one with the greatest epoch that is at least the cursor's. Taking the first entry past the cursor would let the cursor advance to it and then mask the genuinely newest tag on every later cycle. The at-least comparison matters too: a new tag name on an already-built commit (`v1.2.4` cut on `v1.2.3`'s commit) still has no image, since the image is keyed by tag name, so a strict comparison would silently drop it. A cursor that is empty, deleted or pushed past entry 100 resolves no baseline and simply takes the newest entry, which self-heals it. Semver sorting is deliberately not used — it drops non-semver tags (`probe-version` exists in the allowlisted repo) and ranks a prerelease below its own release, so a re-cut `vX.Y.Z-rc1` would sort under `vX.Y.Z` and never dispatch. The common steady state — the cursor is the page's first entry — still costs exactly one list call per cycle and no epoch lookups at all; a page whose first entry is not the cursor costs one `GetCommitEpoch` per entry, which is the price of not trusting the API's ordering. `GetLatestReleaseTag` is left in place but is now unused — nothing in the package calls it, and removing it is out of scope for this change

## v0.12.0

- feat: build the image inside a cluster via `make build BUILD_TARGET=<cluster>`

## v0.11.0

- fix: give the registry pre-flight its own plain HTTP client instead of the GitHub App one. The GitHub App client's RoundTripper sets `Authorization: token <installation-token>` on every request it forwards (`ghinstallation` v2 `transport.go`), so the probe's own `SetBasicAuth` was overwritten and the in-house registry answered 401 to a request carrying a GitHub token — reported as `reason=registry_unreachable` for an image that was perfectly reachable. Measured on nuke dev 2026-11-02: the same credential returned 200 for an existing manifest and 404 for a missing one from a workstation, while the watcher got 401 for both, and the Docker Hub arm's earlier `token request returned 500` has the same cause. `CreateBuildDispatcher` no longer accepts an `*http.Client`; the checker builds its own, so the auth client cannot be threaded back in

## v0.10.1

- fix: log which registry auth entry the pre-flight credential lookup matched, or that none did. v0.10.0 shipped the authenticated probe but the dev watcher still reports `docker hub token request returned 500`, and "still failing" cannot be split into *no credentials were found* and *credentials were sent and the registry refused* — two states with different fixes, a new Secret versus a network problem. Every "no credentials" exit reports its own reason — `secret_not_found`, `no_dockerconfigjson_key`, or `entry_found` plus the candidate keys — because a silent early return is indistinguishable from the bug the line exists to explain, and "add an entry" and "populate the existing one" are different fixes. The line names the registry and the matched dockerconfigjson key only: never a value, a length or a prefix, so a credential cannot reach the log

## v0.10.0

- fix: probe the registry as the principal the build pushes as, instead of anonymously. The pre-flight asked `auth.docker.io` for an anonymous pull token while the Job it gates pushes with the repo's `buildkit-push` dockerconfigjson — two different requests, so the check could answer a question the build never asks. Measured on nuke dev 2026-11-02: `docker hub token request returned 500` from the cluster's egress while the identical URL answered 200 from a workstation, so the fail-closed rule skipped a build that would have pushed fine. `ImageChecker.Exists` now takes the credentials, and a new `CredentialReader` reads them from the same Secret the rendered Job mounts (`get` on the named Secret, no broader grant). The fail-closed rule is unchanged — an unreachable registry still skips, it just no longer reports "unreachable" for a request only the probe makes. `Credentials` renders as `password=<redacted>` through both `String` and `GoString`, and the failure path carries no secret, so a token cannot reach the skip line, the metric label or the task file. A missing Secret or auth entry still means "probe anonymously" rather than an error, so a repo without a push secret behaves exactly as before

## v0.9.0

- feat: render the canonical build-Job template dialect instead of a private one. v0.8.0 shipped a renderer that substituted `${TAG}` / `${TAG_BARE}` / `${REPO}`, but the template `hack/build-job.yaml` that `go-skeleton` and its siblings actually carry uses fourteen `__TOKEN__` placeholders and is rendered by `hack/build-cluster.sh` — so the watcher's substitution left every token literal and would have created Jobs that ran `git clone __REPO_URL__`, failing minutes later in a way that reads as a build bug rather than a contract bug. The dispatcher now supplies all fourteen: `JOB_NAME`, `REPO_URL`, `REF`, `TAG`, `IMAGE`, `DOCKERFILE`, `PUSH`, `PUSH_SECRET`, `DEADLINE_SECONDS`, `SOURCE_DATE_EPOCH`, `SERVICE_PATH`, `CONTEXT_PATH`, `DOCKERFILE_PATH`, `NODE_SELECTOR`. A token that survives rendering is a skip with `reason=unrendered_token`, never a Job. `__SOURCE_DATE_EPOCH__` comes from the tagged commit's committer date, because the build container compares the cloned commit's epoch against it and refuses to run on a mismatch; a zero epoch is rejected before substitution. `__NODE_SELECTOR__` carries only a hostname, and an empty value deletes its line rather than rendering `{kubernetes.io/hostname: }`. `__SERVICE_PATH__` is always owner-qualified, since the template's image-basename default makes two repos sharing a basename indistinguishable
- feat: dedupe dispatches by the cluster's Job labels rather than by Job name. Job names must be unique per run — a tag-derived name collides on a second build of the same tag and a finished Job blocks a same-name re-create for its whole TTL — so the old `JobName(repo, tag)` idempotency key is gone. A dispatch now lists non-terminal Jobs carrying `app.kubernetes.io/component=build` and `app.kubernetes.io/version=<tag>` and skips when one already names this service in its `build.benjamin-borbe.de/service` annotation. The list is filtered to non-terminal Jobs on purpose: completed Jobs linger until `ttlSecondsAfterFinished`, so a bare label list would report finished builds as active and suppress every legitimate re-run. The concurrency cap (`BUILD_MAX_CONCURRENT`, default 3) is enforced the same way and defers with `result=deferred` rather than failing, because the tag is not going away and the next poll cycle retries. `dockerBuild` in `.maintainer.yaml` now carries `destinations`, `pushSecret`, `deadlineSeconds`, `dockerfile`, `servicePath`, `contextPath` and `dockerfilePath` alongside the existing `autoBuild` opt-in
- fix: resolve `dockerBuild.destinations` as named classes, not registry URLs. The shared schema (`github.com/bborbe/maintainer/maintainerconfig`) defines the field as named classes (`dockerhub`, `ghcr`, `internal`) so that moving a registry is one code change rather than a fleet-wide edit, and the only repo carrying the block today (`agent-task-executor`) uses `dockerhub`. Reading the value as an image repository would have built `dockerhub/bborbe/x` — a path with no registry host, which BuildKit pushes to the default registry and which the pre-flight probe then asks a registry that never has it. The three classes now resolve to `docker.io`, `ghcr.io` and `docker.prod.nuke.benjamin-borbe.de:443`, the last shared by both nuke stages because the dev and prod clusters pull from the same host. An unknown class skips with `reason=unknown_destination` rather than being read as "not opted in", since a typo must be visible. A block carrying only `autoBuild` and `destinations` still renders a valid Job: `pushSecret` defaults to `buildkit-push` and `deadlineSeconds` to 3600, the reference renderer's own defaults, because the renderer substitutes `activeDeadlineSeconds` unconditionally and a zero would be rejected by the API server. `ImageReference` now looks for a tag only in the last path segment: the in-house registry host carries a port, and a colon anywhere in the reference was being read as a tag, which would have handed the build a tagless reference and the probe a repository instead of an image
- fix: reject a release tag that is not a valid Kubernetes label value. The tag is written into `app.kubernetes.io/version` twice — on the rendered Job and in the dedupe selector — so a tag git accepts but a label value does not (`v1.0.0+build.7`) would be rejected by the API server only after the whole manifest was built, and one carrying `,` or `=` would terminate the selector requirement, silently defeating the dedupe and letting a second build of the same tag through. `Request.Validate` now rejects it up front, and `ActiveByTag` builds its selector from a `labels.Set` instead of formatting the tag into a string

## v0.8.1

- chore: update github.com/bborbe/agent to v0.136.0, github.com/bborbe/cqrs to v0.6.15, github.com/bborbe/errors to v1.6.6, github.com/bborbe/http to v1.26.32, github.com/bborbe/k8s to v1.14.31, github.com/bborbe/kafka to v1.29.11, github.com/bborbe/kv to v1.21.28, github.com/bborbe/log to v1.7.6, github.com/bborbe/maintainer to v0.51.0, github.com/bborbe/parse to v1.12.5, github.com/bborbe/run to v1.11.10, github.com/bborbe/sentry to v1.10.7, github.com/bborbe/service to v1.11.2, github.com/bborbe/time to v1.27.25, k8s.io/api to v0.38.0-alpha.3

## v0.8.0

- feat: recover a missed tag-push webhook from the existing poll cycle. `Poll` now runs a `TagBackstop` per scanned repo: it asks GitHub for the repo's newest release tag (`GET /releases/latest`, one call rather than a paginated tag walk) and dispatches a build for it with `trigger=poll`, so the dispatch line names which entry point fired. It runs inside `POLL_INTERVAL` rather than on a second ticker so it inherits the `QUOTA_MIN_REMAINING` gate instead of doubling the scan's API cost. The cursor's `RepoState` gains `last_built_tag`; a tag already handled is skipped silently, which keeps the backstop from re-dispatching every repo every 10 minutes and inflating `filter_skipped_total{reason="image_exists"}` by a meaningless count. A backstop failure is logged and does not abort the release scan
- feat: dispatch an in-cluster build Job when a release tag is pushed. A `TriggerReleaseCheckCommand` carrying a `tag` now runs the new `pkg/build` dispatcher before the release-check poll: it reads `dockerBuild.autoBuild` from the repo's `.maintainer.yaml` (opt-in — absent means no build), fetches `hack/build-job.yaml` at the tag and renders `${TAG}` / `${TAG_BARE}` / `${REPO}` into it, then creates the Job in `-n build` via client-go. The Job name is derived from repo+tag, so a repeat dispatch of the same tag collides on `Create` and is absorbed as a no-op instead of a second build. Every dispatch logs `ref=refs/tags/<tag> trigger=<trigger>`; the `trigger` field exists so a future poll-backstop dispatch (`trigger=poll`) is distinguishable from the webhook path in logs, which a bare "was a build dispatched" line could not do. The pre-flight image check fails closed: an unreachable registry skips the build and counts `github_release_watcher_filter_skipped_total{reason="registry_unreachable"}` rather than re-pushing an existing tag, and an already-published image counts `reason="image_exists"`. New counter `github_release_watcher_build_dispatched_total{result="created"|"exists"|"skipped"|"error"}`
- feat: deliver tag pushes to the release-check command — a `ref: refs/tags/<tag>` push carries an empty `commits` array, so `touchesReleaseFiles` dropped every one of them with `reason=no_release_files`. The webhook handler now classifies the tag ref first, bypasses the release-file gate, debounces on repo+tag instead of repo alone (a release cut lands seconds after its merge push, and a repo-only key would swallow exactly the tag event), and carries the bare tag on `TriggerReleaseCheckCommand.Tag`. First half of the release-tag → build trigger from `Release-to-Kaniko Build Trigger Design` § Decision 1

## v0.7.0

- feat: log one `github non-2xx` line per non-2xx GitHub API response at the HTTP boundary (`rateCapturingTransport`), carrying `method`, `host`, `path`, `status`, `resource` (X-RateLimit-Resource), `remaining` (X-RateLimit-Remaining), `retry_after` and a body snippet truncated to 200 runes with `…`; a missing header or empty body is logged as the literal `absent`. Emitted at `glog.V(2)`, which the deployed `-v=2` shows. Without it a 429/403 cannot be split into primary-quota exhaustion and secondary rate limiting — go-github does not log at its HTTP boundary. The full URL and request headers are never logged; the response body is restored for the caller

## v0.6.11

- chore: update github.com/bborbe/agent to v0.114.0, github.com/bborbe/kafka to v1.28.5, github.com/bborbe/kv to v1.21.19, github.com/bborbe/log to v1.7.5, github.com/bborbe/parse to v1.12.4, github.com/bborbe/service to v1.11.1, github.com/bborbe/time to v1.27.18

## v0.6.10

- chore: update Go to 1.27.3 and github.com/bborbe/agent to v0.112.0, github.com/bborbe/kafka to v1.28.4, github.com/bborbe/maintainer to v0.50.12, github.com/bborbe/sentry to v1.10.5, github.com/bborbe/service to v1.11.0, github.com/bborbe/time to v1.27.17

## v0.6.9

- chore: update github.com/bborbe/agent to v0.101.0, github.com/bborbe/http to v1.26.30

## v0.6.8

- chore: update github.com/bborbe/http to v1.26.29, github.com/bborbe/kafka to v1.27.1, github.com/bborbe/kv to v1.21.18, github.com/bborbe/maintainer to v0.50.11, github.com/bborbe/parse to v1.12.3, github.com/bborbe/service to v1.10.16

## v0.6.7

- chore: update Go to 1.27.2 and github.com/IBM/sarama to v1.61.1, github.com/bborbe/agent to v0.100.0, github.com/bborbe/cqrs to v0.6.12, github.com/bborbe/errors to v1.6.3, github.com/bborbe/http to v1.26.28, github.com/bborbe/kafka to v1.27.0, github.com/bborbe/kv to v1.21.17, github.com/bborbe/log to v1.7.4, github.com/bborbe/maintainer to v0.50.9, github.com/bborbe/parse to v1.12.2, github.com/bborbe/run to v1.11.2, github.com/bborbe/sentry to v1.10.4, github.com/bborbe/service to v1.10.15, github.com/bborbe/time to v1.27.16, github.com/onsi/ginkgo/v2 to v2.33.1, github.com/onsi/gomega to v1.44.0, github.com/prometheus/client_golang to v1.25.0

## v0.6.6

- fix: bump `osv-scanner` to v2.6.0 and `golang.org/x/net` to v0.60.0 so the Linux vulnerability gates stop failing. v2.3.1 pins `golang.org/x/tools` v0.38.0, whose SSA builder aborts with `unexpected expr: *ast.KeyValueExpr` on the promoted-field composite-literal key Go 1.27 permits in the Linux stdlib, so a repo on the old pin passes locally on darwin and fails only in Linux CI. `x/net` v0.58.0 carries `GO-2026-6603/6610/6611/6612/6617`, which fail both `vulncheck` and `trivy`.

## v0.6.5

- fix: log every filter skip instead of bumping `filter_skipped_total` alone. A repo skipped by `sha_unchanged` produced no log line, so a dedup-engaged cycle was indistinguishable from "no repo needs releasing" — three operator actions were spent on 2026-09-24 and the cause was findable only by reading the source. Every skip now emits `github-release-watcher skipping repo=<key> reason=<label>` at `V(2)` (the level all three stages run), with the fork label keeping its `allowFork-not-set` detail.
- fix: `main.go`'s dedup comment named only the `/trigger` handler as the source of `force`. It now names both entry points — the `?force=true` query param and a command published with `{"force":true}` — and states that a bare `/trigger`, and the trigger skill's default `{}` payload, both mean `force=false`.

## v0.6.4

- chore: update Go to 1.27.1 and github.com/bborbe/agent to v0.87.6, github.com/bborbe/errors to v1.6.1, github.com/bborbe/http to v1.26.26, github.com/bborbe/kafka to v1.25.16, github.com/bborbe/kv to v1.21.15, github.com/bborbe/maintainer to v0.50.7, github.com/bborbe/parse to v1.11.4, github.com/bborbe/run to v1.10.3, github.com/bborbe/sentry to v1.10.2, github.com/bborbe/service to v1.10.13, github.com/bborbe/time to v1.27.14

## v0.6.3

- fix: `make build` refuses to stamp a version onto a tree that is not that version's tag (`check-version-tag`, escape hatch `ALLOW_UNTAGGED_BUILD=1`). `VERSION` defaults to the newest tag repo-wide, so an operator-run build from an untagged or older tree silently republishes under the newest tag. The guard compares `git describe --exact-match HEAD` against `$(VERSION)` and exits non-zero on mismatch.

## v0.6.2

- chore: update github.com/bborbe/agent to v0.87.0, github.com/bborbe/cqrs to v0.6.10, github.com/bborbe/errors to v1.6.0, github.com/bborbe/http to v1.26.25, github.com/bborbe/kafka to v1.25.11, github.com/bborbe/kv to v1.21.13, github.com/bborbe/maintainer to v0.50.5, github.com/bborbe/parse to v1.11.1, github.com/bborbe/run to v1.10.2, github.com/bborbe/sentry to v1.10.1, github.com/bborbe/service to v1.10.11, github.com/bborbe/time to v1.27.12, github.com/onsi/gomega to v1.43.0

## v0.6.1

- chore: update github.com/bborbe/agent to v0.83.1, github.com/bborbe/errors to v1.5.21, github.com/bborbe/log to v1.6.25, github.com/bborbe/maintainer to v0.50.3

## v0.6.0

- feat: quota-gated full-fleet scan (`QUOTA_MIN_REMAINING`, default 2000) — skip the expensive full-scan cycle when the shared App token's primary remaining drops below the threshold, preserving budget for webhook-triggered scoped checks and the pr/build watchers sharing the token. Deferred cycles recorded as `poll_cycle_total{result="quota_low"}`

## v0.5.1

- chore: update github.com/IBM/sarama to v1.60.2, github.com/bborbe/agent to v0.83.0, github.com/bborbe/log to v1.6.24, github.com/bborbe/maintainer to v0.50.1, github.com/bborbe/sentry to v1.9.27

## v0.5.0

- feat: `github_release_watcher_rate_limit_remaining` gauge — exposes the shared App token's primary rate-limit remaining (from `X-RateLimit-Remaining`) after every poll, the alert surface for quota exhaustion before the fleet-wide 403 stall (2026-08-23)
- fix: resolve default branch in `GetMasterSHA` for scoped release-checks — a webhook-triggered scoped poll dropped every repo because `scopeRepo` built the repo without `DefaultBranch`; the repo endpoint now supplies it when empty (2026-08-23)

## v0.4.3

- fix: debounce + scope webhook-triggered release-checks — the `/webhook/github-release` handler now dispatches only pushes that touch `CHANGELOG.md` / `.maintainer.yaml`, per-repo debounced (`WEBHOOK_MIN_INTERVAL`, default 1m), and the executor scopes the poll to the pushed repo (`cmd.Scope`); kills the full-fleet scan per push that exhausted the shared App token's 12,500/hr rate limit and stalled all bot reviews (2026-08-23)

## v0.4.2

- chore: e2e test of the release-check webhook (2026-08-22)

## v0.4.1

- chore: update Go to 1.27.0 and github.com/bborbe/agent to v0.82.1, github.com/bborbe/cqrs to v0.6.8, github.com/bborbe/errors to v1.5.20, github.com/bborbe/http to v1.26.24, github.com/bborbe/kafka to v1.25.9, github.com/bborbe/kv to v1.21.11, github.com/bborbe/log to v1.6.23, github.com/bborbe/maintainer to v0.49.2, github.com/bborbe/parse to v1.10.21, github.com/bborbe/run to v1.9.37, github.com/bborbe/sentry to v1.9.26, github.com/bborbe/service to v1.10.9, github.com/bborbe/time to v1.27.10

## v0.4.0

- feat: GitHub webhook receiver for instant release-check trigger — POST `/webhook/github-release`, HMAC `X-Hub-Signature-256` verification, `push` events dispatch `TriggerReleaseCheckCommand` to Kafka (release check starts seconds after a merge instead of the 10-min poll); metrics `webhook_deliveries_total`, `webhook_signature_rejections_total`, `webhook_dispatch_latency_seconds`

## v0.3.4

- chore: Bump errcheck to v1.20.0 and golangci-lint to v2.13.1 for Go 1.27 support
## v0.3.3

- chore: update dependencies to clear CVEs/CGOs: CVE-2026-56864, CVE-2026-56865, GO-2026-6179, GO-2026-6180, GO-2026-5026, GO-2026-5972, GO-2026-6089, GO-2026-6090, GO-2026-6218

## v0.3.2

- chore: bump Go 1.26.5 → 1.26.6 and update dependencies to clear CVEs/CGOs: CVE-2026-56864, CVE-2026-56865, GO-2026-6179, GO-2026-6180, GO-2026-5026, GO-2026-5972, GO-2026-6089, GO-2026-6090, GO-2026-6218

## v0.3.1

- fix: move the fork check out of repo listing (`ListRepos`/`mapGitHubRepos`) and into the `TaskCreationFilter` chain as a new `filter.NewForkFilter` trust gate on `.maintainer.yaml: release.allowFork` (requires `github.com/bborbe/maintainer` v0.48.0). Previously forks were dropped silently at listing time, upstream of every filter — a fork with `autoRelease: true` never released and emitted no log line (found on `bborbe/tts-mcp`; cost ~40min to diagnose). Forks now enter the scan set (`Repo.Fork` carries the flag), pass the gate when `allowFork: true`, and are skipped with a `fork` reason (`Metrics.IncFilterSkipped("fork")` + a glog line naming the repo) otherwise — archived repos are still dropped at listing. The per-poll listing log now reports `forks=N` in addition to `total`/`private`/`in_scope`.

## v0.3.0

- fix: list repositories via `GET /installation/repositories` (`Apps.ListRepos`) instead of `GET /users/{u}/repos` (`Repositories.ListByUser`/`ListByOrg`). The user/org endpoints silently omit **private** repos under a GitHub App installation token — no error, no filter drop — so private repos with `autoRelease: true` (e.g. `bborbe/jira-task-creator`) never got a release task and had to be released by hand. The installation endpoint enumerates exactly the installation grant (public + private); results are still filtered to `OWNER`, archived, and forks.
- feat: log a per-poll installation-listing count (`total` / `private` / `in_scope`) so a silent listing shrink is observable in logs before it drops a release task.
- chore: bump `golang.org/x/text` v0.38.0 → v0.39.0 to clear advisory GO-2026-5970 (infinite loop on invalid input).

## v0.2.0

- feat: add optional `--target-vault` / `TARGET_VAULT` flag. When set, the watcher stamps `TargetVault` on every emitted `CreateTaskCommand`, so it routes to a controller whose `VAULT_NAME` matches verbatim. Empty (default) leaves `TargetVault` unset (`omitempty` → wire byte-compatible), preserving the controller's legacy default-vault fallback. Enables deployments whose work-vault is not the controller's hardcoded legacy default (e.g. the Seibert-Data `agent` vault). Threaded through both the poll watcher and the `run-once` command.
- chore: bump Go 1.26.4 → 1.26.5 (go.mod + Dockerfile) to clear stdlib advisory GO-2026-5856; ignore unmaintained-openpgp advisory GO-2026-5932 in `VULNCHECK_IGNORE` + `.trivyignore` (indirect, unreachable, no fix — same class as GO-2022-0470).

## v0.1.1

- refactor: import the shared library from its new root module path `github.com/bborbe/maintainer` (was `github.com/bborbe/maintainer/lib`) and bump to `@v0.45.0`. The maintainer repo flattened `lib/` to its root to match the `bborbe/agent` layout. No behavior change.

## v0.1.0

- Extracted from the `bborbe/maintainer` monorepo (`watcher/github-release`) into a standalone
  publish-only repository. Shared code now comes from the versioned
  `github.com/bborbe/maintainer/lib` module instead of a local `replace`. Builds and
  publishes `docker.io/bborbe/github-release-watcher:<version>` via `make buca`.
