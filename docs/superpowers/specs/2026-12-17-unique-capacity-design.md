# Unique capacity across conflicting observations

## Problem

Two configured members can report the same stable ID. The snapshot adds both RAM
observations, placement can rank both, and clearing the ledger target still allows
ordinary grants by name. A partial observation can also inflate totals. A route
that answers is useful diagnostic evidence even when it cannot support a grant.

## Design

- Keep configured rows, contact status, raw measurements and route counts.
  Multiple endpoints on one configured member already yield one observation.
  Keep the existing preference for configured observations over learned aliases.
  Detect conflicting name claims before dropping aliases. A matching learned
  duplicate must neither add capacity nor disqualify the configured owner.
  Without a configured owner retain conflicting learned observations and
  exclude all claimants, regardless of input order.
- Use one shared classification over the full retained set before any candidate
  filtering. Compare trimmed, case-folded names and observed stable IDs. Block
  every member of a duplicate name or stable ID, including partial claimants.
  Check configured pins against observations and retain contradictory name
  claims, including those seen before deduplication. A pin is never observation.
  A complete row missing its configured identity is ineligible. Also withhold
  capacity when an unresolved claim for that same name survives discovery,
  even if it came from a hint. Neither case upgrades the hint to an identity.
  A legacy row without any such claim retains its ordinary name-based behavior.
  An ambiguous name must not hide a second conflict on the same physical ID.
- Persist a bounded exclusion reason on affected node facts so a serialized
  snapshot or a filtered subset cannot silently restore eligibility. Degrade the
  snapshot and warn for each identity conflict. Clear conflicting reservation
  targets in both representations. Recompute from fresh observations on recovery.
  Recheck visible collisions in raw or legacy input even without the new field.
  A missing binding for an observed ID in an assembled snapshot cannot authorize
  an ordinary grant by name. Keep compatibility for an otherwise unambiguous
  complete legacy node without a stable ID. No new managed authority.
- Only complete, nonconflicting observations with resources contribute RAM or
  device totals, reservable or allocatable capacity, task placement or new
  snapshot-backed ordinary grants. Apply this to the reservation overlay and
  cluster HTTP summary too. Keep per-route measurements separate from derived
  allocatable values. A tool bootstrap exception cannot override this exclusion.
  Explain rejection before ranking, including spread and pinned placement.
  Check the full input before subsetting. Task context fallbacks must respect
  exclusions too. Preserve conflicts across overlays and snapshot serialization.
  The same identity check applies to model placement, serving picks and named
  starts before dispatch. Require a complete resource observation for a
  named start. Keep stop and inspection available.
- Keep commitments through quarantine. Attribute a bound charge to its unique
  proven target or retain it by original name otherwise. Count each charge once
  in the aggregate even for repeated, missing or resource-less rows. Preserve
  existing parent adjustments, managed refusals and normal release behavior.
  Use this same attribution for ledger summaries, available RAM and both
  admission budgets when a name is reused and when its former owner returns.

## Non-goals

No new route selection, discovery protocol, managed enrollment, new identity
source, freshness policy, remote execution changes or ledger format. Legacy
records cannot reconstruct hidden evidence never recorded by the producer.
This covers snapshot capacity, task placement and ledger admission, not a new
authorization policy for independent inventory or advisory model catalogs.

## Alternatives

First-wins selection makes grants depend on collection order. Counting one
arbitrary claimant hides a conflict. Removing rows loses failure and route
evidence. Clearing only the target leaves ordinary grants available.

## Research

[Snapshot assembly](../../../internal/snapshot/snapshot.go) already merges name
claims before deduplication. [Discovery](../../../internal/discovery/udp.go)
preserves aliases and pin evidence. The [ledger](../../../internal/reservation/ledger.go)
and [overlay](../../../internal/snapshotview/overlay.go) each count provers
independently. Replace divergent eligibility rules with a linear pass over rows
and claims using the existing normalization rules. This is a correctness change
with no throughput claim.

## Verification

