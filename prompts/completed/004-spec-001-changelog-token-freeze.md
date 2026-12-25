---
status: completed
spec: [001-multi-destination-builds]
summary: Added the Unreleased multi-destination changelog bullet and verified the frozen 16-token set and all focused specs with precommit passing
execution_id: github-release-watcher-multidest-exec-004-spec-001-changelog-token-freeze
dark-factory-version: v0.201.8
created: "2026-12-25T02:50:00Z"
queued: "2026-12-25T02:24:40Z"
started: "2026-12-25T02:37:29Z"
completed: "2026-12-25T02:38:44Z"
branch: dark-factory/multi-destination-builds
---

<summary>
- The project changelog records the multi-destination build feature under an Unreleased heading.
- The changelog entry sits above the newest released version section and below the frozen preamble.
- The build-job template's placeholder token set is confirmed unchanged, with no token added or removed.
- All focused multi-destination specs and the full test suite are confirmed green.
- The changelog entry uses the required `feat:` prefix on a single flat list item.
</summary>

<objective>
Close the bookkeeping for the multi-destination build change: add the Unreleased changelog bullet and verify the template token set stayed frozen across the preceding prompts.
</objective>

<context>
Read these before changing anything:
- `CHANGELOG.md` — currently starts with the preamble and then `## v0.17.1`; there is no `## Unreleased` section yet.
- `pkg/build/manifest.go` — the frozen `Token*` constant block (16 constants).
- `pkg/build/dispatch_test.go`, `pkg/build/autobuild_test.go` — the focused Ginkgo specs shipped by prompts 1-3.
- `/home/node/.claude/plugins/marketplaces/coding/docs/changelog-guide.md` — prefix, flat-list and frozen-preamble rules.
- `/home/node/.claude/plugins/marketplaces/coding/docs/definition-of-done.md`
- `docs/dod.md` — project definition of done (changelog bullet above the newest version section)

<!-- NOTE: `.git` is masked in this container (it is `/dev/null`), so do not run `git diff`/`git log` here — they fail with "not a git repository". The token-freeze check below uses a non-git comparison against the exact expected token list. Operator-side git diff evidence belongs to the spec's Verification ladder. -->
</context>

<requirements>
1. In `CHANGELOG.md`, insert a `## Unreleased` section immediately after the frozen preamble (after the Semantic Versioning line and before `## v0.17.1`). Do not move, delete or insert anything inside the preamble block above the first `##` heading. Add exactly one flat bullet with a conventional prefix that contains the literal word `multi-destination`, for example:
   ```markdown
   ## Unreleased

   - feat: honour every declared `dockerBuild` destination in multi-destination builds — one Job per destination class with its own image repository, push secret, pre-flight probe and dedupe, so a repo declaring `[dockerhub, internal]` publishes to both from one release tag
   ```
   The bullet must be a flat list item under `## Unreleased` (no `### Added` / `### Fixed` subheadings) and must start with `- feat:`.

2. Confirm the template token set in `pkg/build/manifest.go` is unchanged. Do not add, remove or rename any `Token*` constant. If an earlier prompt introduced a token, remove it. The exact expected set (16 constants) is:
   ```text
   TokenContextPath = "__CONTEXT_PATH__"
   TokenDeadlineSeconds = "__DEADLINE_SECONDS__"
   TokenDockerRegistry = "__DOCKER_REGISTRY__"
   TokenDockerfile = "__DOCKERFILE__"
   TokenDockerfilePath = "__DOCKERFILE_PATH__"
   TokenImage = "__IMAGE__"
   TokenJobName = "__JOB_NAME__"
   TokenNamespace = "__NAMESPACE__"
   TokenNodeSelector = "__NODE_SELECTOR__"
   TokenPush = "__PUSH__"
   TokenPushSecret = "__PUSH_SECRET__"
   TokenRef = "__REF__"
   TokenRepoURL = "__REPO_URL__"
   TokenServicePath = "__SERVICE_PATH__"
   TokenSourceDateEpoch = "__SOURCE_DATE_EPOCH__"
   TokenTag = "__TAG__"
   ```

3. Do not modify `README.md` (no env var, flag or endpoint changed).

4. Do not delete, rename or alter any pre-existing Ginkgo `It` description or assertion. If the full suite reveals a problem in code from prompts 1-3, fix the minimal root cause so `make precommit` passes; do not relax tests.
</requirements>

<constraints>
- Template token set is frozen: `pkg/build/manifest.go` `Token*` constants and the placeholder dialect are unchanged.
- `CHANGELOG.md` gains a bullet under `## Unreleased` naming multi-destination builds, placed directly above the highest released version section.
- `README.md` is updated only if an env var, flag or endpoint changes (none does).
- Each new Ginkgo `It` description equals the focus string quoted in its Acceptance Criterion.
- Existing tests pass unchanged; the `pkg/build` suite stays the contract surface.
- Errors are wrapped with `github.com/bborbe/errors`; tests use Ginkgo v2 / Gomega; Counterfeiter mocks regenerate into `mocks/`.
- Do NOT commit — dark-factory handles git.
</constraints>

<verification>
Run from `/workspace`:

- `ROOTDIR=/workspace make precommit` — must exit 0.
- Changelog section check: `awk '/^## /{sec=$0} /multi-destination/{print sec}' CHANGELOG.md | head -1` — prints `## Unreleased`.
- Token-freeze check (non-git; `.git` is masked):
  ```sh
  grep -oE 'Token[A-Za-z]+ = "__[A-Z0-9_]+__"' pkg/build/manifest.go | sort > /tmp/tokens.actual
  printf '%s\n' \
    'TokenContextPath = "__CONTEXT_PATH__"' \
    'TokenDeadlineSeconds = "__DEADLINE_SECONDS__"' \
    'TokenDockerRegistry = "__DOCKER_REGISTRY__"' \
    'TokenDockerfile = "__DOCKERFILE__"' \
    'TokenDockerfilePath = "__DOCKERFILE_PATH__"' \
    'TokenImage = "__IMAGE__"' \
    'TokenJobName = "__JOB_NAME__"' \
    'TokenNamespace = "__NAMESPACE__"' \
    'TokenNodeSelector = "__NODE_SELECTOR__"' \
    'TokenPush = "__PUSH__"' \
    'TokenPushSecret = "__PUSH_SECRET__"' \
    'TokenRef = "__REF__"' \
    'TokenRepoURL = "__REPO_URL__"' \
    'TokenServicePath = "__SERVICE_PATH__"' \
    'TokenSourceDateEpoch = "__SOURCE_DATE_EPOCH__"' \
    'TokenTag = "__TAG__"' | sort > /tmp/tokens.expected
  diff /tmp/tokens.expected /tmp/tokens.actual
  ```
  — exits 0.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='mounts the push secret for each destination class'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='creates one build job per declared destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='builds only the destinations whose image is absent'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='fails closed per destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='dedupes per destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='treats a pre-change job as matching any destination'` — exits 0 and prints `1 Passed`.
- `GOFLAGS=-buildvcs=false go test -v ./pkg/build/... -args -ginkgo.v -ginkgo.focus='requires every destination to be settled'` — exits 0 and prints `1 Passed`.

Before finishing, run the changelog and token checks and every focused spec above, and confirm each passes.
</verification>
