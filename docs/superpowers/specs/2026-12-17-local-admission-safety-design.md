# Source evidence, refresh cancellation and local admission

## Problem

A freshly assembled snapshot can contain an old observation. The ordinary
ledger copies RAM limits without their source time. A cancelled daemon may
still have a manual collector with a different parent. A transaction lock
orders writes but permits successive independent issuers, and a stale Save
can overwrite a more recent grant.

## Design

1. Use the observer's original NodeFacts.CollectedAt for direct core evidence.
   Require a complete, conflict-free row with resources, positive total RAM
   and a nonzero, nonfuture source time for new snapshot-backed RAM grants.
   Expire core evidence at 90 seconds, or sooner for a tighter consumer such
   as the existing snapshot lease window. Validate both source and envelope
   on that path. Retain the earliest deadline and check again under the writer
   lock at the decision, including after contention. Revocation orders with
   the decision and its write. Keep existing charges visible on expiry.
   Manual numeric limits are for legacy callers without a snapshot. Managed
   admission keeps its separate live observation and bound-store rules.
2. Record additive, independent runtime measurement time and coverage for
   direct collectors. Project expired or unavailable capabilities away before
   decisions, including GPUs, tools, engines and models, without penalizing
   eligible CPU-only work. The runtime deadline is 120 seconds. A missing
   group in older data cannot prove a capability. Keep raw observations
   separate. Re-evaluate at live and cached snapshot boundaries, including
   session cache hits, placement and execution. Do not renew source times at
   assembly, cloning, serialization, overlay or cache read. Preserve original
   identity evidence and publish clear degradation reasons. A diagnostic
   record on its own cannot grant a lease. Keep existing legacy display and
   direct raw ranking interfaces usable where no snapshot authorizes work.
3. Bind refresh work to daemon lifetime as well as its caller. Refuse new
   work after cancellation, cancel in-flight collection on invalidation,
   discard obsolete queued triggers and drain workers before reporting stop.
   Recheck before publication. Preserve distinct independent queued work if
   only one requesting watcher stops. Do not start new probes from a canceled
   discovery queue. Preserve a diagnostic result for unstarted observations.
4. Use a separate, opt-in ordinary issuer for an isolated, prequalified local
   ledger. Require exclusive lifetime ownership besides the transaction lock.
   Bind the directory and both lock identities, recheck before writes, and
   fail closed on replacement or loss. Use a distinct on-disk discriminator
   so standalone ledgers cannot take over between owners, including after a
   crash. Do not auto-enroll existing stores. Provide an internal daemon
   construction path that acquires ownership before loading, refuses a
   contender regardless of socket and releases only after intake and writers
   drain. On recovery reload durable commitments without silently reclaiming
   uncertain work. Start without capacity until a new observation. Allow
   only ordinary grants against unique observed bindings in this trial.
   Preserve the existing authenticated daemon grant entry point. Standalone
   writers must refuse the isolated ledger. Avoid stale Save overwrites and
   reject duplicate committed IDs before indexing also on legacy reload.
   Preserve existing managed entry validation. Do not weaken managed checks.
   Disable engine intent admission for the isolated store. Neither publication
   nor verification may import commitments from a default ledger. Allow no
   ambient parent credit on isolated grants or published views. Keep isolated
   commitments charged through every reload, refresh and pruning pass, even
   after heartbeat expiry, until explicit owner release. A failed durability
   acknowledgement after replacement must never report success or remove
   the observed charge from the issuer's accounting.

## Non-goals

No operational enrollment, new listener, configuration change or automatic
migration. No remote observation protocol, scheduler, mixed-writer site
qualification, old binary or OS isolation guarantee, network retry protocol
or global exclusion across separate stores. The isolated constructor assumes
a private local directory, cooperating binaries and stable local file locks.
Live deployment requires independent external control of writer access.
These changes address direct observations and local allocation only.

## Alternatives

A shorter cache TTL still renews old inputs. Waiting for a periodic tick
leaves a window after expiry. Cancellation of one watcher cannot stand in
for shutdown. A transaction lock alone allows alternating writers with
different accepted snapshots. A lifetime lock alone cannot protect the
restart gap.

## Research

[Collectors](../../../internal/facts/remote.go) already timestamp the start
of direct observation. [Snapshot assembly](../../../internal/snapshot/snapshot.go)
assigns a fresh envelope. [Ordinary admission](../../../internal/reservation/ledger.go)
already reloads under a writer lock and checks a standalone snapshot deadline.
Reuse the [bound store](../../../internal/reservation/managed_store.go) and
[refresh queue](../../../internal/daemon/daemon.go) patterns. Keep the
eligibility pass linear and avoid network calls on cached reads. This is a
correctness change without a performance claim.

## Verification

Start with a failing fresh-envelope, stale-core test. Exercise exact
deadlines, future and missing times, incomplete evidence, stale runtime with
fresh CPU, serialization, repeated reads and lock contention with a controlled
clock. Use channel barriers for blocked manual work, cancellation, invalidation,
queued work, churn and shutdown. In disposable directories test contention
across processes, rejected standalone writes, stale Save, changed locks,
abrupt owner exit, recovery of charges and refusal until new observations.
Include a different default ledger, inherited parent credit, recovery after
heartbeat expiry, pruning, a second restart and failure after replacement.
Run hermetic Go tests, race detection, builds, lint and local repository gates.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: b87f9941af79c2b26e06820051d786c41077a377
Date: 2026-12-17
Verdict: revise