Exercise both input orders, normalized collisions, partial and mismatched pins,
a conflict hidden by alias removal, multiple endpoints, independent healthy
capacity and recovery. Check snapshot warnings, counts and targets, serialized
and filtered views, CLI and HTTP device totals, placement and explanations, ordinary and managed
refusals, historical charges and isolated ledger state. Run Go tests with
isolated homes, focused race tests and repository checks. Use synthetic fixtures.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: dd1cb6b2097e03b5f9e37d50741f4e4084647b55
Date: 2026-12-17
Verdict: approve-with-changes

1. Clarify learned-only conflicts in both orders. Fixed in aa3bbdd6.
2. Test original-name charge fallback at admission and after recovery. Fixed in aa3bbdd6.
3. Include CLI device totals alongside HTTP. Fixed in aa3bbdd6.

Note: The reviewer reproduced the collisions, lost charge and excess devices in a disposable clone. The author reran those probes. The missing-identity question is resolved above for pins, unresolved hints and legacy rows.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: 253806a76a369a4d6ebaefabfc0e0be43e7492f2
Date: 2026-12-17
Verdict: revise

1. A discarded learned name could hide a second stable ID collision. Fixed in 3bf66057.
2. Case changes to a reused name could lose a historical charge. Fixed in 3bf66057.
3. A valid suppressed alias disappeared from lease admission. Fixed in 09b8dfcf.
4. Rechecking a raw snapshot left contradictory totals, bindings and health. Fixed in 3bf66057.
5. The state fallback lost reservations for absent rows. Fixed in 09b8dfcf.
6. The spec review note failed the format check. Fixed in 3bf66057.
7. The state fallback failed the documented behavior check. Fixed in 3bf66057.

Questions:
- Can a partial observation start a named model? Verified: TestUniqueCapacityPartialModelStart checks refusal before dispatch in 09b8dfcf.

Note: The reviewer inspected the diff, ran focused tests and race checks and wrote six additional probes.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: 253806a76a369a4d6ebaefabfc0e0be43e7492f2
Date: 2026-12-17
Verdict: revise

1. Name suppression could mask an overlapping learned identity. Fixed in 3bf66057.
2. A normalized name match could escape a prior commitment. Fixed in 3bf66057.
3. A matching learned alias could no longer prove its lease name. Fixed in 09b8dfcf.
4. The intent planner could accept conflicting names with different casing. Fixed in 09b8dfcf.
5. An owner with proven identity but missing resources lost its existing charge. Fixed in 09b8dfcf.
6. Overlaying legacy snapshots left stale totals and target bindings. Fixed in 3bf66057.
7. The spec review note failed validation. Fixed in 3bf66057.
8. The documented state fallback condition no longer matched. Fixed in 3bf66057.

Note: The reviewer checked discovery with stubbed observations, admission, intent and overlay behavior, ran focused race tests and supplied seven independent probes. No open questions.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: 09b8dfcfaeafed5afc55139b9ea3dab927dbb594
Date: 2026-12-17
Verdict: approve-with-changes

1. A suppressed alias still authorized admission after another owner appeared for its target. Fixed in a3ebbae0.

Note: The original six probes, local documentation and spec checks, and focused race tests passed. Two additional in-memory probes exposed the remaining alias issue.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: 09b8dfcfaeafed5afc55139b9ea3dab927dbb594
Date: 2026-12-17
Verdict: approve

Note: All seven probes passed unchanged in a separate checkout. The reviewer also checked valid and ambiguous aliases, daemon admission, the spec and documentation. No findings or questions.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: a3ebbae09fd3c97d1642b95687d9bc469cf124ea
Date: 2026-12-17
Verdict: approve

Note: The reviewer read the three changed files and reran both alias probes and the lease admission test. The disputed alias was revoked and an unrelated binding survived. No findings or questions.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: a3ebbae09fd3c97d1642b95687d9bc469cf124ea
Date: 2026-12-17
Verdict: approve-with-changes

1. A new name claim could contradict a hidden alias while its owner stayed eligible. Fixed in e0304623.

