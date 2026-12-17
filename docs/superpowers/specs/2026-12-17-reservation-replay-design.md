# Single-use local reservations and lost replies

## Problem

A lost reply can turn an omitted ID into two charges. Reusing a released ID
lets old cleanup delete or heartbeat a new grant. A frozen clock and the same
execution reference make those grants indistinguishable. A failed standalone
release can also persist an unrelated expiry sweep.

## Non-goals

This is a local single-authority trial. No automatic retries or dispatch,
principal enrollment, cross-store routing, managed-format change, execution
migration, or deployment. The isolated HTTP operator already has full ledger
access. Keep the existing authentication checks on each call. A reference,
operation ID or execution string never authenticates a separate tenant. Do
not expose this protocol as multi-user recovery. Require a private cooperative
store, current writers only, no rollback, external file replacement or cloned
processes. No conversion of pre-trial history or claim about earlier requests.

## Design

1. **Physical identity.** The existing entry ID is the sole lifecycle key.
   Prepared grants use fresh cryptographically random slash-free lease IDs
   in a reserved domain. Keep explicit legacy IDs as one-shot physical handles
   for compatibility. Reject collisions, managed/reserved input, ambiguous
   paths and invalid text. Store bounded SHA-256 fingerprints of spent handles
   including active ones in an issuer-only v2 envelope. Validate the history
   on reload, refuse old or malformed envelopes, preserve it in both release
   images and fail closed at the size limit. Never evict history. Never renew
   an inactive issuer record. Reject missing or reversed liveness timestamps.
   Keep a per-process time floor so observed inactivity cannot reverse.
   Require trustworthy time across restart. Reject literal URL query,
   fragment, percent and replacement characters in physical IDs. Keep
   existing capacity and rollback checks.
2. **Operations.** On the authenticated reservations POST for the isolated
   issuer, add explicit prepare, grant, cancel and status actions. Prepare
   freezes the validated ordinary request (including optional caller reference,
   target identity and optional bounded TTL). Return a distinct random
   operation ID, physical ID and short deadline before any write. Store only
   bounded, expiring local preparations per issuer. Grant takes the exact
   pair alone, consumes it once before admission and uses the frozen request.
   Reject payload overrides, unknown actions, missing IDs and cross-instance
   attempts. Recheck target and capacity under the writer lock. No failed
   attempt becomes available again. Cancellation may only consume an idle
   preparation. Reject duplicate grants with a conflict, including concurrent
   ones. An uncertain outcome requires inquiry. Keep no second charge log.
3. **Recovery.** Status reports pending preparation or in-progress for a
   matching pair. Read a locked committed view by exact physical ID even
   after restart. Report current liveness and original commitment without
   attributing a historic operation. Absence or ambiguity requires
   reconciliation. Never restore rollback state on inquiry, write, reclaim,
   extend, dispatch or emit success. No lookup by untrusted owner fields.
   The operator can inspect the existing listing if both IDs were lost.
4. **Legacy safety.** For HTTP and standalone triangle requests without an
   ID, bind a single-use fallback to the canonical request including surface,
   stable request fields and requested duration, excluding retry-time clocks.
   Identical intent must use fresh explicit IDs or preparation for new work.
   For the standalone ledger, keep managed and ordinary entry encodings
   unchanged. Under the writer lock, durably spend a bounded fingerprint for
   every new ordinary grant, including direct execution, before committing
   capacity. Use the private permanent writer lock for this append-only
   history. Refuse cross-path reuse in either direction. Validate
   file identity and records, sync before granting and refuse uncertainty
   or exhaustion. A crash can burn an ID without a charge. Never truncate
   or replace that lock. No mixed writers or support for previously retired
   IDs. Use existing read-only listing for standalone recovery. Remove the
   release pre-sweep. Keep isolated snapshots fenced from standalone writes.

## Alternatives

Timestamps and caller IDs cannot distinguish identical intent. A volatile
cache alone cannot protect legacy handles across restart. Storing retry
fields on each entry breaks strict readers and loses history on deletion.
Replaying success from memory could describe a released lease.

## Research

The [issuer release protocol](../../../internal/reservation/issuer.go) keeps
the prior charge through sync. [Managed preparation](../../../internal/manageddeploy/prepare.go)
and [activation](../../../internal/manageddeploy/activation.go) separate
preparation and consumption. [Strict decoding](../../../internal/persist/strict_json.go)
constrains compatibility. No performance optimization is proposed. Bounded
history scans and a sync prioritize correctness in the local trial.

## Verification

Run the separate 39-case local characterization pack (11 HTTP, nine MCP,
19 issuer cases) for lost replies, racing retries, frozen/reversed clocks,
expiry, subprocess crash and release replay. Commit regression tests with
headroom for two grants that check one charge after reopening. Test execution
first, then expiry, snapshot reuse refusal and delayed execution cleanup
beside a fresh unrelated grant using separate ledger instances. Repeat in
reverse with a snapshot grant, release, reopen and direct reuse refusal.
Use a fresh child ID for the second parent-credit fixture so the spent-ID
check cannot mask the capacity assertion. Assert spent-ID refusal separately.
For replacements requiring a
second grant under the same reference, explicitly prepare fresh intent and
assert different physical IDs while preserving stale actions. Cover altered
payloads, contention, expiry, cancellation, uncertainty, restart, auth,
read-only status, malformed history, exhaustion and managed isolation.
Run focused tests, the repository suite and race detector locally. Keep
automatic retries disabled regardless of results.

## Review

Kind: spec
Reviewer: Fresh-context local reviewer A
Model: OpenAI GPT
Base: b4fb96e2c24e2d6b2508578204030023146c7ba3
Head: a1cc848824cfdb754cd7ff059bc663cb070ebdc6
Date: 2026-12-17
Verdict: revise

1. An expired execution ID could be reused by a standalone snapshot grant. Fixed in 77210896.

Questions:
- Which fixtures cover lost replies? Verified: the external local pack runs 11 HTTP, nine MCP and 19 issuer cases. The revised spec also calls for committed regression tests.

Note: Static review of the spec and reservation, execution, HTTP and MCP source.

Kind: spec
Reviewer: Fresh-context local reviewer B
Model: OpenAI GPT
Base: b4fb96e2c24e2d6b2508578204030023146c7ba3
Head: 77210896f509e33527edd8998a71d76e0800797d
Date: 2026-12-17
Verdict: approve-with-changes

1. Separate the second parent-credit case from retired-ID refusal. Fixed in aeb19691.
2. Specify snapshot-first replay coverage too. Fixed in aeb19691.

Note: Static review of admission, rollback, HTTP, MCP and existing test fixtures.