1. Engine admission could use commitments from a different store. Fixed in a5b32b62.
2. Reconciliation could drop recovered commitments on first refresh. Fixed in a5b32b62.
3. Ambient parent credit could understate both grants and published charges. Fixed in a5b32b62.

Note: The reviewer inspected the pinned source and the proposed design.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: 8f55d5550b1e07d025e0bd5ccc1f4548118bfa0d
Date: 2026-12-17
Verdict: approve

Note: The reviewer checked all three changes and the added test requirements against the original findings. No open questions.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: c6c53e4655a86370c4e8960d28c8ca8bc454abb3
Date: 2026-12-17
Verdict: revise

1. A cached runtime replaced isolated charges with an ordinary writer. Fixed in 75f17cb7.
2. A failed release could drop a charge on reload. Fixed in 75f17cb7.
3. A successor could accept a predecessor's observation. Fixed in 75f17cb7.
4. A model-name launch could dispatch after expiry. Fixed in 75f17cb7.
5. Canceling the newest watcher discarded an independent request. Fixed in 75f17cb7.
6. The transaction wait exceeded the source deadline. Fixed in 75f17cb7.
7. Published model plans accepted undated inputs. Fixed in 75f17cb7.
8. Missing runtime coverage removed capabilities silently. Fixed in 75f17cb7.

Note: The reviewer read the full change, ran focused race checks and reproduced all eight cases in a disposable checkout.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: c6c53e4655a86370c4e8960d28c8ca8bc454abb3
Date: 2026-12-17
Verdict: revise

1. The default cache lost a serialized trial charge and admitted a second grant. Fixed in 75f17cb7.
2. Failed release durability allowed reassignment after reload. Fixed in 75f17cb7.
3. A pending trigger retained only the most recent owner. Fixed in 75f17cb7.
4. Background and HTTP refresh hints could cancel themselves on enqueue. Fixed in 75f17cb7.

Note: The reviewer inspected the change and reproduced the cache, release and two queue failures under the race detector.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: 6e0b65bcd6287a0c158b727332dbd48078b2f2c9
Date: 2026-12-17
Verdict: revise

1. Shutdown could prevent restoration after the last release sync failed. Fixed in 7b7a9a31.

Note: The eight earlier probes passed. The combined shutdown and sync failure reproduced three times.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: 6e0b65bcd6287a0c158b727332dbd48078b2f2c9
Date: 2026-12-17
Verdict: revise

1. A sealed issuer could lose the original charge at takeover after a cleanup sync error. Fixed in 7b7a9a31.

Note: The four earlier cases passed. The reviewer independently injected shutdown at the final sync and confirmed the new failure under the race detector.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: c4b57baf570e0e1ba78e608fbdf1a7f3074d154e
Date: 2026-12-17
Verdict: approve

Note: The reviewer checked the full diff and corrections, replayed nine probes and tested recovery under the race detector. A second sync failure retained both charges and blocked two successive takeover attempts with and without shutdown. Physical power loss and failure to write the recovery marker were outside this check. No open findings or questions.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: c4b57baf570e0e1ba78e608fbdf1a7f3074d154e
Date: 2026-12-17
Verdict: approve

Note: The reviewer checked the diff and replayed all earlier cases under the race detector. A successor retained the charge after shutdown. Separate failures of the recovery sync and the writer binding blocked takeover even when the binding returned. The marker depends on a writable, durable owner descriptor. No open findings or questions.

Kind: diff
Reviewer: independent subagent A
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: 56a7cfe764870d83ec8fc3185c5c562ded0f5f2e
Date: 2026-12-17
Verdict: approve

Note: The reviewer checked the shared ownership rule and ran the alias restart regression and an independent mixed-node serialization test under the race detector. Both the snapshot and ledger withheld predecessor capacity while retaining its charge. A fresh observation restored the correct balance. No findings or questions.

Kind: diff
Reviewer: independent subagent B
Model: OpenAI GPT
Base: 8d977e1c54d28178852984799436ecb1861fd453
Head: 56a7cfe764870d83ec8fc3185c5c562ded0f5f2e
Date: 2026-12-17
Verdict: approve

Note: The reviewer verified the publication change, the earlier regressions and the shutdown fault tests. A separate mixed-node test confirmed that only the current bound node received new capacity and that the cluster totals matched after serialization. No findings or questions.

Note: This branch was rebased onto main (016567c0) after the reviews above. Fixed-in and other references now cite this branch's commits. Base and Head lines still name the commits each reviewer saw. Each maps to the commit here with the same subject: 56a7cfe7 → f26305ce (fix: withhold trial capacity until a bound observation follows takeover); 6e0b65bc → 75f17cb7 (fix: retain uncertain releases and enforce ownership through cache, queue and dispatch); 8d977e1c → none here: a base on the earlier stacked branch whose content reached main through #745 and #746 (016567c0); 8f55d555 → a5b32b62 (docs: specify issuer recovery, parent isolation and publication constraints); b87f9941 → 90b8b580 (docs: design source evidence, refresh lifecycle and local issuer safety); c4b57baf → 7b7a9a31 (fix: restore uncertain releases during issuer shutdown and fence failed recovery); c6c53e46 → 6cf8dca5 (fix: expire source evidence, drain refresh workers and isolate ordinary ledger ownership).
