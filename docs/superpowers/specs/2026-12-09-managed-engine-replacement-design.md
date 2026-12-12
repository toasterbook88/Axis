# Approved replacement of a stopped managed engine

## Problem

A controller can reopen the first apply journal and identify the same invocation after a lost reply. A different invocation observed at the same unit or port has no authority to serve the generation. The operator needs a way to recover a stopped engine under the existing approved model configuration and capacity hold. This operation preserves the deployment generation and advances an invocation sequence within it.

## Non-goals

Support one explicitly approved replacement of a stopped predecessor per decision. This includes a planned restart only after a separate authorized stop has fenced the predecessor. The operation does not change model settings, relocate capacity, stop a live process, enable unattended supervisor restarts or grant a production alias cutover. Keep the v1 apply decision and its byte-for-byte replay semantics.

## Design

### Authority and durable identity

Use a separate restart decision signed by the pinned operator key. Bind the action, deployment ID and generation, original signed apply digest, manifest digest, exact target and supervisor scope, reservation ID and owner, predecessor invocation receipt digest, expected invocation sequence, new operation ID, issued time, expiry, and the gateway identity and exact alias revisions authorized for withdrawal and restoration. Define receipt digests over the exact versioned bytes kept by the authority. The original start occupies sequence 1. Verify the original journal, approval and managed hold independently of all request-supplied values. Reject obsolete or inconsistent facts. Two valid decisions competing on the same predecessor can claim at most one successor. Reject sequence overflow. A different request under an existing operation ID conflicts. Legacy journals can establish sequence 1 only from a complete first-start receipt corroborated by the native activation record.

## Native history and compatibility

Provision a v2 native history and controller journal before enabling replacement. Upgrade every reader and writer that can operate on that target or exclude it using supervisor permissions. Under the existing journal and native history locks, stage complete v2 copies, synchronize them, and activate them with a single durable version selector. Retain the v1 originals outside the active paths. On interrupted migration resume from the selector; an incomplete or incompatible pair disables mutations. An old process must be stopped and denied access to the active unit before v2 can dispatch.

V2 indexes native acceptance by effect ID and by (unit, deployment generation, invocation sequence). Every entry after sequence 1 binds the previous entry's immutable receipt digest. The authority accepts at most one child of each predecessor. Reject duplicate sequence numbers, forks, gaps and cross-unit links at acceptance, lookup and whole-file validation. Lookup for first apply remains pinned to its original effect. After succession it may report historical state but cannot present the old start as current or dispatch it again. Reopen a migrated v1 journal after two replacements and verify every link, current sequence and historical replay.

### Bounded durable receipt storage

V2 stores immutable attempt histories separately from the active deployment indexes. Give every variable-length receipt field an enforced serialized bound and reject oversized inputs before admission. Under the shared native store lock, reserve durable exclusive storage for the complete attempt, including its acceptance, returned job identity, activation, exit, fencing and closure evidence. Reserve both controller transition and owner receipt slots, including the bounded per-alias vector and atomic update/recovery overhead. Preallocate or otherwise actually guarantee the bytes; a free-space estimate or an in-memory promise is insufficient. Persist and fsync the allocation identity before the first route withdrawal. The allocation belongs to this deployment, sequence and attempt across a crash and cannot be consumed by another operation. Recovery can finish writing already-promised receipts even when new allocations are refused. New same-sequence attempts and continuations must obtain their own complete reservation before any of their effects. Keep originals and historical links readable. Reserve failures leave the existing route, native state and capacity untouched except for idempotent cleanup of unused allocations. Handle actual I/O loss as ambiguous and fail closed. Read and write receipt banks without the page cache, with synchronous writes, because after a failed writeback Linux can keep the lost pages cached and report the error only once, so a cached read or a later fsync would acknowledge bytes that never reached the media.

Exercise the exact encoded-size limits with two concurrent deployments and cold restart. When acceptance alone fits but the complete scheduling and activation records do not, require zero withdrawals and zero enqueues. When all slots are reserved, exhaust the remaining allocatable storage, finish the issued effects, reopen and verify every receipt.

## Replacement protocol

