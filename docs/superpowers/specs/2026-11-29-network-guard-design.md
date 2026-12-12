# Network guard: scoped change with independently observed acceptance

Status: approved for implementation; runtime-only candidate, not deployed.
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a

## Problem

AXIS can collect facts and run supervised work, but has no typed network-hardening
workflow. A listening socket, a successful local request, a written plan, and a
successful firewall command prove different things. An agent can currently narrate
completion without testing the intended reachability and application health.

## Non-goals

Implement one local Linux/systemd/nftables operation: make a selected wildcard TCP
listener loopback-only, retain it only after peer and health checks, and support exact
rollback. Add a read-only audit MCP tool. No generic automation scheduler, arbitrary
scripts, remote firewall writes, fleet policy, credential handling, service restart,
UFW enablement, persistence, or collection/index operations. Runtime-only protection
must always be labelled as such. Existing unrelated firewall rules remain unchanged.

## Design

### Operator interfaces

New `axis network` CLI group, JSON results by default:

- `audit`: read local TCP listeners using bounded `ss -H -ltn`; return addresses,
  ports, wildcard classification, probe time, OS, and explicit unknowns. Do not infer
  remote reachability or authentication from binding. Do not collect process args.
- `plan --port N --peer ALIAS --target IP --health-url URL --out FILE`: repeatable
  peers, targets and health URLs. Require at least one peer, one target and one URL.
  A target must be a non-loopback IP assigned to this machine; addresses, aliases,
  and URLs come from the operator, never source-code inventory. Read-only probes
  prove the port is locally reachable and all declared external target/peer pairs
  initially connect. Peer control TCP port defaults to22 and must differ from N.
  Health GETs must initially return2xx. Record exact observed coverage, not whole-fleet
  health. Refuse port22 in v1. Save a new owner-only plan without overwriting a file.
- `apply PLAN --confirm SHA256`: exact typed plan digest is the operator's approval
  of this specific scope. Reject unknown/trailing JSON, changed digest, foreign host,
  expired plans (15min), existing owned table/state, unsupported OS, missing privilege
  tools, or failing fresh baselines. Apply does not imply verified completion.
- `verify PLAN --keep --confirm SHA256`: run the same acceptance checks; `--keep`
  cancels independent rollback only after all pass. Without keep, report observations
  and leave rollback armed. Failed/inconclusive checks trigger immediate own-table
  rollback; report rollback failure honestly and retain timer. `--keep` cannot promote
  externally supplied observations into verification.
- `rollback PLAN --confirm SHA256`: remove only this plan's table and its rollback
  timer, after proving ownership. Never flush a ruleset or touch another plan.

The first build is a candidate binary, not automatically installed or used against
live services. Use RFC5737 addresses and generic aliases in tests/docs.

## Plan, receipt and probe contract

Versioned strict JSON plan holds a random128-bit plan ID, creation/expiry, local hostname,
Linux boot identity, effective UID,
port, targets, peers, control port, health URLs, rollback duration (300s default,
60..900s), baseline observations, and digest. Hash canonical JSON with digest blank;
recompute on every use. No shell commands, headers, credentials or arbitrary paths
inside the plan. HTTP URLs must be http/https, have no userinfo/fragment/query, and
use bounded GETs with redirects refused. Do not log response bodies. Display
runtime endpoint identities only in local output; never put inventory in source.

SSH alias must match `[A-Za-z0-9][A-Za-z0-9_.-]{0,62}` and cannot be an option.
Use the operator's SSH configuration and existing credentials. Bounded ssh with
BatchMode and host-key verification enabled runs fixed Python3 socket probes;
validated IP literals and integers are the only probe arguments, quoted correctly.
Require a separately successful TCP control connection on the same target before a
timeout/refusal counts as blocked. Failed SSH, missing Python, failed control,
unparseable output or missing address-family coverage are inconclusive, never pass.
Probe a peer identity and reject the local hostname as its own independent peer.