Note: All seven original probes passed. An additional comparison of fresh and rechecked views reproduced the remaining issue when a claim changed in memory.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: e0304623f8173845c4d06195dbf57f3680f37e43
Date: 2026-12-17
Verdict: approve

Note: The reviewer inspected the last two changed files and ran the unchanged independent probe and the new regression. Matching, empty, contradictory and unknown claims behaved as expected. No findings or questions.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: e0304623f8173845c4d06195dbf57f3680f37e43
Date: 2026-12-17
Verdict: approve

Note: The reviewer read the incremental name claim fix and ran the hidden alias regression and the committed lease name test in a fresh checkout. Fresh and rechecked views agreed. No findings or questions.

Kind: diff
Reviewer: fresh-context subagent C (Claude Code)
Model: Anthropic Claude
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: e0304623f8173845c4d06195dbf57f3680f37e43
Date: 2026-12-17
Verdict: approve-with-changes

1. Minor: when nodes exist but none is eligible, the task context block says "No nodes found in cluster." (cmd/axis/task.go:753-756 and 711-714, from selectContextNode at task.go:945). A probe with two unreachable nodes fails at Head and passes at Base. Use a distinct message when the snapshot has nodes, and list each node's status or capacity_conflict. Fixed in 75a5c1be.

Questions:
- Should per-node listings follow the same charge attribution? Ledger.EntriesForNode (ledger.go:959-969, used by mcp/reservations.go:68) still filters on the raw entry name, so it can disagree with NodeSummaryFor after a target moves. The same mismatch exists at Base. open: deferred by the operator as a follow-up; per-entry listings are outside the surfaces this spec names, and the behavior predates it.
- Should readers bound a persisted capacity_conflict? It is copied verbatim from cached JSON into warnings (capacity.go:43-45, 132). Producers write fixed strings. verified: CapacityView caps a read-back reason at 128 bytes on a rune boundary in ba815f82; TestCapacityViewBoundsPersistedConflictReason checks that node facts and new warnings stay bounded and the node stays excluded. Persisted warnings were not bounded until da8bcb13; see subagent F's finding 1.

Note: The reviewer ran make test and hack/ci-preflight.sh in a fresh clone at Head (both exit 0) and wrote its own classification, serialization and ledger probes outside the repo. Every design bullet maps to code. The partial-node Ollama bootstrap removal matches the spec. Not probed: no real daemon, cluster or network.

Kind: diff
Reviewer: fresh-context subagent D (Claude Code)
Model: Anthropic Claude
Base: 034e3c1ffdf9fadd4ae782d0ed792a8b99cbb768
Head: e0304623f8173845c4d06195dbf57f3680f37e43
Date: 2026-12-17
Verdict: approve-with-changes

1. Major: an unreachable or partial node with a stable_id pin or a beacon ID is reported as an identity conflict. A row with no Identity records an empty observation, and discovery attaches the node's own pin claim to every row (discovery.go:286, udp.go:333), so snapshot.go:34 marks the name disputed. A probe with an unreachable pinned node and a partial one gives both "capacity excluded: conflicting name before deduplication". Capacity stays excluded either way, but the output reports a conflict nobody observed. Treat an empty observation from a row that is not complete as not observed, keep refusing a complete row that lacks its pinned identity, and add a test that an unreachable pinned node gets no identity_conflict. Fixed in 75a5c1be.
2. Minor: the task context block says "No nodes found in cluster." when nodes exist but none is eligible (task.go:945 and 755). This is the same defect as subagent C's finding 1. Fixed in 75a5c1be.

Questions:
- Does a partial collection normally carry an Identity? If so, finding 1 is limited to unreachable rows and partial rows without one. verified: by reading internal/facts/remote_bundle.go at ba815f82, lines 241-247 set Identity from the bundle's identity key independently of the partial status set at line 429, so a partial row carries an Identity whenever its identity probe returned. Finding 1 therefore affected unreachable rows and partial rows whose identity probe failed; 75a5c1be covers both.
- Are the two diff reviews recorded? verified: the GPT diff blocks above were added after e0304623, so the reviewer, reading the spec at Head, did not see them.