1. Under the deployment fence, bind the signed bytes to a durable replacement intent before any external action. Compare generation, sequence, predecessor receipt and retained hold. Persist deterministic effect IDs. A caller retry reads the same intent. The service independently qualifies gateway and supervisor capabilities before acquiring new effects.
2. Before touching any route, obtain authoritative native evidence that the predecessor has stopped and cannot reactivate under its old permission. Require zero gateway writes for a live or ambiguous predecessor. Preflight the entire alias vector before the first write using checked arithmetic for the actual gateway revision type. Budget a withdrawal if required, one restoration, and one further authorized withdrawal in case the restored child dies. Every operation exposing a successor must leave room for that cleanup and recheck this condition at its own fence. For a present alias at MaxUint64−2 reject the whole two-alias operation before changing either alias. At MaxUint64−3 test withdrawal, partial restoration, child exit, and authorized cleanup at the last revision. An exhausted tombstone remains withdrawn until a separately approved namespace migration; never wrap or reset the epoch. Conditionally withdraw the predecessor's eligible routes using their signed owner and epochs. Reconcile the durable gateway receipt and drain outstanding requests. Confirm every relevant ingress excludes the old invocation. For each alias persist one restoration precondition: the verified resulting tombstone from this operation’s withdrawal receipt, or a pre-existing tombstone explicitly signed for restoration, corroborated by the gateway owner at the signed gateway identity and exact epoch. Bind the alias, state and epoch in that durable per-alias record. Never-created aliases are ineligible for replacement; initial registration is a separate action. A tombstone already exhausted or lacking room for both restoration and cleanup is ineligible. If any source is ambiguous, preserve the hold and leave the replacement pending.
3. Reconfirm the native fence against further execution of the predecessor at its supervisor. Require the native manager to prove the old job and its descendants have exited, its listener is released, and no pending restart can consume the old permission. Absence of a PID, timeout or port response is insufficient. Requalify artifact, engine, device, effective settings, target authority and physical capacity against the existing hold. Never double count that hold as new usage. Refuse a live predecessor, a different occupant or missing owner history.
4. At acceptance and child activation, conditionally consume a new native effect bound to the original generation and next invocation sequence. Both boundaries check current time and operation fence. The first-start effect and receipt remain immutable. A lost response is recovered only from the matching accepted effect and the supervisor's observation. After expiry, allow readback of accepted effects. Each new dispatch or route restoration requires a still-valid decision. Missing or contradictory evidence preserves the pending state.
5. Keep the successor ineligible until readback verifies native invocation, process start identity, listener, artifact, engine, effective configuration, selected device and inference completion. Use a private probe route for the new invocation and require terminal-attempt evidence. Bind each conditional restoration to its persisted per-alias tombstone precondition and the same verified invocation. A different epoch conflicts even if the alias is absent again. Test cold recovery with one newly withdrawn alias and one pre-existing signed tombstone, then advance the latter epoch and verify refusal. Preserve unrelated aliases and fallbacks. Commit the new active sequence only after verifying gateway visibility and a completion through the restored route. A crash after the route write reconciles through its effect receipt, including when approval has since expired.
6. On failure, retain the hold, both invocation receipts and the last verified route state. Never re-enable a dead predecessor. Restoring an earlier deployment requires its own verified live invocation and authorized conditional route change. Capacity release remains a separately authorized operation after all owned processes have exited and no activation can recur.

## Expired intent before native acceptance

When expiry interrupts an intent before native acceptance, a fresh signed continuation may take ownership of that same pending replacement under its deployment fence. Bind the original intent digest, exact scope, predecessor, reserved successor sequence, retained hold, prior continuation revision, all recorded withdrawal effect IDs and a new validity window. Compare-and-advance the continuation revision once. Preserve every previous decision and receipt. Do not create a second successor claim.

Before granting any new effect, revoke old dispatch permissions at the native and gateway owners and resolve every attempted effect by its deterministic ID. Require the native owner to prove no start was accepted or can still be accepted under the old permission. For each alias, carry forward its exact completed withdrawal receipt, or require proof of no accepted write plus its unchanged signed prior state. Resolve any outstanding gateway request under the owner fence before authorizing another. Ambiguous or externally changed state stays pending. Recheck the stopped predecessor, capacity, assets, device and current route ownership before resuming just the remaining withdrawals and one start. Test cold recovery after one of two withdrawals and after both, with expiry before native acceptance. Assert one successor and one hold, including after a delayed old request and concurrent continuation claims.

