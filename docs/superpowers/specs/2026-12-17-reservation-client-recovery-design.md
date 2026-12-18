# Local reservation client recovery

## Problem

An isolated issuer consumes one preparation even when delivery of the grant reply fails.
The caller can lose both handles on restart. A second preparation would create an independent
charge. Build a local trial that recovers the original pair and measures what a bounded retry
policy would decide.

## Non-goals

Never automatically resend a grant, mint a replacement, execute work,
cancel, heartbeat or release. No production wiring, network endpoint, scheduler, MCP change,
retry switch or new dependency. Opt-in retries require a separate decision.

## Design

1. Use only a qualified isolated ledger in the same process. Pin its immutable store generation
   from the ledger itself. Deliver single HTTP requests directly to the existing authenticated
   reservation handler in memory. No redirects, legacy fallback or transport replay. A small
   offline example may exercise the trial with a disposable store and synthetic data.
   In a pre-existing trusted private journal, claim a stable nonempty caller reference exclusively
   and sync the directory **before prepare**. Never reuse a claim, including incomplete ones.
   Before the one initial grant, persist a versioned integrity-checked private record of the
   frozen request including TTL, reference, issuer, operation ID, lease ID, start and server
   deadline. Never store the bearer. Write a same-directory temporary file, fsync, close, rename
   and strictly sync the parent. Any failure aborts before grant. Incomplete, corrupt or untrusted
   records require reconciliation. Assume a cooperative local filesystem, no hostile writers,
   deletion or rollback. Retain claims for the trial's lifetime.
2. On ambiguous initial grant (including lost response, conflict or server error) or explicit
   restart recovery, query only status for the original pair. A failed prepare cannot be retried.
   Match active entries to the original physical lease and request. Active means visible capacity
   only, including after an uncertain sync. A terminal result conveys no execution authority.
3. Only a fresh, valid HTTP 200 prepared response for that pair on the same issuer can suggest
   one same-pair resend while still authorized. Recheck cancellation and deadlines. Stop on
   a status response of reconciliation_required with 200 or 409, stale, expired, invalid, unavailable, mismatched or
   unknown evidence. Bound in_progress and transient lost status polls by a small attempt limit,
   exponential delay with jitter, caller cancellation and a short monotonic timeout. Anchor
   the 30-second admission limit to monotonic time before preparation. On restart, require
   explicit trusted clock evidence for a suggestion, reject reversal and conservatively subtract
   a skew margin from the remaining wall-clock window, then use monotonic time. Uncertain time
   allows read-only inspection only. No restart can restore canceled authorization implicitly.
4. Exercise the 39 previous local scenarios plus the twelve below with the race detector
   three times. A test-only second delivery can challenge the issuer after observing prepared.
5. Record the shadow decision and reason privately without changing the ledger. Serialize
   decisions per intent and durably spend at most one suggestion across concurrent owners and
   restarts. Fail closed on ambiguous storage. Never connect a suggestion to a writer. Re-run the
   full matrix with shadow recording.

## Research

[Lease operations](../../../internal/reservation/lease_operations.go) keep preparations in
memory and serialize consumption. [HTTP actions](../../../internal/api/reservation_replay.go)
can return reconciliation with either success or conflict. [Replay tests](../../../internal/api/reservation_replay_test.go)
demonstrate dropped replies, including recovery by physical ID. [Atomic persistence](../../../internal/persist/recovery.go)
provides the file protocol and a strict parent sync. Reuse these contracts. This is a correctness
trial with no performance optimization or throughput claim.

## Alternatives

Blind POST retries or recreating a preparation can double-charge. A memory-only receipt loses the
pair on restart. Persisting pending grants inside the issuer would change crash semantics and
broaden the trial. Starting with a local in-memory transport avoids remote identity and rollout
assumptions.

## Verification

1. Lose the original request before delivery.
2. Lose the committed grant response. Also return grant conflict followed by active status.
   Report the visible charge and make no suggestion.
3. Drop a consumed refusal.
4. Lose status requests and responses.
5. Restart the client from durable intent, including the pre-send crash window.
6. Restart the issuer before commitment.
7. Restart the issuer after commitment.
8. Hold the original in flight, observe prepared, commit the original before a test-only second
   delivery, and race both deliveries. Assert issuer-side pair exclusion, one creation event,
   one durable charge and unchanged expiry. Reject crossed pairs.
9. Race cancellation with delivery and suppress canceled suggestions.
10. Expire admission while waiting for the writer.
11. Change issuer identity, reverse time and withhold trusted clock evidence.
12. Fail persistence and exhaust both budgets. After dropping an authorized initial request,
    race two recovering owners on the fresh prepared pair. Require exactly one durable suggestion,
    none on reopen and no additional grant requests.

Check exact request counts, no replacement preparation, no unintended execution, no duplicate
charges or events, no expiry extension, and terminal handling of both reconciliation statuses.
Require all 51 cases in each run, no skips and no race reports.

## Review

Kind: spec
Reviewer: Fresh-context local reviewer
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: 4935bc28820a9f84e9b374fdb0ddcd585a486c39
Date: 2026-12-17
Verdict: approve-with-changes

1. Test positive shadow decisions and concurrent owners. Fixed in 4620c207.
2. Distinguish grant conflicts from status conflicts and test an active charge. Fixed in 4620c207.

Note: Static review checked the issuer, action handler, persistence and existing restart tests.

Kind: diff
Reviewer: Fresh-context local reviewer A
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: e72d3ecbd3c70481078e254940b4bbc3f2a4fcd3
Date: 2026-12-17
Verdict: revise

