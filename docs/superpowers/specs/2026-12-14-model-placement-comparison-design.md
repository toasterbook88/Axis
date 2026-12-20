# Compare model placements against a frozen observation

## Problem

A single-node plan answers whether a particular profile fits. An operator
choosing between a local accelerator, CPU assistance and a split also needs
a common workload, a budget for every participant and comparable evidence.
A route's bandwidth alone cannot answer which placement finishes first.

## Non-goals

No discovery, configuration, state migration, execution, reservation, gateway
changes, group enumeration or performance promise. Keep existing plan,
manifest and task placement behavior. The input is an operator-supplied
observation, with the same trust limits as an offline report. AXIS checks
internal consistency. It cannot attest the source or verify a file on another
machine. No private inventory belongs in examples.

## Design

Add `axis model compare FILE [--format text|json] [--as-of RFC3339]`.
Read a single bounded strict JSON object (also stdin via -). Bypass root
integration setup like the manifest command. Do not load configuration,
state, ledger or caches. The default evaluation time is UTC now. Label an
explicit clock as replay. Use versioned request, result and policy v1.
A malformed document is an error. A valid comparison with no eligible
candidate emits a refusal report and exits nonzero. Success is advisory only.
Both renderings show the same outcome, rationale, participants in order,
engine paths and digests, artifact path, devices, routes, per-pool arithmetic,
timing basis and exclusions or unknowns. Never produce a launch profile.
Groups are benchmark-only and execution is unsupported.

Use a pure function in internal/modelplan. Accept a compact projection of
AXIS observations alongside the candidate profiles. This allows recording
only the relevant facts and avoids replaying an entire inventory. Document
the projection and give a runnable synthetic example.

- One workload pins artifact SHA-256, quantization, context per request,
  uncached input and generated tokens, concurrency and warm/cold state.
  Require positive sizes with input plus output within context. Speed is
  the v1 objective. Pin positive artifact bytes and layer count. Each
  worker declares consecutive CPU and accelerator layer counts, partitioned
  in worker order from layer zero without gaps. Counts must sum exactly
  to the workload count. Each nonempty assignment requires positive weights
  and the total assigned MiB must cover artifact bytes rounded up. Use
  checked sums. An observed coordinator artifact must match size too.
  Per-profile context and concurrency must match the workload.
  A nonempty allowlist of cpu, accelerator, assisted and
  group modes enforces policy. Accelerator and group profiles assign every layer to accelerators.
  Only groups have multiple workers, with at least two. Every other mode
  requires exactly one worker. CPU assigns every layer to CPU. Assisted
  requires positive CPU and discrete accelerator layer counts. Every worker
  must have work. Negative layer counts are invalid. A unified accelerator uses host memory while executing
  on the accelerator. A discrete group worker must declare zero host weights.
  Bind each assignment to its compute backend independently of its pool.
- A profile specifies mode, ordered participants (one per host in v1),
  engine build, settings digest, device, port and directed hops linking consecutive
  participants. Each hop pins source, destination, route ID and transport
  in both the profile and timing record. Match all four to current evidence. Each participant supplies host memory demand
  and, for a discrete device, a separate accelerator demand. Explicit
  per-pool weights, per-request KV, workspace and extra headroom are MiB.
  Demand is additive with KV multiplied by concurrency, using checked
  arithmetic. Require positive host workspace for each worker, positive
  KV on at least one of that worker's pools and positive headroom on
  every pool. All components must be explicitly present and nonnegative.
  Each selected compute pool must carry positive weights. Every pool must
  fit independently, including the host RAM of each discrete worker.
  Assisted execution requires both host and discrete weights. Unified
  devices share the host budget and never get a second pool. Reject repeated
  hosts, ambiguous device identities and incoherent shapes.
- Capture complete host observations with stable IDs, topology, system
  reserve, total and measured free RAM and published allocatable RAM.
  Reconcile it with the existing AXIS reservable RAM helper and reserved
  RAM. Start with allocatable and for unified hosts deduct a required,
  separately observed outstanding device commitment (including explicit
  zero) absent from that figure, even in CPU mode. Never charge it twice.
  Require fresh available ledger
  evidence. For each discrete device require its own host-scoped
  fingerprint, index, total and measured free memory. Subtract only
  outstanding device commitments not already reflected in free memory.
  Unknown attribution blocks that host's accelerator placement. Zero measured
  is real. Missing is unknown. Never borrow from another device.
