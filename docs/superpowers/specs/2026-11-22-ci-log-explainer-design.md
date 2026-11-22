# CI log explainer

Date: 2026-11-22
Status: draft. No §8 review yet. `go run hack/verify-specs.go` fails this file on rule 3 until a real `Kind: spec` block is recorded below. No workflow change until that review approves.
Owning area: `.github/workflows/ci.yml`

## Problem

`.github/workflows/ci.yml` is one job, `Test & Build`, on `ubuntu-latest`. It runs `make lint`, `make test`, `make test-race`, `make test-install`, the build, and the repo gates (`./hack/coverage-check.sh`, `./hack/verify-public-boundary.sh`, `./hack/verify-doc-facts.sh`, and the rest of that file). The first failing step stops the job. The explanation is the step log.

`docs/current-state.md` names `Test & Build` as a required status check. Nothing in the workflow turns that log into a short advisory note. `.github/workflows/claude.yml` runs only when a collaborator writes `@claude`, and it can edit the repo. `.github/workflows/pr-truth-audit.md` is `workflow_dispatch`, posts at most one PR comment, and audits the diff for public-boundary and doc-fact mistakes. Neither one reads a failed CI log, and neither one exposes a field a later shell step can read.

## Non-goals

- Not a required status check, and not a change to branch protection. `Test & Build` stays the check that fails the pull request.
- The explainer does not fail, pass, or rerun `Test & Build`. A model error, a missing secret, or an empty log still exits 0.
- No pull-request comment and no issue comment. `claude.yml` and the truth audit already comment.
- No edit to a gate script, a Makefile target, or a Go package. The scripts remain the pass/fail decision.
- No `base_url` override. The job runs on GitHub-hosted `ubuntu-latest`, which cannot reach a private network, and this public workflow file must not contain a real host, a tailnet name, or a LAN address.
- No run on a green `Test & Build`, on `cancelled`, or on `skipped`.
- No new command, flag, MCP tool, config key, or state file.

## Design

Add one job, `explain`, to `.github/workflows/ci.yml`. It does not replace `test`.

```yaml
explain:
  name: Explain CI failure
  needs: test
  if: needs.test.result == 'failure'
  runs-on: ubuntu-latest
  permissions:
    actions: read
    contents: read
```

`name` must not be `Test & Build`. That string is the required check.

The job has three steps.

1. **Log.** `gh run view "$GITHUB_RUN_ID" --log-failed`, with `GH_TOKEN` set to `secrets.GITHUB_TOKEN`. Keep the last 8,000 characters. This workstation's `gh run view --help` documents `--log-failed`. The implementation's first probe is whether that command returns the finished `test` job's log while this same run is still open. If it does not, stop and switch to the fallback in Alternatives. Do not merge a job that sends an empty log to the model.

2. **Model.** `appleboy/LLM-action` pinned to commit `775201178d54d7e5c627860a5b61f347da9c65cf`, which is the `v1.4.0` tag resolved on 2026-11-22. A floating `@v1` ref is not acceptable: `hack/workflow-action-pins.py` reads `uses:` lines, and the major tag `v1` currently points at a different commit (`26e6c6aad79241353e4e0960b3d693f48f1c1bcd`). Pass `api_key` from `secrets.LLM_ACTION_API_KEY` and do not set `base_url`, so the action's own default endpoint is used. `input_prompt` is the capped log plus this instruction: name the failing gate, copy a file path that appears in the log or write `not named`, and give one sentence on the cause. Do not say the check passed. `tool_schema` is an object named `explain_ci_failure` with required string fields `gate`, `file`, and `cause`. The field name `response` is reserved by the action and is not used.

3. **Summary.** Append a job summary titled `Advisory CI log note` with those three fields and the sentence "This note does not change the Test & Build result." If `LLM_ACTION_API_KEY` is empty, skip the model step and write `Explainer skipped: LLM_ACTION_API_KEY is not set.` Fork pull requests do not receive secrets, so that line is the expected result there. If the model step errors, catch it and write `Explainer failed.` plus the action's error text, then exit 0.

The new job must pass `actionlint` and `hack/workflow-action-pins.py`. No other doc has to name it. `docs/current-state.md` mentions the required check by the name `Test & Build`, which this job does not take.

## Alternatives

