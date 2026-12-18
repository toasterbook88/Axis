# Local same-call grant pilot

## Problem

The recovery trial can observe a prepared pair before any grant, after a denial,
or while an original is delayed. A shadow file can survive failed final checks.
Only the original invocation has the first attempt's transport outcome.
Typed loss means no response was observed. The original can still arrive.

## Design

Keep public Start one-shot, Recover inspection-only and automatic retries disabled.
Use a package-private pilot for explicit test calls only. Require a per-call opt-in
and a live enable check (nil or false disables) at entry and again at dispatch.
Keep the transport fixed for both grant attempts. Only an explicit, typed delivery
loss from the first attempt while still live, with no response, can enter the
pilot. Numeric zero, cancellation, malformed successes, refusals, conflict and
server errors cannot authorize a write. Preserve read-only reconciliation,
including active after conflict. Suppress same-call positive suggestions after
HTTP errors or invalid replies. Prior shadow files and returned booleans are
never dispatch inputs. Existing authorized reopen suggestions stay advisory.

Under the existing intent decision lock, poll the exact pair on the pinned
issuer within the existing bounded budget. Stop on anything except a fresh
qualified prepared response. Both HTTP 200 and 409 reconciliation states stop.
Exclusively consume a separate retry allowance in the private intent directory
before dispatch. Bind it to the immutable intent including both IDs and issuer.
Use a permanent exclusive claim with strict directory sync and a durable atomic
record. Any existing, uncertain or incomplete spend blocks sending. Revalidate
the spend, intent, issuer preparation, live permission, cancellation and earlier
caller or monotonic admission deadline after persistence. Authorization ends
at handoff to transport. A cancellation racing admission may still leave a charge.

Allow at most one additional byte-identical grant in the same live invocation.
No transparent transport retry. Use the original admission deadline through
writer waits. Resolve the second outcome with bounded read-only status only,
even on lost reply or conflict. Never wait for acknowledgment to consume the
allowance. No process restart, second owner or subsequent call can resume it.
Retain the existing trusted local filesystem assumptions and restart skew guard.

## Non-goals

No daemon, CLI, network, MCP, config, public API, scheduler, heartbeat, execution
or release integration. Never re-prepare or create a replacement. No issuer
protocol changes or guarantee that delivery succeeds. No power-loss claim.

## Research

[Client](../../../internal/api/lease_client.go) publishes a permanent claim
before grant. [Shadow recording](../../../internal/api/lease_shadow.go) spends
a suggestion before final checks. [Recovery](../../../internal/api/lease_recovery.go)
already bounds polling. [Issuer](../../../internal/reservation/lease_operations.go)
serializes pending pair consumption. Reuse these constraints and strict local
persistence. This is a correctness trial with no performance optimization.

## Alternatives

Dispatch from a suggestion would confuse inspection with authorization.
Retrying across restart would need durable revocation and ownership transfer.
Spending after an acknowledgment allows another attempt after reply loss.

## Verification

Run the prior 51 cases and twelve review probes three times under the race
detector. Cover dropped original, synthetic 400/401/403/409/500 and malformed
201, recovery before original, cancellation and failure after suggestion sync,
forced overlap and death after suggestion sync. Force the competing grant to
return reconciliation while the writer is blocked and verify one charge, one
event and unchanged expiry across reopen. Additionally exercise default-off,
two owners, lost second request and reply, deadline under writer contention,
disable and cancellation after spend, issuer and intent changes, persistence
failures and process death before and after spend and second delivery. Assert
exact requests, no third grant, no replacement and status-only recovery.
With both gates on and identical prepared status, require one attempt and
no spend on bare zero or loss mixed with response evidence. Require a spend
and two identical attempts on typed loss alone. Each observation phase gets
at most four polls in one second, eight total only if a second send occurred.

## Review

Kind: spec
Reviewer: Fresh-context local reviewer
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 1fb6baa3c8d27dcc492ce898c979891d8d899c19
Date: 2026-12-17
Verdict: approve-with-changes

1. Require paired enabled loss tests including mixed response evidence. Fixed in f8e5e136.
2. Clarify that the original can arrive after typed loss. Fixed in f8e5e136.

Questions:
- How is polling bounded? Became an explicit per-phase requirement in f8e5e136.

Kind: diff
Reviewer: Fresh-context local reviewer A
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 29d7377a9c102c757425d251d0b61a99a25df068
Date: 2026-12-17
Verdict: revise

1. Admission expiry hid an active charge during read-only reconciliation. Fixed in 9ece0798.

Questions:
- Did the external baseline pass at this revision? Verified: all 39 external cases passed three times under the race detector within the 63-case matrix.

Kind: diff
Reviewer: Fresh-context local reviewer B
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 29d7377a9c102c757425d251d0b61a99a25df068
Date: 2026-12-17
Verdict: revise

1. Admission expiry hid an active charge during read-only reconciliation. Fixed in 9ece0798.

Questions:
- Did the external baseline pass at this revision? Verified: all 39 external cases passed three times under the race detector within the 63-case matrix.

Kind: diff
Reviewer: Fresh-context local reviewer C
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 9795276d15c801a9dd42a367af63f63700cab2b2
Date: 2026-12-17
Verdict: revise

1. Delayed child cancellation allowed a handoff after the caller canceled. Fixed in e01113e4.

Questions:
- Did the external baseline pass at this revision? Verified: all 39 external cases passed three times under the race detector within the 63-case matrix.

Kind: diff
Reviewer: Fresh-context local reviewer D
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 9795276d15c801a9dd42a367af63f63700cab2b2
Date: 2026-12-17
Verdict: revise

1. Delayed notification allowed a canceled handoff and admission beyond the caller deadline. Fixed in e01113e4.

Kind: diff
Reviewer: Fresh-context local reviewer E
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 327909e4d11f873391f5e5a150013c7d1f65de9c
Date: 2026-12-17
Verdict: approve

Note: Static review traced both dispatch gates, durable spending, issuer admission and restart behavior. No findings.

Kind: diff
Reviewer: Fresh-context local reviewer F
Model: OpenAI GPT
Base: 818eef7a882e183d17ea0a214bf4439617b61458
Head: 327909e4d11f873391f5e5a150013c7d1f65de9c
Date: 2026-12-17
Verdict: approve-with-changes

1. A status body without an HTTP code could be mistaken for a lost poll. Fixed in c71c7a8b.

Note: This branch was rebased onto main (016567c0) after the reviews above. Fixed-in and other references now cite this branch's commits. Base and Head lines still name the commits each reviewer saw. Each maps to the commit here with the same subject: 1fb6baa3 → 8e1dc662 (docs: define a disabled same-call reservation grant pilot); 29d7377a → 8782d0ea (feat: gate one same-call local grant retry behind explicit trial controls); 327909e4 → e01113e4 (fix: check caller cancellation at handoff and enforce issuer admission deadline); 4ea66a84 → f8e5e136 (docs: distinguish uncertain delivery from an untyped zero); 60d72dc4 → c71c7a8b (fix: reject contradictory status evidence before retry admission); 818eef7a → 11788b92 (docs: record recovery trial reviews and resolved timing and storage findings); 9795276d → 9ece0798 (fix: preserve status observation after grant admission expires).
