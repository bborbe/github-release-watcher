---
status: completed
approved: "2026-12-25T01:46:04Z"
generating: "2026-12-25T01:48:14Z"
prompted: "2026-12-25T02:09:32Z"
verifying: "2026-12-25T02:38:44Z"
completed: "2026-12-25T03:45:49Z"
branch: dark-factory/multi-destination-builds
---

## Summary

- A repo that declares two registries gets its image on both from one release tag, instead of only the first one.
- A repo declaring the Docker Hub and internal classes publishes to both; a repo declaring internal only stays internal-only.
- Each destination uses the push credential for its own registry: Docker Hub `buildkit-push`, internal `docker`.
- An image already on one destination does not stop the other destination from building, and an unreachable registry fails closed for that destination alone.
- No new placeholder token is needed in the per-repo build Job template.

## Problem

A repo's `.maintainer.yaml` can declare more than one destination class — the agent class declares `[dockerhub, internal]` — but the dispatcher only resolves the first entry: `Config.ImageRepositoryFor` returns `Destinations[0]`, `dispatch.go` renders one Job with one `__IMAGE__` and one `__PUSH_SECRET__`, and runs one pre-flight probe. A two-destination repo therefore silently publishes to its first destination only, and the second declared destination never receives the image. The operator's policy (2026-12-25) routes agent images to Docker Hub plus the internal registry and trading images to the internal registry only, so the fleet rollout cannot proceed until the dispatcher honours every declared destination.

## Goal

A single release-tag dispatch builds and pushes the image to every destination class the repo declares, with a per-destination image repository, push credential, pre-flight check and dedupe, while a single-destination repo behaves exactly as before.

## Non-goals

- Changing the per-repo `hack/build-job.yaml` template or its placeholder token set; one Job is created per destination and each Job still pushes one image.
- Adding or removing a destination class or changing a class's registry host (`ghcr` stays resolvable when declared, exactly as today; no in-scope repo declares it).
- Per-class push-secret overrides in `.maintainer.yaml` — the two classes have fixed class defaults and the existing scalar `dockerBuild.pushSecret` still overrides them.
- Publishing to GHCR (operator policy: GHCR is out).
- Retiring the manual publish path or deploying built images.
- Multi-arch builds.

## Assumptions

- `dockerBuild.destinations` is an ordered list of named classes; each class maps to one registry host (`pkg/build/destination.go`).
- The template renders one image per Job, so N declared destinations means N Jobs — one per destination — not one Job pushing to N registries.
- The build concurrency cap is the existing cluster-wide count from `ActiveByTag`; each destination's Job consumes one slot.
- A Job created before this change carries no destination annotation; it is treated as matching any destination for dedupe.
- `dockerBuild.pushSecret` is an existing scalar; a multi-destination repo leaves it unset so each class uses its default.
- The dedupe lookup (`JobLister.ActiveByTag` / `pkg/buildadapters.go`) must surface each active Job's destination annotation; `ActiveJob` currently carries only `Name` and `Service`.

## Acceptance Criteria

