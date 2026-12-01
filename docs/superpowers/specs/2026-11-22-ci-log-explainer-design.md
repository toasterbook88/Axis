# CI log explainer

Date: 2026-11-22
Status: draft. The re-review of `bf95b0c3` approves a design whose log reader does not work, so that approval does not carry over. Four changes since then, all in Design, are unreviewed: (1) the reader is the job-log API with `gh api --allow-escape-sequences`, because `gh run view --log-failed` refuses any run still in progress and this job always runs inside one; (2) the model step carries `continue-on-error: true` and is gated on a job-level `env` mapping, because the action's `api_key` is required and a step `if:` cannot read `secrets`; (3) the structure test also registers in `hack/ci-preflight.sh` and scans textually; (4) the two-notes requirement is met by two leg pipelines with distinct step ids and one `always()` summary step, not by a matrix (alternative 9). No workflow file changes in this spec. A fresh spec review is required before code starts.
Owning area: `.github/workflows/ci.yml`

## Problem

`.github/workflows/ci.yml` has two jobs on `ubuntu-latest`. `test`, named `Test & Build`, runs `make lint`, `make test`, `make test-race`, `make test-install`, the build, and `./hack/coverage-check.sh`. `gates`, named `Independent gates`, runs the other repo gates, including `./hack/verify-public-boundary.sh` and `./hack/verify-doc-facts.sh`. The first failing step stops that job. The explanation is that job's step log.

`docs/current-state.md` names `Test & Build` and `govulncheck` as required status checks. Nothing in the workflow turns a failed job log into a short advisory note. `.github/workflows/claude.yml` runs only when a collaborator writes `@claude`, and it can edit the repo. `.github/workflows/pr-truth-audit.md` is `workflow_dispatch`, posts at most one PR comment, and audits the diff for public-boundary and doc-fact mistakes. Neither one reads a failed CI log, and neither one exposes a field a later shell step can read.

## Non-goals

- Not a required status check, and not a change to branch protection. `Test & Build` and `govulncheck` stay the checks that fail the pull request.
- The explainer does not fail, pass, or rerun `test` or `gates`. A model error, a missing secret, an empty log, or a `gh` error still exits 0.
- No pull-request comment and no issue comment. `claude.yml` and the truth audit already comment.
- No edit to an existing gate script, a Makefile target, or a Go package. The scripts remain the pass/fail decision. Two new files are allowed: the structure test named below, and one `run` line for it in `hack/ci-preflight.sh`. The scripts inside `test` and `gates` that decide pass/fail are not touched.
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

**How two notes come out of one job, when only one needed job failed.** There is no `strategy.matrix`: matrix legs are separate *jobs*, each with its own job summary, so a matrix would produce two summaries ("the job summary has two notes" would be false) and would also run a leg for a job that succeeded unless each leg were filtered. The job is instead two parallel leg pipelines with distinct step ids, plus one shared summary step:

| step id | scope | `if:` |
|---|---|---|
| `log_test`, `model_test` | `Test & Build` | `needs.test.result == 'failure'` |
| `log_gates`, `model_gates` | `Independent gates` | `needs.gates.result == 'failure'` |
| `summary` | both | `always()` |

Each `log_<leg>` step resolves that job's `databaseId` from `gh run view --json jobs`, fetches its log, and writes two step outputs: `note` (the capped log path under `$RUNNER_TEMP`) and `nonempty` (`true`/`false`). Each `model_<leg>` step's `if:` is `needs.<job>.result == 'failure' && steps.log_<leg>.outputs.nonempty == 'true' && env.LLM_ACTION_API_KEY != ''`. Step outputs and `needs` are both available in a step `if:` (context-availability table), which is what makes this legible without a matrix. `hashFiles` is not usable for the empty-log test because it only searches `GITHUB_WORKSPACE` and the log lives in `$RUNNER_TEMP`.

The single `summary` step runs `if: always()` and appends each leg's note in fixed order (`Test & Build` then `Independent gates`), testing `[ -f "$RUNNER_TEMP/<leg>-note.md" ]` in shell rather than in an expression, so one leg's absence or failure cannot suppress the other. This is what makes "a failure while preparing one note does not skip the other" true by construction instead of by hope.