Note: The reviewer ran make test, make lint, the repository gates and focused race tests in a fresh clone at Head, all exit 0, and wrote probes outside the repo for legacy nodes, case-variant names, pinned unreachable nodes and the context block. The author of these blocks confirmed finding 1 by reading snapshot.go:26-37 and discovery.go:286 at Head.

Kind: diff
Reviewer: fresh-context subagent E (Claude Code)
Model: Anthropic Claude
Base: f2850a4f
Head: b4fb96e2
Date: 2026-12-17
Verdict: approve-with-changes

1. Major: a configured node that is down but visible through mesh with a matching stable ID was still reported as "target does not match observation". The unobserved row inherited the target its learned alias supplied (snapshot.go:90), and the target check in CapacityView was not gated on observation. A probe with an unreachable pinned or unpinned row plus a matching learned alias reported the conflict in both orders. Fixed in fb35b28c.
2. Minor: the ineligible-node listing called a stale complete node "complete" under a header saying no node is complete, because it judged eligibility through CapacityView while selection used DecisionView. declined: does not apply on this branch, which has no DecisionView or CapacityUnavailable (grep of internal/models at fb35b28c finds neither); the fix belongs with the change that adds staleness exclusion and lands there, not here.

Questions:
- Should the JSON output of task context also explain an ineligible cluster? It still returns an empty node with no reason. open: an empty node is "not observed", which the Truth Rule allows; a reason field is an output-schema change and needs its own spec.
- Does a partial collection normally carry an Identity? verified: answered under subagent D's questions above, by reading internal/facts/remote_bundle.go.

Note: Reviewed on fix/observation-safety-v9, where f2850a4f..b4fb96e2 holds the commits ported here as 75a5c1be and 9757f52d. The reviewer ran make test, make lint and the repository gates in a fresh clone at Head, all exit 0, and probed matching aliases, pinned and unpinned rows, input order and stale nodes. Its ci-preflight run had not finished when it reported.

Kind: diff
Reviewer: fresh-context subagent F (Claude Code)
Model: Anthropic Claude
Base: 75a5c1be
Head: fb35b28c
Date: 2026-12-17
Verdict: approve-with-changes

1. Minor: a persisted identity_conflict warning was not bounded on read-back, and RecheckCapacity appended the bounded copy beside it. A JSON round-trip probe with a 4096-byte reason left two warnings for the node, of 4115 and 147 bytes. Fixed in da8bcb13: RecheckCapacity drops stored identity_conflict warnings and rebuilds them from the rechecked rows (both producers derive them from the row's reason), and TestRecheckCapacityRebuildsPersistedConflictWarnings covers it.
2. Minor: the cached-snapshot target gate in CapacityView had no test of its own. Removing it left the models and snapshot tests green. Fixed in da8bcb13: TestRecheckCapacityIgnoresStaleTargetOnUnobservedRow fails with the gate removed and passes with it.
3. Minor: the review record cited pre-rebase SHAs (34283609, 2c1271ef) and had no block for review E. declined: already fixed at the PR head in bf3ebc7b, which maps the SHAs to 75a5c1be and ba815f82 and records review E (grep of this spec at da8bcb13 finds neither old SHA); the reviewer read the spec at fb35b28c, before that commit.

Questions:
- Could a reason whose first 128 bytes are all UTF-8 continuation bytes pass through whole? became a fix in da8bcb13: such a reason becomes "invalid conflict reason", and TestCapacityViewBoundsReasonWithoutRuneStart covers it.
- Is the internal/manageddeploy race timeout under ci-preflight a host flake? open: the package is untouched by this change and passed alone under -race in 192 s in the reviewer's clone; this PR's CI and the author's ci-preflight at bf3ebc7b passed it.

Note: The reviewer ran focused tests, make lint, race tests on models and snapshot, the public boundary and verify-specs in a fresh clone at Head, all exit 0. It confirmed fb35b28c's regression test by reverting the fix, and probed cached read-back with JSON round trips. Its ci-preflight timed out in internal/manageddeploy, as noted above.
