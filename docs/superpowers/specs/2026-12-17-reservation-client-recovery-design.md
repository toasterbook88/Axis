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

1. Test positive shadow decisions and concurrent owners. Fixed in 3514106e.
2. Distinguish grant conflicts from status conflicts and test an active charge. Fixed in 3514106e.

Note: Static review checked the issuer, action handler, persistence and existing restart tests.