- [ ] Two declared destinations `[dockerhub, internal]` produce two Jobs in one dispatch, one per destination, with image references `docker.io/<repo>:<tag>` and `docker.prod.nuke.benjamin-borbe.de:443/<repo>:<tag>`, and each created Job carries annotation `build.benjamin-borbe.de/destination` equal to its class (`dockerhub` / `internal`) — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='creates one build job per declared destination'` exits 0 and its output contains `1 Passed`; the focused spec asserts exactly two `jobs.Create` calls with those image references and that annotation on each created Job.
- [ ] Each destination's Job mounts its class push secret: `buildkit-push` for `dockerhub`, `docker` for `internal`; a scalar `dockerBuild.pushSecret` on a single-destination repo still overrides the class default — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='mounts the push secret for each destination class'` exits 0 and its output contains `1 Passed`; the focused spec asserts the rendered Job's mounted secret name for each destination.
- [ ] When one destination's image exists and the other's is absent, only the absent destination gets a Job — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='builds only the destinations whose image is absent'` exits 0 and its output contains `1 Passed`; the focused spec asserts one `jobs.Create` call for the absent destination only.
- [ ] When one destination's registry is unreachable, that destination records `registry_unreachable` and creates no Job while the other destination still builds — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='fails closed per destination'` exits 0 and its output contains `1 Passed`; the focused spec asserts one `jobs.Create` call and one `registry_unreachable` metric increment.
- [ ] A non-terminal Job for a tag and destination suppresses a second build for that destination only — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='dedupes per destination'` exits 0 and its output contains `1 Passed`; the focused spec seeds `ActiveJob.Destination` from the destination annotation read by the real `buildJobLister` adapter and asserts the other destination still creates a Job.
- [ ] A pre-change Job with no destination annotation suppresses both destinations for that tag — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='treats a pre-change job as matching any destination'` exits 0 and its output contains `1 Passed`; the focused spec uses a Job fixture without the annotation, asserts no `jobs.Create` call and `Result.Handled()` true.
- [ ] `Result.Handled()` is true only when every destination is settled: a config-level `no_auto_build` skip yields handled true regardless of destination count; `no_build_config` and the other config faults keep their existing not-handled classification; otherwise handled is true iff every resolved destination outcome is `Job created`, `image_exists` or `job-exists`. A fault reason on any destination makes it false, `Result.JobName` is the first created Job's name, and `Result.Reason` is the first fault reason (empty when no destination faults) — evidence: `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='requires every destination to be settled'` exits 0 and its output contains `1 Passed`; the focused spec asserts each clause.
- [ ] Existing single-destination behaviour is unchanged: a config with one destination creates exactly one Job with the same image repository, push secret and pre-flight probe as before — evidence: `go test ./pkg/build/...` exits 0, and `git diff origin/master -- pkg/build/dispatch_test.go pkg/build/autobuild_test.go pkg/build/manifest_test.go | grep -E '^--.*It\('` returns 0 lines (no pre-existing `It` description deleted).
- [ ] No new template placeholder token is introduced: the `Token*` constants in `pkg/build/manifest.go` are unchanged — evidence: `git diff origin/master -- pkg/build/manifest.go` contains no added `Token` constant.
- [ ] `CHANGELOG.md` carries a bullet under `## Unreleased` naming multi-destination builds — evidence: `awk '/^## /{sec=$0} /multi-destination/{print sec}' CHANGELOG.md | head -1` prints `## Unreleased`.
- [ ] `make precommit` exits 0 — evidence: command exit code 0.

## Verification

### Container-executable (runs inside the YOLO container at prompt time)

- `ROOTDIR=/workspace make precommit` — format, generate, lint, test, security checks exit 0
- `go test ./pkg/build/...` — the `pkg/build` Ginkgo suite exits 0
- `go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='<spec name>'` — exits 0 and prints `1 Passed` for each focused spec named in the Acceptance Criteria
- `git diff origin/master -- pkg/build/manifest.go` — no added `Token` constant
- `awk '/^## /{sec=$0} /multi-destination/{print sec}' CHANGELOG.md | head -1` — prints `## Unreleased`

## Desired Behavior

1. A dispatch resolves each declared destination class to its image repository and its push secret: class default `buildkit-push` for `dockerhub`, class default `docker` for `internal`; `ghcr` keeps the `DefaultPushSecret` (`buildkit-push`) default and no in-scope repo declares it. An explicit scalar `dockerBuild.pushSecret` overrides the default for a single-destination repo.
2. A multi-destination repo with no scalar `pushSecret` uses each class's default; `Config.PushSecret` stays empty rather than being pre-filled with `buildkit-push`. A single-destination repo keeps the scalar default (`dockerhub` → `buildkit-push`, `internal` → `docker`).
3. One dispatch renders and creates one Job per destination; each destination's Job uses the existing `NewJobName` scheme unchanged (no destination suffix — the two Jobs carry distinct names through the existing timestamp/random suffix) and carries the annotation `build.benjamin-borbe.de/destination: <class>` so dedupe is per destination.
4. The pre-flight probe and its credentials are per destination: an image present on one destination skips only that destination; a registry error on one destination records `registry_unreachable` for that destination and the other destination still builds.
5. Dedupe is per destination: a non-terminal Job for the same tag and destination suppresses that destination only; a pre-change Job without the destination annotation matches any destination for that tag.
6. Each dispatch reports the aggregate result: `Result.Handled()` is true when a config-level `no_auto_build` skip short-circuits the dispatch or when every resolved destination outcome is settled (`Job created`, `image_exists`, `job-exists`); `no_build_config` and the other config faults keep their existing not-handled classification, and a fault reason on any destination makes it false. `Result.JobName` is the first created Job's name and `Result.Reason` is the first fault reason, empty when no destination faults.
7. `CHANGELOG.md` gains a bullet under `## Unreleased` and the template token set in `pkg/build/manifest.go` stays unchanged.