- Verify current artifact path, digest and quantization on the coordinator,
  compatible engine path and digest, available port and device per worker,
  and each required route's endpoints, ID, transport and availability.
  For v1 a host observation is a single contemporaneous capture including
  these facts. Require nominal, fair or serious thermal state and, on
  Linux, full memory PSI avg10 from 0 through 70 inclusive. Reject critical
  thermal state or higher pressure. Missing required readings mean unknown.
  Support Linux and Darwin observations in v1. Darwin has no PSI requirement.
  Require positive evidence for each match. Reject stale,
  future, absent or conflicting observations and busy devices. Apply the observation policy below to each contributing clock. An unsafe or unknown
  participant disqualifies the whole candidate. Preserve reasons. Distinguish
  excluded candidates from incomplete evidence. Reject duplicate input IDs.
- Timing records independently repeat the exact workload and profile
  (including settings, ordered assignments, builds and paths through the
  group), with a capture time. Use structural equality without the candidate
  label. Discard mismatched, future or older-than-seven-day timing records
  without changing eligibility. For each eligible option prefer positive,
  finite elapsed seconds when at least three valid samples exist. Otherwise
  choose all valid rate estimates with measured setup if any exist, else
  all valid processing-only estimates, else unknown. Take the ordinary
  sorted median (mean of middle pair for even counts). Never pool
  rates and elapsed samples. Require protocol batch-v1 for both methods.
  Input and output counts are per request. Elapsed covers all concurrent
  requests from processing start to last output. Rates are aggregate tokens
  per second at that concurrency. Estimate the whole batch as concurrency
  times (uncached input / prompt rate + output / decode rate) plus uncovered
  seconds once per batch. Rates include transport. Exclude queueing and
  loading. Only add measured overhead explicitly typed as non-transport
  setup outside those rates. Discard records with unknown or conflicting
  coverage categories. Label an omitted overhead as unknown
  and compare such processing-only estimates only to the same basis.
  Report estimates separately. Never infer speed from fit.
- Compare the median and min–max range of repeated samples. Missing or
  mixed evidence across eligible candidates gives no speed claim. Prefer
  fewer hosts, then fewer accelerators, then stable candidate ID in that
  case. With comparable evidence first discard any interval whose minimum
  exceeds the smallest maximum. Among survivors prefer simplicity and
  explain uncertainty for overlap. Report the median of each distribution.
  Break equal medians by simplicity first. Sort alternatives by stable ID.
  One eligible candidate can win without a speed claim.

## Alternatives

Extending the existing engine intent plan would mix replay inputs with a
daemon publication and its qualification rules. Reusing task placement
would record a group as one task target. A separate command keeps both
contracts intact. Explicit profiles require more input than a search over
all possible splits but preserve device order and measured settings.

## Research

- [Placement selection contract](../../decisions/placement-selection-contract.md)
  separates hard fit from the ranking objective and limits task placement.
- [Engine evidence](../../../internal/modelplan/intent_inputs.go) provides
  the existing engine identity and strict input decoder precedent.
- [Reservation overlay](../../../internal/snapshotview/overlay.go) applies
  outstanding RAM to the [system reserve](../../../internal/models/memory.go).
  Subtracting those holds again would incorrectly reject an exact fit.

This is a decision-quality change. No runtime optimization is claimed.
Measure quality with fixed replay outcomes and counterexamples below.

## Observation policy for the recovered command

The original comparison used a five-minute freshness window even for a
present decision. A 150-second observation could therefore win. Reuse
[AXIS evidence clocks](../../../internal/models/evidence.go) instead of
dating a payload on receipt or using the history window for live decisions.

- Without an explicit clock, host observed_at (oldest core fact) and
  ledger_at must independently be current under CoreMaxAge (under 90 s).
  Every host also requires runtime_evidence containing coverage "observed"
  and observed_at under RuntimeMaxAge (120 s). Every directed route requires
  an observation under RuntimeMaxAge. Missing, future or exactly expired
  times and unavailable coverage make the candidate unknown. Timing
  measurements cannot restore eligibility. The report stays advisory.