## Expired acceptance before activation

Successor sequence identifies the single logical child of its predecessor. Record numbered native dispatch attempts within that sequence, each with an immutable acceptance record, digest and single-use activation permission. At most one attempt is eligible to activate. If acceptance was persisted but activation missed its deadline, exact replay reads history and never enqueues again.

A fresh signed resume-activation decision may continue that same sequence only after the native owner durably invalidates the old activation permission and proves no activation was ever consumed, no live or queued payload can still execute, and the predecessor remains fenced. Serialize that proof, revocation and choice of the new attempt under the native acceptance/activation fence. An old queued job must be drained or canceled with authoritative readback. An absent job alone proves nothing. Bind a new operation ID, the pending replacement digest, previously accepted attempt ID and receipt digest, next attempt ordinal, existing predecessor/sequence/hold, exact manifest and target, and a new time window. Validate the original replacement signature and journal as well. Preserve all earlier attempts. Reject ordinal overflow, competing resumes and any attempt to change the model, generation, successor or hold. Recheck assets, device and route exclusion before dispatch. The new permission grants one guarded activation; later restoration uses the ordinary restoration protocol and valid authority. Already-activated or ambiguous attempts cannot use this path. Retain the hold and pending state until proven.

Cold-process acceptance must force expiry between the saved native acceptance and enqueue and, separately, after enqueue but before activation. Recover each with a fresh resume decision and verify one actual activation, one successor sequence, one hold, refusal of delayed older work and immutable history. A consumed activation that later exits is a distinct predecessor; it cannot be retried as an unactivated attempt.

## Expired restoration

If activation succeeded but restoration has not completed when its decision expires, an operator can sign a restore-only continuation. Give it a new operation ID and bind its digest to the pending replacement, original decision, current generation and successor sequence, accepted invocation receipt, target, manifest, exact retained hold and gateway scope. For each alias bind the owner's current withdrawn epoch or the exact already-restored receipt from this replacement. Claim the continuation idempotently under the deployment lock with no competing restoration owner. It authorizes only pending conditional gateway writes and verification during its own signed time window. It cannot start or stop an engine, acquire a hold or create another successor. Reobserve the successor and its readiness before any remaining write. Replay returns exact receipts if already applied. An expired continuation may be superseded only by a new signed continuation under the same fence after readback resolves all of its attempted writes. An ambiguous write remains pending. Test expiry after activation, a cold controller process, partial multi-alias restoration and successful continuation with one native dispatch in total.

## Consumed successor exits before becoming active

Keep the latest consumed invocation sequence distinct from the last verified serving sequence. When a child consumes activation, persist its invocation as the native lineage head even if exec, readiness or restoration later fails. On a reported exit, obtain authoritative proof that this exact invocation and descendants have stopped, the listener is released and no pending job can reactivate it. Revoke outstanding activation and restoration permissions for this intent at all effect owners. Read back each attempted route write and record the complete alias vector, including partial restorations. Under separately valid withdrawal authority exclude and drain any route still pointing at the dead child. If authorization is missing, wait for a fresh scoped decision to fence and withdraw those exact routes; never grant permission to serve the dead child. Ambiguous outcomes remain pending.

Once the owners confirm exclusion and no remaining effects, durably close the prior intent as consumed-and-exited. Preserve its receipts, original hold and last verified serving history. A new signed replacement now names the exited lineage head, even if that sequence never served; it claims the next sequence and binds the reconciled alias vector. It cannot reuse the dead child's sequence or inherit its restoration permission. On cold restart test death immediately after consumption before exec, and after restoring only one of two aliases. Verify the next child links to the consumed predecessor, delayed writes cannot restore it and the same hold survives.

## Integration dependencies

This feature owns the restart decision, journal compatibility, native sequence acceptance, replay and restore-only continuation. Linux packaged apply is present. Darwin protected transport and service composition, qualified conditional gateway writes and draining, independent readiness and terminal inference attribution are delivery prerequisites for platform acceptance. The existing read-only GatewayAdmission interface cannot satisfy those effects. Each platform needs receipts against the exact integrated revision before its acceptance box can close.

## Delivered in this change and deferred

