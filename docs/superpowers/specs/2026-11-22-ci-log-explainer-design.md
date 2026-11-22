# CI log explainer

Date: 2026-11-22
Status: draft. The spec review of `dc4cc3c5` was revise, and the design below applies it. The re-review of `bf95b0c3` approves. No workflow file changes in this spec. Do not merge an explain job until the open in-progress log probe passes.
Owning area: `.github/workflows/ci.yml`

## Problem

`.github/workflows/ci.yml` has two jobs on `ubuntu-latest`. `test`, named `Test & Build`, runs `make lint`, `make test`, `make test-race`, `make test-install`, the build, and `./hack/coverage-check.sh`. `gates`, named `Independent gates`, runs the other repo gates, including `./hack/verify-public-boundary.sh` and `./hack/verify-doc-facts.sh`. The first failing step stops that job. The explanation is that job's step log.

`docs/current-state.md` names `Test & Build` and `govulncheck` as required status checks. Nothing in the workflow turns a failed job log into a short advisory note. `.github/workflows/claude.yml` runs only when a collaborator writes `@claude`, and it can edit the repo. `.github/workflows/pr-truth-audit.md` is `workflow_dispatch`, posts at most one PR comment, and audits the diff for public-boundary and doc-fact mistakes. Neither one reads a failed CI log, and neither one exposes a field a later shell step can read.

## Non-goals

- Not a required status check, and not a change to branch protection. `Test & Build` and `govulncheck` stay the checks that fail the pull request.
- The explainer does not fail, pass, or rerun `test` or `gates`. A model error, a missing secret, an empty log, or a `gh` error still exits 0.
- No pull-request comment and no issue comment. `claude.yml` and the truth audit already comment.
- No edit to an existing gate script, a Makefile target, or a Go package. The scripts remain the pass/fail decision. One new structure test, named below, is allowed.
- No `base_url` override. The job runs on GitHub-hosted `ubuntu-latest`, which cannot reach a private network, and this public workflow file must not contain a real host, a tailnet name, or a LAN address.
- No run when both `test` and `gates` succeeded. No run when the workflow was cancelled. A green `Test & Build` does not suppress the note when `Independent gates` failed.
- No new command, flag, MCP tool, config key, or state file.

## Design

Add one job, `explain`, to `.github/workflows/ci.yml`. It does not replace `test` or `gates`.

```yaml
explain:
  name: Explain CI failure
  needs: [test, gates]
  if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}
  runs-on: ubuntu-latest
  permissions:
    actions: read
    contents: read
```

`name` must not be `Test & Build` or `govulncheck`. The `if` must contain a status function (`success`, `always`, `failure`, or `cancelled`). A bare `needs.*.result` comparison is not enough: GitHub applies a default `success()` unless one of those functions is present, and a job that needs a failed job is skipped. The expression starts with `!`, so it uses `${{ }}`.

The job writes one note per failed needed job. If both failed, the job summary has two notes. A failure while preparing one note does not skip the other. The job exits 0.

1. **Log.** Set `GH_TOKEN` to `secrets.GITHUB_TOKEN` and `GH_REPO` to `${{ github.repository }}`. `GITHUB_REPOSITORY` alone does not tell `gh` which repository to use. Read the jobs with `gh run view "$GITHUB_RUN_ID" --json jobs`. For each of `Test & Build` and `Independent gates` whose conclusion is `failure`, run `gh run view "$GITHUB_RUN_ID" --job <id> --log-failed` and keep the last 8,000 characters. If `gh` fails, write the error into that job's note, skip the model for that job, and continue. If `gh` succeeds and the log is empty, the only fallback is the job-log API for that numeric job id: [Download job logs for a workflow job](https://docs.github.com/en/rest/actions/workflow-jobs#download-job-logs-for-a-workflow-job). Take the last 8,000 characters of that body. If that is also empty, write `Explainer skipped: failed job log was empty.` and skip the model for that job. Do not tee steps in `test` or `gates`, and do not upload an artifact.

   Before merge, one live run must show that `gh run view --log-failed` returns the finished failed job's log while this same workflow run is still in progress. If that probe fails, the job-log API is the only reader and the `gh run view --log-failed` call is removed. Do not merge a job that sends an empty log to the model.

2. **Model.** Once per failed job that has a non-empty log. `appleboy/LLM-action` pinned to commit `775201178d54d7e5c627860a5b61f347da9c65cf`, which is the `v1.4.0` tag resolved on 2026-11-22. A floating `@v1` ref is not acceptable: `hack/workflow-action-pins.py` reads `uses:` lines, and the major tag `v1` currently points at a different commit (`26e6c6aad79241353e4e0960b3d693f48f1c1bcd`). Pass `api_key` from `secrets.LLM_ACTION_API_KEY` and do not set `base_url`, so the action's own default endpoint is used. `input_prompt` is the capped log plus this instruction: name the failing gate, copy a file path that appears in the log or write `not named`, and give one sentence on the cause. Do not say the check passed. `tool_schema` is an object named `explain_ci_failure` with required string fields `gate`, `file`, and `cause`. The field name `response` is reserved by the action and is not used.

