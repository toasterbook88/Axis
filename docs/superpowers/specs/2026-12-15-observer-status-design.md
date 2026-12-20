# Observer-scoped status

## Problem
One observer failing to collect a node cannot establish fleet-wide downtime.
Operators need to compare independent daemon publications without changing placement.

## Design
Scope text status (including watch) to the snapshot vantage, explicitly unknown when missing.
Add repeatable --peer-status FILE to one-shot text status. Operators supply trusted regular files
from the same roster via axis status --cached-only --format json. Compare by configured node name,
explicitly labeling this as a name match rather than machine identity. Show a separate table of
timestamped collection observations for each primary name, including primary and peer observer names.
Distinguish complete, unreachable and unknown. Show disagreement only for fresh complete versus
unreachable. All failures leave global availability unknown. Never infer path cause, service health,
or power state. Keep existing snapshot and machine outputs untouched.

Require axis.output/v1 status envelopes with snapshots. Reject invalid, oversized (>16 MiB),
or duplicate observers, missing observer identifiers (name and stable ID required for comparison),
duplicate/empty node names and incompatible watch or machine modes. Bound to eight peers.
Missing rows, missing, future or older than five minute snapshot, vantage or row timestamps,
and nondefinitive statuses yield unknown. Quote untrusted names. Test these cases and reversed
disagreement. No network calls beyond normal status loading.

## Non-goals
No automatic remote execution, Cortex persistence, configuration changes or routing decisions.

## Alternatives
A peer collection service needs a separate trust and retention design. File input supports
disconnected comparison without delegating credentials.

## Research
[Dashboard vantage](../../../cmd/axis/dashboard.go) and [snapshot types](../../../internal/models/types.go)
already expose the observation source. Reuse the existing status envelope and freshness window.
No performance optimization is proposed for this bounded on-demand diagnostic.

## Review

Kind: spec
Reviewer: observer_spec
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: a4194c81b0f977bb1b44f221273d9b066742d694
Date: 2026-12-15
Verdict: approve-with-changes

1. [minor] Cover valid degraded status envelopes. fixed in 08f03429 with a real writer test of a complete primary and an unreachable peer.

Questions:
- What if only the two peers conflict? verified: any two fresh conflicting observations flag disagreement even when the primary is unknown. TestObserverComparison covers this case.

Kind: diff
Reviewer: observer_diff_a
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 08f0342950739de948c7b2c1766ffcd677693a51
Date: 2026-12-15
Verdict: approve-with-changes

1. [minor] Add missing input validation and fresh envelope regression tests. fixed in f945d251.

Kind: diff
Reviewer: observer_diff_b
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 08f0342950739de948c7b2c1766ffcd677693a51
Date: 2026-12-15
Verdict: revise

1. [major] Case variants of one stable ID could count as independent. fixed in 40535dff using the shared identity normalizer.
2. [minor] Require the warnings array in peer exports. fixed in 40535dff with missing, null and boolean test cases.
3. [minor] Check successful fresh exports, blank names and IDs, and eight versus nine files. fixed in f945d251.

Kind: diff
Reviewer: observer_recheck
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 40535dff4f3f7eb945dd8a7c06673a0e3f7ea1bd
Date: 2026-12-15
Verdict: approve-with-changes

1. [minor] Reject malformed individual warnings. fixed in 13ec8b59 with regression coverage for missing and null fields.

Kind: diff
Reviewer: observer_recheck_two
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 40535dff4f3f7eb945dd8a7c06673a0e3f7ea1bd
Date: 2026-12-15
Verdict: approve-with-changes

1. [minor] Reject malformed individual warnings. fixed in 13ec8b59 with regression coverage for missing and null fields. The same fix requires a nonblank status source as requested in this review.

Kind: diff
Reviewer: obs1
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 52b0b15974caae37479716b2445af2eeddbc60a1
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Reject malformed offsets that the time decoder can normalize into a fresh observation. Fixed in c2ed5900 with regression cases for all three comparison timestamps.

Kind: diff
Reviewer: obs2
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 52b0b15974caae37479716b2445af2eeddbc60a1
Date: 2026-12-20
Verdict: approve

Note: Checked status rendering, observer identity, learned nodes and the focused command suite.