1. **Log.** Set `GH_TOKEN` to `secrets.GITHUB_TOKEN` and `GH_REPO` to `${{ github.repository }}`. `GITHUB_REPOSITORY` alone does not tell `gh` which repository to use. Read the jobs with `gh run view "$GITHUB_RUN_ID" --json jobs`, which works on an in-progress run (probed 2026-12-01). For each of `Test & Build` and `Independent gates` whose `conclusion` is `failure`, read that job's log from the job-log API by its numeric `databaseId`: [Download job logs for a workflow job](https://docs.github.com/en/rest/actions/workflow-jobs#download-job-logs-for-a-workflow-job). `gh api` refuses a log containing terminal escapes and exits 1 with empty stdout unless `--allow-escape-sequences` is passed, so the call is `gh api --allow-escape-sequences "repos/$GITHUB_REPOSITORY/actions/jobs/<databaseId>/logs"`; without that flag every log reads as empty. Keep the last 8,000 characters. If the call fails, write the error into that job's note, skip the model for that job, and continue. If the body is empty, write `Explainer skipped: failed job log was empty.` and skip the model for that job. Do not tee steps in `test` or `gates`, and do not upload an artifact.

   **`gh run view --log-failed` is not the reader.** The probe this spec previously gated on was run on 2026-12-01 and fails: `gh run view <run> --job <id> --log-failed` exits 1 with `run <id> is still in progress; logs will be available when it is complete` for a job whose own conclusion is `failure`, while its run is in progress (evidence in Research). The explain job runs inside that same run, so that reader can never work here; it is removed rather than kept as a first choice.

2. **Model.** Once per failed job that has a non-empty log. `appleboy/LLM-action` pinned to commit `775201178d54d7e5c627860a5b61f347da9c65cf`, which is the `v1.4.0` tag resolved on 2026-11-22. A floating `@v1` ref is not acceptable: `hack/workflow-action-pins.py` reads `uses:` lines, and the major tag `v1` currently points at a different commit (`26e6c6aad79241353e4e0960b3d693f48f1c1bcd`). Pass `api_key` from `secrets.LLM_ACTION_API_KEY` and do not set `base_url`, so the action's own default endpoint is used. `input_prompt` is the capped log plus this instruction: name the failing gate, copy a file path that appears in the log or write `not named`, and give one sentence on the cause. Do not say the check passed. `tool_schema` is an object named `explain_ci_failure` with required string fields `gate`, `file`, and `cause`. The field name `response` is reserved by the action and is not used.

   **The steps must not be able to fail the job, and skipping them must be a job-level decision.** `api_key` and `input_prompt` are both `required: true` in that action's `action.yml`, so a missing secret or any API error exits the step non-zero; a bare step would red the `explain` job and contradict the rule that it always exits 0. Three things are therefore part of the design, not implementation detail:

   - **both** `model_test` and `model_gates` set `continue-on-error: true` and carry distinct `id`s, and the summary step branches on each one's `.outcome` (`failure` writes `Explainer failed.` for that leg), never on `.conclusion`;
   - each model step's `if:` tests a **job-level `env`** mapped from the secret, not `secrets.LLM_ACTION_API_KEY` directly. The `secrets` context is not in the availability list for `jobs.<job_id>.steps[*].if`, so the job sets `env: { LLM_ACTION_API_KEY: "${{ secrets.LLM_ACTION_API_KEY }}" }` and each step tests `env.LLM_ACTION_API_KEY != ''`. `env` *is* available there. On a fork pull request the value is empty and both steps are skipped, which is the documented reason the summary line for that case is `Explainer skipped: LLM_ACTION_API_KEY is not set.`;
   - the step's `input_prompt` names its leg's log path, so two legs never read the same file.

   `hack/ci-explainer-structure-tests.py` must fail a job with fewer than two model steps, a model step missing `continue-on-error: true` or an `id`, a job that gates a model step directly on `secrets.` rather than on an `env` mapping, or a summary step reading `.conclusion` instead of `.outcome`.

3. **Summary.** Append a job summary titled `Advisory CI log note`. Each note names the failed job (`Test & Build` or `Independent gates`), then `gate`, `file`, and `cause`, then `This note does not change the <job name> result.` If `LLM_ACTION_API_KEY` is empty, both model steps are skipped and each failed leg's note says `Explainer skipped: LLM_ACTION_API_KEY is not set.` Fork pull requests do not receive secrets, so that line is the expected result there. If a model step errors, its `continue-on-error` leaves the job green, the summary writes `Explainer failed.` plus that step's error text for that leg only, and the job still exits 0.