Each operation has a bounded context and bounded stdout/stderr; killed subprocesses
must not strand readers. Operator-facing receipts under private AXIS_HOME/network-guards
include plan digest, timestamps, status, local/peer observations, rollback timer status
and runtime-only flag. These user-owned files are reports, not privileged ownership
state. Use restrictive permissions and reject symlinked state/plan files. A saved
receipt is not proof of current kernel state; verify always re-reads the owned table.

Acceptance after apply means: local loopback TCP N succeeds, every declared peer/target
control TCP connection succeeds while its TCP N fails with timeout or refusal, every
health GET returns2xx, and the exact owned rule remains installed. A missing or failed
control makes that pair inconclusive. Keep requires every declared pair, including
both IP families when declared; never collapse missing coverage into a success.

States: planned, applied-pending-verification, verified-runtime, rolled-back,
rollback-failed. Only current in-process probes can set verified-runtime.

## Typed execution and ownership

The normal-user CLI performs network/SSH probes using that user's configuration.
The only privileged entry is a hidden `axis network _worker` with a fixed operation
enum (apply, inspect, keep, rollback) and validated plan ID; it is never an MCP tool.
The same AXIS executable must already be installed root-owned with no group/world-
writable file or ancestor (resolve symlinks first). Check this in frontend and worker;
a development binary in a writable directory cannot mutate the host. Do not install
or elevate an untrusted binary automatically. Invoke this trusted binary with fixed
arguments through noninteractive sudo; missing authorization fails without a password
prompt. Root direct invocation remains an explicit operator surface.

The worker validates strict bounded plan input, digest approval, boot identity and
scope again. Apply also checks the hostname and the submitting UID against
SUDO_UID (or root for a direct root invocation); that is what binds a new plan
to this host. Inspect, keep, and rollback of an accepted record authorize with
the boot identity, the original submitting UID or a direct root operator, and
the plan digest. A later hostname change on the same boot does not block them.
A timer rollback runs as root without SUDO_UID and is authorized solely by the
previously accepted root-owned record for its plan ID; it cannot load a
replacement user plan.
Expiry prevents new apply only; inspect/rollback of an accepted plan remains available
after expiry, using root-owned state. All new
mutation descriptions pass safety.Check; deny is final and a prompt requires this
exact CLI digest approval. Rollback of that same accepted plan is preauthorized.
No shell, arbitrary executable/arguments, user-supplied privileged paths, or external
observations can command the worker. It runs fixed nft/systemd arguments only.

Root-owned runtime directory `/run/axis-network-guards` is0700; all runtime records
and locks are0600. A root worker owns one nonblocking per-port flock throughout a
transaction. Timer rollback acquires the same lock, waiting with a bounded timeout
and systemd retry if busy. Normal-user frontend never manipulates this state.
Apply creates root state exclusively before arming its timer; this stores the
plan, table marker, absolute deadline and phase, without claiming installation.
The random plan ID is consumed for this boot in root-owned runtime state.
An incomplete prepared record with the same plan digest and the same snapshot
digest may be resumed by that same plan. Every other record for that ID is
single-use and cannot be re-applied. Root records are retained for the boot; a later
boot rejects plans with the prior boot identity. User journals cannot authorize reuse. Runtime state
is cross-checked against systemd and nft on every operation.

Table `inet axis_guard_<32-hex-plan-id>` has the plan ID and digest in its ownership
comment, one `ingress` prerouting chain at priority-310, and exactly one rule:
`fib daddr type local tcp dport N iifname != "lo" counter drop`. This affects host-local
destinations only, before INPUT overlay rules. Refuse any pre-existing table or unit
of that name; create the table with exclusive nft create semantics. No adoption of
manually installed rules. Inspect JSON chain/rule shape (ignoring counter values and
handles); unexpected extra rules fail verification. Ownership is the unique table
name plus plan marker; a replacement with missing/changed marker is never removed.
Extra rules inside our still-marked table are treated as drift, then rollback removes
that entire owned table to restore its absent baseline. Other tables remain untouched.

