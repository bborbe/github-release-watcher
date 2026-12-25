---
status: completed
spec: [001-multi-destination-builds]
summary: Added per-destination Job annotation, surfaced it through the active-job lister, and looped dispatch to render, dedupe and create one Job per declared destination.
execution_id: github-release-watcher-multidest-exec-002-spec-001-destination-annotation-dedupe
dark-factory-version: v0.201.8
created: "2026-12-25T02:50:00Z"
queued: "2026-12-25T02:24:40Z"
started: "2026-12-25T02:28:10Z"
completed: "2026-12-25T02:32:36Z"
branch: dark-factory/multi-destination-builds
---

<summary>
- Each created build Job is labelled with the destination class it builds for, using a dedicated annotation.
- The build-job lister reads that annotation back onto the active-job record so dedupe can distinguish destinations.
- One dispatch now renders and creates one Job per declared destination instead of only the first.
- A non-terminal Job suppresses a second build for its own destination only; the other destination still gets a Job.
- A pre-change Job carrying no destination annotation is treated as matching any destination for its tag.
- Job naming, the existing template token set and single-destination behaviour are unchanged.
</summary>

<objective>
Add the per-destination annotation, surface it through the active-job lister, and turn the single-target dispatch into a loop that renders, dedupes and creates one Job per declared destination.
</objective>

<context>
Read these before changing anything:
- `pkg/build/destination.go` — `Destination`, `ImageRepository`, `DefaultPushSecretFor`, `DestinationAnnotation` (to be added).
- `pkg/build/config.go` — `Config.Targets`, `ResolvedTarget`, `ActiveJob`, `JobLister` (`ReasonJobExists` lives in `pkg/build/dispatch.go`).
- `pkg/build/dispatch.go` — `prepare`, `render`, `admit`, `DispatchAndReport`, `Result`.
- `pkg/buildadapters.go` — `BuildJobServiceAnnotation`, `buildJobLister.ActiveByTag`, `NewBuildJobLister`.
- `pkg/build/dispatch_test.go`, `pkg/build/manifest_test.go` (helpers `renderParams()`), `pkg/buildadapters_test.go`.
- `mocks/build_job_lister.go`, `mocks/build_image_checker.go` — generated Counterfeiter fakes (do not hand-edit).

