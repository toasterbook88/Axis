# Managed picker routes

## Problem

The picker can offer a runtime port alongside an independent gateway alias. A raw selection can skip admission. Preserve process facts and lifecycle identity.

## Non-goals

No fleet changes, new publisher, queue implementation, or endpoint scans.

## Design

Optional ai.yaml `policy_revision` and `bindings` define managed choices. Each unique binding ID selects exactly one (node, engine, runtime_model) and one named enabled OpenAI-compatible backend, exact wire_model and transport (gateway or loopback). Quantization and replica_id are descriptive only. A pooled role remains independent unless explicitly matched by backend and wire ID. Reject duplicate selectors and conflicting routes. The backend owns approved URLs, path and credentials. Keep BaseURL on-box and AdvertiseURL for peers. A loopback queue uses its serving node and explicit port, via SSH only when remote.

Join before probing. Merge loopback evidence and keep runtime ports for inventory only on managed choices. Unknown or expired inventory cannot establish load. Keep configured choices with unknown load, disable stale inventory-only rows, reject ambiguity. Preserve unmanaged valid routes. Resolve picker, explicit and saved names through the same guard. Require exact served ID before activation. Block redirects, scope secrets to the backend, recheck policy and cancellation at commit, and release only staged resources on failure. Never fall back from a managed selection. Policy distribution and preventing older clients from directly reaching a runtime remain deployment responsibilities.

## Alternatives

Inferring a proxy from adjacent ports or shared filenames cannot establish authorization. Reuse [backend URLs](../../runbooks/ai-config.md) and [route staging](../../../cmd/axis/agent_model_route.go). No performance optimization is proposed.

## Research

[HTTP 429](https://www.rfc-editor.org/rfc/rfc6585#section-4) permits Retry-After. Surface admission failures without replay. Use hermetic route spies, synthetic HTTP responses, fake time, cancellation and policy changes to test identity, concurrent variants, SSH eligibility, outage recovery, streaming and a second engine. Server FIFO, capacity and wait deadlines belong to the separate admission service.

## Observation and startup contract

Use one evaluation time and [current evidence policy](../../../internal/models/evidence.go).
Snapshot time and complete node core facts must each be younger than CoreMaxAge
(90 seconds), with no CoreIssue. RuntimeEvidence must separately be observed
and younger than RuntimeMaxAge (120 seconds). Missing, future, exactly expired,
or unavailable evidence cannot confer loaded/loading state, capabilities,
window or runtime port. Catalog availability alone cannot stand in for core
freshness. Keep explicit configuration selectable with unknown residency,
subject to exact live verification. Do not infer residency from a route probe.
Disable inventory-only choices lacking current evidence. Preserve independent
configured choices and explicitly addressed unmanaged endpoints.

Exercise each clock independently just inside, at and outside the limit, with
missing and future clocks, invalid core and runtime coverage, plus picker and
startup integration. Reserve `managed:<binding-id>` for durable defaults and explicit references.
Reject missing bindings for that namespace before any direct lookup, even on
a fresh start with a raw namesake. In-flight managed choices also fail closed on
ambiguity, policy loss, invalid configuration, or failed activation without
substituting another route. Preserve existing startup behavior for unrelated
models. Bare names and legacy catalog IDs are aliases only while a binding
exists. After complete policy removal these have no persistent identity and
retain ordinary unmanaged behavior. Test this control alongside the reserved
reference. Two runtime ports matching a single selector disable the binding
and clear all residency metadata, even if the states or windows agree.
No changes to fact collection, placement or deployment.

## Review

Kind: spec
Reviewer: pickerspec
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 2dae0c632d291ec921882ee6e0c313f7faafd172
Date: 2026-12-20
Verdict: revise

1. Managed aliases lose identity after policy removal. Fixed in ed287285f by reserving managed IDs.

Questions:
- What happens with two matching runtime ports? Became the rule disabling ambiguous selectors in ed287285f.

Kind: spec
Reviewer: pickerspec
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: ed287285f849516cc18f3b45f1d6e92ea48d2606
Date: 2026-12-20
Verdict: approve

Note: F1 and Q1 fixed in ed287285f849516cc18f3b45f1d6e92ea48d2606. No open questions.

Kind: diff
Reviewer: picker_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 717bc9b0c41b5a0e95f6d64c7e62371f7f223633
Date: 2026-12-20
Verdict: revise

1. Major: Activation could retain expired or ambiguous observations. Fixed in 5c3d354 by rejoining before activation.
2. Major: Distinct Ollama ports collapsed during catalog construction. Fixed in 5c3d354 by checking process ports.

Kind: diff
Reviewer: picker_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 5c3d354e27a704e030bd8196419df81f1e45b5bd
Date: 2026-12-20
Verdict: approve

Note: All three independent probes and the managed routing tests passed in a fresh clone.

Kind: diff
Reviewer: picker_second
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 5c3d354e27a704e030bd8196419df81f1e45b5bd
Date: 2026-12-20
Verdict: revise

1. Major: Slash selection could probe raw inventory before rejecting a missing managed ID. Fixed in 6501967 for both slash selection and consultation.

Kind: diff
Reviewer: picker_second
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 3042b3b932a45310f9d9ee21d60970c95d74f37f
Date: 2026-12-20
Verdict: approve

Note: Independent slash probe and policy removal regressions passed with no raw lookups.

Kind: diff
Reviewer: picker_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 3042b3b932a45310f9d9ee21d60970c95d74f37f
Date: 2026-12-20
Verdict: revise

1. Major: Consult could activate a withdrawn route after a successful probe. Fixed in 4d4a4a7 with a final policy and cancellation check.

Kind: diff
Reviewer: picker_second
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 4d4a4a73a91e4681d86b0c3bbacc263a7e88019c
Date: 2026-12-20
Verdict: approve

Note: Verified cancellation and withdrawal close only the staged tunnel and return no backend.

Kind: diff
Reviewer: picker_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 4d4a4a73a91e4681d86b0c3bbacc263a7e88019c
Date: 2026-12-20
Verdict: approve

Note: Independent policy withdrawal probe, managed routing, consultation and slash selection tests passed. The staged tunnel closed exactly once.