Before arming rollback, copy the validated trusted executable to a root-owned0700
plan-specific directory under `/var/lib/axis-network-guard-workers` (the root and
plan directories are0700), save its code digest, and use that immutable snapshot
for all timers. Normal AXIS upgrades/removal do not remove this pending rollback
dependency; reject a missing/changed snapshot. Records and locks stay under `/run`;
executable snapshots cannot live there because common Linux images mount it noexec.
Snapshots are inert without the matching boot-bound root record and transient timer.
Preserve snapshots after rollback and across boots; stale snapshot cleanup is manual
and outside this operation. A noexec snapshot filesystem fails before rule installation.
Arm a uniquely named system-manager timer that runs this worker snapshot's rollback
operation for this plan ID. Confirm it is active before syntax-check and apply. While
holding the lock, require at least30s remaining before installation and bound nft steps
to10s. A mutating nft child inherits the worker lock descriptor, so death of its parent
cannot let rollback run before a still-running child commits. The rollback worker can
recover prepared or installed state: inspect the ownership marker; delete only its own
table if present; record rolled-back or rollback-failed. If no table exists, rollback
succeeds. It can retry when a short-lived competing operation holds the lock.

Verify collects all network acceptance observations outside the root lock. With keep,
the worker acquires the lock and requires still-pending state. Before stopping the
original timer, arm and confirm a second plan-specific recovery timer (60s) using
the same worker snapshot. Require that recovery unit name absent; reuse is refused.
Then stop BOTH original timer and any activated original rollback service, confirm
neither can run, and inspect the exact owned table. If expiry already removed it,
keep fails; never recreate it or report verified. A waiting rollback service cannot
acquire the held lock; stopping it must be bounded and terminate it without waiting
for graceful lock acquisition. Ambiguous stop/inspection fails keep.

While the recovery timer is still active, atomically persist the retained root state.
If persistence or immediate rollback fails, leave this recovery timer armed and report
the failure; do not cancel it as cleanup. Test these two failures together. Only after
durable retained state and all prior checks succeed, stop the recovery timer AND its
activated service and confirm neither can execute. No further fallible root-state
write follows this final disarm. If final disarm is ambiguous, fail keep and attempt
rollback; confirm any remaining recovery or, if none is active and deletion failed,
rearm a separately named emergency recovery timer and verify it. If systemd also
refuses recovery scheduling, explicitly report rollback-failed/recovery-unavailable;
never claim unconditional recovery under a failed system manager.

The retained root record is the commit point, conditional on successful final disarm;
inspection reconciles any ambiguous retained record with live table and recovery units.
A user-facing receipt write failure AFTER completed keep reports retained-but-receipt-
failed, with nonzero exit; it does not invalidate committed root state or silently
remove a correctly retained guard. Before that commit, a state write failure triggers
rollback with independent recovery retained. The worker reports retained, not verified:
only the normal CLI that actually ran all checks can emit verified-runtime. A direct
worker invocation cannot produce a verified report from caller-supplied observations.

On any failed/inconclusive post-apply check, immediately invoke owned rollback.
Every outcome reports actual state and timer observations. A failed nft listing
reports table presence as unknown and does not report the table absent.
The timer survives frontend/worker exit. The v1 is runtime-only; no startup unit,
global firewall service, or existing service configuration is changed.

## MCP and architecture

Expose only `axis_network_audit` through MCP, with read-only annotations and bounded
context, backed by the same local audit collector. No apply/keep/rollback MCP tools.
CLI orchestration belongs in cmd/axis; typed network checks and action handling in
internal/execution (execution layer); models contain no cluster inventory. Cortex
can store operator-selected result summaries through its existing memory interface;
no automatic memory publication or Cortex code changes in v1.

## Research

Existing supervised execution: docs/future-roadmap.md, Path6; MCP remains advisory:
internal/mcp/doc.go. Existing safety.Check is authoritative; capability records are
advisory and cannot grant action permission. nftables uses atomic ruleset batches
and inet prerouting supports both IP families: https://wiki.nftables.org/wiki-nftables/index.php/Configuring_chains .
Independent rollback follows systemd-run timer semantics:
https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html .
No performance optimization applies: correctness, bounded probes and exact rollback
are the acceptance criteria, not throughput.