- An explicit --as-of evaluates history only and always marks the output as
  replay. Preserve the original inclusive five-minute window relative to
  that clock, including for a supplied runtime record. Legacy fixtures
  without a separate runtime record can only qualify in replay and use
  the host time for contemporaneous runtime facts. Explicit unavailability
  or an incomplete runtime record cannot be revived. Use the same strict
  timestamp decoding rules for all fields. The command does not assemble
  status exports or infer missing live timestamps.
- Keep assignment order when matching sample profiles. Absent hops and
  an empty hop list describe the same zero-hop route. Never equate them
  with a nonempty hop list. Preserve the CLI's independent gateway mode.
- Test just inside, at and beyond both limits, clock skew, missing time,
  unavailable coverage, group member and edge expiry, legacy replay at
  300 and 301 s, omitted hops, and the actual CLI with 150-second data.
  Sample UTC after decoding. Test a delayed reader moving the age from
  89 to 91 seconds while an explicit replay clock remains fixed.
  The five-minute observer report remains a diagnostic only.

## Acceptance

Exercise the real command in both formats with a fixed clock, an empty home
and migration-era state that must remain unchanged. Check malformed, duplicate,
oversized and unknown input, nonzero refusal, no implicit discovery, identical
results on reorder and existing single-node behavior. Test exact fit, one
over, overflow, missing versus zero, stale facts and ledger, duplicate
identities, a busy sibling, device holds, unified memory, CPU assistance,
port collision, build and artifact mismatch, and missing or reversed routes.

Use portable fixtures for a clear split win, a narrow split win with
disjoint ranges and a rate-based local assistance win. For each of two
workloads compare identical requests on two eligible profiles with overlapping
ranges. Include a lower group median and require an explicit overlap reason.
Test mixed and missing evidence, one elapsed sample plus valid rates,
two elapsed samples retaining a rate winner, a third switching to the
opposite elapsed winner and a fourth giving median 5 for [1,4,6,9],
and a protocol mismatch. At concurrency four, 100 input and 20 output tokens,
rates 100/20 with three uncovered seconds versus 50/10 with zero must yield
11 versus 16 seconds. Check a transport-only change, an assisted worker
rejected in a group and a unified accelerator accepted in its place.
Prohibit CPU layers and require a qualified group or refusal. Reverse sample
winners, rename devices, permute candidates, change one workload, build,
setting, path, worker order or freshness field and check the explanation.
Reject double-counted transport, incomplete layers, underbudgeted splits,
critical temperature and unsafe PSI. Repeat exact fit and one over with
a unified device hold in CPU and accelerator modes. Permute ranges
[1,2,100], [3,4,5], [89,90,91] for a group, accelerator and CPU respectively.
The accelerator wins since the CPU is dominated and the group is complex.
Relabel a group as each single-worker mode and require rejection. At the
same concurrency, give both candidates estimates with and without setup,
changing the three seconds to ten. Require 18 versus 16 in either order.
Reject a two-worker split where the second worker fits only weights in
device memory and has no allocatable RAM, workspace or headroom. Include
an exact-fit control with that worker's own overhead fully covered.
Run package regression and race checks,
repository preflight, public boundary checks and independent diff reviews.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 3247009449519ce4dbf6f832fed3c6a3a2d0dbe9
Date: 2026-12-14
Verdict: revise

1. Major: Timing units could reverse a concurrent comparison. Fixed in bd108e4b with a batch protocol and reversal case.
2. Major: Group offload policy was ambiguous. Fixed in bd108e4b with explicit accelerator roles.
3. Major: Timing identity could omit transport. Fixed in bd108e4b with ordered hop tuples.
4. Minor: Overlap fixtures could compare different workloads. Fixed in bd108e4b with same-workload assertions.

Questions:
- How many elapsed samples supersede rates? Verified: bd108e4b requires three and specifies fallback to valid rate estimates.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: bd108e4b3a2b3df49f65f2ac94ff3fd769bd6f96
Date: 2026-12-14
Verdict: revise

