# Managed prepare under a gateway grant

## Problem

The gateway admission check and target journal commit are separate events.
An exclusive namespace can change between them. A lost reply can also leave
the gateway holding a grant that the target has never recorded.

## Non-goals

This change covers the target's first-create prepare stage. Capacity, native
dispatch and route mutation need stage-specific integration. Production
enrollment, the gateway transport and effects after prepare remain separate.
Existing ungated package fixtures and historical journal readback keep their
current behavior. They are not a basis for operator enrollment.

## Design

Reserve one persistent prepare intent under the protected operation journal
lock before invoking a gateway owner. Derive its ID from the signed decision
and pin the exact operation, deployment, target, gateway, configured enrollment
generation, and ordered alias vector. Require a canary whose aliases are all
never-created. Reverify the signed plan and its target binding on every entry.
The owner is supplied only by protected service construction. Its contract
requires independently authenticated exact grants and closure responses
from the same authority as the effective gateway writer. Issuance atomically
compares the full alias vector and holds the namespace against every writer,
revocation, and overlapping grant until terminal outcome or the decision's
expiry, whichever comes first. The target commits success only while one
bounded owner call still fits before that expiry, so its finish can reach the
owner before the hold lapses; otherwise it records an expired abort. A
missing or conflicting reply authorizes no local progress.

Use one local journal lock for prepare, commit, recovery and abort. Provision
its permanent lock separately. For grant-enabled operations pin the lock and
directory identities and use descriptor-relative reads and durable writes.
Persist intent, then receive an exact grant, then recheck cancellation,
approval expiry, pinned policy and maximum plan age. Check the retained
ledger binding. Commit the prepared
operation and its terminal outcome atomically in that journal. The terminal
outcome includes its exact grant and a digest of the immutable prepared
receipt. After confirming durability, submit that outcome for acknowledgment.
Persist the confirmed acknowledgment before returning preparation success.
An unacknowledged prepare is unavailable to capacity, dispatch and migration.
Competing decisions for one operation or deployment must wait or conflict.
Migration refuses any pending intent or terminal record without a confirmed
owner closure, even when the prepared-operation map is empty. Downstream
eligibility checks sync the journal directory under the bound lock. A visible
acknowledgment after rename but failed directory sync is not yet evidence.

Exact retries reestablish durability before another external call. Recover
an issued grant or its closure using the same intent, including after expiry.
A stale intent with no committed operation durably records terminal abort.
The owner processes that abort against the exact intent, closing any earlier
grant or recording a permanent refusal to issue one. It serializes abort
with delayed issuance and returns the exact closure. Missing readback or a
transient error cannot stand in for that closure. Abort and commit are mutually exclusive under the same durable
journal lock. A delayed handler must reload and honor the outcome. A socket
failure or unknown outcome does not authorize release. Retain the recovery
record. Historical records without grant authority remain readable. A
grant-enabled controller refuses to resume them as gated preparations.

## Alternatives

A point-in-time inspection can supply diagnostics but leaves the race before
commit. A lease that releases automatically on timeout can race a delayed
commit. A separate target database would require atomic cross-store writes
for the prepared receipt. Store the new transition with the existing receipt.

## Research

The disposable canonical registry and modeled target trial exercised lost
grant replies, transaction commit before acknowledgment, lost closure replies,
and abort racing a delayed writer. This design ports the prepare transaction
to the existing AXIS journal. Use Go's directory-relative file APIs to bind
writes to the checked store owner and reuse the journal locks already used by
capacity and launch. Compare outcomes across independent process reopen.
[PostgreSQL locking](https://www.postgresql.org/docs/current/explicit-locking.html)
[Go os.Root](https://pkg.go.dev/os#Root)

## Acceptance

Verify the intent is durable before issuer entry. Lose both grant and closure
replies and recover the same records after reopen with no duplicate prepare.
Cross expiry and the maximum plan age separately during delayed issuance.
Verify terminal abort and refusal of a delayed
prepare. Reject a mismatched grant or closure, mixed present and absent alias
vectors, foreign gateway generations, stale lock identities, and competing
operations. Confirm that an unacknowledged record cannot reach capacity,
native launch or migration. Inject an acknowledgment write failure after
rename and exercise direct downstream calls before and after re-sync.
Replace the lock or directory and reopen from a new process, requiring
refusal of the changed store identity. Keep the existing hermetic and legacy tests green.

## Review

Kind: spec
Reviewer: prepare_spec
Model: OpenAI GPT
Base: 71965277b90fa2f8ee4fc9aff8997b49c84f34ef
Head: 98fe517edd8f67198776c5f9ae6b3d916a0d3aa5
Date: 2026-12-09
Verdict: approve

Questions:
- Where is the private registry trial? open: the artifact remains outside this review's independent verification.

Note: Namespace fencing, migration and freshness findings were fixed in adb4408ed292fd639a2a3d1096539942c815487e. Downstream durability was fixed in 98fe517edd8f67198776c5f9ae6b3d916a0d3aa5. Focused baseline tests passed in a fresh clone.