## Alternatives

Cortex-only implementation mixes privileged host actions into memory/retrieval.
A shell script lacks a typed state and acceptance contract. A generic task scheduler
exceeds AXIS doctrine. Enabling the global nftables service risks unrelated rules.
An INPUT-only filter can be bypassed by an earlier interface allowance in the SAME
chain (accept in a separate base chain is not final). This v1 deliberately restricts
host-local destination traffic only; it makes no claim to filter Docker DNAT traffic.

## Test plan

Hermetic fakes for command execution, clock, identity, network and state; no test
changes real rules, services, credentials or AXIS_HOME. Cover listener parsing,
strict/digest-bound/expired/foreign plans, alias/URL validation, every baseline and
inconclusive probe path, IPv4+IPv6 coverage, overlay-injected rule detection,
exact rule ownership, live timer prerequisite, cancellation/deadline/output bounds,
concurrent operations, persistence I/O failure, rollback on failed verification,
rollback failure, trusted executable ancestry, root worker UID/input validation,
replacement-table markers, nonroot-plan timer authorization, executable update/removal,
combined retained-state-write plus rollback failure, timer expiry before/during keep, child
lock inheritance under parent death, and no keep before successful peer/control/local/
health probes. Verify direct worker keep never emits a verified outcome.
CLI/MCP registration/help/contracts and current-state docs/count gates updated.
Run affected packages, race checks for lifecycle/state, and full ci-preflight.
Linux integration uses disposable fixtures only when explicitly provisioned;
without them report kernel application as untested, never claim live rollout.
Cover separate record/snapshot roots, preservation after rollback, and refusal
without a matching current-boot root record. In the disposable systemd VM, prove
rollback execution with noexec `/run`, then inject a noexec snapshot filesystem
and require rejection before any nft mutation.

## Review

Kind: spec
Reviewer: fresh-context subagent snapshot_spec_review
Model: OpenAI GPT
Base: 5ffb8c68f4a476c53bfe0d00e339c7f823a577b8
Head: 03de3ef320736335eb19a54eb7a3713b6f02ee98
Date: 2026-11-30
Verdict: approve-with-changes

1. F1: required separate-root, noexec rejection, snapshot preservation and
   current-boot authorization cases. Fixed in d2f42e39 before implementation.

Questions: none.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT-6
Base: f4846850e171a52fdfba2c88f3a520cd2378648e
Head: e69952c6c95c6945ec7155319a4e45ac94004285
Date: 2026-11-29
Verdict: revise

1. Port-only independent rollback bypassed ownership and lifecycle locks. Fixed in 0af62d26.

Questions:
- Acceptance matrix was ambiguous. verified: explicit local/peer/control/health conditions added in 0af62d26.
- INPUT allowance rationale confused within-chain and base-chain accept semantics. verified: distinction corrected in 0af62d26.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT-6
Base: f4846850e171a52fdfba2c88f3a520cd2378648e
Head: 589d7554
Date: 2026-11-29
Verdict: revise

1. Keep could disarm independent recovery before failed retained-state persistence. Fixed in 2d55d95c.

Questions:
- Timer authorization for a nonroot-origin plan was unspecified. verified: accepted root-state authorization specified in 2d55d95c.
- Trusted executable replacement could invalidate pending rollback. verified: root-owned snapshot lifetime specified in 2d55d95c.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT-6
Base: f4846850e171a52fdfba2c88f3a520cd2378648e
Head: 2d55d95c
Date: 2026-11-29
Verdict: approve

Note: The required Claude review was attempted at maximum effort but could not return
  a verdict because of a weekly usage limit. On 2026-11-30 the operator explicitly
  approved substituting the completed fresh OpenAI spec reviews for this feature.
  The final reviewer reported no findings or questions. No runtime rollout is implied.


