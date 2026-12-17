# Reservation and gossip guardrails

## Problem

Ordinary requests have a VRAM amount but no verified physical device. Two 6144 MiB requests can pass the host RAM checks on an 8192 MiB GPU. The managed device limit is only available when a matching managed hold supplies one. Separately, gossip chooses any live hostname including those learned from other members. A copied address can survive seed replacement through DNS resolution.

## Design

- Refuse nonzero VRAM for every **new ordinary** grant at the shared ledger entry point, including direct execution, HTTP and MCP. Keep the optional field for compatibility and return a clear error. Validate the MCP argument without lossy conversion or treating malformed input as zero. Preserve existing commitments, legacy decoding, release and heartbeat, and device-bound managed admission. Existing tests that need historical unbound leases may exercise the old internal transaction in test fixtures. No caller-controlled policy bypass.
- Prepare the standalone MCP observation before locking. Let the existing reservation transaction own its single file lock and reload. Carry caller cancellation from MCP and HTTP into the lock and grant decision. Recheck the original MCP snapshot deadline at the decision, including the lock wait. Reject missing or future collection times. Keep the existing file contention timeout. No automatic retries.
- Only non-dead configured destinations may receive gossip. Learned and locally promoted rows remain visible, with no outbound authority. Keep the existing wire format and random fan-out cap. Capture a local configuration epoch with the peer list. Check epoch and eligibility before resolution and again under the mesh read lock immediately before sending. Resolve outside the lock. Hold the lock through a bounded datagram write so the policy replacement and send have a definite order. No send from an obsolete batch even after A → B → A.
- Suspend outbound gossip on observed configuration changes before parsing or reconciling. Keep the previous peers for diagnosis on failure, including unreadable, invalid or restart-required input. Resume only on successful revalidation, including a return to the last good bytes. Initial seeds come from approved configuration. A reload cannot retract an already submitted datagram.
- Fix the existing daemon coalescer. Use one critical section for deciding whether to join a refresh and for claiming the next set of pending triggers. A single late trigger must run without an unrelated wake. Keep coalescing, existing refresh labels and bounded scheduling. Do not start a second collector concurrently.

For standalone MCP the live path reuses only configuration, discovery and snapshot assembly. It must not load a runtime ledger. For both live and cached requests use a request-private ledger, reload under the one writer lock, stage the existing ordinary inactivity sweep there, and persist that sweep only with a successful grant. A refusal leaves the original bytes and counters unchanged. Retain active and managed charges. Test observation with a contended real ledger and stub discovery, plus a rejected then successful grant with an expired sibling.

## Non-goals

No new routes, credentials, configuration keys, disk schema, network services or rollout. This is local protection for existing interfaces. It does not implement the future sole issuer, cross-observer accounting, physical device selection, target inventory export, or a per-peer scheduler. No managed activation. Existing charges must survive these changes.

## Alternatives

Summing device memory overstates the largest usable device and cannot account for topology. Refusing unbound VRAM is conservative until evidence supports device selection. Granting send authority to trusted gossip rows would turn a status promotion into route approval. Holding the mesh lock during DNS would delay revocation. A larger wake channel still allows the pending set and worker ownership to diverge.

## Research

[Managed admission](../../../internal/reservation/managed.go) already debits historical VRAM. [Ledger admission](../../../internal/reservation/ledger.go) already reloads after acquiring its writer lock. [Seed reconciliation](../../../internal/mesh/reconcile.go) preserves unrelated learned rows. [Daemon refresh](../../../internal/daemon/daemon.go) currently separates pending-map exchange from release of the active flag. Reuse those paths. This is a correctness change. No throughput improvement is assumed.

## Verification

Use synthetic fixtures. Race two requests without a managed hold, check unchanged disk state and successful RAM-only and managed controls. Verify HTTP and MCP refusal and historical VRAM accounting. Prove another handle can lock during observation, and test contention, cancellation and stale evidence during the wait. Exercise learned and promoted peers, invalid input then recovery, changed and restored routes during resolution, send ordering and dead destinations. Submit a single late refresh with no ticker and require exactly one follow-up. Run affected packages and focused race tests.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 1ebd5d7746227238803d1813572a39b6537eb35b
Head: 5bd38cac87141141ed55f35a8b5963da403b44d7
Date: 2026-12-17
Verdict: approve-with-changes

1. Preserve expired ordinary lease reclamation within the grant transaction. Fixed in 1855d5f4 and implemented in 4c40a5a0.
2. Avoid the implicit ledger load in live runtime discovery. Fixed in 1855d5f4 and implemented in 4c40a5a0.

Note: The reviewer checked the pinned code and disposable synthetic fixtures. No open questions.
