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
- Use one shared classification over the full retained set before any candidate
  filtering. Compare trimmed, case-folded names and observed stable IDs. Block
  every member of a duplicate name or stable ID, including partial claimants.
  Check configured pins against observations and retain contradictory name
  claims, including those seen before deduplication. A pin is never observation.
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
- Keep commitments through quarantine. Attribute a bound charge to its unique
  proven target or retain it by original name otherwise. Count each charge once
  in the aggregate even for repeated, missing or resource-less rows. Preserve
  existing parent adjustments, managed refusals and normal release behavior.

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
and filtered views, HTTP totals, placement and explanations, ordinary and managed
refusals, historical charges and isolated ledger state. Run Go tests with
isolated homes, focused race tests and repository checks. Use synthetic fixtures.

## Review