## Constraints

- Template token set is frozen: `pkg/build/manifest.go` `Token*` constants and the placeholder dialect are unchanged; the template is rendered once per destination with the existing tokens (one `__IMAGE__`, one `__PUSH_SECRET__`).
- Destination classes stay the closed set `dockerhub`, `ghcr`, `internal`; an unknown class is a configuration fault (skip reason `no_build_config` at config validate, `unknown_destination` at target resolution).
- Existing `Config` fields and their meaning for a single-destination repo are unchanged; `Config.PushSecret` keeps its current default for single-destination repos.
- Each new Ginkgo `It` description equals the focus string quoted in its Acceptance Criterion.
- Errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega; Counterfeiter mocks regenerate into `mocks/`.
- Existing tests pass unchanged; the `pkg/build` suite stays the contract surface.
- `README.md` is updated only if an env var, flag or endpoint changes (none does).

## Failure Modes

| Trigger | Expected behavior | Recovery |
|---|---|---|
| One destination's registry unreachable | That destination records `registry_unreachable` and creates no Job; other destinations still build; `Result.Handled()` is false | Next poll cycle retries the unreachable destination |
| One destination's image already exists | That destination records `image_exists`; other destinations still build | None — settled |
| A non-terminal Job exists for the tag on one destination | That destination records `job-exists`; other destinations still build | None — settled |
| Build concurrency cap reached | The affected destination records `build_cap_reached` and creates no Job | Next poll cycle retries |
| Registry throttles (HTTP 429) | Treated as `registry_unreachable` for that destination; other destinations still build | Next poll cycle retries |
| Unknown destination class in `.maintainer.yaml` | Config validate fails → dispatch skips with `no_build_config`, `Result.Handled()` is false and no Job is created | Fix the class name in `.maintainer.yaml`; the next poll cycle retries the tag |
| Template carries a placeholder outside the renderer set | Dispatch skips with `unrendered_token`; no Job is created for that destination | Fix the template token; [[The Shared Build Template Cannot Build on Any Cluster — Mint Image Missing and Stale Pull Secret]] owns the token set |
| Dispatcher crashes after creating destination 1's Job and before destination 2's | On the next cycle destination 1's Job is non-terminal → `job-exists`; destination 2 has no Job → it is created | Next poll cycle completes the missing destination |
| Upgrade while a pre-change Job (no destination annotation) is in flight | That Job matches both destinations → both record `job-exists`, `Result.Handled()` is true; the second destination's image is not built for that tag | Accepted trade-off; re-run the build for that tag after the pre-change Job finishes, or publish the missing destination by hand |
| Two dispatches of the same tag run concurrently | `ActiveByTag` dedupe and the per-destination annotation prevent a second Job for a destination that already has a non-terminal Job | None — one Job per destination |

## Security / Abuse Cases

No HTTP endpoint or user input is added. Push credentials are read from the existing `build`-namespace dockerconfigjson secrets through the existing `CredentialReader`; no credential value is logged. The destination annotation holds a class name only.

## Suggested Decomposition

Prompts are generated in this order — each row is a single prompt with a clear scope.

| # | Prompt focus | Covers DBs | Covers ACs | Depends on |
|---|---|---|---|---|
| 1 | Destination target resolution and class-default push secret | 1, 2 | 2, 9 | — |
| 2 | Destination annotation on the Job, `ActiveJob.Destination`, adapter read, per-destination dedupe | 3, 5 | 1, 5, 6 | prompt 1 |
| 3 | Per-destination dispatch loop, per-destination pre-flight, aggregate Result | 4, 6 | 3, 4, 7, 8 | prompts 1, 2 |
| 4 | CHANGELOG bullet and token-freeze check | 7 | 10, 11 | prompts 1-3 |

Rationale: prompt 1 establishes the resolved-target and push-secret contract the dispatcher loop consumes; prompt 2 adds the annotation and adapter dedupe seam; prompt 3 wires the loop, the per-destination pre-flight and the aggregated result; prompt 4 closes the bookkeeping. One Job per destination was chosen over one Job pushing to N registries because the template renders one image per Job and its token set is frozen for this change.

## Do-Nothing Option

A repo declaring `[dockerhub, internal]` keeps publishing to Docker Hub only; the internal destination never receives the image. The agent-class rollout (goal SC2) cannot ship, and the fleet keeps relying on manual builds for the internal registry.