Kind: diff
Reviewer: fresh-context subagent A
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: 4d546703c229d8d7121906b150a1f4e3c044f7c3
Date: 2026-11-30
Verdict: approve

Kind: diff
Reviewer: fresh-context subagent B
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: 4d546703c229d8d7121906b150a1f4e3c044f7c3
Date: 2026-11-30
Verdict: approve-with-changes

1. Final apply inspection errors bypassed immediate rollback. Fixed in 1f3d39ef.

Questions:
- Real nftables JSON normalization. verified: create/list/delete roundtrip and expression checks passed in an anonymous disposable network namespace without changing host rules.
- Full systemd lifecycle integration. open: no isolated system-manager fixture; lifecycle behavior is tested with command fakes, not live services.

Kind: diff
Reviewer: fresh-context subagent A
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: 1f3d39efa31b657cc0c14a8cb7f7322e115938db
Date: 2026-11-30
Verdict: revise

1. Final apply observations could report lost timer or rule drift without error. Fixed in ab866f41.

Kind: diff
Reviewer: fresh-context subagent B
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: 1f3d39efa31b657cc0c14a8cb7f7322e115938db
Date: 2026-11-30
Verdict: approve

Questions:
- Real nftables JSON normalization. verified: isolated network namespace roundtrip passed.
- Full systemd lifecycle integration. open: no isolated system-manager fixture; command-fake coverage is not production acceptance.

Kind: diff
Reviewer: fresh-context subagent A
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: ab866f41bfe74a6fa4182beaf8df7a90be2bd34d
Date: 2026-11-30
Verdict: approve

Kind: diff
Reviewer: fresh-context subagent B
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: ab866f41bfe74a6fa4182beaf8df7a90be2bd34d
Date: 2026-11-30
Verdict: approve

Questions:
- Real nftables JSON normalization. verified: isolated network namespace create/list/delete and exact expression comparisons passed.
- Full systemd lifecycle integration. open: only fake-backed lifecycle and race tests have run; no live guard was applied by this candidate.

Note: Both reviewers approved ab866f41 before the later authorization hardening. The
  listener interface-scope bug was reproduced by the read-only audit smoke test,
  corrected in 1f3d39ef and covered by scoped IPv6/wildcard regressions. Both final
  reviews included that correction. Record-only updates after the reviewed head do
  not imply that an earlier full preflight tested a later record commit.


Kind: diff
Reviewer: fresh-context subagent A
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: eadc9e653a4cfc4a3a7d6aef5ad8585d4aafaac1
Date: 2026-11-30
Verdict: approve

Note: An additional author regression showed that a sudo caller could select timer
  mode to bypass submitting-UID checks. The regression failed before eadc9e65 and
  passed afterwards; this reviewer checked the fix and legitimate root timer path.
  Full feature race tests and public/doc/spec gates passed in a disposable clone.

Kind: diff
Reviewer: fresh-context subagent B
Model: OpenAI GPT-6
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: eadc9e653a4cfc4a3a7d6aef5ad8585d4aafaac1
Date: 2026-11-30
Verdict: approve

Questions:
- Full systemd lifecycle integration. open: no disposable system-manager fixture has been provisioned; timer/recovery fakes and race tests do not establish production acceptance.

Note: Both independent reviewers approve this final implementation head with no
  remaining findings. The subsequent commit records reviews only. A fresh full
  preflight must run on that clean record-inclusive head before publication.

Kind: diff
Reviewer: fresh-context subagent vm_diff_review_a
Model: OpenAI GPT
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: dfcf25214e43048f5597c3cde2eb6cb108ed83ee
Date: 2026-11-30
Verdict: approve

Questions:
- Exact-head disposable VM acceptance. verified: the frozen d7e31f33 candidate passed all six real systemd/nft cases described in the validation record below.

Note: No remaining findings. Full diff, affected package/race tests, driver safety
  checks and followup timeout/record/cleanup regressions reviewed independently.

