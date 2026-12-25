---
status: completed
spec: [001-multi-destination-builds]
summary: Added destination target resolution and class-default push-secret resolution, updated dispatch to consume resolved targets, added tests and changelog entry.
execution_id: github-release-watcher-multidest-exec-001-spec-001-destination-targets
dark-factory-version: v0.201.8
created: "2026-12-25T02:50:00Z"
queued: "2026-12-25T02:24:40Z"
started: "2026-12-25T02:25:43Z"
completed: "2026-12-25T02:28:08Z"
branch: dark-factory/multi-destination-builds
---

<summary>
- Every declared destination class resolves to its own image repository and its own push secret.
- Docker Hub uses the `buildkit-push` secret by default, the internal registry uses `docker`, and GHCR keeps the existing default.
- A single-destination Docker Hub or GHCR repo keeps today's default; a single-destination internal repo now resolves its own `docker` secret, and an explicit scalar push secret still overrides the class default.
- A repo with several destinations leaves the scalar push secret empty and resolves each class's default when the destinations are resolved.
- An unknown destination class is still rejected as a configuration fault, and no new template placeholder token is introduced.
- Dispatch now consumes the resolved target list (its first target) so the rendered Job and the pre-flight probe use the same resolved image repository and push secret.
</summary>

<objective>
Add destination target resolution (image repository plus push secret per declared class) and class-default push-secret resolution, so a later prompt can dispatch one Job per destination while a single-destination repo keeps its single-Job behaviour and push-secret default (with the internal class now resolving the `docker` secret).
</objective>

<context>
Read these before changing anything:
- `pkg/build/destination.go` — `Destination`, the closed set (`dockerhub`, `ghcr`, `internal`), `registryHosts`, `ImageRepository`, `ValidateDestination`, `ErrUnknownDestination`.
- `pkg/build/config.go` — `Config`, `DefaultPushSecret` (`"buildkit-push"`), `Validate`, `ImageRepositoryFor`, `ActiveJob`, `JobLister`.
- `pkg/build/autobuild.go` — `ParseBuildConfig` (currently defaults `PushSecret` to `DefaultPushSecret` unconditionally).
- `pkg/build/dispatch.go` — `dispatcher.prepare` and `dispatcher.render` (currently use `cfg.ImageRepositoryFor` and `cfg.PushSecret`).
- `pkg/build/dispatch_test.go` and `pkg/build/autobuild_test.go` — existing Ginkgo contract surface and helpers (`renderParams()` lives in `pkg/build/manifest_test.go`).
- `pkg/build/manifest.go` — the frozen `Token*` constants and `RenderJob`/`RenderParams`.

