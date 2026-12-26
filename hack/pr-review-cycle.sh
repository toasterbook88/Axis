#!/usr/bin/env bash
# PR review cycle helper for AXIS (Linux / Bash 4+; not stock macOS bash 3.2).
#
# Purpose: compress the solo-operator loop
#   checks green → collect full review state → print for evaluation
# without fail-open check parsing and without auto-merge.
#
# Usage:
#   ./hack/pr-review-cycle.sh <pr-number> [--wait-bots SEC] [--wait-reviews SEC]
#                             [--allow-pending LOGIN]...
#
#   --wait-bots SEC      minimum wait after checks go green, for bots nobody requested (default 120)
#   --wait-reviews SEC   how long to wait for requested reviews, counted from when checks go green
#                        (default 1200); 0 checks once
#   --allow-pending LOGIN  do not wait for this reviewer (it will not answer); printed as a waiver
#
# Exit codes:
#   0  unchanged open, non-draft PR is CLEAN with green checks and no pending reviews or threads
#   1  tool failure, timeout, changed revision, or merge requirements not met
#   2  checks green but unresolved review threads remain (judgment needed)
#   3  a requested review is still pending (the list is printed); do not merge
#
# Does NOT: auto-patch, auto-reply, auto-resolve, or merge.
# Bot comments are advisory; evaluate credibility before applying.
set -euo pipefail