1. Bound admission by the earlier monotonic client deadline. Fixed in e210674e.
2. Check live issuer enrollment and both permanent markers. Fixed in e210674e.
3. Record negative decisions after a poll timeout. Fixed in e210674e.

Questions:
- Did the full matrix pass with recording? Verified: all 51 cases passed each of three race runs at aa2bc43d without skips.

Note: Static review. Local regressions reproduced all three findings before the fixes.

Kind: diff
Reviewer: Fresh-context local reviewer B
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: e72d3ecbd3c70481078e254940b4bbc3f2a4fcd3
Date: 2026-12-17
Verdict: revise

1. Reject changed directory identity or permissions even for pending operations. Fixed in e210674e.
2. Keep the timeout reason and poll count after the polling context expires. Fixed in e210674e.

Note: The reviewer ran the twelve client cases three times with the race detector, then reproduced store replacement, permission drift and a missing stop record in an isolated checkout.

Kind: diff
Reviewer: Fresh-context local reviewer C
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: 53f983f226fc0a50166a01556181651764737ce5
Date: 2026-12-17
Verdict: revise

1. Suppress a suggestion when final qualification outlives the caller. Fixed in 2bd94cd5.
2. Reconcile a delayed creation response that can describe an expired lease. Fixed in 2bd94cd5.

Questions:
- Did the 39 prior probes and twelve new cases pass three race runs? Verified: all 153 executions at e210674e passed without skips.

Note: Static review. Both findings were reproduced in focused regression tests.

Kind: diff
Reviewer: Fresh-context local reviewer D
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: 53f983f226fc0a50166a01556181651764737ce5
Date: 2026-12-17
Verdict: revise

1. Require a readable, settled issuer image before accepting pending evidence. Fixed in 2bd94cd5.
2. Recheck liveness after delayed delivery of a creation response. Fixed in 2bd94cd5.

Note: The reviewer ran the twelve scenarios and supporting tests three times with the race detector. Additional probes reproduced a corrupt image, a pending release and a delayed grant callback.

Kind: diff
Reviewer: Fresh-context local reviewer E
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: 1796dd57c76ba8c3bd2d4bc27e5f6963cf781e0e
Date: 2026-12-17
Verdict: approve-with-changes

1. Downgrade a status reply that reaches the client after expiry. Fixed in ece1d8b8.

Note: Static review. A one-second lease queried at 900 ms with a delayed reply reproduced the incorrect active observation before the fix.

Kind: diff
Reviewer: Fresh-context local reviewer F
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: 1796dd57c76ba8c3bd2d4bc27e5f6963cf781e0e
Date: 2026-12-17
Verdict: revise

1. Require the durable intent to still match on ambiguous delivery and recovery. Fixed in 30bbfa25.
2. Recheck the liveness of a delayed status response. Fixed in ece1d8b8.

Questions:
- Is a visible checksum sufficient after an uncertain directory sync? Verified: the checksum-rename regression in 30bbfa25 requires the later readiness marker and refuses an incomplete publication.

Note: The reviewer ran the isolated client and issuer tests three times, checked the public boundary and dead-code gates, and reproduced checksum, journal and status failures.

Kind: diff
Reviewer: Fresh-context local reviewer G
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: d438d29e43b366699f1b42c3e241d228d0330a5f
Date: 2026-12-17
Verdict: approve-with-changes

1. Reconcile a future heartbeat in an initial creation response. Fixed in aee9cc94.

Questions:
- What if syncing the readiness marker fails? Verified: injected storage exhaustion stopped the initial grant. Reopening refused the still-failing sync. Once syncing succeeded, inspection reported prepared without sending another grant.

Note: The review was static. The future-dated success regression failed before correction and passed afterward.

Kind: diff
Reviewer: Fresh-context local reviewer H
Model: OpenAI GPT
Base: 77bc55498a038ac9724c55bbed170f6cc38d2dba
Head: d438d29e43b366699f1b42c3e241d228d0330a5f
Date: 2026-12-17
Verdict: approve

Questions:
- Which earlier cases formed the baseline? Verified: the external manifest retained all 39 prior replacement-aware cases, with byte-identical probes. They comprised 11 HTTP cases covering cancellation, concurrent retry and reply loss, nine standalone MCP reply cases and 19 issuer cases covering abrupt grant and release, active retry, clock reversal, frozen lifecycle and overlap.

Note: The reviewer independently ran 86 distinct leaf tests three times, plus the public boundary, import tiers and spec checks. The reviewer's offline dead-code tool could not resolve its module. The author ran it successfully from the local module cache. The combined external matrix passed three times at 30bbfa25 and again at aee9cc94.

Note: This branch was rebased onto main (016567c0) after the reviews above. Fixed-in and other references now cite this branch's commits. Base and Head lines still name the commits each reviewer saw. Each maps to the commit here with the same subject: 1796dd57 → 2bd94cd5 (fix: recheck pending pair and committed image and suppress stale or canceled decisions); 3514106e → 4620c207 (docs: require positive and concurrent shadow checks and disambiguate grant conflicts); 4935bc28 → d78a375d (docs: design local reservation intent recovery and shadow decisions); 53f983f2 → e210674e (fix: enforce client admission deadline and verify live issuer markers before shadow decisions); 77bc5549 → 6ea1da39 (docs: record reservation replay reviews and regression evidence); 98c4481c → ece1d8b8 (fix: downgrade active status replies that expire in transit); bbef925a → aee9cc94 (fix: reject future grant timestamps and require a successful readiness sync); d438d29e → 30bbfa25 (fix: require verified journal publication before delivery and shadow suggestions); e72d3ecb → aa2bc43d (feat: persist bounded shadow decisions without retrying grants).
