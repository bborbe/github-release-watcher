# github-release-watcher

Polls the GitHub API for repositories with something to release — a non-empty `## Unreleased` block in `CHANGELOG.md`, or releasable commits since the last tag for repos that set `changelog: from-commits` — and publishes a `CreateTaskCommand` to Kafka per affected repo so the [`github-releaser-agent`](https://github.com/bborbe/github-releaser-agent) picks each up and cuts the release autonomously.

The watcher is the **producer** half of the pipeline. It never modifies the target repo — no commit, no tag, no push. The agent owns release execution.

## Links

Dev:
https://dev.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/setloglevel/3
https://dev.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/metrics
https://dev.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/trigger

Prod:
https://prod.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/setloglevel/3
https://prod.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/metrics
https://prod.quant.benjamin-borbe.de/admin/maintainer-watcher-github-release/trigger

## How It Works

On each poll cycle:

1. **List repos** under `OWNER` (non-archived; forks are INCLUDED — see `ForkFilter` below for the fork trust gate).
2. For each repo in scope (filtered against `REPO_ALLOWLIST`):
   - Fetch master HEAD SHA.
   - Fetch `CHANGELOG.md`; parse `## Unreleased` bullet count + first-section flag + latest version header.
   - Fetch `.maintainer.yaml` to read `release.autoRelease`, `release.allowFork` and `changelog`; the watcher proceeds only when `autoRelease` is `true` (trust gate — repos without the file are skipped).
3. **Apply filter chain** (skip if ANY votes skip):
   - `RepoAllowlistFilter` — host-qualified scope filter
   - `EmptyUnreleasedFilter` — skip repos whose `## Unreleased` has zero bullets. Does not apply to from-commits repos (see [Commit-Range Trigger](#commit-range-trigger)); a repo with neither the heading nor the opt-in is skipped here, because the releaser cannot release it
   - `AutoReleaseFilter` — gate; passes only when `.maintainer.yaml: release.autoRelease: true`, skips every other shape (file absent, key absent, false)
   - `ForkFilter` — gate; non-forks always pass; a fork passes only when `.maintainer.yaml: release.allowFork: true`, otherwise skipped with reason `fork` (logged with the repo name — a fork stuck here without `allowFork` set is debuggable from logs alone)
   - `SHAUnchangedFilter` — skip if cursor already records this master HEAD (cursor-aware, composed per-cycle)
4. **Read the commit range** of a from-commits repo that passed the chain; skip it unless the range has a releasable commit.
5. **Publish** `CreateTaskCommand` per non-skipped repo.
6. **Save cursor** at `/data/cursor.json` (per-repo `LastSeenMasterSHA`, atomic temp+rename).

Cycle abort (no cursor save) on GitHub 5xx, rate limit, or `ListRepos` failure — next cycle resumes from the same cursor.

## Commit-Range Trigger

A repo is judged on its commits instead of its `## Unreleased` bullets when both hold:

- `.maintainer.yaml` has `changelog: from-commits`
- `CHANGELOG.md` has no literal `## Unreleased` heading (case-insensitive). While the heading exists, the bullets decide. Other headings such as `## License` or `## WIP` do not count, which is the rule the releaser uses.

The range is the highest `vX.Y.Z` tag to master HEAD. A commit is releasable when it is not a merge, its subject starts with `feat:`, `fix:`, `perf:` or `revert:` (optional scope and `!`), and it has no `Changelog: skip` trailer. These rules are ported from `github-releaser-agent` (`pkg/githubcommits`) and must stay in step with it; see `pkg/commitrange.go`.

An emitted task logs the repo and `range=<from-SHA>..<to-SHA>`. Otherwise the repo is skipped with one of these reasons:

| Reason | Meaning |
|---|---|
| `no_releasable_commits` | Nothing to release. Recorded in the cursor, so an unchanged HEAD is not compared again |
| `range_unresolvable` | GitHub cannot resolve the range, e.g. after a force-push |
| `range_truncated` | More commits than one compare response holds (250); the releaser would write an incomplete section |
| `range_no_tag` | No `vX.Y.Z` tag yet. The releaser cannot compare without one; a `## Unreleased` section gets the first release out |
| `range_error` | Any other GitHub API failure |
| `changelog_missing` | No `CHANGELOG.md`; the releaser fails without it |

All reasons except `no_releasable_commits` are faults: each logs an error line with the repo, reason and range, leaves the other repos alone, and is retried on every poll. A rate limit aborts the whole cycle, as everywhere else.

`/trigger`, `force` and webhook-scoped checks run the same code. A webhook push that touches neither `CHANGELOG.md` nor `.maintainer.yaml` is still dropped by the webhook handler, so a normal merge in a from-commits repo is picked up by the next poll.

## Task Contract

Per the agent task-file contract — every emitted `CreateTaskCommand` carries this frontmatter shape:

```yaml
task_type: github-release
assignee: github-releaser-agent
phase: planning
status: in_progress
stage: dev|prod
task_identifier: <UUID5(owner, repo, head_sha)>
title: Release <owner>-<repo> <sha[:7]>
repo: owner/name
clone_url: git@github.com:owner/name.git
ref: <full HEAD SHA>
current_version: vX.Y.Z   # or v0.0.0 if no prior release
```

The `title` field uses a **dash** between owner+repo (not slash) — the controller's CreateCommand validator rejects `/` in titles.

Body is an operator-readable header only (title + version + HEAD + changelog URL + repo link). The downstream agent clones the repo at `ref` and reads CHANGELOG itself — never parses the body.

## Environment Variables

| Variable | Required | Default | Description |
|---|---|---|---|
| `OWNER` | yes | — | GitHub owner / org to scan (e.g. `bborbe`) |
| `KAFKA_BROKERS` | yes | — | Comma-separated Kafka broker list |
| `STAGE` | yes | — | Deployment stage (`dev` or `prod`) |
| `APP_ID` | no | — | GitHub App ID (set all three of `APP_ID` + `INSTALLATION_ID` + `PEM_KEY` for App auth) |
| `INSTALLATION_ID` | no | — | GitHub App Installation ID |
| `PEM_KEY` | no | — | GitHub App private key (PEM content from k8s Secret envFrom — see `teamvault-conventions.md`) |
| `GH_TOKEN` | no | — | Legacy PAT fallback when App credentials are absent |
| `LISTEN` | no | `:9090` | HTTP listen address (`/healthz`, `/readiness`, `/metrics`) |
| `POLL_INTERVAL` | no | `10m` | Poll interval (Go duration string) |
| `RESULT_WAIT_TIMEOUT` | no | `30s` | How long one poll cycle waits for the create-task results of the commands it published before leaving the repo pending for the next cycle |
| `TARGET_VAULT` | no | — | Vault slug stamped on every CreateTaskCommand (matched verbatim against the controller's `VAULT_NAME`); empty leaves it unset so the controller's legacy default-vault fallback applies |
| `REPO_ALLOWLIST` | no | — | Comma-separated host-qualified repo allowlist (`host/owner/repo`); empty = allow-all within `OWNER` |
| `CURSOR_PATH` | no | `/data/cursor.json` | Cursor persistence path (PVC mount) |
| `SENTRY_DSN` | no | — | Sentry DSN for error tracking |
| `SENTRY_PROXY` | no | — | HTTP proxy URL for Sentry transport |

### `REPO_ALLOWLIST` syntax

Entries are comma-separated. A leading `!` marks an exclusion. A target is allowed iff `(includes is empty OR any include matches) AND (no exclude matches)`; excludes always override includes.

| Entry shape | Example | Meaning |
|---|---|---|
| Literal include | `github.com/bborbe/maintainer` | Allow exactly this repo |
| Wildcard include | `github.com/bborbe/*` | Allow every repo under this owner |
| Literal exclude | `!github.com/bborbe/go-skeleton` | Reject exactly this repo (overrides any matching include) |
| Wildcard exclude | `!github.com/bborbe/*` | Reject every repo under this owner |

An allowlist consisting of only exclude entries is treated as allow-all-except: every target passes the include gate, and only the exclude gate filters. Example: `REPO_ALLOWLIST=!github.com/bborbe/go-skeleton` rejects go-skeleton and allows every other repo (including all other bborbe repos). To allow every bborbe repo except go-skeleton, write `github.com/bborbe/*,!github.com/bborbe/go-skeleton`.

## HTTP Endpoints

| Path | Method | Purpose |
|---|---|---|
| `/healthz` | GET | Liveness probe (always returns 200 OK) |
| `/readiness` | GET | Readiness probe (always returns 200 OK) |
| `/metrics` | GET | Prometheus metrics |

No `/check` or `/trigger` endpoint — release work is one-task-per-repo-per-master-SHA; operator-triggered single-repo runs go through `cmd/run-once` instead (see below).

## Metrics

| Metric | Cardinality | Purpose |
|---|---|---|
| `github_release_watcher_poll_cycle_total{result}` | `result=success\|github_error\|rate_limited` | Poll health |
| `github_release_watcher_published_total{status}` | `status=create\|skipped\|error` | Per-cycle task emission |
| `github_release_watcher_repos_scanned_total` | none | Sanity check on scope filter |
| `github_release_watcher_filter_skipped_total{reason}` | `reason=empty_unreleased\|auto_release\|sha_unchanged\|scope\|fork`, plus the [commit-range reasons](#commit-range-trigger) | Filter chain visibility |

## Development

```bash
make test          # run unit tests
make generate      # regenerate counterfeiter mocks
make precommit     # format + lint + test + security checks
```

## Rung-1 Smoke Test (`cmd/run-once`)

Single Poll cycle against real dev Kafka, then exits. Use to verify the watcher↔controller↔vault chain without deploying.

```bash
cd cmd/run-once
make run-once REPO_ALLOWLIST=github.com/bborbe/<repo>
```

Authenticates via `gh auth token` (PAT mode); cursor at `/tmp/cursor.json`; defaults to the same dev Kafka brokers as the deployed StatefulSet. See `docs/verifying-specs.md` for the full rung-1/2/3 evidence procedure.

## Cursor Mechanism

The cursor at `/data/cursor.json` is a per-repo map:

```json
{
  "repos": {
    "bborbe/disk-status": {"last_seen_master_sha": "6893c206..."},
    "bborbe/lib-foo":     {"last_seen_master_sha": "deadbeef..."}
  }
}
```

`SHAUnchangedFilter` consults this on each poll — only emits a task when a repo's HEAD has advanced since the last successful publish. Re-publish at the same SHA is suppressed at the filter layer; deterministic UUID5 (`owner`, `repo`, `head_sha`) at the controller layer provides a second defence (controller dedup makes re-emit a no-op).

Atomic write: temp file + rename. Corrupt cursor refuses startup — see `pkg/cursor.go`.

## Relationship to github-releaser-agent

The watcher publishes `CreateTaskCommand` events on `agent-task-v1-request`. The controller materialises each into a vault task file at `<vault>/24 Tasks/Release <owner>-<repo> <sha[:7]>.md` with `assignee: github-releaser-agent`. Tasks at `phase: planning, status: in_progress` get picked up by the agent's Pattern B Job, which classifies the bump (patch/minor/major), rewrites the CHANGELOG, commits, tags, pushes — handling branch protection via PR + auto-merge fallback.

The [`github-releaser-agent`](https://github.com/bborbe/github-releaser-agent) is
live and consumes these tasks. The slash-command `/github-release-repo` performs
the same release manually when a human wants to drive it.

## License

BSD 2-Clause License. See [LICENSE](LICENSE).
