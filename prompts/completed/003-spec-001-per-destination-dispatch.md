---
status: completed
spec: [001-multi-destination-builds]
summary: Moved the pre-flight probe and Job creation into a per-destination dispatch loop with DestinationOutcome, aggregate Result settlement, and added the three required specs plus DestinationOutcome table tests.
execution_id: github-release-watcher-multidest-exec-003-spec-001-per-destination-dispatch
dark-factory-version: v0.201.8
created: "2026-12-25T02:50:00Z"
queued: "2026-12-25T02:24:40Z"
started: "2026-12-25T02:32:38Z"
completed: "2026-12-25T02:37:27Z"
branch: dark-factory/multi-destination-builds
---

<summary>
- The pre-flight registry check now runs separately for every declared destination.
- An image that already exists on one destination skips only that destination; the others still build.
- An unreachable registry fails closed for that destination alone and records `registry_unreachable`; the other destinations still build.
- Dispatch reports one aggregate result: handled only when every destination is settled, with the first created Job's name and the first fault reason.
- A config-level `no_auto_build` skip still counts as handled; a `no_build_config` fault keeps its existing not-handled classification.
- Existing single-destination behaviour is unchanged and no template token is added.
</summary>

<objective>
Complete the per-destination dispatch loop with a per-destination pre-flight probe and an aggregate `Result` whose `Handled()` is true only when every destination is settled, so multi-destination repos fail closed per destination without blocking the others.
</objective>

<context>
Read these before changing anything:
- `pkg/build/dispatch.go` — `prepare` (after prompt 2: loops targets but probes only `targets[0]`), `admit`, `create`, `Result`, `Result.Handled`, `outcome`, `DispatchAndReport`, `Reason*` constants, `AvailableReasons`.
- `pkg/build/config.go` — `Config.Targets`, `ResolvedTarget`, `ActiveJob`.
- `pkg/build/destination.go` — `DestinationAnnotation`.
- `pkg/build/dispatch_test.go` — existing `Describe("Result.Handled", ...)` and dispatch specs; `pkg/build/autobuild_test.go`; `pkg/build/manifest_test.go`.
- `mocks/build_image_checker.go`, `mocks/build_job_lister.go` — generated fakes (do not hand-edit).