3. **Summary.** Append a job summary titled `Advisory CI log note`. Each note names the failed job (`Test & Build` or `Independent gates`), then `gate`, `file`, and `cause`, then `This note does not change the <job name> result.` If `LLM_ACTION_API_KEY` is empty, skip the model step and write `Explainer skipped: LLM_ACTION_API_KEY is not set.` Fork pull requests do not receive secrets, so that line is the expected result there. If the model step errors, catch it and write `Explainer failed.` plus the action's error text, then continue. The job still exits 0.

`explain` must pass `actionlint` and `hack/workflow-action-pins.py`. It must also pass a new script, `hack/ci-explainer-structure-tests.py`, run as its own step on the `gates` job. That script reads `.github/workflows/ci.yml` and fails unless all of these hold: a job key `explain` exists; its name is not `Test & Build` or `govulncheck`; `needs` lists `test` and `gates`; `if` contains a status function and both `needs.test.result` and `needs.gates.result`; a step sets `GH_REPO` to `${{ github.repository }}`, or the job checks out the repo; no step sets `base_url`; the job has no pull-request or issue comment step and does not grant `pull-requests: write` or `issues: write`. No other doc has to name the job. `docs/current-state.md` mentions the required checks by the names `Test & Build` and `govulncheck`, which this job does not take.

## Alternatives