Coding guidance (in-container paths):
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-patterns.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-error-wrapping-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-testing-guide.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-precommit.md`
- `/home/node/.claude/plugins/marketplaces/coding/docs/go-mocking-guide.md`

Do not add a project `CLAUDE.md`; the repo has none. Follow the conventions already in the package.
</context>

<requirements>
1. In `pkg/build/destination.go`, add the class-default push-secret mapping and resolver:
   ```go
   // destinationPushSecrets maps each class to its default push secret. dockerhub
   // and ghcr share DefaultPushSecret ("buildkit-push"); the in-house registry
   // needs the secret whose auths key is the nuke host, not the docker.io one.
   var destinationPushSecrets = map[Destination]string{
       DestinationDockerHub: DefaultPushSecret,
       DestinationGHCR:      DefaultPushSecret,
       DestinationInternal:  "docker",
   }

   // DefaultPushSecretFor returns the class-default push secret for a destination.
   func DefaultPushSecretFor(ctx context.Context, dest Destination) (string, error) {
       secret, ok := destinationPushSecrets[dest]
       if !ok {
           return "", errors.Wrapf(
               ctx, ErrUnknownDestination,
               "resolve push secret destination=%s (known: dockerhub, ghcr, internal)",
               dest,
           )
       }
       return secret, nil
   }
   ```
   `DefaultPushSecret` is a package constant in `config.go`, so it is usable here without an import.

2. In `pkg/build/config.go`, add the resolved-target type and resolver:
   ```go
   // ResolvedTarget is one declared destination resolved to the image repository
   // and push secret the dispatcher uses for that destination's Job and pre-flight.
   type ResolvedTarget struct {
       // Destination is the declared destination class.
       Destination Destination
       // ImageRepository is the registry-host-qualified image repository, without tag.
       ImageRepository string
       // PushSecret is the dockerconfigjson Secret name mounted at /docker-config.
       PushSecret string
   }

   // Targets resolves every declared destination to its image repository and push
   // secret. A multi-destination config with no scalar PushSecret uses each class's
   // default; a single-destination config uses its configured PushSecret (which
   // ParseBuildConfig has already defaulted from the class, or left empty for a
   // caller that deliberately probes anonymously).
   func (c Config) Targets(ctx context.Context, repo string) ([]ResolvedTarget, error) {
       if len(c.Destinations) == 0 {
           return nil, errors.Wrapf(ctx, ErrBuildNotConfigured, "dockerBuild.destinations is empty")
       }
       targets := make([]ResolvedTarget, 0, len(c.Destinations))
       for _, raw := range c.Destinations {
           dest := Destination(raw)
           imageRepo, err := ImageRepository(ctx, dest, repo)
           if err != nil {
               return nil, errors.Wrapf(
                   ctx, err, "resolve image destination=%s repo=%s", dest, repo,
               )
           }
           secret := c.PushSecret
           if secret == "" && len(c.Destinations) > 1 {
               secret, err = DefaultPushSecretFor(ctx, dest)
               if err != nil {
                   return nil, errors.Wrapf(
                       ctx, err, "resolve push secret destination=%s", dest,
                   )
               }
           }
           targets = append(targets, ResolvedTarget{
               Destination:     dest,
               ImageRepository: imageRepo,
               PushSecret:      secret,
           })
       }
       return targets, nil
   }
   ```
   Keep `ImageRepositoryFor` unchanged (other code or tests may call it). Update the `Destinations` field comments on both `Config` and `DockerBuildConfig` so they no longer say "the first is used" — every declared destination is resolved; the first is only the primary for legacy `ImageRepositoryFor`.

3. In `pkg/build/autobuild.go`, change `ParseBuildConfig` so an unset `pushSecret` defaults from the destination class when there is exactly one destination, and stays empty when there are multiple destinations:
   ```go
   pushSecret := b.PushSecret
   if pushSecret == "" && len(b.Destinations) == 1 {
       if defaultSecret, err := DefaultPushSecretFor(ctx, Destination(b.Destinations[0])); err == nil {
           pushSecret = defaultSecret
       }
   }
   ```
   Return `PushSecret: pushSecret` in the `Config`. Do NOT return an error for an unknown class here: `Config.Validate` already reports `ErrUnknownDestination`, and the dispatcher maps a validate failure to skip reason `no_build_config`. A single-destination `dockerhub` config still yields `buildkit-push`; a single-destination `internal` config now yields `docker`; a multi-destination config yields `""` (empty).

4. In `pkg/build/dispatch.go`, switch `prepare` and `render` to consume the resolved target list:
   - Replace the `cfg.ImageRepositoryFor(ctx, req.Repo)` call with `targets, err := cfg.Targets(ctx, req.Repo)`. On error, return the existing `ReasonUnknownDestination` skip (keep `manifests.LoadBuildJobManifest` not called in that case, as today).
   - Use `target := targets[0]` for this prompt (per-destination looping ships in prompt 2).
   - Change `render` to `func (d *dispatcher) render(ctx context.Context, raw []byte, req Request, cfg Config, target ResolvedTarget) (batchv1.Job, error)`. Inside, set `Image: target.ImageRepository` and `PushSecret: target.PushSecret` in `RenderParams` (instead of `imageRepo` and `cfg.PushSecret`). Do not set any destination annotation yet — that ships in prompt 2.
   - Compute `imageRef := ImageReference(target.ImageRepository, req.Tag)` and pass `target.PushSecret` to `d.credentials(...)`.

5. Add tests in `pkg/build` (package `build_test`, Ginkgo v2 / Gomega):
   - In `pkg/build/autobuild_test.go`, add a spec with the exact description:
     `It("mounts the push secret for each destination class", ...)`
     It must:
     a) parse `.maintainer.yaml` bytes `dockerBuild:\n  autoBuild: true\n  destinations: [dockerhub, internal]\n`, call `cfg.Targets(ctx, "bborbe/example")`, render a Job per target with `build.RenderJob` using a minimal manifest whose volume mounts `secretName: __PUSH_SECRET__` (reuse `renderParams()` from `manifest_test.go`, overriding `Image` and `PushSecret`), and assert the rendered volume secret is `buildkit-push` for `dockerhub` and `docker` for `internal`;
     b) parse a single-destination config with `destinations: [dockerhub]` and `pushSecret: registry-secret`, resolve its target, and assert the mounted secret is `registry-secret` (scalar override still wins).
     Use a manifest constant local to the test, for example:
     ```go
     //nolint:gosec // G101: the values are template placeholders, never credentials.
     const secretManifest = `apiVersion: batch/v1
     kind: Job
     metadata:
       name: __JOB_NAME__
       namespace: build
     spec:
       template:
         spec:
           volumes:
             - name: docker-config
               secret:
                 secretName: __PUSH_SECRET__
           containers:
             - name: build
               image: __IMAGE__:__TAG__
     `
     ```
   - In `pkg/build/autobuild_test.go`, also add specs asserting:
     - `ParseBuildConfig` with `destinations: [internal]` and no `pushSecret` yields `cfg.PushSecret == "docker"`; `[dockerhub]` yields `build.DefaultPushSecret`; `[ghcr]` yields `build.DefaultPushSecret`; explicit `pushSecret` is preserved.
     - `ParseBuildConfig` with `destinations: [dockerhub, internal]` and no `pushSecret` yields `cfg.PushSecret == ""`.
   - In `pkg/build/dispatch_test.go` (or `autobuild_test.go`), add `DescribeTable("DefaultPushSecretFor", ...)` covering `dockerhub` → `"buildkit-push"`, `ghcr` → `"buildkit-push"`, `internal` → `"docker"`, and an unknown class → error satisfying `stderrors.Is(err, build.ErrUnknownDestination)`.
   - Add a `Describe("Config.Targets", ...)` covering: two destinations with empty `PushSecret` resolve each class default and each image repository; two destinations with an explicit `PushSecret` apply that scalar override to both; a single destination with empty `PushSecret` resolves `PushSecret` empty (preserving the existing anonymous-probe test); zero destinations returns `ErrBuildNotConfigured`.

6. Do not add, remove or rename any `Token*` constant in `pkg/build/manifest.go`, and do not change the template placeholder dialect. No new placeholder token is introduced by this prompt.

7. Do not delete, rename or alter the assertions of any pre-existing Ginkgo `It` description.
</requirements>

<constraints>
- Template token set is frozen: `pkg/build/manifest.go` `Token*` constants and the placeholder dialect are unchanged; the template is rendered with the existing tokens (one `__IMAGE__`, one `__PUSH_SECRET__`).
- Destination classes stay the closed set `dockerhub`, `ghcr`, `internal`; an unknown class is a configuration fault (skip reason `no_build_config` at config validate, `unknown_destination` at target resolution).
- Existing `Config` fields and their meaning for a single-destination repo are unchanged; `Config.PushSecret` keeps its current default for single-destination repos (`dockerhub` → `buildkit-push`, `internal` → `docker`).
- A multi-destination repo with no scalar `pushSecret` keeps `Config.PushSecret` empty rather than pre-filling `buildkit-push`; each class default is resolved by `Config.Targets`.
- Each new Ginkgo `It` description equals the focus string quoted in its Acceptance Criterion (`mounts the push secret for each destination class`).
- Errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega; Counterfeiter mocks regenerate into `mocks/`.
- Existing tests pass unchanged; the `pkg/build` suite stays the contract surface.
- `README.md` is updated only if an env var, flag or endpoint changes (none does).
- Lint limits in `.golangci.yml`: funlen 80 lines / 50 statements, nestif complexity 4, golines max line length 100. Extract helpers instead of growing `prepare` or `ParseBuildConfig` past the limits.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='mounts the push secret for each destination class'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test ./pkg/...` — exits 0.
- Token count unchanged: `test "$(grep -cE '^[[:space:]]+Token[A-Za-z]+ = "__[A-Z0-9_]+__"' pkg/build/manifest.go)" = 16` — exits 0.

Before finishing, re-run the focused command and confirm `1 Passed`, and walk each requirement above against your diff.
</verification>
