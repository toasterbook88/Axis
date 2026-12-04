# GitHub Workflows and the “Grok Gate”

Operator orientation for PR / CI signals on this repository.

Companion docs: [`AGENTS.md`](../../AGENTS.md) (§3 gates, §8 reviews),
[`docs/current-state.md`](../current-state.md) (branch protection claims),
[`CONTRIBUTING.md`](../../CONTRIBUTING.md).

**Method:** tracked workflow YAML under `.github/workflows/` +
`docs/current-state.md` + `hack/pr-review-cycle.sh` + Actions workflow list
(API) + live PR evidence (notably [#697](https://github.com/toasterbook88/Axis/pull/697)
and neighboring merges). No cluster probes; review-bot behavior is from GitHub
PR objects, not guessed secrets or private Cursor dashboards.

**Truth order:** live workflow files and GitHub check names →
`docs/current-state.md` for branch protection claims → PR timeline samples for
bots that are not defined in YAML. Prefer live GitHub Settings / rulesets if
this doc and branch protection ever disagree.

---

## Executive take

Axis PR quality is enforced mainly by **GitHub Actions CI** (`Test & Build`,
`Independent gates`, `govulncheck`) plus **branch rules** that require
`Test & Build` and `govulncheck`, squash merges, and resolved conversations
(per `docs/current-state.md`). The phrase **“AXIS Grok gate”** is **not** a
workflow under `.github/workflows/`. It is an advisory PR review, usually posted
as `toasterbook88`, that checks doctrine/invariants and returns a verdict
(`PASS` / `PASS-WITH-RISK`). Cursor Cloud Agents (`cursor[bot]`) and
Copilot/Devin/TestDriver bots sit **beside** that stack: they comment, fix, or
merge via platform apps; they are not substitutes for the Makefile/`ci.yml`
gates.

---

## 1. Inventory of `.github/workflows`

Tracked workflow sources on disk (plus related GitHub-hosted “dynamic”
workflows that show up in the Actions UI but are not repo files).

### Active, PR-relevant (repo YAML)

| Workflow file | Name | Triggers | What it does | Required vs optional |
| --- | --- | --- | --- | --- |
| `ci.yml` | **CI** | `pull_request`; `push` to `main` only; `merge_group` | Two jobs: **Test & Build** (`make lint/test/test-race/test-install`, build, coverage) and **Independent gates** (public boundary, deadcode, import tiers, specs, repo-truth, doc-facts, Claude workflow tests, action pins, actionlint, lifecycle, real `ssh -G` sandbox) | **Required for merge (branch protection):** `Test & Build` (per `docs/current-state.md`). **Independent gates** runs on every PR in this workflow but is **not** listed among required status checks in that doc — treat it as strongly expected CI, not as the documented merge gate name. |
| `govulncheck.yml` | **govulncheck** | `pull_request`; `push` to `main`; `merge_group`; weekly cron; `workflow_dispatch` | Installs pinned `govulncheck` and runs `hack/govulncheck_gate.py` (+ gate tests) | **Required for merge** (same doc). |
| `dependabot-auto-merge.yml` | **Dependabot Auto-Merge** | `pull_request` | If actor is Dependabot and update is not semver-major, enables squash auto-merge | Optional automation for Dependabot only; not a human-PR gate. |

### Active, not PR gates (repo YAML)

| Workflow file | Name | Triggers | What it does | Required vs optional |
| --- | --- | --- | --- | --- |
| `hardware-validation.yml` | **Hardware Validation** | Daily cron; `workflow_dispatch`; `push` to `main` on selected paths | Self-hosted runner (`self-hosted, Linux, X64, axis, trusted`): hermetic tests, build, coverage, repo-truth, `axis facts` JSON smoke | **Not a PR check** by design (fork PRs must never run on the LAN runner). Optional post-merge / scheduled trust signal. |
| `release.yml` | **Release** | Tag push `v*.*.*`; `workflow_dispatch` (`dry_run` true/false) | Release candidate: full test/lint/coverage + truth/doc/actionlint/lifecycle/import-tiers; version/main ancestry; govulncheck; GoReleaser dry-run or publish + attest + asset verify | Release path only; not a PR required check. Operator sequence is documented in the file header (dry-run on main SHA, then annotated tag). A tag push skips Test Gate when a dry run on main at exactly the tag's commit passed it (job **Find a Passing Dry Run** names that run); **Tag Checkout Gates** re-runs `verify-doc-facts.sh` and `verify-repo-truth.sh` on the tag either way. Tag the exact dry-run SHA to get the reuse; force a full run with repo variable `AXIS_RELEASE_REUSE_DRY_RUN=off`. |
| `refresh-current-state.yml` | **Refresh Current State** | `workflow_dispatch` only | Job has `if: false` — intentionally disabled (header: protection + thrash vs `verify-repo-truth`). Actions list may still show the workflow as `active`; the job never runs until that `if` changes. | Dead / manual-debug only; always fails if somehow enabled without changing `if`. |

### Present on disk but disabled in Actions UI

| Workflow file | Name | State (Actions API) | Notes |
| --- | --- | --- | --- |
| `claude.yml` | **Claude Code** | `disabled_manually` | Would run Anthropic `claude-code-action` when collaborators `@claude` on issues/PR comments/reviews. Needs `ANTHROPIC_API_KEY`. Not part of merge requirements while disabled. |
| `pr-truth-audit.md` + `pr-truth-audit.lock.yml` | **PR Truth & Boundary Audit** | `disabled_manually` | GitHub Agentic Workflows (`gh-aw`) source + compiled lockfile. Manual `workflow_dispatch` only; advisory comment on public-boundary / doc-facts issues. Do not hand-edit the lockfile. |

### Listed in Actions but not in the current tracked tree

These still appear in the repo’s Actions workflow list (`disabled_manually`) and
are **not** first-class tracked PR gates in the current tree:

| Name (Actions) | Notes |
| --- | --- |
| **TestDriver.ai Tests** | Path historically `testdriver.yml`; disabled. The TestDriver app can still comment on PRs. |
| **Debug init lint** | Historical debug workflow; disabled. |
| **Resolve PR 227 conflicts** | One-off conflict helper; disabled. |

### GitHub-hosted / dynamic (not under `.github/workflows/` as editable YAML)

These appear in the repo’s Actions workflow list and on PR checks:

| Name | Role |
| --- | --- |
| **CodeQL** / **Analyze (\*)** | GitHub code scanning (Advanced Security path). Ran green on #697. Not authored as a tracked `codeql.yml` in this tree. |
| **Copilot code review** / **Copilot** / **Copilot cloud agent** | GitHub Copilot product workflows (ruleset-driven review + optional SWE agent). |
| **Dependabot Updates** / **Dependency Graph** | Dependabot product plumbing. |

Local mirror of the PR suite (not GitHub): `make ci-preflight` / `hack/ci-preflight.sh`
runs the same class of gates an operator should pass before opening a PR; it also
runs `pr-review-cycle` **tests**, not a live PR watch.

---

## 2. How the “Grok gate” and Cursor review bots show up on PRs

### AXIS Grok gate (advisory review, not CI)

**What you see:** a pull-request **review** (state usually `COMMENTED`) whose
body starts with `AXIS Grok gate`, then a **Verdict** such as `PASS` or
`PASS-WITH-RISK`, a head SHA, a short invariant checklist (advisory surfaces, MCP
authority, cache badges, Truth Rule), and often a note that it is **not** an
`APPROVE`.

**Who posts it:** almost always the GitHub user **`toasterbook88`** (OWNER), not
`cursor[bot]` and not a workflow job name. Example on
[#697](https://github.com/toasterbook88/Axis/pull/697) (2026-12-03 ~15:27
America/New_York): verdict `PASS-WITH-RISK`, “Do not treat this review as
APPROVE,” while `Test & Build` was still in progress.

**Where it is defined:** **not** in `.github/workflows/`. Repo docs that mention
it:

- `docs/superpowers/specs/2026-10-31-pr-review-pending-gate-design.md` — treats
  Grok-gate reviews as **unrequested** bots that can arrive **long after** CI
  (measured 97–155 minutes in one window), so `hack/pr-review-cycle.sh` only
  floors a short `--wait-bots` sleep for them; it does **not** block merge on
  Grok-gate arrival.
- Spec **Review** blocks elsewhere often record `Model: Grok (xAI)` for
  fresh-context design/diff reviews — that is the **AGENTS.md §8** review
  process, related culturally but separate from the PR comment titled “AXIS Grok
  gate.”

**Operator meaning:** useful second opinion / doctrine sweep. It does **not**
satisfy branch protection (approvals are not required anyway) and is **not** a
green check in the Checks tab.

### Copilot code review (ruleset + requested reviewer)

- Ruleset name recorded in-repo: `copilot_code_review`
  (`review_draft_pull_requests: true`, `review_on_push: false` per the
  pending-gate spec).
- Appears as requested reviewer / reviews from
  **`copilot-pull-request-reviewer[bot]`** (inline findings + overview). On #697
  it flagged heartbeat reclaim vs `destructiveHint: false`; the Cloud Agent fixed
  it and replied.
- `hack/pr-review-cycle.sh` **does** wait for **requested** reviewers (default up
  to 20 minutes after checks go green) and exits **3** while one is pending.
  Copilot is the usual requested bot.

### Cursor Cloud Agents (`cursor[bot]`)

On #697:

- PR body carried Cursor agent footer / open-in-web links.
- **`cursor[bot]`** replied on the Copilot thread (“Fixed in b04fbf3… Resolving
  this thread.”).
- **`cursor[bot]`** was the **merger** (`merged_by`).

That is Cursor’s GitHub App acting on behalf of a Cloud Agent run (author branch,
fix-forward, merge when configured/allowed). It is **platform-side**, not an Axis
workflow YAML check named “Cursor” or “Grok.”

### Other PR chatter (optional / product apps)

Observed on recent PRs, independent of Axis CI YAML:

| Actor | Typical role |
| --- | --- |
| `testdriverai[bot]` | Long PR summary / walkthrough comment (#697). Workflow **TestDriver.ai Tests** is disabled; the app can still comment. |
| `devin-ai-integration[bot]` | “Devin Review” summaries / flags on many earlier PRs. |
| Empty-body reviews from `toasterbook88` | Often thread-resolve or UI review submissions without text — do not confuse with the titled Grok gate. |

### Operator helper (local, not a check)

```bash
./hack/pr-review-cycle.sh <PR>   # wait for required checks + requested reviews; print threads
```

Exit **0** = required checks green, no pending requested review, no unresolved
threads, merge state `CLEAN`. Bot comments remain advisory; the script never
merges.

---

## 3. Plain language: Cursor Cloud Agents + Grok vs Axis CI today

Think in three layers:

1. **Must be green to merge (GitHub branch rules)**  
   Documented required status checks: **`Test & Build`** and **`govulncheck`**.
   Also: squash-only merges, conversation resolution required, **approving reviews
   not required** (`docs/current-state.md`).  
   Practically, PR runs also show **Independent gates**, **CodeQL** / **Analyze**,
   and Dependabot auto-merge (often skipped). Those are useful signals; only the
   documented required names are the hard merge gate.

2. **Should be read before merge (humans / agents)**  
   - Copilot (and any other **requested**) review threads — `pr-review-cycle`
     treats unresolved threads as exit 2 and pending requests as exit 3.  
   - Spec/diff review records in `docs/superpowers/specs/…` for features
     (AGENTS.md §8) — process gate for contributors, not a GitHub check.  
   - **AXIS Grok gate** review — doctrine/invariant advisory; often
     `PASS-WITH-RISK`; explicitly not APPROVE.

3. **Who does the coding / merging**  
   - Cursor Cloud Agents open branches, push, open PRs, address review comments,
     sometimes merge as `cursor[bot]`.  
   - Copilot SWE agent / Devin / Claude (if re-enabled) are alternate or
     complementary coding bots.  
   - None of those replace `make ci-preflight` or the Actions jobs; a bot merge
     still needs the required checks green and threads resolved under current
     protection.

**Relation to “Grok”:** Grok (xAI) shows up as (a) the model family used in many
recorded §8 reviews and (b) the branded **AXIS Grok gate** PR review. Cursor is
the harness that often drives agents that post as the maintainer or as
`cursor[bot]`. Axis CI remains ordinary GitHub Actions on `ubuntu-latest` (plus a
separate self-hosted hardware job off the PR path).

---

## 4. Gaps and confusion points for a new operator

1. **“Grok gate” sounds like CI** — It is a review comment/verdict, not a check
   run. Green CI ≠ Grok PASS, and Grok PASS ≠ merge approval.
2. **Required vs “ran on the PR”** — Independent gates, CodeQL, and Analyze appear
   next to Test & Build; only Test & Build + govulncheck are documented as
   **required**. Confirm live rules in GitHub Settings / rulesets if in doubt
   (API may need admin).
3. **Disabled workflows still litter the UI** — Claude Code, PR Truth Audit,
   TestDriver Tests, old debug workflows: disabled but listed. Presence ≠
   enforcement.
4. **`pr-truth-audit.lock.yml` looks like a huge real workflow** — It is a
   compiled `gh-aw` artifact; source of truth for intent is `pr-truth-audit.md`;
   currently disabled; advisory only even when enabled.
5. **Hardware Validation never protects PRs** — Correct and intentional
   (self-hosted / LAN). Do not expect it on fork or cloud-agent PRs.
6. **Copilot is requested; Grok gate is not** — Waiting scripts treat them
   differently. Merging before Copilot finishes was a real failure mode (#577
   story in the pending-gate spec).
7. **`CLEAN` ≠ “good to land”** — Copilot skill and AGENTS.md: branch protection
   satisfied is not product fitness; bots are advisory.
8. **Many bot brands on one PR** — Copilot + Grok gate + Cursor + TestDriver +
   Devin can all speak. Resolve findings with “fixed in \<commit\>” /
   “declined: …” per the PR template; do not assume every bot is a merge blocker.
9. **Claude `@claude` workflow is off** — Mentions will not run the Actions job
   until re-enabled and keyed.
10. **Release vs PR CI** — Tag/release path re-runs a heavy suite and GoReleaser;
    everyday PR CI is the lighter `ci.yml` + govulncheck pair. The heavy suite
    runs once per release commit in the dry run; the tag push reuses it when the
    tag is on the dry-run SHA (`hack/release-dry-run-reuse.sh`).

---

## 5. What the maintainer can change vs Cursor-platform side

### Maintainer (repo / GitHub admin) can change

| Area | Examples |
| --- | --- |
| Workflow YAML | Edit `ci.yml`, `govulncheck.yml`, release/hardware/dependabot workflows; re-enable or delete disabled workflows; keep action SHA pins (CI enforces pins). |
| Local gates | `Makefile`, `hack/verify-*.sh`, `hack/pr-review-cycle.sh`, preflight. |
| Branch protection / rulesets | Required check names, conversation resolution, squash policy, Copilot auto-review ruleset (`copilot_code_review`), who may merge. |
| Secrets / vars for Actions | e.g. `ANTHROPIC_API_KEY` if Claude workflow returns; `gh-aw` / OTEL vars for truth-audit; Dependabot. |
| Self-hosted hardware runner | Labels, availability, what `hardware-validation.yml` runs. |
| Docs and process | AGENTS.md §8 spec/diff reviews, PR template, when to require Grok-gate text in the PR body. |
| GitHub Apps installed on the repo | Copilot, Cursor, TestDriver, Devin — install/uninstall and app settings (permissions, which events comment). |

### Cursor-platform side (not owned by Axis YAML)

| Area | Examples |
| --- | --- |
| Cloud Agent runtime | Models available (including Grok), agent prompts, whether the agent may push/open PR/merge, environment snapshots, MCP installs for the agent. |
| `cursor[bot]` behavior | Review replies, thread resolve, merge attribution, PR footers / “Open in Cursor” badges. |
| How “AXIS Grok gate” is launched | If that review is produced by a Cursor automation, Cloud Agent, or maintainer-side script using Grok: configuration lives in Cursor (or the operator’s local harness), **not** in Axis `.github/workflows/`. This repo does not contain a workflow job named Grok gate. |
| Cursor product review features | Bugbot-style or product review toggles in Cursor settings — orthogonal to Axis Actions. |

### Shared / overlapping

- A Cloud Agent still has to **pass the required GitHub checks** to merge under
  current protection.
- Agents should still run **`make ci-preflight`** and
  **`hack/pr-review-cycle.sh`** when following AGENTS.md; those are repo-owned
  habits, not Cursor features.
- Changing “Grok must PASS before merge” into a **hard** gate would require a
  **new** GitHub check or ruleset (maintainer) **and/or** a reliable automation
  that always posts before merge (Cursor/operator) — neither exists as a required
  status check today.

---

## Quick reference (PR #697)

| Signal | Observation |
| --- | --- |
| Checks | Test & Build, Independent gates, govulncheck, CodeQL, Analyze (actions) success; Dependabot auto-merge skipped |
| Copilot | Requested-style review with medium finding on heartbeat reclaim |
| AXIS Grok gate | `toasterbook88` review, `PASS-WITH-RISK`, not APPROVE |
| Cursor | `cursor[bot]` reply + merge |
| TestDriver | Summary issue comment |