This change delivers the first layer only, and no production caller invokes it yet. Delivered: the replacement decision, its signature domain and validation; the v1 to v2 store migration with its bootstrap projection; the first replacement claim with exact replay and restart serialization; bounded receipt slot reservation with exact-prepared recovery; the historical read of an original apply; and hardened Linux apply reply checks for v1 requests, which this change also needs.

Deferred to a later change with its own review: the protected operation that executes a claim (stop fence, conditional route withdrawal and drain, successor verification, restoration), v2 native acceptance and lookup for sequence 2 and later, the signed continuation and closure transitions for expired or consumed attempts, owner-side receipt size schemas, a lossless migration path for controller journals above the 64 MiB bootstrap ceiling, retirement of v1 prepared-only records that never started, exact v1 replay through the packaged apply entry point after enrollment, and Darwin receipt storage. Until that change lands, the acceptance cases for those steps stay open and nothing composes `MigrateReplacementStores`, `ClaimFirstReplacement` or `ReserveReplacementReceipts` in a running service.

## Acceptance

Use the protected apply service and packaged CLI to exercise lost replies before and after each effect, concurrent replace requests, duplicate retries, expiry during activation or restoration, stale gateway epochs, old job still pending, process identity reuse and a fallback returning success. Verify one hold, at most one accepted successor, and immutable predecessor history. A controller process restart must reconcile the same durable outcome. On actual Linux discrete GPU and Apple Metal, prove a request reaches the replacement invocation, with accelerator and effective settings measured again. Keep the old route fenced throughout any uncertain interval. Production rollout needs an approved canary and a verified rollback.

## Alternatives

Unconditional supervisor restart cannot bind a replacement to current route and capacity authority. A fresh independent deployment would need separate placement and capacity and would obscure the existing hold during recovery.

## Research

Reuse the existing managed apply journal, native acceptance history and conditional gateway effects. The acceptance metric is the number of authorized invocations and terminal requests under interruption. No throughput optimization is proposed. [Managed deployment design](2026-12-09-managed-engine-deployment-design.md) · [Systemd service restart semantics](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html)

## Review

Kind: spec
Reviewer: Codex fresh-context engine replacement reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 8fa13f3bcff739e9a8db5c92ab56a067abbd8606
Date: 2026-12-09
Verdict: revise

1. Premature withdrawal. Fixed in 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9.
2. Same-unit history compatibility. Fixed in 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9.
3. Expired restoration. Fixed in 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9.
4. Revision exhaustion. Fixed in 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9.

Questions:
- Platform delivery dependencies: verified: scope and prerequisites are recorded in 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9.


Kind: spec
Reviewer: Codex fresh-context replacement revision reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 56b482bfd88bd6508c37a2d1a6f4a5ddbdd125c9
Date: 2026-12-09
Verdict: revise

1. Expired native acceptance before enqueue. Fixed in 29127861dbb0ec04a77a0b26da41c90b5cd66e70.


Kind: spec
Reviewer: Codex fresh-context replacement acceptance reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 29127861dbb0ec04a77a0b26da41c90b5cd66e70
Date: 2026-12-09
Verdict: revise

1. Expiry during withdrawal. Fixed in 3da8d008b53fff6fcde3df73e63631a92ee54c81.


Kind: spec
Reviewer: Codex fresh-context continuation reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 3da8d008b53fff6fcde3df73e63631a92ee54c81
Date: 2026-12-09
Verdict: revise

1. Death after consuming activation. Fixed in 2a57d4ce56701ef5089a3a6e937309af5715edd7.

Kind: spec
Reviewer: Codex fresh-context lineage reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 2a57d4ce56701ef5089a3a6e937309af5715edd7
Date: 2026-12-09
Verdict: revise

1. Cleanup revision exhaustion. Fixed in 390fac69a6bf557d4f2987a1713f6215eb760400.

Kind: spec
Reviewer: Codex fresh-context replacement spec reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 390fac69a6bf557d4f2987a1713f6215eb760400
Date: 2026-12-09
Verdict: revise

1. Missing restoration precondition for a pre-existing tombstone. Fixed in f6801fdf1f713ceddddae6832a70170c3da24cff.