`explain` must pass `actionlint` and `hack/workflow-action-pins.py`. It must also pass a new script, `hack/ci-explainer-structure-tests.py`, in two places: its own step on the `gates` job, and one `run python3 hack/ci-explainer-structure-tests.py` line in `hack/ci-preflight.sh`. Both are required. `ci-preflight.sh` is the local gate set; registering only in `ci.yml` makes CI and the local preflight disagree, and a contributor would see preflight pass on a workflow that CI then rejects. The script scans the workflow as text, the way `hack/workflow-action-pins.py` does — no `import yaml`, no `PyYAML` dependency, so it cannot depend on a runner image's Python packages (no gate in `hack/` imports YAML today). That script reads `.github/workflows/ci.yml` and fails unless all of these hold: a job key `explain` exists; its name is not `Test & Build` or `govulncheck`; `needs` lists `test` and `gates`; `if` contains a status function and both `needs.test.result` and `needs.gates.result`; a step sets `GH_REPO` to `${{ github.repository }}`, or the job checks out the repo; the job reads job logs with `gh api --allow-escape-sequences` against `actions/jobs/<databaseId>/logs` and never with `gh run view --log-failed`, because that command refuses any run that is still in progress and this job always runs inside one; the model steps (at least two, one per failed-needed-job leg, distinct ids) carry `continue-on-error: true`, are gated on an `env` mapping rather than `secrets.`, and the summary step reads their `.outcome` not their `.conclusion`; there is no `strategy.matrix` and no second `explain` job, because either would emit a separate job summary and break the "one note per failed job, two notes total" rule; no step sets `base_url`; the job has no pull-request or issue comment step and does not grant `pull-requests: write` or `issues: write`. No other doc has to name the job. `docs/current-state.md` mentions the required checks by the names `Test & Build` and `govulncheck`, which this job does not take.

## Alternatives