Coding guidance (in-container paths):
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-mocking-guide.md`

After prompt 1 the dispatcher resolves `cfg.Targets(ctx, req.Repo)` and uses only `targets[0]`. This prompt introduces the loop; per-destination pre-flight probing and the aggregated `Result` semantics ship in prompt 3. Keep the pre-flight probe on the first destination in this prompt so the existing single-destination tests stay green.
</context>

<requirements>
1. In `pkg/build/destination.go`, add the annotation key constant:
   ```go
   // DestinationAnnotation is the Job annotation carrying the destination class
   // the Job builds for. It makes dedupe per destination.
   const DestinationAnnotation = "build.benjamin-borbe.de/destination"
   ```

2. In `pkg/build/config.go`, extend `ActiveJob`:
   ```go
   // ActiveJob identifies a non-terminal build Job.
   type ActiveJob struct {
       // Name is the Job's name.
       Name string
       // Service is the `build.benjamin-borbe.de/service` annotation value.
       Service string
       // Destination is the `build.benjamin-borbe.de/destination` annotation value.
       // Empty for a Job created before the annotation existed; such a Job matches
       // any destination for dedupe.
       Destination Destination
   }
   ```

3. In `pkg/buildadapters.go`, in `buildJobLister.ActiveByTag`, populate the new field from the Job annotation:
   ```go
   active = append(active, build.ActiveJob{
       Name:        job.Name,
       Service:     job.Annotations[BuildJobServiceAnnotation],
       Destination: build.Destination(job.Annotations[build.DestinationAnnotation]),
   })
   ```
   Do not add a second constant for the same key; reuse `build.DestinationAnnotation`.

4. In `pkg/build/dispatch.go`, make `render` attach the destination annotation after `RenderJob` succeeds. Keep the existing `NewJobName(req.Repo, req.Tag)` scheme unchanged (no destination suffix — the Jobs are distinguished by the existing timestamp/random suffix):
   ```go
   job, err := RenderJob(ctx, raw, RenderParams{ /* existing params, Image: target.ImageRepository, PushSecret: target.PushSecret */ })
   if err != nil {
       return batchv1.Job{}, err
   }
   if job.Annotations == nil {
       job.Annotations = map[string]string{}
   }
   job.Annotations[DestinationAnnotation] = string(target.Destination)
   return job, nil
   ```
   Ensure the annotation is set even when the template's `metadata.annotations` map is absent (the real `hack/build-job.yaml` has no annotations block).

5. In `pkg/build/dispatch.go`, change `prepare` to loop over `targets`:
   - Keep the config gates and `targets, err := cfg.Targets(ctx, req.Repo)` as prompt 1 left them.
   - Keep the pre-flight probe (credentials + `Images.Exists`) on `targets[0]` only in this prompt. If it reports `image_exists` or `registry_unreachable`, return that single outcome as today (no Job is created for any destination yet). Per-destination pre-flight ships in prompt 3.
   - Render the first target's Job once before the loop and use it for that first target's `admit`; render each remaining target's Job with `d.render(ctx, raw, req, cfg, target)`. An `ErrUnrenderedToken` from any target's render (including the first) records a `ReasonUnrenderedToken` outcome for that destination, records the `skipped` dispatch metric and log line (as `d.skip` does today), and continues; for the first target that yields a single-element slice. Any other render error is returned.
   - For each target, run `admit` (dedupe + cap) with the target so dedupe is per destination.
   - `prepare` returns `[]outcome, error`. Config-level skips (`no_auto_build`, `no_build_config`, `no_build_manifest`, target-resolution `unknown_destination`) return a single-element slice.

6. In `pkg/build/dispatch.go`, update `admit` to take the `target ResolvedTarget` and match active Jobs by service AND destination:
   ```go
   for _, a := range active {
       if a.Service != req.ServicePath() {
           continue
       }
       // A pre-change Job has no destination annotation and matches any
       // destination for that tag; a Job annotated for a different destination
       // does not suppress this one.
       if a.Destination != "" && a.Destination != target.Destination {
           continue
       }
       d.deps.Metrics.IncBuildDispatched("exists")
       glog.V(2).Infof(
           "github-release-watcher build dispatched repo=%s ref=%s trigger=%s image=%s job=%s namespace=%s result=job-exists",
           req.Repo, req.Ref(), trigger, imageRef, a.Name, job.Namespace,
       )
       return outcome{reason: ReasonJobExists}, nil
   }
   ```
   The cap check stays as today (`len(active) >= d.deps.MaxConcurrent`), returning `outcome{reason: ReasonBuildCapReached}`.

7. In `pkg/build/dispatch.go`, update `DispatchAndReport` to consume `[]outcome`:
   - For each outcome with `proceed == true`, call `d.create(ctx, req, out.job, out.imageRef, trigger)`; on error return `Result{}, err`. Record the first created Job's name into `Result.JobName`.
   - For non-proceed outcomes, record the first non-empty reason into `Result.Reason`.
   - Keep `Dispatch` unchanged (it delegates to `DispatchAndReport` and discards the Result).
   - This simple aggregation is intentionally superseded by prompt 3's `Result.Handled` contract; do not add `Outcomes` yet.

8. Tests (Ginkgo v2 / Gomega, package `build_test` unless noted). Add exactly these `It` descriptions:
   - In `pkg/build/dispatch_test.go`:
     `It("creates one build job per declared destination", ...)`
     Set config to `AutoBuild: true`, `Destinations: []string{"dockerhub", "internal"}`, `PushSecret: ""`, `DeadlineSeconds: 900`; `images.ExistsReturns(false, nil)`. Dispatch. Assert `jobs.CreateCallCount() == 2`; index the two created Jobs by `job.Annotations[build.DestinationAnnotation]`; assert the `dockerhub` Job's `build.JobImage(job)` is `docker.io/bborbe/example:v1.2.3`, the `internal` Job's is `docker.prod.nuke.benjamin-borbe.de:443/bborbe/example:v1.2.3`; assert both Jobs carry the destination annotation and that the two Job names are distinct and both have prefix `build-example-v1-2-3-` (no destination suffix).
   - In `pkg/build/dispatch_test.go`:
     `It("dedupes per destination", ...)`
     Seed a real `pkg.NewBuildJobLister(fake.NewSimpleClientset(job))` where `job` is a `batchv1.Job` in namespace `build.DefaultBuildNamespace` with labels `app.kubernetes.io/component: build` and `app.kubernetes.io/version: v1.2.3`, annotations `build.benjamin-borbe.de/service: bborbe/example` and `build.DestinationAnnotation: dockerhub`, and zero status. Rebuild `dispatcher` with `ActiveJobs: pkg.NewBuildJobLister(clientset)`, config `Destinations: []string{"dockerhub", "internal"}`, `images.ExistsReturns(false, nil)`. Dispatch. Assert `jobs.CreateCallCount() == 1` and the created Job's destination annotation is `internal`. This requires importing `github.com/bborbe/github-release-watcher/pkg` (package `pkg`), `k8s.io/api/batch/v1`, `k8s.io/apimachinery/pkg/apis/meta/v1`, and `k8s.io/client-go/kubernetes/fake` in the test; `pkg` imports `build`, not the reverse, so there is no import cycle.
   - In `pkg/build/dispatch_test.go`:
     `It("treats a pre-change job as matching any destination", ...)`
     Seed a real `pkg.NewBuildJobLister(fake.NewSimpleClientset(job))` where `job` is a `*batchv1.Job` in namespace `build.DefaultBuildNamespace` with labels `app.kubernetes.io/component: build` and `app.kubernetes.io/version: v1.2.3` and annotations `build.benjamin-borbe.de/service: bborbe/example` only (no `build.DestinationAnnotation`), and zero status; rebuild `dispatcher` with `ActiveJobs: pkg.NewBuildJobLister(clientset)`. Config `Destinations: []string{"dockerhub", "internal"}`, `images.ExistsReturns(false, nil)`. Call `DispatchAndReport`. Assert `jobs.CreateCallCount() == 0`, no error, and `result.Handled()` is true. This is the spec AC 6 evidence: a Job fixture without the annotation, read through the real adapter.
   - In `pkg/buildadapters_test.go` (package `pkg_test`), add `Describe("BuildJobLister", ...)` with an `It` whose description is `reads the destination annotation into ActiveJob.Destination` (must NOT reuse any focus string above). Build a fake clientset holding two `*batchv1.Job` objects in namespace `build.DefaultBuildNamespace` (distinct names), each with labels `app.kubernetes.io/component: build` and `app.kubernetes.io/version: v1.2.3` and zero status: one carrying `build.DestinationAnnotation: dockerhub` (plus `build.benjamin-borbe.de/service: bborbe/example`) and one without the destination annotation. Call `pkg.NewBuildJobLister(clientset).ActiveByTag(ctx, "v1.2.3")`, index the returned `ActiveJob`s by `Name`, and assert the annotated Job's `ActiveJob.Destination` equals `build.Destination("dockerhub")` and the unannotated Job's is empty.
   - In `pkg/build/dispatch_test.go`, add `Describe("DestinationAnnotation", ...)` with an `It` whose description is `is a valid Kubernetes annotation key`. Traverse the API server's own annotation validator and pin the literal key:
     ```go
     errs := validation.ValidateAnnotations(
         map[string]string{build.DestinationAnnotation: string(build.DestinationDockerHub)},
         field.NewPath("metadata", "annotations"),
     )
     Expect(errs).To(BeEmpty())
     Expect(build.DestinationAnnotation).To(Equal("build.benjamin-borbe.de/destination"))
     ```
     (imports `validation "k8s.io/apimachinery/pkg/api/validation"` and `"k8s.io/apimachinery/pkg/util/validation/field"`). Indexing a map with the constant asserts what you typed, not what the API server accepts; this call is the boundary contract.

9. Do not change `NewJobName`, the template token set in `pkg/build/manifest.go`, or any existing `It` description/assertion.
</requirements>

<constraints>
- Template token set is frozen: `pkg/build/manifest.go` `Token*` constants and the placeholder dialect are unchanged; one Job is created per destination and each Job still pushes one image.
- Destination classes stay the closed set `dockerhub`, `ghcr`, `internal`; an unknown class is a configuration fault.
- Each destination's Job uses the existing `NewJobName` scheme unchanged (no destination suffix) and carries annotation `build.benjamin-borbe.de/destination: <class>`.
- Dedupe is per destination: a non-terminal Job for the same tag and destination suppresses that destination only; a pre-change Job without the destination annotation matches any destination for that tag.
- A pre-change Job with no annotation must still suppress both destinations for that tag and yield `Result.Handled()` true.
- Each AC-focused Ginkgo `It` description equals the focus string quoted in its Acceptance Criterion (`creates one build job per declared destination`, `dedupes per destination`, `treats a pre-change job as matching any destination`); the two non-AC specs quoted in requirement 8 (`reads the destination annotation into ActiveJob.Destination`, `is a valid Kubernetes annotation key`) use those exact descriptions.
- Errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega; Counterfeiter mocks regenerate into `mocks/` (do not hand-edit them).
- Existing tests pass unchanged; the `pkg/build` suite stays the contract surface.
- `README.md` is updated only if an env var, flag or endpoint changes (none does).
- Lint limits in `.golangci.yml`: funlen 80 lines / 50 statements, nestif complexity 4, golines max line length 100. Extract per-destination helpers rather than growing `prepare` past the limits.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='creates one build job per declared destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='dedupes per destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='treats a pre-change job as matching any destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test ./pkg/...` — exits 0.

Before finishing, re-run each focused command and confirm `1 Passed`, and walk each requirement above against your diff.
</verification>