Kind: spec
Reviewer: Codex fresh-context tombstone reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: f6801fdf1f713ceddddae6832a70170c3da24cff
Date: 2026-12-09
Verdict: revise

1. Incomplete receipt allocation before withdrawal. Fixed in 244378239b3baa81d567e42be844d7e598ad22a4.

Kind: spec
Reviewer: Codex fresh-context replacement storage reviewer
Model: OpenAI GPT
Base: 41b8a769c49fa529a02efa3fc40ab3a37bc20aaa
Head: 244378239b3baa81d567e42be844d7e598ad22a4
Date: 2026-12-09
Verdict: approve-with-changes

1. Missing fixing commit references. Fixed in 4a3c8e31d1b76b52261c542dd2941233680cda4e.

Kind: diff
Reviewer: fresh-context subagent (store, migration and claims)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: fc9bd8befaf4d6bff3dad4d0ab00f38ba06738be
Head: cae1ac128983df33ff5127f175c5c09580523e1c (before the rebase onto 15404b4; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

1. The deadcode gate failed on the waitForLock helper the rebase introduced. Fixed in c703b26905b967c12eabf8a13dec8abe4d91f21b.

Questions:
- Should an exact replay outlive a released hold? open: after a separately authorized hold release, a replay of an already-claimed intent returns ErrConflict because checkRetained runs before the replay branch; hold release with a pending replacement is deferred, so the change that adds it decides.
- Does CheckFirstReplacement imply claimability? open: on active v2 stores it does not consult the claims index, so no later caller may treat its success as claimability.

Kind: diff
Reviewer: fresh-context subagent (receipt slots, apply replies, locks)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: fc9bd8befaf4d6bff3dad4d0ab00f38ba06738be
Head: cae1ac128983df33ff5127f175c5c09580523e1c (before the rebase onto 15404b4; the diff is unchanged)
Date: 2026-12-12
Verdict: revise

1. After a failed fsync, a retry or a fresh read acknowledged a receipt that was still only in the page cache and was gone after eviction. Fixed in c703b26905b967c12eabf8a13dec8abe4d91f21b and d06406f3747717e6a686b8af9e801c6eb2da0045.
2. The deadcode gate failed on waitForLock. Fixed in c703b26905b967c12eabf8a13dec8abe4d91f21b.
3. LockOpenedFileContext ignored an already-ended context. Fixed in c703b26905b967c12eabf8a13dec8abe4d91f21b.

Questions:
- Can a reader without the payload recover a valid first bank whose second bank is empty? open: it stays ambiguous; the deferred recovery caller settles it.
- Does an unsealed expired reservation block a different decision? open: its pending record remains, so a different decision for the same native effect ID meets ErrJournal; confirm the claim store forbids that decision.
- Is the arena size bound acceptable on small nodes? open: it grows 768 KiB per signed alias, bounded by maxApproval.

Kind: diff
Reviewer: fresh-context subagent (durability fix re-review)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: cae1ac128983df33ff5127f175c5c09580523e1c
Head: 1089474b373495e4e38eeaf1be6f404de7a64292 (before the rebase onto 15404b4; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

1. The changed short-write test claimed a direct write cannot tear a bank, which is false for a block-aligned limit. Fixed in d06406f3747717e6a686b8af9e801c6eb2da0045.
2. No test failed when the bank descriptor lost O_DIRECT or O_DSYNC. Fixed in d06406f3747717e6a686b8af9e801c6eb2da0045 (flag assertion; a privileged fault-injection test remains a follow-up).
3. Slot tests failed instead of skipping where the temporary filesystem lacks direct I/O, such as tmpfs before Linux 6.6. Fixed in d06406f3747717e6a686b8af9e801c6eb2da0045.

Questions:
- Does a data=journal mount defeat the uncached banks? open: ext4 falls back to buffered I/O for O_DIRECT on such a mount; receiptBacking could refuse it from /proc/self/mountinfo.
- Does the fix hold under a real writeback failure? verified: a loop ext4 over a full tmpfs with the arena extent punched reproduces the loss at cae1ac128983df33ff5127f175c5c09580523e1c and fails closed at this head before and after drop_caches.
- Can the reopen through /proc/self/fd fail for a legitimate holder? open: it checks access on the inode, so no later change may pass arena descriptors across users or into a sandbox without /proc.