1. **Post a pull-request comment.** Rejected. Two workflows already comment, and a comment on every red run is noise. The job summary is visible on the failed run and nowhere else.
2. **Tee every step in `test` and `gates` to a file.** Rejected. It edits every step and can drift from the `make` lines. It is not the fallback. There is no empty-log fallback: the job-log API is the only reader (Design step 1), and an empty body writes `Explainer skipped: failed job log was empty.`
3. **Read the log with `gh run view --log-failed`.** Rejected. Measured on 2026-12-01: it exits 1 with `run <id> is still in progress` for a failed job inside a run that is still going, which is the only situation this job runs in. The job-log API returns the same job's log, HTTP 200, while that run is in progress.
4. **Call the model from a later step in `test`.** Rejected. GitHub does not keep a previous step's log in the workspace, and the job log is not a complete file until the job finishes. That also leaves a red `gates` job unexplained.
5. **Let the model fail the workflow, or replace a gate.** Rejected. Advisory output does not override the fact plane. The scripts stay authoritative.
6. **Send the log to a private model server.** Rejected. `ubuntu-latest` cannot reach it, and the workflow file cannot name it.
7. **Reuse `claude.yml`.** Rejected. That workflow is mention-triggered, can write the repo, and does not return `gate`, `file`, and `cause` as step outputs.
8. **Pin a finished explainer action instead of `appleboy/LLM-action`.** Rejected for this version. Checked 2026-11-22. [ErenOzgu/ci-failure-explainer](https://github.com/ErenOzgu/ci-failure-explainer) is the closest: 57 offline rules, cited log lines, a job summary, and an optional model whose file names are checked against the log. The fetched repository had 5 commits and the example used a floating `@v0.1.0` tag. [Neal0326/ci-log-summarizer](https://github.com/marketplace/actions/ci-log-summarizer), [Neal0326/ci-failure-explainer](https://github.com/marketplace/actions/ai-ci-failure-explainer), [Explain CI](https://github.com/marketplace/actions/explain-ci), and [ianlintner/ai_summary_action](https://github.com/ianlintner/ai_summary_action) download the failed log and then post a pull-request comment or ask for `pull-requests: write`. [P156HAM/logslim](https://github.com/P156HAM/logslim) parses a teed test log and posts a comment, with no model. [The-DevOps-Daily/ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is a CLI that keeps an error window and calls DigitalOcean inference. The chosen caller stays the pinned `appleboy/LLM-action` commit, which already satisfies `hack/workflow-action-pins.py` and does not comment. Search also named `highk/ci-triage-lite` and `zthyhy123-prog/ci-evidence`. Those two pages were not opened, so they are not candidates.

9. **`strategy.matrix` over the two job names, or a second `explain` job.** Rejected. Both make more than one *job*, and each job writes its own `$GITHUB_STEP_SUMMARY`, so the design's "one job summary containing two notes" would become two summaries — a different, worse surface (the reader gets two separate summary tabs and the "This note does not change the `<job name>` result" pairing is lost). A matrix leg also cannot be filtered to only the failed job without a leg-level `if:`, so it would run a leg for the job that passed. Two leg pipelines inside one job, with distinct step ids and one `always()` summary step, give the stated output with no extra job.

## Research

- At Base `84ace603`, re-read in this working tree on 2026-12-01 after rebasing onto `origin/main`, `.github/workflows/ci.yml` has two jobs. `test` / `Test & Build` is lines 15–54 and ends with `./hack/coverage-check.sh`. `gates` / `Independent gates` starts at line 56. `./hack/verify-public-boundary.sh` is line 98 and `./hack/verify-doc-facts.sh` is line 124. `docs/current-state.md` line 103 lists `Test & Build` and `govulncheck` as the required checks. Both jobs pin `actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5` (`v7.1.0`); the line numbers here were re-checked after the rebase, not carried from `340c1bc0`.
- `.github/workflows/claude.yml` runs `anthropics/claude-code-action` when a collaborator comment contains `@claude`. `.github/workflows/pr-truth-audit.md` is a manual Claude audit that may post one comment and may not merge.
- [appleboy/LLM-action v1.4.0](https://github.com/appleboy/LLM-action/releases/tag/v1.4.0) was published 2026-09-13. The tag resolves to commit `775201178d54d7e5c627860a5b61f347da9c65cf`. Its `action.yml` at that tag requires `api_key` and `input_prompt`. `base_url`, `model`, and `tool_schema` are optional. The README on 2026-11-22 says a `tool_schema` field becomes a step output, and a field named `response` is skipped because the action already uses that name for the raw text.
- The major tag `v1` is not that commit. `GET /repos/appleboy/LLM-action/git/ref/tags/v1` on 2026-11-22 returned `26e6c6aad79241353e4e0960b3d693f48f1c1bcd`.
- `gh` 2.105.0 (2026-11-17) on this workstation documents `--log-failed` as "View the log for any failed steps in a run or specific job." The same help page has two separate warnings. The first: a zip fetch may not associate jobs with their logs, and `gh` then fetches each job log via the API. The second: some lines have no step and are shown as `UNKNOWN STEP`. Neither warning is the in-progress-run probe. That probe stays a separate check in Design step 1.
- On 2026-11-22, in an empty directory, `GITHUB_ACTIONS=true` and `GITHUB_REPOSITORY=octocat/Hello-World` were set and `GH_REPO` was not. `gh run view 1 --log-failed` exited 1 with `failed to determine base repo: failed to run git: fatal: not a git repository`. The same command with `GH_REPO=octocat/Hello-World` and a dummy `GH_TOKEN` reached `https://api.github.com/repos/octocat/Hello-World/actions/runs/1` and returned HTTP 401.
- GitHub's [status check functions](https://docs.github.com/en/actions/reference/workflows-and-actions/expressions#status-check-functions) say: "A default status check of `success()` is applied unless you include one of these functions." The functions are `success`, `always`, `cancelled`, and `failure`. The same page says that to run regardless of success or failure, prefer `if: ${{ !cancelled() }}` rather than `always()`. [`jobs.<job_id>.needs`](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idneeds) says a job that needs a failed or skipped job is skipped unless its `if` uses a conditional that lets it continue. [`jobs.<job_id>.if`](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idif) says an expression that starts with `!` must use `${{ }}` because `!` is reserved in YAML.
- The job-log API is the only viable reader, and `gh api` needs `--allow-escape-sequences`: [Download job logs for a workflow job](https://docs.github.com/en/rest/actions/workflow-jobs#download-job-logs-for-a-workflow-job). The summary page is [Adding a job summary](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-commands#adding-a-job-summary).
- **The in-progress probe, run 2026-12-01 with `gh` 2.106.0 (2026-11-25), fails for `gh run view`.** Live subject: `home-assistant/core` run `46695240776`, status `in_progress`, whose job `142814448766` (`Check mypy`) had already `completed`/`failure`. `gh run view 46695240776 --repo home-assistant/core --job 142814448766 --log-failed` exited 1, 0 bytes, `run 46695240776 is still in progress; logs will be available when it is complete`; the run-level form without `--job` gave the identical error. `gh api --allow-escape-sequences repos/home-assistant/core/actions/jobs/142814448766/logs` returned HTTP 200 and 46,024 bytes of that job's log, including its `##[group]Run mypy (fully)` step, and the run was still `in_progress` immediately after. Reproduced on a second public repo (`rust-lang/rust` run `46694020438`, job `142808900754`): `gh run view --log-failed` exited 1 with the same message; the job-log endpoint returned HTTP 200, 34,858 bytes, stable over three attempts. `gh run view --json jobs` on that in-progress run exited 0 with job JSON.
- `gh api` without `--allow-escape-sequences` is a silent-empty trap for this job: on `toasterbook88/Axis` job `140320401253` it exited 1 with 0 bytes of stdout and `the response contains terminal escape sequences; pass --allow-escape-sequences to output it anyway`; with the flag it exited 0 with 38,471 bytes. That log carries 28 ANSI SGR sequences (`\e[36;1m`, `\e[0m`) from the runner's own step framing, so any failure that runs a shell step trips this. Verified on the fetched bytes, not inferred: `cat -v` shows the SGR escapes and 24 `##[group]` markers in the same body.
- `gh run view --job <id> --log-failed` does work on a **completed** run: run `45942716778` job `140320401253` exited 0 with 53,193 bytes. That is the case the explain job is never in, which is why the command is not used.
- `hack/workflow-action-pins.py` rejects an unpinned `uses:` line. The pin above is the optimization: one pinned release commit, one call per failed job, and only after `test` or `gates` has already failed. No latency or token measurement applies. The cap of 8,000 characters is a budget, not a measured optimum.
- **The model step needs `continue-on-error` because its inputs are required.** `appleboy/LLM-action`'s `action.yml` at `7752011` marks `api_key` (`required: true`) and `input_prompt` (`required: true`); `base_url`, `model`, and `tool_schema` are `required: false`. A step using those required inputs exits non-zero when the secret is absent (fork pull requests) or the API errors, which would red the job rather than write a note.
- **A step `if:` cannot read `secrets`; it can read `env`.** GitHub's [Context availability](https://docs.github.com/en/actions/reference/workflows-and-actions/contexts#context-availability) table lists the `secrets` context for `env` and for `jobs.<job_id>.container.credentials`, but not for `jobs.<job_id>.steps[*].if`; `env` is listed for step-level keys. So the secret is mapped to job-level `env` and the step tests `env.LLM_ACTION_API_KEY != ''`. `.github/workflows/pr-truth-audit.lock.yml:152,161` already uses exactly this shape (`if: ${{ env.GH_AW_MAX_DAILY_AI_CREDITS != '' }}` next to `continue-on-error: true`), so it matches an existing convention rather than inventing one.
- `hack/ci-preflight.sh` (lines 39–57) is the local gate set and already runs each structure gate twice, once as its own `-tests.sh`/`_test.py` and once for real (`verify-public-boundary-tests.sh` then `verify-public-boundary.sh`, `workflow-action-pins.py` last). A gate that exists only in `ci.yml` is invisible to that list. No `hack/*.py` gate imports `yaml`, so the textual-scan requirement is already the house style.
- On 2026-11-22 TinyFish search and page fetches compared purpose-built explainers with this design. The pages and the reject reasons are alternative 8. The useful technique taken from [ci-log-triage](https://github.com/The-DevOps-Daily/ci-log-triage) is already the cap: one fetched example cut a log by 92.5% before the model call. This design caps by characters instead of adopting that CLI.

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
- Does `gh run view --log-failed` return the finished job log while this same run is still in progress? Open: no live Actions run was started, and this edit does not start one.

Note: Peer cachy-qwen35 spent 4630 prompt tokens and returned reasoning only, cut off at 900 completion tokens, with a draft verdict of approve-with-changes. Tree lines, the appleboy tag SHAs, and the GitHub status-check docs were checked before this approve.