1. Major: Unified device holds absent from published RAM. Fixed in ab0ebd71 with a separate outstanding commitment.
2. Major: Small positive assignments could omit most weights. Fixed in ab0ebd71 with artifact and layer coverage.
3. Major: A broad interval could admit a dominated winner. Fixed in ab0ebd71 by eliminating dominated intervals first.
4. Major: Missing safety observations. Fixed in ab0ebd71 with host thermal and pressure requirements.

Questions:
- How is extra transport rejected? Verified: ab0ebd71 requires an explicit non-transport setup category.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: ab0ebd71f42b26f8e2fdf93ac877b5ddead1b05e
Date: 2026-12-14
Verdict: revise

1. Major: Incorrect local label could bypass group policy. Fixed in 4e6c7281 with exact worker and layer constraints.
2. Major: Different rate coverage could reverse the winner. Fixed in 4e6c7281 with per-profile precedence and a reversal fixture.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 4e6c72817e51a0c3eb7479b9137413f8743a5d2c
Date: 2026-12-14
Verdict: revise

1. Major: A worker could omit host workspace. Fixed in 4a39aeac with individual runtime budgets and an exact-fit control.

Kind: spec
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 4a39aeac6515a0de06a8964582c678a11ca10b2d
Date: 2026-12-14
Verdict: approve-with-changes

1. Minor: Pin the elapsed-sample threshold and even median. Fixed in 69952961 with explicit boundary cases.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: c3d1d122b51aaa421c062d40a0cf27c4edd709e1
Date: 2026-12-14
Verdict: revise

1. Major: Stable host aliases could double-count capacity. Fixed in fa4f43d0 with canonical IDs.
2. Major: Unattributed sibling holds could pass. Fixed in fa4f43d0 with whole-host device validation.
3. Major: One path could represent conflicting artifacts. Fixed in fa4f43d0 with digest reconciliation.
4. Minor: Engine observation order changed refusal reasons. Fixed in fa4f43d0 with deterministic conflict precedence.
5. Minor: Acceptance omissions. Fixed in fa4f43d0 with ledger, occupied port, byte budget and measured setup regressions.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: c3d1d122b51aaa421c062d40a0cf27c4edd709e1
Date: 2026-12-14
Verdict: revise

1. Major: Host aliases could double-count a worker. Fixed in fa4f43d0 with canonical IDs and a regression.
2. Major: Effective clock preceded blocking input. Fixed in fa4f43d0 by dating the decoded observation.
3. Major: Device identity and sibling holds were incomplete. Fixed in fa4f43d0 by validating every supplied device.
4. Minor: Absent evidence could appear contradictory. Fixed in fa4f43d0 with explicit missing-fact outcomes.
5. Minor: Engine order changed rejection classification. Fixed in fa4f43d0 by resolving digest conflicts first.
6. Minor: Insufficient test sensitivity. Fixed in fa4f43d0 with protocol, freshness, port, byte coverage and timing thresholds.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: bb7db16a59fbcf4457326c17a98d8869ae720cc1
Date: 2026-12-14
Verdict: revise

1. Major: Unified CPU placement ignored conflicting device holds. Fixed in 65905444 by validating every shared pool.
2. Major: Aliased engine paths bypassed conflict detection. Fixed in 65905444 with canonical observed paths.
3. Major: Missing layer counts became zero. Fixed in 65905444 with presence checks and null and omission regressions.
4. Minor: Timing gaps. Fixed in 65905444 with path-only changes, six permutations and exact concurrent reversal cases.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: bb7db16a59fbcf4457326c17a98d8869ae720cc1
Date: 2026-12-14
Verdict: revise

1. Major: CPU mode ignored a contradictory shared pool. Fixed in 65905444 with an idle-independent check.
2. Major: A host-bound device fingerprint was repeated across hosts. Fixed in 65905444 with cross-host ownership checks.
3. Major: Alternate spellings could obscure file conflicts. Fixed in 65905444 with canonical observed paths.
4. Minor: Concurrent reversal and permutation coverage was incomplete. Fixed in 65905444 with the specified rates and all six orders.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: f0c5e71f0db4c59abcbeead84ca63a76a5aaa88a
Date: 2026-12-14
Verdict: revise