Coding guidance (in-container paths):
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`

</context>

<requirements>
1. In `pkg/build/dispatch.go`, extend `Result` and add a per-destination outcome type:
   ```go
   // DestinationOutcome is one destination's dispatch outcome.
   type DestinationOutcome struct {
       // Destination is the destination class this outcome belongs to.
       Destination Destination
       // JobName is the created Job's name; empty when no Job was created.
       JobName string
       // Reason is the skip, defer or fault reason; empty when a Job was created
       // or when a settled outcome carries no fault.
       Reason Reason
   }

   // Settled reports whether this destination's build state is settled.
   func (o DestinationOutcome) Settled() bool {
       return o.JobName != "" || o.Reason == ReasonImageExists || o.Reason == ReasonJobExists
   }

   // Result reports what a dispatch did.
   type Result struct {
       // JobName is the first created Job's name; empty when no Job was created.
       JobName string
       // Reason is the first fault reason; empty when no destination faulted.
       Reason Reason
       // Outcomes is the per-destination outcome of an aggregate dispatch. Empty
       // for a config-level skip that short-circuited before destinations were
       // resolved.
       Outcomes []DestinationOutcome
   }
   ```

2. Update `Result.Handled()`:
   ```go
   func (r Result) Handled() bool {
       if len(r.Outcomes) > 0 {
           for _, o := range r.Outcomes {
               if !o.Settled() {
                   return false
               }
           }
           return true
       }
       if r.JobName != "" {
           return true
       }
       switch r.Reason {
       case ReasonNoAutoBuild, ReasonImageExists, ReasonJobExists:
           return true
       }
       return false
   }
   ```
   Document that a config-level `no_auto_build` skip is handled regardless of destination count, that `no_build_config` and the other config faults keep their existing not-handled classification, and that an aggregate result is handled iff every `DestinationOutcome` is settled.

3. Add an aggregate helper:
   ```go
   // aggregateResult folds per-destination outcomes into the dispatch Result:
   // the first created Job's name and the first fault reason.
   func aggregateResult(outcomes []DestinationOutcome) Result {
       result := Result{Outcomes: outcomes}
       for _, o := range outcomes {
           if result.JobName == "" && o.JobName != "" {
               result.JobName = o.JobName
           }
       }
       for _, o := range outcomes {
           if o.Reason != "" && !o.Settled() {
               result.Reason = o.Reason
               break
           }
       }
       return result
   }
   ```
   A settled outcome (`image_exists`, `job-exists`) must NOT populate `Result.Reason`; only a fault reason does.

4. In `pkg/build/dispatch.go`, move the pre-flight probe inside the per-destination loop. Keep the config gates and the repo-level manifest load once, then:
   - Fetch `active, err := d.deps.ActiveJobs.ActiveByTag(ctx, req.Tag)` once before the loop; on error return `Result{}, errors.Wrapf(ctx, err, "list active build jobs tag=%s", req.Tag)`. Keep a local `activeCount := len(active)`.
   - For each `target` in `targets`, in order:
     a) Render `job, err := d.render(ctx, raw, req, cfg, target)`. If `stderrors.Is(err, ErrUnrenderedToken)`, record `DestinationOutcome{Destination: target.Destination, Reason: ReasonUnrenderedToken}`, record the `skipped` dispatch metric (`d.deps.Metrics.IncBuildDispatched("skipped")`) and the skip log line, and continue to the next destination. Any other render error is returned.
     b) Compute `imageRef := ImageReference(target.ImageRepository, req.Tag)`.
     c) Resolve credentials: `creds, err := d.credentials(ctx, target.PushSecret, imageRef)`. A credential lookup error is returned as a dispatch error (do not fall back to anonymous; this preserves the existing `fails rather than probing anonymously when the credential lookup errors` spec). Do not call `Images.Exists` or `Jobs.Create` for that destination.
     d) Probe: `exists, err := d.deps.Images.Exists(ctx, imageRef, creds)`.
        - On error: `d.deps.Metrics.IncFilterSkipped(string(ReasonRegistryUnreachable))`, log the existing `registry_unreachable` warning naming the destination/image, append `DestinationOutcome{Destination: target.Destination, Reason: ReasonRegistryUnreachable}`, and continue to the next destination (the other destinations still build).
        - On `exists == true`: `d.deps.Metrics.IncFilterSkipped(string(ReasonImageExists))`, log the existing `image_exists` V(2) line, append `DestinationOutcome{Destination: target.Destination, Reason: ReasonImageExists}`, and continue.
     e) Dedupe: match `active` Jobs where `a.Service == req.ServicePath()` and (`a.Destination == ""` or `a.Destination == target.Destination`). On a match, `d.deps.Metrics.IncBuildDispatched("exists")`, log the `job-exists` line, append `DestinationOutcome{Destination: target.Destination, Reason: ReasonJobExists}`, and continue.
     f) Cap: if `activeCount >= d.deps.MaxConcurrent`, `d.deps.Metrics.IncBuildDispatched("deferred")`, log the `build_cap_reached` line, append `DestinationOutcome{Destination: target.Destination, Reason: ReasonBuildCapReached}`, and continue. Each destination's created Job consumes one slot: increment `activeCount` after a successful create so later destinations see the reduced headroom.
     g) Create the Job. Change `create` to `func (d *dispatcher) create(ctx context.Context, req Request, job batchv1.Job, imageRef string, trigger Trigger) (created bool, err error)`:
        - `ErrJobAlreadyExists` → increment `exists`, return `false, nil`.
        - create error → increment `error`, return `false, errors.Wrapf(...)`.
        - success → increment `created`, log the `dispatched` line, return `true, nil`.
        - When `created` is true, increment `activeCount` and append `DestinationOutcome{Destination: target.Destination, JobName: job.Name}`. When `created` is false (`ErrJobAlreadyExists`), append `DestinationOutcome{Destination: target.Destination, Reason: ReasonJobExists}` (settled, not a fault).
   - Move Job creation into the loop and change `prepare` to `func (d *dispatcher) prepare(ctx context.Context, req Request, trigger Trigger) (Result, error)`, returning `aggregateResult(outcomes), nil`. `DispatchAndReport` then validates the request, calls `prepare`, and returns its `Result` directly — remove the separate post-`prepare` creation loop that prompt 2 added.
   - Config-level skips (`no_auto_build`, `no_build_config`, target-resolution `unknown_destination`, repo-level `no_build_manifest`) still return a `Result` with no `Outcomes` and the single reason, exactly as today (and still increment `skipped` / log once).
   - Keep `Dispatch` delegating to `DispatchAndReport`.
   - Retire prompt 2's internal `outcome` type and its `Result()` method once `prepare` returns `Result`: per-destination results are `DestinationOutcome`, config-level skips return `Result{Reason: ...}` directly, and any now-unused fields or helper methods must be removed so the `unused` linter passes. Adapt the existing `admit` helper to the pre-fetched `active` slice and the local `activeCount` — do not leave its old `len(active) >= d.deps.MaxConcurrent` cap check or a fresh `ActiveByTag` call in place — and have it return a per-destination outcome. Extract small helpers so `prepare` stays under the funlen 80 / nestif 4 lint limits.

5. Do not change any existing test description or assertion. The existing classification tests `It("treats a fault skip and a cap deferral as not handled")` and `It("classifies every reason in AvailableReasons")` stay as they are — `ReasonNoBuildConfig` remains a fault (`Handled() == false`).

6. Add tests in `pkg/build/dispatch_test.go` (Ginkgo v2 / Gomega, package `build_test`) with exactly these `It` descriptions:
   - `It("builds only the destinations whose image is absent", ...)`
     Config `Destinations: []string{"dockerhub", "internal"}`, `PushSecret: ""`. Use `images.ExistsCalls(func(_ context.Context, ref string, _ build.Credentials) (bool, error) { return ref == "docker.io/bborbe/example:v1.2.3", nil })` so dockerhub exists and internal does not. Dispatch. Assert `jobs.CreateCallCount() == 1`; the created Job's destination annotation is `internal` and its image is `docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3`.
   - `It("fails closed per destination", ...)`
     Same two destinations. Use `images.ExistsCalls` returning an error for `docker.io/bborbe/example:v1.2.3` and `(false, nil)` for the internal reference. Dispatch. Assert `jobs.CreateCallCount() == 1` (the internal Job), the created Job's annotation is `internal`, and `metrics.IncFilterSkippedCallCount() == 1` with arg `"registry_unreachable"`.
   - `It("requires every destination to be settled", ...)`
     Assert every clause of the aggregate contract:
     a) config-level `no_auto_build` with two destinations → `DispatchAndReport` returns no error, `Result.Handled()` true, `Result.Reason == build.ReasonNoAutoBuild`, no `jobs.Create`;
     b) config-level `no_build_config` with two destinations (e.g. `Destinations: []string{"dockerhub", "dockerhub-typo"}`, `AutoBuild: true`) → no error, `Result.Handled()` false, `Result.Reason == build.ReasonNoBuildConfig`, no `jobs.Create`;
     c) both destinations already published (`images.ExistsReturns(true, nil)`) → no error, `Result.Handled()` true, `Result.JobName` empty, `Result.Reason` empty, no `jobs.Create`;
     d) one created + one already published (`images.ExistsCalls` true for dockerhub, false for internal) → no error, `Result.Handled()` true, `Result.JobName` equals the created internal Job's name, `Result.Reason` empty;
     e) one `registry_unreachable` + one created (error for dockerhub, false for internal) → no error, `Result.Handled()` false, `Result.Reason == build.ReasonRegistryUnreachable`, `Result.JobName` equals the created internal Job's name;
     f) one `job-exists` + one created (seed `ActiveJob{Name: "old", Service: "bborbe/example", Destination: build.DestinationDockerHub}`, images false for both) → no error, `Result.Handled()` true, `Result.JobName` equals the created internal Job's name, `Result.Reason` empty (a settled `job-exists` is not a fault reason);
     g) build cap reached for the second destination (seed two `ActiveJob`s for other services, e.g. `{Name: "a", Service: "bborbe/other1"}` and `{Name: "b", Service: "bborbe/other2"}`, `Destinations: []string{"dockerhub", "internal"}`, images false for both, default `MaxConcurrent` 3) → the first destination creates its Job, the second records `build_cap_reached`; no error, `Result.Handled()` false, `Result.Reason == build.ReasonBuildCapReached`, `Result.JobName` equals the created dockerhub Job's name, `jobs.CreateCallCount() == 1`;
     h) both destinations absent (`images.ExistsReturns(false, nil)`, `Destinations: []string{"dockerhub", "internal"}`) → two Jobs created, no error, `Result.Handled()` true, `Result.JobName` equals the first created (dockerhub) Job's name, `Result.Reason` empty, `jobs.CreateCallCount() == 2`.
   - Also add a `Describe("DestinationOutcome", ...)` with a small `DescribeTable` asserting `Settled()` is true for a created Job, `image_exists` and `job-exists`, and false for `registry_unreachable`, `build_cap_reached`, `unrendered_token` and `unknown_destination`.

7. Verify existing single-destination behaviour is unchanged: the pre-existing `pkg/build` specs (including `creates the build job for the tag`, `builds to the in-house registry for the internal class`, `skips when the image is already published`, `fails closed when the registry is unreachable`, `probes the registry as the principal the build pushes as`, `probes anonymously when the repo configures no push secret`, `defers rather than failing when the build cap is reached`, `treats an existing job as a successful no-op`, `returns an error when job creation fails`) must still pass without changing their assertions. Do not add, remove or rename any `Token*` constant in `pkg/build/manifest.go`.
</requirements>

<constraints>
- Template token set is frozen: `pkg/build/manifest.go` `Token*` constants and the placeholder dialect are unchanged; the template is rendered once per destination with the existing tokens.
- Destination classes stay the closed set `dockerhub`, `ghcr`, `internal`; an unknown class is a configuration fault.
- The pre-flight probe and its credentials are per destination: an image present on one destination skips only that destination; a registry error on one destination records `registry_unreachable` for that destination and the other destinations still build.
- `Result.Handled()` is true when a config-level `no_auto_build` skip short-circuits the dispatch or when every resolved destination outcome is settled (`Job created`, `image_exists`, `job-exists`); `no_build_config` and the other config faults keep their existing not-handled classification, and a fault reason on any destination makes it false. `Result.JobName` is the first created Job's name; `Result.Reason` is the first fault reason (empty when no destination faults).
- Existing single-destination behaviour is unchanged: a config with one destination creates exactly one Job with the same image repository, push secret and pre-flight probe as before.
- Each new Ginkgo `It` description equals the focus string quoted in its Acceptance Criterion (`builds only the destinations whose image is absent`, `fails closed per destination`, `requires every destination to be settled`).
- Errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega; Counterfeiter mocks regenerate into `mocks/`.
- Existing tests pass unchanged (no pre-existing `It` description or assertion is deleted, renamed or altered).
- `README.md` is updated only if an env var, flag or endpoint changes (none does).
- Lint limits in `.golangci.yml`: funlen 80 lines / 50 statements, nestif complexity 4, golines max line length 100. Extract per-destination helpers rather than growing `prepare` past the limits.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='builds only the destinations whose image is absent'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='fails closed per destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='requires every destination to be settled'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test ./pkg/...` — exits 0.
- Token count unchanged: `test "$(grep -cE '^[[:space:]]+Token[A-Za-z]+ = "__[A-Z0-9_]+__"' pkg/build/manifest.go)" = 16` — exits 0.

Before finishing, re-run each focused command and confirm `1 Passed`, and walk each requirement above against your diff.
</verification>
