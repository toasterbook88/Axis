#!/usr/bin/env bash
# release-dry-run-reuse.sh — may this release tag push reuse a dry run's Test Gate?
#
# The publish path runs a Release dry run (workflow_dispatch, dry_run=true) on
# the release-prep merge SHA on main, then tags that SHA. The tag run used to
# run the same Test Gate on the same commit again. This script looks for that
# dry run and prints reuse=true only when one run of this workflow:
#
#   - has head_sha equal to the tag's commit (the API filter is re-checked),
#   - was dispatched on main,
#   - concluded success,
#   - and has both "Test Gate" and "Cross-platform Release Dry Run" jobs
#     concluded success in its latest attempt (the second proves it was a
#     dry run, not a dispatch that skipped everything).
#
# Every doubt answers reuse=false with a reason, and the script always exits 0:
# a failed lookup can only cost the time of a full Test Gate, never weaken it.
# The tag-dependent checks (verify-doc-facts.sh, verify-repo-truth.sh) run on
# the tag in the workflow's Tag Checkout Gates job either way.
#
# Inputs (environment):
#   AXIS_REUSE_REPO               owner/repo; default GITHUB_REPOSITORY
#   AXIS_REUSE_SHA                commit to match; default GITHUB_SHA
#   AXIS_RELEASE_REUSE_DRY_RUN    "off" forces reuse=false (repository variable)
#   GH_TOKEN                      for gh api (actions: read)
# Test seams (no network), see hack/release-dry-run-reuse-tests.sh:
#   AXIS_REUSE_RUNS_FILE          workflow-runs API response
#   AXIS_REUSE_JOBS_DIR           <dir>/<run-id>.json jobs API responses
# Outputs: reuse=, run_id=, reason= lines on stdout and in GITHUB_OUTPUT when
# set; a short explanation in GITHUB_STEP_SUMMARY when set.
#
# Design: docs/superpowers/specs/2026-12-03-release-reuse-dry-run-test-gate-design.md
set -uo pipefail

repo="${AXIS_REUSE_REPO-${GITHUB_REPOSITORY:-}}"
sha="${AXIS_REUSE_SHA-${GITHUB_SHA:-}}"
server="${GITHUB_SERVER_URL:-https://github.com}"

decide() {
  local reuse="$1" run_id="$2" reason="$3"
  printf 'reuse=%s\nrun_id=%s\nreason=%s\n' "$reuse" "$run_id" "$reason"
  if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
    printf 'reuse=%s\nrun_id=%s\nreason=%s\n' "$reuse" "$run_id" "$reason" >>"$GITHUB_OUTPUT"
  fi
  if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
    if [[ "$reuse" == true ]]; then
      printf 'Test Gate reused from dry run [%s](%s/%s/actions/runs/%s) on `%s`.\n' \
        "$run_id" "$server" "$repo" "$run_id" "$sha" >>"$GITHUB_STEP_SUMMARY"
    else
      printf 'Test Gate runs in full: %s.\n' "$reason" >>"$GITHUB_STEP_SUMMARY"
    fi
  fi
  exit 0
}

if [[ "${AXIS_RELEASE_REUSE_DRY_RUN:-}" == off ]]; then
  decide false "" "disabled (AXIS_RELEASE_REUSE_DRY_RUN=off)"
fi
if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
  decide false "" "no full commit SHA to match"
fi
if [[ ! "$repo" =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]]; then
  decide false "" "no repository to query"
fi

runs_json() {
  if [[ -n "${AXIS_REUSE_RUNS_FILE:-}" ]]; then
    cat "$AXIS_REUSE_RUNS_FILE" 2>/dev/null
  else
    timeout 60 gh api "repos/${repo}/actions/workflows/release.yml/runs?event=workflow_dispatch&head_sha=${sha}&status=completed&per_page=20" 2>/dev/null
  fi
}

jobs_json() {
  if [[ -n "${AXIS_REUSE_JOBS_DIR:-}" ]]; then
    cat "${AXIS_REUSE_JOBS_DIR}/$1.json" 2>/dev/null
  else
    timeout 60 gh api "repos/${repo}/actions/runs/$1/jobs?filter=latest&per_page=100" 2>/dev/null
  fi
}

runs="$(runs_json)" || decide false "" "API error listing dry runs"
# Candidate run ids, newest first, that pass the run-level checks.
candidates="$(jq -r --arg sha "$sha" '
  .workflow_runs
  | if type == "array" then . else error("no workflow_runs") end
  | .[]
  | select(.head_sha == $sha and .head_branch == "main" and .conclusion == "success"
           and .event == "workflow_dispatch")
  | .id' <<<"$runs" 2>/dev/null)" || decide false "" "API error listing dry runs"

if [[ -z "$candidates" ]]; then
  decide false "" "no successful dry run on main at ${sha}"
fi

while read -r id; do
  [[ "$id" =~ ^[0-9]+$ ]] || continue
  jobs="$(jobs_json "$id")" || continue
  ok="$(jq -r '
    .jobs
    | if type == "array" then . else error("no jobs") end
    | (map(select(.name == "Test Gate" and .conclusion == "success")) | length > 0)
      and (map(select(.name == "Cross-platform Release Dry Run" and .conclusion == "success")) | length > 0)
  ' <<<"$jobs" 2>/dev/null)" || continue
  if [[ "$ok" == true ]]; then
    decide true "$id" "dry run ${id} passed Test Gate on ${sha}"
  fi
done <<<"$candidates"

decide false "" "no dry run at ${sha} with Test Gate and the dry-run job both successful"
