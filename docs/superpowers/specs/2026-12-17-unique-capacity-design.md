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
