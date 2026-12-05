# Release: reuse a passing dry run's Test Gate on the tag push

## Problem

The `Release` workflow (`.github/workflows/release.yml`) runs the same `Test Gate` job three
times for one release commit:

1. in PR CI (`ci.yml`) and on the push to `main`,
2. in the required pre-tag dry run (`workflow_dispatch`, `dry_run=true`, on `main` at the
   release-prep merge SHA; step 2 of the publish path in the workflow's header comment),
3. again on the tag push, on the same commit.

When the operator tags the dry-run SHA, as the publish path says, run 3 checks a tree that run 2
already checked. Nothing enforces that: `validate-version` only requires the tag commit to be
reachable from `main`. v0.29.0 is a counterexample: its dry run (45780591862) ran on `13aad0ca`
and the tag is on the next commit, `ab2adcc5` (#684). Under this design such a tag finds no
qualifying run and runs Test Gate in full. Only two Test Gate steps read anything that changes when the tag appears:

- `hack/verify-doc-facts.sh` reads `git tag --list 'v*'` (CHANGELOG coverage of every tag,
  `verify-release-claims.sh`'s two-tag window);
- `hack/verify-repo-truth.sh` queries published GitHub Releases over the network.

Measured from the GitHub API job timings (per-job `started_at`/`completed_at`):

| Release | Test Gate on the tag run | Tag push to release done |
|---|---|---|
| v0.27.1 (run 44690789229) | 5m48s | 2h32m (approval wait ~2h23m) |
| v0.28.0 (run 44750665236) | 5m16s | 39m |
| v0.29.0 (run 45796600207) | 5m22s | 50m |
| v0.30.0 (run 47248202556) | 6m33s | 12m57s |

With the approval wait at 3m45s on v0.30.0, Test Gate is now half of the tag run (6m33s of
12m57s). `Security Scan` (23s) and `Validate Version` (9s) run in parallel with it and are not
the critical path. The v0.30.0 dry run on the same SHA (run 47246680504) passed its Test Gate in
6m43s, 11 minutes before the tag was pushed.

## Non-goals

- Not changing PR CI (`ci.yml`), the dry run, `Security Scan`, `Validate Version`, the `release`
  environment approval, GoReleaser, or `Verify Release Assets`.
- Not skipping anything on `workflow_dispatch` with `dry_run=false` (manual publish on a tag ref).
  That path stays a full run.
- Not making Test Gate itself faster (sharding is a separate change).
- Not trusting runs of other workflows (`ci.yml`) or other commits. Only a dry run of this same
  workflow on this same SHA counts.

## Design

### 1. A lookup job: `dry-run-evidence`

New job, `name: Find a Passing Dry Run`, only on `push` of a tag
(`if: github.event_name == 'push'`), `permissions: actions: read, contents: read`,
`timeout-minutes: 5`. It runs a new script, `hack/release-dry-run-reuse.sh`, and exposes its
result as job outputs `reuse` (`true` or `false`) and `run_id`.

The script is network-only (`gh api`, `GH_TOKEN` from `secrets.GITHUB_TOKEN`) and decides
`reuse=true` only when one run satisfies every condition:

- it is a run of this workflow file (`.github/workflows/release.yml`) in this repository,
  listed by `GET /repos/{repo}/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=<GITHUB_SHA>&status=completed`;
- `head_sha` equals `GITHUB_SHA` exactly (the API filter is re-checked in the script);
- `head_branch` is `main` (a dispatch on another branch at the same SHA does not count);
- `conclusion` is `success`;
- among its jobs (`GET .../actions/runs/{id}/jobs`, latest attempt), the job named `Test Gate`
  and the job named `Cross-platform Release Dry Run` both have `conclusion: success`. The second
  proves the run was a dry run (`dry_run=true`) and not a skipped-everything dispatch.

The newest qualifying run wins. Any API error, malformed response, or missing field prints
`reuse=false` with a reason and exits 0: the lookup can only lose time, never weaken the gate.
A repository variable kill switch forces `reuse=false` without a code change. The lookup step
passes it to the script as `env: AXIS_RELEASE_REUSE_DRY_RUN: ${{ vars.AXIS_RELEASE_REUSE_DRY_RUN }}`,
and the script is the only decision point: when the value is `off` it prints `reuse=false` before
any API call. No job `if:` reads the variable.

When it falls back, the script writes the reason (`no dry run on <sha>`, `Test Gate not
successful in run <id>`, `API error`, `disabled`) to the step summary, so an operator sees why
Test Gate ran in full.

The dry run's age is deliberately not bounded. Test Gate's inputs are the commit, `go.mod`/`go.sum`
(checked by `go mod verify`), and tools at pinned versions; the only time- or state-dependent
steps are the two re-run in step 3 (tags and published releases). A newly published vulnerability
is the job of `Security Scan`, which still runs on every tag push.

### 2. Test Gate becomes conditional

`test` gains `needs: dry-run-evidence` and
`if: ${{ !cancelled() && (github.event_name != 'push' || needs.dry-run-evidence.outputs.reuse != 'true') }}`.
`!cancelled()` is needed because a job whose `needs` was skipped (on `workflow_dispatch` the lookup
job is skipped) is otherwise skipped too. If the lookup job fails outright, `reuse` is empty and
Test Gate runs.

### 3. The tag-dependent checks always run on a tag push

New job, `name: Tag Checkout Gates`, on `push` only, `needs` nothing, `contents: read`: checkout
with `fetch-depth: 0`, set up Go, install ripgrep, run `./hack/verify-repo-truth.sh` (with
`GITHUB_TOKEN`) and `./hack/verify-doc-facts.sh`. These are the two Test Gate steps that read tags
or published-release state; they run whether or not Test Gate is reused, so the release-claims
and CHANGELOG-coverage checks still see the new tag (`verify-doc-facts.sh` takes ~15s locally).
They also stay in Test Gate, so a full run is unchanged.

### 4. Publish waits on the right combination

`release` (Publish Release) keeps its `environment: release` approval. Its `needs` becomes
`[dry-run-evidence, test, tag-gates, validate-version, security]` and its `if` becomes:

```yaml
if: >-
  !cancelled() &&
  (github.event_name == 'push' || (github.event_name == 'workflow_dispatch' && inputs.dry_run == 'false')) &&
  needs.validate-version.result == 'success' &&
  needs.security.result == 'success' &&
  (needs.test.result == 'success' ||
   (github.event_name == 'push' && needs.test.result == 'skipped' && needs.dry-run-evidence.outputs.reuse == 'true')) &&
  (github.event_name != 'push' || needs.tag-gates.result == 'success')
```

`dry-run` (Cross-platform Release Dry Run) gets an explicit
`if: ${{ !cancelled() && github.event_name == 'workflow_dispatch' && inputs.dry_run == 'true' && needs.test.result == 'success' && needs.validate-version.result == 'success' && needs.security.result == 'success' }}`
so the skipped lookup job upstream of Test Gate cannot skip it.

### 5. Operator-visible trace

When Test Gate is reused, the lookup job writes a step summary naming the dry run it trusted
(run id and URL), and Publish Release's log shows `needs.test.result == skipped`. The workflow's
header comment and `docs/runbooks/workflows-and-grok-gate.md` say that a tag push reuses the
dry run's Test Gate, which run it trusts, that the tag must be on the exact dry-run SHA for the
reuse to apply (any other commit runs Test Gate in full), and how to force a full run (set the
variable to `off`, or dispatch `dry_run=false` on the tag).

Cost when nothing is reused: Test Gate now waits for the lookup job (one runner start plus two
API calls, expected well under a minute). The first release after this change records that
job's duration.

### Tests

`hack/release-dry-run-reuse-tests.sh` drives the script with fixture JSON through
`AXIS_REUSE_RUNS_FILE` and `AXIS_REUSE_JOBS_DIR` (no network), in the style of
`hack/verify-release-claims-tests.sh`. Each case asserts the printed `reuse=` line:

1. one successful main dispatch on the SHA with both jobs successful: `true`;
2. the same run but `Cross-platform Release Dry Run` skipped: `false`;
3. `Test Gate` failed: `false`;
4. `head_branch` is not `main`: `false`;
5. `head_sha` differs from the target (filter not trusted): `false`;
6. `conclusion` is `failure` or `cancelled`: `false`;
7. no runs: `false`;
8. malformed JSON or API error (missing file): `false`, exit 0;
9. two runs, newer fails and older passes: `true` with the older run's id;
10. kill switch `AXIS_RELEASE_REUSE_DRY_RUN=off`: `false`.

`actionlint` accepts a wrongly wired gate (an inverted `test` condition, or a `release` that
accepts any skipped Test Gate both pass it), so a second, static test,
`hack/verify-release-gating.go` (`go run`, `//go:build ignore`, parsing with `gopkg.in/yaml.v3`, already a
direct dependency; PyYAML is not installed on every contributor machine), parses `.github/workflows/release.yml`
and asserts:

- (a) `test.needs` contains `dry-run-evidence`, and `test.if` is the string in Design 2;
- (b) `release.needs` is exactly `[dry-run-evidence, test, tag-gates, validate-version, security]`,
  and `release.if` contains the clause
  `needs.test.result == 'skipped' && needs.dry-run-evidence.outputs.reuse == 'true'` and the
  `tag-gates` clause;
- (c) `dry-run.if` requires `needs.test.result == 'success'`;
- (d) `tag-gates` runs `./hack/verify-repo-truth.sh` with `GITHUB_TOKEN` set and
  `./hack/verify-doc-facts.sh`, only on `push`;
- (e) `dry-run-evidence` runs only on `push`, has `actions: read`, and maps
  `vars.AXIS_RELEASE_REUSE_DRY_RUN` into the script's env;
- (f) a truth table for `release.if`: it evaluates the condition (a small evaluator over the
  operators the expression uses) for every combination of event (`push`, dispatch false,
  dispatch true), `test.result` (success, skipped, failure), `reuse` (true, false, empty) and
  `tag-gates.result` (success, failure, skipped), with `validate-version` and `security`
  successful, and asserts publish happens exactly when Test Gate succeeded, or on a push when it
  was skipped with `reuse == 'true'`; and, on a push, only when `tag-gates` succeeded.

Both tests run in `ci.yml` and `hack/ci-preflight.sh`. The end-to-end proof is the
next release: its tag run must show Test Gate skipped, Tag Checkout Gates green, and Publish
Release waiting for approval; a tag with no dry run must still run Test Gate.

## Alternatives

- **Do nothing.** About 6.5 minutes per release, half the tag run now that approval is quick.
- **Skip Test Gate on every tag push** (trust that a dry run happened). Rejected: nothing would
  enforce the dry run, and a tag on an untested SHA would publish.
- **Reuse `ci.yml`'s push-to-main run instead of the dry run.** Rejected: a different workflow
  file whose job set and step list are maintained separately from Test Gate, so its "passed"
  is not the same claim; the publish path already requires the dry run.
- **Move the publish into the dry run** (`dry_run=false` dispatch on the tag only). Rejected:
  that changes the documented publish path and the tag-push trigger.
- **Cache test results** (`go test` cache via `actions/cache`). Helps all runs, but the race and
  install tests still rebuild; it is complementary, not a replacement.

## Research

- GitHub Actions: a job whose dependency is skipped is skipped unless its `if` uses a status
  function such as `!cancelled()` or `always()`
  ([Using conditions to control job execution](https://docs.github.com/en/actions/writing-workflows/choosing-what-your-workflow-does/using-conditions-to-control-job-execution),
  [Using jobs: defining prerequisite jobs](https://docs.github.com/en/actions/writing-workflows/choosing-what-your-workflow-does/using-jobs-in-a-workflow#defining-prerequisite-jobs)).
- The workflow-runs API filters by `event`, `head_sha` and `status` and returns `head_branch` and
  `conclusion`; the jobs API returns each job's `name` and `conclusion`
  ([List workflow runs for a workflow](https://docs.github.com/en/rest/actions/workflow-runs#list-workflow-runs-for-a-workflow),
  [List jobs for a workflow run](https://docs.github.com/en/rest/actions/workflow-jobs#list-jobs-for-a-workflow-run)).
  The `actions: read` permission covers both.
- "Build once, promote the same artifact" is the standard continuous-delivery rule (Humble and
  Farley, *Continuous Delivery*, ch. 5, "Only Build Your Binaries Once"). Here it applies to the
  verification of one commit rather than to a binary: GoReleaser still builds on the tag.
- Optimization chosen: skip a redundant 5m16s–6m43s job on a gate whose other inputs (tags,
  published releases) are re-checked. Measurement above; the expected tag-run time with a quick
  approval is about 6.5 minutes instead of 13.

## Review

Kind: spec
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose)
Model: Claude Opus 5.5 (same family as the author; a fresh session, not cross-family)
Base: b591d98675ce4e3f7e640a536341b0a0a774a4a5
Head: 7a31cc2b
Date: 2026-12-03
Verdict: approve-with-changes

1. Major: no listed test failed when the workflow gating was wired wrong; actionlint v1.7.12 accepted an inverted `test` condition and a `release` that took any skipped Test Gate (reviewer ran it, rc=0). Fixed in 14522311dcf1a6565006e2237a92c965ce02c285: a static gating test over release.yml with assertions (a)-(f), including a truth table for `release.if`; the parser moved to Go and yaml.v3 in the next spec commit because PyYAML is not installed on every contributor machine.

2. Minor: the Problem said the tag must point at the dry-run SHA, but validate-version only checks main ancestry, and v0.29.0 (ab2adcc5) was tagged one commit after its dry run (13aad0ca). Fixed in 14522311dcf1a6565006e2237a92c965ce02c285: Problem reworded with v0.29.0 as the counterexample; §5 tells operators to tag the exact dry-run SHA; the fallback reason goes to the step summary.

3. Minor: the kill switch was a repository variable in the design but an env var in test 10, with no mapping. Fixed in 14522311dcf1a6565006e2237a92c965ce02c285: the lookup step maps `vars.AXIS_RELEASE_REUSE_DRY_RUN` into the script's env, the script is the only decision point, and gating check (e) asserts the mapping.

Questions:

- Should reuse be bounded by the dry run's age? verified: decided no and recorded in Design 1; the only time- or state-dependent Test Gate steps (verify-doc-facts.sh, verify-repo-truth.sh) are re-run on the tag by Tag Checkout Gates, and Security Scan still runs on every tag.

- Does Test Gate waiting on the lookup job delay a full run? open: needs a real tag run; §5 now says the first release records the lookup job's duration.

- Does "Re-run failed jobs" keep the lookup outputs and the skipped Test Gate? open: needs a real failed tag run; not probed because re-running would require a publish-capable run.

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), review 1 of 2
Model: Claude Opus 5.5 (same family as the author; a fresh session, not cross-family)
Base: b591d98675ce4e3f7e640a536341b0a0a774a4a5
Head: 9b8e791083091d48d28a19639547e4db77287ea0
Date: 2026-12-03
Verdict: approve-with-changes

1. Major: the gating truth table held validate-version and security at success, so removing either clause from `release.if` (or the security clause from `dry-run.if`) still passed; reviewer mutants rc=0. Fixed in 653638ab657c85f5140a623ae69a3e5ea9611854: the release table varies every need (lookup, test, reuse, tag-gates, validate-version, security) and a new table covers `dry-run.if`; the reviewer's mutants are now caught.

2. Minor: the evaluator did not model GitHub's implicit success(), so dropping `!cancelled()` from `release.if` or `dry-run.if` passed although it would skip publish on the reuse path and the dry run on every dispatch. Fixed in 653638ab657c85f5140a623ae69a3e5ea9611854: a condition with no status function is false unless every upstream job succeeded; both mutants are caught.

3. Minor: the reuse-script tests never isolated the Test Gate conclusion check or the event check. Fixed in 653638ab657c85f5140a623ae69a3e5ea9611854: cases for dry-run job success with Test Gate failed, skipped and absent, and for a push-event run; the reviewer's three script mutants are caught.

Questions:

- Does "Re-run failed jobs" keep the lookup outputs, and does filter=latest include jobs carried over from an earlier attempt? open: needs a real re-run of a release run; if the jobs list omits carried-over jobs the result is a safe reuse=false.

- What happens if the lookup job times out? verified: each gh api call is now bounded by `timeout 60` (653638ab657c85f5140a623ae69a3e5ea9611854), well inside the job's 5 minutes; a failed lookup job leaves reuse empty and the gating table covers lookup=failure (Test Gate runs; publish needs its success).

- Does GITHUB_TOKEN with actions: read reach the runs and jobs endpoints? open: needs a live tag run; a refusal falls back to reuse=false with reason "API error listing dry runs".

Kind: diff
Reviewer: fresh-context subagent (Claude Code Agent tool, general-purpose), review 2 of 2, security and trust focus
Model: Claude Sonnet 5.5 (same family as the author; a fresh session, not cross-family)
Base: b591d98675ce4e3f7e640a536341b0a0a774a4a5
Head: 9b8e791083091d48d28a19639547e4db77287ea0
Date: 2026-12-03
Verdict: approve

Questions:

- Does the Go test suite read git tags, so that a tag-time difference could escape a skipped Test Gate? verified: the only generic git helpers in tests (internal/agent/p1_test.go mustRunGit, internal/execution/guarded_test.go runCmd) run in t.TempDir() repositories; no test reads the checkout's tags or GITHUB_REF.

- Does "Re-run failed jobs" on a tag run keep the lookup output and the skipped Test Gate? open: same as review 1; needs a real re-run.

- Does filter=latest behave as assumed after a dry run's "re-run failed jobs"? open: same as review 1; the failure mode is a safe reuse=false.
