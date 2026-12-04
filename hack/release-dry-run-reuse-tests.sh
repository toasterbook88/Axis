#!/usr/bin/env bash
# Regression tests for hack/release-dry-run-reuse.sh.
#
# The script decides whether a release tag push may skip Test Gate because a
# dry run of the Release workflow already passed it on the same commit. Every
# doubt must answer reuse=false, so these tests drive it with fixture API
# responses (no network) and check each way a run can fail to qualify.
# Design: docs/superpowers/specs/2026-12-03-release-reuse-dry-run-test-gate-design.md
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

fail() {
  printf 'release-dry-run-reuse-tests: %s\n' "$1" >&2
  exit 1
}

test_root="$(mktemp -d "${TMPDIR:-/tmp}/axis-release-reuse-tests.XXXXXX")"
trap 'rm -rf "$test_root"' EXIT

SHA=b591d98675ce4e3f7e640a536341b0a0a774a4a5
OTHER=13aad0ca00000000000000000000000000000000
runs_file="$test_root/runs.json"
jobs_dir="$test_root/jobs"
mkdir -p "$jobs_dir"

# run_json <id> <head_sha> <head_branch> <conclusion> [event]
run_json() {
  printf '{"id":%s,"head_sha":"%s","head_branch":"%s","event":"%s","status":"completed","conclusion":"%s","path":".github/workflows/release.yml"}' \
    "$1" "$2" "$3" "${5:-workflow_dispatch}" "$4"
}

# write_runs <run-json>...  (newest first, as the API lists them)
write_runs() {
  local IFS=,
  printf '{"total_count":%s,"workflow_runs":[%s]}\n' "$#" "$*" >"$runs_file"
}

# write_jobs <run-id> <test-gate-conclusion> <dry-run-conclusion>
write_jobs() {
  printf '{"total_count":3,"jobs":[{"name":"Validate Version and Main Ancestry","conclusion":"success"},{"name":"Test Gate","conclusion":"%s"},{"name":"Cross-platform Release Dry Run","conclusion":"%s"}]}\n' \
    "$2" "$3" >"$jobs_dir/$1.json"
}

# decide [VAR=value...]: run the script against the fixtures, print its stdout.
decide() {
  env -u GITHUB_OUTPUT -u GITHUB_STEP_SUMMARY \
    AXIS_REUSE_RUNS_FILE="$runs_file" AXIS_REUSE_JOBS_DIR="$jobs_dir" \
    AXIS_REUSE_REPO=toasterbook88/axis AXIS_REUSE_SHA="$SHA" \
    AXIS_RELEASE_REUSE_DRY_RUN="" "$@" ./hack/release-dry-run-reuse.sh
}

# expect <case> <want-reuse> [want-run-id] [VAR=value...]
expect() {
  local name="$1" want="$2" want_id="$3"
  shift 3
  local out rc=0
  out="$(decide "$@")" || rc=$?
  [[ $rc -eq 0 ]] || fail "$name: exit $rc, want 0 (the lookup never fails the job). Output: $out"
  grep -qx "reuse=$want" <<<"$out" || fail "$name: want reuse=$want. Output: $out"
  if [[ -n "$want_id" ]]; then
    grep -qx "run_id=$want_id" <<<"$out" || fail "$name: want run_id=$want_id. Output: $out"
  fi
  if [[ "$want" == false ]]; then
    grep -q '^reason=.' <<<"$out" || fail "$name: a fallback must say why. Output: $out"
  fi
}

# 1. One successful dry run on main at the SHA, both jobs green.
write_runs "$(run_json 101 "$SHA" main success)"
write_jobs 101 success success
expect "qualifying dry run" true 101

# 2. Dispatch that did not run the dry-run job (dry_run=false, or skipped).
write_jobs 101 success skipped
expect "dry-run job skipped" false ""

# 3. Test Gate failed in that run.
write_jobs 101 failure skipped
expect "Test Gate failed" false ""