1. **Post a pull-request comment.** Rejected. Two workflows already comment, and a comment on every red run is noise. The job summary is visible on the failed run and nowhere else.
2. **Tee every step in `test` to a file.** Rejected for the first version. It edits every step and can drift from the `make` lines. It is the fallback if `gh run view --log-failed` cannot read the failed job while the run is still open: one `if: failure()` step uploads that file, and `explain` downloads it.
3. **Call the model from a later step in `test`.** Rejected. GitHub does not keep a previous step's log in the workspace, and the job log is not a complete file until the job finishes.
4. **Let the model fail the workflow, or replace a gate.** Rejected. Advisory output does not override the fact plane. The scripts stay authoritative.
5. **Send the log to a private model server.** Rejected. `ubuntu-latest` cannot reach it, and the workflow file cannot name it.
6. **Reuse `claude.yml`.** Rejected. That workflow is mention-triggered, can write the repo, and does not return `gate`, `file`, and `cause` as step outputs.
7. **Pin a finished explainer action instead of `appleboy/LLM-action`.** Rejected for this version. Checked 2026-11-22. [ErenOzgu/ci-failure-explainer](https://github.com/ErenOzgu/ci-failure-explainer) is the closest: 57 offline rules, cited log lines, a job summary, and an optional model whose file names are checked against the log. The fetched repository had 5 commits and the example used a floating `@v0.1.0` tag. [Neal0326/ci-log-summarizer](https://github.com/marketplace/actions/ci-log-summarizer), [Neal0326/ci-failure-explainer](https://github.com/marketplace/actions/ai-ci-failure-explainer), [Explain CI](https://github.com/marketplace/actions/explain-ci), and [ianlintner/ai_summary_action](https://github.com/ianlintner/ai_summary_action) download the failed log and then post a pull-request comment or ask for `pull-requests: write`. [P156HAM/logslim](https://github.com/P156HAM/logslim) parses a teed test log and posts a comment, with no model. [The-DevOps-Daily/ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is a CLI that keeps an error window and calls DigitalOcean inference. The chosen caller stays the pinned `appleboy/LLM-action` commit, which already satisfies `hack/workflow-action-pins.py` and does not comment. Search also named `highk/ci-triage-lite` and `zthyhy123-prog/ci-evidence`. Those two pages were not opened, so they are not candidates.

## Research

- `.github/workflows/ci.yml` at this writing is the `test` job named `Test & Build`. The failure text is the step log. `docs/current-state.md` lists `Test & Build` and `govulncheck` as the required checks.
- `.github/workflows/claude.yml` runs `anthropics/claude-code-action` when a collaborator comment contains `@claude`. `.github/workflows/pr-truth-audit.md` is a manual Claude audit that may post one comment and may not merge.
- [appleboy/LLM-action v1.4.0](https://github.com/appleboy/LLM-action/releases/tag/v1.4.0) was published 2026-09-13. The tag resolves to commit `775201178d54d7e5c627860a5b61f347da9c65cf`. Its `action.yml` at that tag requires `api_key` and `input_prompt`. `base_url`, `model`, and `tool_schema` are optional. The README on 2026-11-22 says a `tool_schema` field becomes a step output, and a field named `response` is skipped because the action already uses that name for the raw text.
- The major tag `v1` is not that commit. `GET /repos/appleboy/LLM-action/git/ref/tags/v1` on 2026-11-22 returned `26e6c6aad79241353e4e0960b3d693f48f1c1bcd`.
- `gh run view --help` on this workstation documents `--log-failed` as "View the log for any failed steps in a run or specific job." The same page warns that log-to-step association can fall back to per-job API calls. That is why the design probes this flag before relying on it.
- GitHub's job-log API is the fallback if that probe fails: [Download job logs for a workflow job](https://docs.github.com/en/rest/actions/workflow-jobs#download-job-logs-for-a-workflow-job). The summary page is [Adding a job summary](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary).
- `hack/workflow-action-pins.py` rejects an unpinned `uses:` line. The pin above is the optimization: one pinned release commit, one call, and only after `Test & Build` has already failed. No latency or token measurement applies. The cap of 8,000 characters is a budget, not a measured optimum.
- On 2026-11-22 TinyFish search and page fetches compared purpose-built explainers with this design. The pages and the reject reasons are alternative 7. The useful technique taken from [ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is already the cap: one fetched example cut a log by 92.5% before the model call. This design caps by characters instead of adopting that CLI.

## Review