1. **Post a pull-request comment.** Rejected. Two workflows already comment, and a comment on every red run is noise. The job summary is visible on the failed run and nowhere else.
2. **Tee every step in `test` and `gates` to a file.** Rejected. It edits every step and can drift from the `make` lines. It is not the fallback. The only fallback for an empty `gh` log is the job-log API in Design step 1.
3. **Call the model from a later step in `test`.** Rejected. GitHub does not keep a previous step's log in the workspace, and the job log is not a complete file until the job finishes. That also leaves a red `gates` job unexplained.
4. **Let the model fail the workflow, or replace a gate.** Rejected. Advisory output does not override the fact plane. The scripts stay authoritative.
5. **Send the log to a private model server.** Rejected. `ubuntu-latest` cannot reach it, and the workflow file cannot name it.
6. **Reuse `claude.yml`.** Rejected. That workflow is mention-triggered, can write the repo, and does not return `gate`, `file`, and `cause` as step outputs.
7. **Pin a finished explainer action instead of `appleboy/LLM-action`.** Rejected for this version. Checked 2026-11-22. [ErenOzgu/ci-failure-explainer](https://github.com/ErenOzgu/ci-failure-explainer) is the closest: 57 offline rules, cited log lines, a job summary, and an optional model whose file names are checked against the log. The fetched repository had 5 commits and the example used a floating `@v0.1.0` tag. [Neal0326/ci-log-summarizer](https://github.com/marketplace/actions/ci-log-summarizer), [Neal0326/ci-failure-explainer](https://github.com/marketplace/actions/ai-ci-failure-explainer), [Explain CI](https://github.com/marketplace/actions/explain-ci), and [ianlintner/ai_summary_action](https://github.com/ianlintner/ai_summary_action) download the failed log and then post a pull-request comment or ask for `pull-requests: write`. [P156HAM/logslim](https://github.com/P156HAM/logslim) parses a teed test log and posts a comment, with no model. [The-DevOps-Daily/ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is a CLI that keeps an error window and calls DigitalOcean inference. The chosen caller stays the pinned `appleboy/LLM-action` commit, which already satisfies `hack/workflow-action-pins.py` and does not comment. Search also named `highk/ci-triage-lite` and `zthyhy123-prog/ci-evidence`. Those two pages were not opened, so they are not candidates.

## Research

- At Base `340c1bc0`, re-read in this working tree on 2026-11-22, `.github/workflows/ci.yml` has two jobs. `test` / `Test & Build` is lines 15–54 and ends with `./hack/coverage-check.sh`. `gates` / `Independent gates` starts at line 56. `./hack/verify-public-boundary.sh` is line 98 and `./hack/verify-doc-facts.sh` is line 124. `docs/current-state.md` line 103 lists `Test & Build` and `govulncheck` as the required checks.
- `.github/workflows/claude.yml` runs `anthropics/claude-code-action` when a collaborator comment contains `@claude`. `.github/workflows/pr-truth-audit.md` is a manual Claude audit that may post one comment and may not merge.
- [appleboy/LLM-action v1.4.0](https://github.com/appleboy/LLM-action/releases/tag/v1.4.0) was published 2026-09-13. The tag resolves to commit `775201178d54d7e5c627860a5b61f347da9c65cf`. Its `action.yml` at that tag requires `api_key` and `input_prompt`. `base_url`, `model`, and `tool_schema` are optional. The README on 2026-11-22 says a `tool_schema` field becomes a step output, and a field named `response` is skipped because the action already uses that name for the raw text.
- The major tag `v1` is not that commit. `GET /repos/appleboy/LLM-action/git/ref/tags/v1` on 2026-11-22 returned `26e6c6aad79241353e4e0960b3d693f48f1c1bcd`.
- `gh` 2.105.0 (2026-11-17) on this workstation documents `--log-failed` as "View the log for any failed steps in a run or specific job." The same help page has two separate warnings. The first: a zip fetch may not associate jobs with their logs, and `gh` then fetches each job log via the API. The second: some lines have no step and are shown as `UNKNOWN STEP`. Neither warning is the in-progress-run probe. That probe stays a separate check in Design step 1.
- On 2026-11-22, in an empty directory, `GITHUB_ACTIONS=true` and `GITHUB_REPOSITORY=octocat/Hello-World` were set and `GH_REPO` was not. `gh run view 1 --log-failed` exited 1 with `failed to determine base repo: failed to run git: fatal: not a git repository`. The same command with `GH_REPO=octocat/Hello-World` and a dummy `GH_TOKEN` reached `https://api.github.com/repos/octocat/Hello-World/actions/runs/1` and returned HTTP 401.
- GitHub's [status check functions](https://docs.github.com/en/actions/reference/workflows-and-actions/expressions#status-check-functions) say: "A default status check of `success()` is applied unless you include one of these functions." The functions are `success`, `always`, `cancelled`, and `failure`. The same page says that to run regardless of success or failure, prefer `if: ${{ !cancelled() }}` rather than `always()`. [`jobs.<job_id>.needs`](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idneeds) says a job that needs a failed or skipped job is skipped unless its `if` uses a conditional that lets it continue. [`jobs.<job_id>.if`](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idif) says an expression that starts with `!` must use `${{ }}` because `!` is reserved in YAML.
- The job-log API is the only log fallback: [Download job logs for a workflow job](https://docs.github.com/en/rest/actions/workflow-jobs#download-job-logs-for-a-workflow-job). The summary page is [Adding a job summary](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary).
- `hack/workflow-action-pins.py` rejects an unpinned `uses:` line. The pin above is the optimization: one pinned release commit, one call per failed job, and only after `test` or `gates` has already failed. No latency or token measurement applies. The cap of 8,000 characters is a budget, not a measured optimum.
- On 2026-11-22 TinyFish search and page fetches compared purpose-built explainers with this design. The pages and the reject reasons are alternative 7. The useful technique taken from [ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is already the cap: one fetched example cut a log by 92.5% before the model call. This design caps by characters instead of adopting that CLI.

## Review

Kind: spec
Reviewer: fresh-context subagent (Grok Build)
Model: Grok, same vendor family as the author (spawn_subagent has no model selector, so Claude Opus 5.5 was not the reviewer)
Base: 340c1bc0da3a1065ed0d8ec7e77cc88735424b02
Head: dc4cc3c570405717f1df45ae364c4c33280a9ae6
Date: 2026-11-22
Verdict: revise

1. Blocker: `if: needs.test.result == 'failure'` is skipped when Test & Build fails. GitHub applies a default `success()` unless the `if` includes `success`, `always`, `failure`, or `cancelled`. Fixed: Design uses `if: ${{ !cancelled() && (needs.test.result == 'failure' || needs.gates.result == 'failure') }}`.
2. Major: the problem described one job and placed the public-boundary and doc-facts scripts inside Test & Build. At Base, those scripts are on `gates` / Independent gates, and `needs: test` never starts the note for a red gates job. Fixed: Problem names both jobs, `needs` lists `test` and `gates`, a green Test & Build does not suppress a failed gates job, and each failed job gets its own gate, file, and cause.
3. Blocker: the log step had no checkout and no `GH_REPO`. In an empty directory, `GITHUB_REPOSITORY` alone made `gh run view --log-failed` exit with `failed to determine base repo`. Fixed: the log step sets `GH_REPO` to `${{ github.repository }}`. On `gh` failure it writes the error and still exits 0.
4. Major: an empty log had two fallbacks, tee-and-upload in Alternatives and the job-log API in Research. Fixed: the only fallback is the job-log API. Tee stays rejected and is not the fallback.
5. Major: `actionlint` and `hack/workflow-action-pins.py` do not fail when the job is named Test & Build, runs on success, sets `base_url`, posts a comment, or omits `GH_REPO`. Fixed: Design adds `hack/ci-explainer-structure-tests.py` on the gates job with those checks.
6. Minor: Research treated the zip-to-per-job fallback and the `UNKNOWN STEP` lines as one warning. Fixed: Research quotes them as two warnings, and the in-progress-run probe stays its own check.

Questions:
- Does `gh run view --log-failed` return the finished job log while this same run is still in progress? Open: no live Actions run was started, and this edit does not start one.

Kind: spec
Reviewer: Grok
Model: grok-4.7
Base: dc4cc3c570405717f1df45ae364c4c33280a9ae6
Head: bf95b0c31c94ba837d6f03a791195aa533806759
Date: 2026-11-22
Verdict: approve

Questions:
- Does `gh run view --log-failed` return the finished job log while this same run is still in progress? open: no live Actions run was started, and this edit does not start one.
Note: Peer cachy-qwen35 spent 4630 prompt tokens and returned reasoning only, cut off at 900 completion tokens, with a draft verdict of approve-with-changes. Tree lines, the appleboy tag SHAs, and the GitHub status-check docs were checked before this approve.