# 3b. Test Gate is required on its own, not only through the dry-run job:
# a successful dry-run job with Test Gate failed, skipped or absent does not
# qualify.
write_jobs 101 failure success
expect "dry run passed, Test Gate failed" false ""
write_jobs 101 skipped success
expect "dry run passed, Test Gate skipped" false ""
printf '{"total_count":1,"jobs":[{"name":"Cross-platform Release Dry Run","conclusion":"success"}]}\n' >"$jobs_dir/101.json"
expect "dry run passed, no Test Gate job" false ""

# 3c. Only workflow_dispatch runs are dry runs; a push run (a tag) at the
# same SHA on a branch reported as main does not qualify.
write_runs "$(run_json 109 "$SHA" main success push)"
write_jobs 109 success success
expect "push event" false ""

# 4. Same SHA, dispatched on another branch.
write_runs "$(run_json 102 "$SHA" release-prep success)"
write_jobs 102 success success
expect "not on main" false ""

# 5. The API filter is not trusted: a run on another commit is ignored.
write_runs "$(run_json 103 "$OTHER" main success)"
write_jobs 103 success success
expect "different head_sha" false ""

# 6. Failed or cancelled runs never qualify.
write_runs "$(run_json 104 "$SHA" main failure)"
write_jobs 104 success success
expect "run failed" false ""
write_runs "$(run_json 105 "$SHA" main cancelled)"
write_jobs 105 success success
expect "run cancelled" false ""

# 7. No dry run at all (v0.29.0's tag was one commit after its dry run).
write_runs
expect "no runs" false ""

# 8. Malformed JSON, or the API call failing (missing file).
printf 'not json\n' >"$runs_file"
expect "malformed runs JSON" false ""
rm -f "$runs_file"
expect "runs API error" false ""
write_runs "$(run_json 106 "$SHA" main success)"
rm -f "$jobs_dir/106.json"
expect "jobs API error" false ""
printf '{"jobs":"oops"}\n' >"$jobs_dir/106.json"
expect "malformed jobs JSON" false ""

# 9. Newest run failed, an older one passed: the older one qualifies.
write_runs "$(run_json 108 "$SHA" main failure)" "$(run_json 107 "$SHA" main success)"
write_jobs 108 failure skipped
write_jobs 107 success success
expect "older run qualifies" true 107

# 10. Kill switch: off wins before any lookup, even with a qualifying run.
write_runs "$(run_json 101 "$SHA" main success)"
write_jobs 101 success success
expect "kill switch off" false "" AXIS_RELEASE_REUSE_DRY_RUN=off

# 11. Missing inputs fall back instead of guessing.
expect "no SHA" false "" AXIS_REUSE_SHA=

# 12. GITHUB_OUTPUT and the step summary get the decision.
out_file="$test_root/github_output"
summary_file="$test_root/summary.md"
: >"$out_file"
: >"$summary_file"
env AXIS_REUSE_RUNS_FILE="$runs_file" AXIS_REUSE_JOBS_DIR="$jobs_dir" \
  AXIS_REUSE_REPO=toasterbook88/axis AXIS_REUSE_SHA="$SHA" AXIS_RELEASE_REUSE_DRY_RUN="" \
  GITHUB_OUTPUT="$out_file" GITHUB_STEP_SUMMARY="$summary_file" \
  ./hack/release-dry-run-reuse.sh >/dev/null
grep -qx 'reuse=true' "$out_file" || fail "GITHUB_OUTPUT lacks reuse=true: $(cat "$out_file")"
grep -qx 'run_id=101' "$out_file" || fail "GITHUB_OUTPUT lacks run_id=101: $(cat "$out_file")"
grep -q 'actions/runs/101' "$summary_file" || fail "step summary does not link the trusted run: $(cat "$summary_file")"

printf 'release dry-run reuse regression tests passed\n'