Kind: diff
Reviewer: fresh-context subagent vm_diff_review_b
Model: OpenAI GPT
Base: 84ace603a53412b1f1aad239fc4d7e1ab1335b6a
Head: dfcf25214e43048f5597c3cde2eb6cb108ed83ee
Date: 2026-11-30
Verdict: approve

Questions:
- Exact-head disposable VM acceptance. verified: the frozen d7e31f33 candidate passed all six cases with matching installed binary hash and unchanged tracked source throughout the trial.

Note: No remaining findings. Full diff, affected package tests, driver safety checks
  and followup timeout/record/cleanup regressions reviewed independently.
  This approval covers Head dfcf25214e43048f5597c3cde2eb6cb108ed83ee only.
  Every earlier Kind: diff block covers only the Head that block names.
  Later blocks record the reviews of the commits after this Head. An approval
  covers only the Head named in that block.

Kind: diff
Reviewer: fresh-context subagent A
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 129173a0495699b881fe2bd53a619d5f5d82ab3b
Date: 2026-12-11
Verdict: revise

1. Major: a snapshot or arm failure after the prepared record left that phase in place, so the port stayed reserved with no table. Fixed in f744e9d134444a2f477d947ecf2663e9a958bb53.
2. Minor: two different peer names that share a first DNS label were treated as the same host. Fixed in f744e9d134444a2f477d947ecf2663e9a958bb53.

Kind: diff
Reviewer: fresh-context subagent B
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 129173a0495699b881fe2bd53a619d5f5d82ab3b
Date: 2026-12-11
Verdict: revise

1. Major: the same prepared-record failure stranded the port, and a noexec snapshot was consumed before refusal. Fixed in f744e9d134444a2f477d947ecf2663e9a958bb53.
2. Major: the first publish of a plan ID was check-then-rename, so two ports could store one ID. Fixed in f744e9d134444a2f477d947ecf2663e9a958bb53.

Kind: diff
Reviewer: fresh-context subagent B
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: f744e9d134444a2f477d947ecf2663e9a958bb53
Date: 2026-12-11
Verdict: revise

1. Major: mutating nft was reported to drop the transaction flock inherited on fd 3. declined: nftables v1.0.9 as root kept that flock while nft --file - waited on an empty stdin, and the child was killed with no ruleset written.
2. Minor: a failed write of the rolled-back record reported the timer inactive. Fixed in 8eeae3ec8ad2d115e9f3459c4c44d8f7ba870999.

Questions:
- Timer rollback skips the hostname compare. verified: the timer path is boot-ID only, covered by TestNetworkWorkerTimerRollbackSurvivesHostnameChange.

Kind: diff
Reviewer: fresh-context subagent A
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: f744e9d134444a2f477d947ecf2663e9a958bb53
Date: 2026-12-11
Verdict: approve-with-changes

1. Minor: inspect reported rolled-back for a prepared or rollback-failed record that still reserved the port. Fixed in 8eeae3ec8ad2d115e9f3459c4c44d8f7ba870999.
2. Minor: the spec forbade re-applying a consumed plan ID while a matching prepared record resumes. Fixed in 8eeae3ec8ad2d115e9f3459c4c44d8f7ba870999.

Questions:
- Whether a successful root nft transaction closes an inherited lock fd. open: a root nft --file - with stdin held open kept fd 3 and the flock; a real ruleset was not submitted.
- Whether StartLimitBurst exhausts while the port lock is held across the worker and rollback deadlines. open: not run against systemd in this pass.

Note: Review A of f744e9d1 is approve-with-changes. Review B of that head is revise.
  Neither block approves 8eeae3ec8ad2d115e9f3459c4c44d8f7ba870999 or the commit
  that only records these reviews. Two later diff reviews of the head that
  contains this note are still required.

Kind: diff
Reviewer: fresh-context subagent A
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 3d7caa1237eb9a5e4ec3035cdc8a92c5619f9b47
Date: 2026-12-11
Verdict: revise

1. Major: after keep disarms the timer, a same-boot hostname change made rollback return before reading the kernel, so the drop rule stayed installed and the receipt said the table was absent. Fixed in 00dccf5139e68d18b00483b94d2a8a503662f850.