render_review_bodies() {
  jq -r '
    .. | .reviews?.nodes[]?
    | select((.body // "") != "")
    | "### @\(.author.login) \(.state) commit=\(.commit.oid[0:7] // "?")\n\(.body)\n"
  '
}

render_general_comments() {
  jq -r '
    .. | .comments?.nodes[]?
    | select(.url == null) # Exclude inline comments
    | "### @\(.author.login) @ \(.createdAt)\n\(.body)\n"
  '
}

render_inline_threads() {
  local head_oid="$1"
  jq -r --arg head "$head_oid" '
    .. | .reviewThreads?.nodes[]?
    | . as $t
    | ($t.comments.nodes[0] // {}) as $c
    | "thread resolved=\($t.isResolved) outdated=\($t.isOutdated) path=\($t.path // "?")\n  @\($c.author.login // "?") head_match=\(($c.commit.oid // "") == $head)\n  \($c.body // "")\n  \($c.url // "")\n"
  '
}

count_unresolved_threads() {
  jq -r '[.. | .reviewThreads?.nodes[]? | select(.isResolved == false)] | length'
}

require_clean_merge_state() {
  local merge_state="$1"
  if [[ "$merge_state" != "CLEAN" ]]; then
    echo "error: merge state is not CLEAN: $merge_state" >&2
    return 1
  fi
}

# Bind protection discovery, check results and the final decision to one PR
# revision. A retarget can change the required checks even at the same base OID.
read_pr() {
  gh pr view "$PR" --json url,title,state,isDraft,baseRefName,baseRefOid,headRefOid,mergeStateStatus,statusCheckRollup
}

pr_revision() {
  # The PR's recorded base commit can lag its branch. Track both values
  # independently so a stable recorded base cannot mask a moving target.
  local recorded branch live
  recorded="$(jq -ce '[.baseRefName, .baseRefOid, .headRefOid]
    | select(all(.[]; type == "string" and length > 0))')" || return 1
  branch="$(jq -r '.[0] | @uri' <<<"$recorded")" || return 1
  live="$(gh api "repos/$repo_owner/$repo_name/branches/$branch")" || return 1
  jq -cse --argjson pr "$recorded" '
    select(length == 1) | .[0] | select(.name == $pr[0])
    | .commit.sha | select(type == "string" and test("^[0-9a-f]{40}$"))
    | $pr + [.]' <<<"$live"
}

require_same_revision() {
  local current
  if ! current="$(pr_revision <<<"$1")" || [[ "$current" != "$2" ]]; then
    echo "error: PR base or head changed or unavailable during review, re-run" >&2
    return 1
  fi
}

# Checks can be rerun or disappear while the review is waiting.
require_green_rollup() {
  local name conclusion
  for name in "${REQUIRED_CHECKS[@]}"; do
    conclusion="$(jq -r --arg n "$name" '
      [
        .statusCheckRollup[]?
        | select((.name // "") == $n or (.context // "") == $n)
        | (.conclusion // .state // "PENDING")
        | if . == "" then "PENDING" else ascii_upcase end
      ] | unique | join(",")
    ' <<<"$1")"
    if [[ -z "$conclusion" ]]; then
      echo "error: required check context missing from rollup: $name" >&2
      return 1
    fi
    # One successful run cannot hide a pending or failed run of the same name.
    if [[ "$conclusion" != "SUCCESS" ]]; then
      echo "error: required check not SUCCESS: $name=$conclusion" >&2
      return 1
    fi
  done
}

now_epoch() { date +%s; }

# pending_reviewers reads one requested-review GraphQL response on stdin and prints
# "login<TAB>requested-at" for each requested reviewer that has not answered: one still in
# reviewRequests, or one whose latest request has no later review or removal (a reviewer can leave
# reviewRequests when it starts, before it submits). It fails on a response of the wrong shape, so
# an API error never reads as "nothing pending".
pending_reviewers() {
  local json
  json="$(cat)" || return 1
  printf '%s\n' "$json" | jq -e '
    (.data.repository.pullRequest.reviewRequests.nodes | type == "array")
    and (.data.repository.pullRequest.timelineItems.nodes | type == "array")' >/dev/null 2>&1 \
    || return 1
  if printf '%s\n' "$json" | jq -e '.data.repository.pullRequest.timelineItems.pageInfo.hasPreviousPage == true' \
    >/dev/null 2>&1; then
    echo "error: more than 100 review timeline events; cannot verify pending reviews" >&2
    return 1
  fi
  printf '%s\n' "$json" | jq -r '
    def norm: sub("\\[bot\\]$"; "");
    .data.repository.pullRequest as $pr
    | $pr.timelineItems.nodes as $ev
    | ([$pr.reviewRequests.nodes[].requestedReviewer
        | if . == null then {login: "?unknown", at: "requested"}
          elif .__typename == "Team" then {login: ("@" + (.name // "team")), at: "requested"}
          elif (.login // null) == null then {login: ("?" + (.__typename // "unknown")), at: "requested"}
          else {login: (.login | norm), at: "requested"} end]
      + [range(0; $ev | length) as $i
        | $ev[$i]
        | select(.__typename == "ReviewRequestedEvent" and .requestedReviewer.__typename != "Team")
        | (if .requestedReviewer == null then "?unknown"
           elif (.requestedReviewer.login // null) == null then "?" + (.requestedReviewer.__typename // "unknown")
           else .requestedReviewer.login | norm end) as $l
        | select([$ev[$i + 1:][]
            | select((.__typename == "PullRequestReview" and .submittedAt != null
                and ((.author.login // "") | norm) == $l)
              or (.__typename == "ReviewRequestRemovedEvent"
                and ((.requestedReviewer.login // "") | norm) == $l))] | length == 0)
        | {login: $l, at: .createdAt}])
    | group_by(.login)
    | map({login: .[0].login, at: ([.[].at | select(. != "requested")] | first // "requested")})
    | .[]
    | "\(.login)\t\(.at)"' || return 1
}

fetch_pending_json() {
  local reviewer='requestedReviewer { __typename ... on User { login } ... on Bot { login } ... on Team { name } }'
  gh api graphql -f query="
query {
  repository(owner: \"$repo_owner\", name: \"$repo_name\") {
    pullRequest(number: ${PR}) {
      reviewRequests(first: 100) { nodes { $reviewer } }
      timelineItems(last: 100, itemTypes: [REVIEW_REQUESTED_EVENT, REVIEW_REQUEST_REMOVED_EVENT, PULL_REQUEST_REVIEW]) {
        pageInfo { hasPreviousPage }
        nodes {
          __typename
          ... on ReviewRequestedEvent { createdAt $reviewer }
          ... on ReviewRequestRemovedEvent { createdAt $reviewer }
          ... on PullRequestReview { id submittedAt author { login } }
        }
      }
    }
  }
}"
}

# read_pending prints the pending reviewers not waived with --allow-pending and records waivers.
# Every step checks its own status: set -e does not apply inside a caller's || or $(...).
read_pending() {
  local json all login at
  json="$(fetch_pending_json)" || { echo "error: unable to read requested reviews for PR #${PR}" >&2; return 1; }
  printf '%s\n' "$json" >"$scratch/pending-json" \
    || { echo "error: unable to save the requested-review response for PR #${PR}" >&2; return 1; }
  all="$(printf '%s\n' "$json" | pending_reviewers)" \
    || { echo "error: malformed requested-review response for PR #${PR}" >&2; return 1; }
  local waived allowed
  while IFS=$'\t' read -r login at; do
    [[ -n "$login" ]] || continue
    waived=0
    for allowed in "${ALLOW_PENDING[@]}"; do
      [[ "$allowed" == "$login" ]] && waived=1
    done
    if ((waived)); then
      printf '%s\n' "$login" >>"$scratch/waivers" || return 1
    else
      printf '%s\t%s\n' "$login" "$at"
    fi
  done <<<"$all"
}

# print_new_waivers prints each waived reviewer once, however many reads recorded it.
print_new_waivers() {
  local login
  sort -u "$scratch/waivers" | while read -r login; do
    grep -qxF -- "$login" "$scratch/printed" 2>/dev/null && continue
    echo "waived pending review: $login"
    printf '%s\n' "$login" >>"$scratch/printed"
  done
}

fetch_thread_json() {
  gh api graphql --paginate -f query="
query(\$endCursor: String) {
  repository(owner: \"$repo_owner\", name: \"$repo_name\") {
    pullRequest(number: ${PR}) {
      reviewThreads(first: 100, after: \$endCursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          isResolved
          isOutdated
          path
          comments(first: 50) {
            nodes {
              author { login }
              body
              createdAt
              outdated
              url
              originalCommit { oid }
              commit { oid }
            }
          }
        }
      }
      reviews(first: 50) {
        nodes {
          id
          author { login }
          state
          body
          submittedAt
          commit { oid }
        }
      }
      latest: reviews(last: 5) { nodes { id submittedAt } }
      comments(first: 50) {
        nodes {
          author { login }
          body
          createdAt
        }
      }
    }
  }
}"
}

# read_threads fetches review threads and fails closed on a response of the wrong shape: a
# missing connection would otherwise render as no threads and count as zero unresolved.
read_threads() {
  local json
  json="$(fetch_thread_json)" || { echo "error: unable to read review threads for PR #${PR}" >&2; return 1; }
  printf '%s\n' "$json" | jq -se 'length > 0 and all(.[]; (.data.repository.pullRequest.reviewThreads.nodes | type == "array")
    and (.data.repository.pullRequest.reviews.nodes | type == "array"))' >/dev/null 2>&1 \
    || { echo "error: malformed review-thread response for PR #${PR}" >&2; return 1; }
  printf '%s\n' "$json"
}

# newest_review_at prints the newest submitted review time seen in a thread read.
newest_review_at() {
  jq -rs '[.[] | .. | objects | select(has("submittedAt")) | .submittedAt | select(. != null)] | max // ""'
}

# submitted_review_ids prints the sorted IDs of submitted reviews in a thread read.
submitted_review_ids() {
  jq -rs '[.[] | .. | objects | select(has("submittedAt") and .submittedAt != null) | .id] | unique | .[]'
}

# unseen_reviews <since> <thread-json-file> <pending-json-file> prints the IDs of submitted reviews
# in the pending read, at or after <since>, that the thread read did not include. Reviews can share
# a submittedAt, so a timestamp alone cannot tell a new review from one already read.
unseen_reviews() {
  jq -rn --arg since "$1" --slurpfile threads "$2" --slurpfile pending "$3" '
    [$threads[] | .. | objects | select(has("submittedAt") and .submittedAt != null) | .id] as $seen
    | $pending[].data.repository.pullRequest.timelineItems.nodes[]
    | select(.__typename == "PullRequestReview" and .submittedAt != null and .submittedAt >= $since)
    | .id as $id | select($seen | any(. == $id) | not) | $id // "?"'
}

# review_is_fresh succeeds when the newest review was submitted under 60 s ago: its inline
# comments may not have reached reviewThreads yet.
review_is_fresh() {
  jq -e --argjson now "$(now_epoch)" '
    [.. | .latest?.nodes[]?.submittedAt | select(. != null)] | last
    | . != null and ($now - fromdateiso8601) < 60' >/dev/null 2>&1
}

main() {
if [[ $# -lt 1 ]]; then
  echo "Usage: $0 <pr-number> [--wait-bots SEC] [--wait-reviews SEC] [--allow-pending LOGIN]..." >&2
  exit 1
fi

PR="$1"
shift
WAIT_BOTS=120
WAIT_REVIEWS=1200
ALLOW_PENDING=()
while (($# > 0)); do
  case "$1" in
    --wait-bots)
      WAIT_BOTS="$2"
      shift 2
      ;;
    --wait-reviews)
      WAIT_REVIEWS="$2"
      shift 2
      ;;
    --allow-pending)
      ALLOW_PENDING+=("${2%\[bot\]}")
      shift 2
      ;;
    --merge)
      echo "error: --merge removed; this script is fail-closed and will not merge" >&2
      exit 1
      ;;
    *)
      echo "unknown arg: $1" >&2
      exit 1
      ;;
  esac
done

if ! [[ "$PR" =~ ^[0-9]+$ ]]; then
  echo "error: PR number must be an integer, got: $PR" >&2
  exit 1
fi
if ! [[ "$WAIT_BOTS" =~ ^[0-9]+$ && "$WAIT_REVIEWS" =~ ^[0-9]+$ ]]; then
  echo "error: --wait-bots and --wait-reviews take whole seconds" >&2
  exit 1
fi
scratch="$(mktemp -d)"
trap 'rm -f "$scratch/waivers" "$scratch/printed" "$scratch/pending-json" "$scratch/thread-json"; rmdir "$scratch"' EXIT
: >"$scratch/waivers"

for dep in gh jq; do
  if ! command -v "$dep" >/dev/null 2>&1; then
    echo "error: required dependency not found: $dep" >&2
    exit 1
  fi
done

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

# Dynamically fetch required checks and repo info.
repo_owner="$(gh repo view --json owner --jq .owner.login)"
repo_name="$(gh repo view --json name --jq .name)"
pr_json="$(read_pr)"
revision="$(pr_revision <<<"$pr_json")" || { echo "error: missing PR base, live branch tip or head" >&2; exit 1; }
base_branch="$(jq -r '.baseRefName | @uri' <<<"$pr_json")"
head_oid="$(jq -r .headRefOid <<<"$pr_json")"

# Keep API errors and malformed responses distinct from a confirmed empty list.
# Never treat a failed discovery request as "no required checks".
if ! required_json="$(gh api "repos/$repo_owner/$repo_name/branches/$base_branch/protection/required_status_checks")"; then
  echo "error: unable to discover required checks for $base_branch" >&2
  exit 1
fi
if ! printf '%s\n' "$required_json" | jq -e '.contexts | type == "array" and all(.[]; type == "string" and length > 0)' >/dev/null; then
  echo "error: malformed required-check response for $base_branch" >&2
  exit 1
fi
mapfile -t REQUIRED_CHECKS < <(printf '%s\n' "$required_json" | jq -r '.contexts[]')
if [[ ${#REQUIRED_CHECKS[@]} -eq 0 ]]; then
  echo "warning: no required checks found for branch $base_branch; proceeding without checks verification" >&2
fi

echo "== PR #${PR} =="
jq '{url,title,state,isDraft,mergeStateStatus,baseRefName,baseRefOid,headRefOid}' <<<"$pr_json"

if [[ ${#REQUIRED_CHECKS[@]} -gt 0 ]]; then
  echo "== Required checks (fail-closed) =="
  # Official gate: only required contexts; watch until done; non-zero on failure.
  if ! gh pr checks "$PR" --required --watch --fail-fast --interval 15; then
    echo "error: required checks failed or did not complete successfully" >&2
    gh pr checks "$PR" >&2 || true
    exit 1
  fi

  # Re-fetch rollup after watch.
  pr_json="$(read_pr)"
  require_same_revision "$pr_json" "$revision"
  require_green_rollup "$pr_json"
  echo "required checks: green"
fi

checks_green_at="$(now_epoch)"
echo "== Bot floor wait (${WAIT_BOTS}s, for bots nobody requested; not a quality gate) =="
sleep "$WAIT_BOTS"

echo "== Requested reviews (wait up to ${WAIT_REVIEWS}s from checks green) =="
while :; do
  pending="$(read_pending)" || exit 1
  [[ -z "$pending" ]] && break
  (( $(now_epoch) - checks_green_at >= 10#$WAIT_REVIEWS )) && break
  sleep 15
done
print_new_waivers
if [[ -n "$pending" ]]; then
  printf '%s\n' "$pending" | while IFS=$'\t' read -r login at; do echo "pending: $login (requested $at)"; done
else
  echo "requested reviews: none pending"
fi

echo "== Review state (head ${head_oid:0:7}) =="

# Review thread state via GraphQL with pagination support (up to 100 items/page).
thread_json="$(read_threads)" || exit 1
if printf '%s\n' "$thread_json" | review_is_fresh; then
  # Inline comments can reach reviewThreads after their review; read once more.
  ids_before="$(printf '%s\n' "$thread_json" | submitted_review_ids)" || exit 1
  sleep 10
  thread_json="$(read_threads)" || exit 1
  ids_after="$(printf '%s\n' "$thread_json" | submitted_review_ids)" || exit 1
  if [[ "$ids_after" != "$ids_before" ]]; then
    echo "error: a review was submitted during this run (while its threads settled); re-run" >&2
    exit 1
  fi
fi
threads_seen_through="$(printf '%s\n' "$thread_json" | newest_review_at)"
printf '%s\n' "$thread_json" >"$scratch/thread-json" \
  || { echo "error: unable to save the review-thread response for PR #${PR}" >&2; exit 1; }

echo "--- Review bodies ---"
echo "$thread_json" | render_review_bodies

echo "--- General PR comments ---"
echo "$thread_json" | render_general_comments

echo "--- Inline threads ---"
echo "$thread_json" | render_inline_threads "$head_oid"

unresolved="$(echo "$thread_json" | count_unresolved_threads)"
echo "unresolved_threads=${unresolved}"

echo
echo "OPERATOR NEXT STEPS"
echo "  1. Evaluate each unresolved/current-head comment for credibility."
echo "  2. If credible and cheap: patch, push, re-run this script."
echo "  3. Reply on threads; resolve only after handling."
echo "  This script will not merge."

if [[ -n "$pending" ]]; then
  echo "error: requested review still pending after ${WAIT_REVIEWS}s; do not merge (re-run later, or --allow-pending LOGIN)" >&2
  exit 3
fi
if [[ "$unresolved" != "0" ]]; then
  exit 2
fi
# Re-read at enforcement: the bot wait and review collection take minutes,
# and an earlier CLEAN must not pass a PR whose base or head has moved, or
# that gained a review request, since.
pending="$(read_pending)" || exit 1
print_new_waivers
unseen="$(unseen_reviews "$threads_seen_through" "$scratch/thread-json" "$scratch/pending-json")" \
  || { echo "error: unable to compare reviews with the thread read for PR #${PR}" >&2; exit 1; }
if [[ -n "$unseen" ]]; then
  echo "error: a review was submitted during this run ($(printf '%s' "$unseen" | tr '\n' ' ')); its threads were not read; re-run" >&2
  exit 1
fi
if [[ -n "$pending" ]]; then
  printf '%s\n' "$pending" | while IFS=$'\t' read -r login at; do echo "pending: $login (requested $at)"; done
  echo "error: requested review still pending at the final re-read; do not merge" >&2
  exit 3
fi
final_json="$(read_pr)"
require_same_revision "$final_json" "$revision"
if ! jq -e '.state == "OPEN" and .isDraft == false' <<<"$final_json" >/dev/null; then
  echo "error: the pull request must be open and out of draft" >&2
  exit 1
fi
require_green_rollup "$final_json"
require_clean_merge_state "$(jq -r .mergeStateStatus <<<"$final_json")"
echo "Review checks passed for PR #$PR at $head_oid. A maintainer must authorize any merge."
exit 0
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