1. Major: Standard CPU placement ignored conflicting unified accelerators. Fixed in 613ea19a with topology checks.
2. Minor: Missing route attributes became mismatches. Fixed in 613ea19a with unknown classification.
3. Minor: Filesystem root could stand in for files. Fixed in 613ea19a with absolute file checks.
4. Minor: Invalid RFC3339 offsets normalized. Fixed in 613ea19a before classification.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: f0c5e71f0db4c59abcbeead84ca63a76a5aaa88a
Date: 2026-12-14
Verdict: revise

1. Major: An observed file path could be an ancestor of another file or the root. Fixed in 613ea19a with component checks.
2. Minor: Missing route attributes became conflicts. Fixed in 613ea19a with explicit unknown outcomes.
3. Minor: Numeric clock offsets could be invalid. Fixed in 613ea19a with strict parsing.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: c01172610037bf3e97457f948bdd0c269ced47fc
Date: 2026-12-14
Verdict: revise

1. Major: An exact rate tie selected the split after intermediate rounding. Fixed in 2c57b554 using rational intermediate arithmetic and a single rounding step.
2. Minor: Distinct malformed paths could decode to the same replacement character. Fixed in 2c57b554 by rejecting invalid Unicode before decoding.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: c01172610037bf3e97457f948bdd0c269ced47fc
Date: 2026-12-14
Verdict: revise

1. Major: Mathematically equal rates differed by one floating-point step. Fixed in 2c57b554 and tested with and without measured setup, both candidate orders and a narrow genuine win.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: b3ef411af1b3cdc48811b3572bdb6d0b81903c33
Date: 2026-12-14
Verdict: approve-with-changes

1. Minor: An empty route list was omitted on output and broke replay identity. Fixed in 51939f3b with an explicit hops field and a round-trip test.
2. Minor: Valid JSON escapes failed in RFC3339 fields. Fixed in 51939f3b by decoding timestamp strings before strict parsing.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: b3ef411af1b3cdc48811b3572bdb6d0b81903c33
Date: 2026-12-14
Verdict: approve-with-changes

1. Minor: Even medians of subnormal samples underflowed. Fixed in 57e3adc5 with tests at both limits of the finite range.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 57e3adc5de3943516248f4272b2888b3101c5f16
Date: 2026-12-14
Verdict: approve

Note: No findings or questions. The second reviewer verified the median repair with the original reproducer and focused race tests.

Kind: diff
Reviewer: fresh-context subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 51939f3b2d5e2864c100775f5fff098fc5d59d7c
Date: 2026-12-14
Verdict: approve

Note: No findings or questions. Verified byte-identical profile replay and escaped timestamps, rejection of invalid offsets, focused race tests and repository checks.

Kind: diff
Reviewer: fresh-context subagent (independent second review)
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 51939f3b2d5e2864c100775f5fff098fc5d59d7c
Date: 2026-12-14
Verdict: approve

Note: No findings or questions. Verified empty and null hop replay, strict input checks, finite medians and focused race tests.

Kind: spec
Reviewer: compspec
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 5b822e610353a32f21f33431f45c68399ff1fe8d
Date: 2026-12-20
Verdict: approve-with-changes

1. [minor] Require delayed input regression coverage. Fixed in 72304a7 and tested in 3a5ef19.

Kind: diff
Reviewer: compare_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 937ef09bef9232d1789f5a3f30727302a3dc9943
Date: 2026-12-20
Verdict: approve

Note: Checked delayed reads, replay, live evidence limits, gateway handling and timing profiles. Focused tests passed.

Kind: diff
Reviewer: compare_second
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: 937ef09bef9232d1789f5a3f30727302a3dc9943
Date: 2026-12-20
Verdict: approve-with-changes

1. Minor: Pressure readings can round across the eligibility cutoff. Fixed in c2e435b with boundary decoding tests.

Kind: diff
Reviewer: compare_second
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: c2e435b4239f719385c87dcc3da5b86ddab8b163
Date: 2026-12-20
Verdict: approve

Note: Verified pressure cutoffs and malformed readings using a built CLI, including negative underflow and values barely above 70.

Kind: diff
Reviewer: compare_review
Model: OpenAI GPT
Base: 3cb77f6175ea1b4c3bba68b615e9b8ed3f8080ef
Head: c2e435b4239f719385c87dcc3da5b86ddab8b163
Date: 2026-12-20
Verdict: approve

Note: Rechecked the pressure decoding delta in isolation and ran the comparison tests.