Kind: diff
Reviewer: fresh-context subagent B
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 3d7caa1237eb9a5e4ec3035cdc8a92c5619f9b47
Date: 2026-12-11
Verdict: approve-with-changes

1. Minor: a failed nft table listing was copied into the receipt as an absent table. Fixed in 00dccf5139e68d18b00483b94d2a8a503662f850.

Questions:
- Whether a completed root nft --file - transaction closes the inherited flock on fd 3. open: the production open is O_CLOEXEC, and this pass did not submit a ruleset; a held-open empty stdin kept the flock.
- Whether StartLimitBurst=6 runs out while the port flock is held across the worker deadline and rollback retries. open: that systemd run was not executed.
- Whether the 2026-11-30 disposable VM record covers this head. open: the recorded candidate is d7e31f33207695b51d44c20055cf19852aed7cfb, and this head was not booted in that guest.

Note: These blocks record the reviews of 3d7caa1237eb9a5e4ec3035cdc8a92c5619f9b47.
  The findings were fixed in 00dccf5139e68d18b00483b94d2a8a503662f850.
  Neither block approves that later commit.

Kind: diff
Reviewer: fresh-context subagent A
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 33d1b0993d12998b3145c5fde62e3ba53b744424
Date: 2026-12-11
Verdict: approve

Questions:
- The disposable VM record is candidate d7e31f33207695b51d44c20055cf19852aed7cfb, not this head. open: make test-network-guard-vm was not run on this head.
- StartLimitBurst=6 was not run on systemd while the port flock was held. open: a live timer for the full worker deadline was not executed.
- After a same-boot rename, peer identity is compared with the plan hostname. open: a self-SSH alias was not probed against an installed rule.

Kind: diff
Reviewer: fresh-context subagent B
Model: xAI Grok
Base: bab184dbf08be091369fd0e8bf80ccaa56114db3
Head: 33d1b0993d12998b3145c5fde62e3ba53b744424
Date: 2026-12-11
Verdict: approve

Questions:
- The disposable VM record is candidate d7e31f33207695b51d44c20055cf19852aed7cfb, not this head. open: make test-network-guard-vm was not run on this head.
- Whether StartLimitBurst=6 still covers a holder that keeps the port flock for the worker deadline. open: that systemd run was not executed.

Note: Both independent reviewers approve 33d1b0993d12998b3145c5fde62e3ba53b744424 with no findings.
  Open questions are not findings. This record does not approve a later commit.
  The pull request stays a draft.

## Disposable VM validation

On 2026-11-30, candidate d7e31f33207695b51d44c20055cf19852aed7cfb
(SHA256 `07a899e6d18ec26e6d5bf44669a30b7d63c3930327eae0b6cff470b77c6fcc60`)
passed the opt-in six-case harness on Ubuntu 24.04, kernel 6.8, systemd 255 and
nftables 1.0.9. Tracked source hashes before/after matched. Both peers exercised
IPv4 and IPv6 while control and loopback connections remained reachable.

The cases proved automatic rollback after frontend exit; keep beyond the original
deadline followed by manual rollback; immediate rollback after HTTP503; rollback
after SIGKILL of the identified normal-user frontend; refusal of a noexec snapshot
filesystem; and independent recovery after simultaneous retained-state write and
owned-table deletion failures. The latter used disposable-guest-only bind mounts.
Timer cases retained the matching service's completed rollback journal entry.
All case checks passed, final cleanup inventory passed, and no limitations or
cleanup errors remained. This supersedes earlier open integration questions;
it establishes isolated Linux acceptance, not production rollout or persistence.

The first real trial exposed noexec `/run` preventing snapshot execution. The
separate executable root fixes that failure; noexec at the new root fails closed
before rules are installed. Subsequent trial failures were fixture SSH path,
cross-filesystem rename and asynchronous veth cleanup defects, corrected before
the final successful trial. Earlier failed trials are not counted as acceptance.
