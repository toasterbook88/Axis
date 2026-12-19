# OS and architecture filters, and the headroom objective

Date 2026-12-18. Base af000a94. Implements the next two items of the placement selection contract: the OS and architecture feasibility filters, and the explicit `headroom` ranking objective.

## Problem

`TaskRequirements` has no OS or architecture field. `evaluateCandidate` never reads `NodeFacts.OS` or `NodeFacts.Arch`. A platform-specific task can be ranked onto a node whose collected OS differs. That is audit finding B4, and the contract's feasibility table already states the rule.

`ParseObjective` accepts only an empty string, `capacity`, and `spread`. The contract's `headroom` row is still unimplemented. The existing `Headroom()` helper is a capacity tie-break: it subtracts the minimum-free floor or a peak hint, then a cluster-pressure penalty. The contract's `headroom` objective is a different number, allocatable RAM remaining after this placement, and it must not reuse that helper.

## Non-goals

`fastest`, `local`, and `preserve` stay unimplemented. Workload classification does not infer OS or architecture from the task description. The model-fit filter stays unimplemented. Collectors keep storing the arch strings they store today. `Headroom()` and `PlacementCandidateExplanation.HeadroomMB` keep their current pressure-adjusted meaning. Empty OS, empty Arch, and an empty objective leave today's capacity outcomes unchanged. `spread` stays unchanged. `axis task context`, the TUI placement modal, A2A observe, and execution prepare gain no new inputs. No Gitea push, no taxonomy expansion, and no new command.

## Design

### Feasibility

Add `OS` and `Arch` strings to `TaskRequirements` (`json:"os,omitempty"`, `json:"arch,omitempty"`). `evaluateCandidate` checks them after the required-label block. A requirement that is empty after `strings.TrimSpace` does not filter. Comparison trims both the requirement and the node value and does not fold case. An empty node value excludes the node. A different non-empty value excludes it. Both checks run, and each failure appends its own reason:

- `os mismatch: need linux, have darwin`
- `os unobserved: need linux`
- `arch mismatch: need amd64, have arm64`
- `arch unobserved: need amd64`

The words `need` and `have` use the trimmed strings.

Collected OS already uses one vocabulary. Local facts store `runtime.GOOS`. Remote facts store `uname -s` lowercased. `linux` matches `linux` on both paths.

Collected arch does not. Local facts store `runtime.GOARCH` (`amd64`, `arm64`). Remote facts store raw `uname -m` (`x86_64`, `aarch64`, and on some hosts `arm64`). Exact equality would exclude a compatible node. For this filter only, these pairs are equal, in either direction:

- `amd64` and `x86_64`
- `arm64` and `aarch64`

Every other arch string is equal only to itself. `armv7l` does not match `arm64`. `AMD64` does not match `amd64` or `x86_64`. The node fact is not rewritten. A later collector change can store one spelling; the pairs stay so a snapshot collected before that change still matches.

### Headroom objective

Add `PlacementObjectiveHeadroom = "headroom"`. `ParseObjective` accepts it after the same trim and lowercasing it already applies to `spread`. The unknown-objective error becomes `unknown placement objective %q (want capacity, spread, or headroom)`. `ResolveObjective` returns headroom with source `explicit`. An unknown value still falls back to capacity inside `ResolveObjective`.

The ranking metric name is `post_placement_ram`, unit `MB`, provenance `derived`. Its value is `allocatableRAM(node) - ReservationMBForRequirements(reqs)`, ordinary int64 subtraction, with no clamp. Higher wins. `ReservationMBForRequirements` is the same for every node, so this order matches allocatable order. The difference from capacity is the headline number and the tie-break.

`rankComparisonSteps` for headroom returns one step, `RankingCriterionPostPlacementRAM` (`post_placement_ram`), with `render: nil`, the same shape as the capacity and spread headlines. The existing terminal sort, node name ascending, stays outside that step list. When residuals differ, `decisive_by` is `post_placement_ram` and `TieBreak` is nil. When they tie, the existing node-name path reports the two names. Capacity's later keys, including the pressure-adjusted `Headroom()`, do not run.

`rankingMetricFor`, each `ExplainPlacement` candidate's `Metric`, `simulate_workload_plan`'s per-candidate `ranking_metric`, and the runner-up line in `buildSuccessDecision` all use one helper so the displayed number is the sort key. Today that runner-up line calls `CapacityMetric` for every objective other than `spread` (`internal/placement/selector.go`). Under `headroom` it must read `post_placement_ram` for the runner-up as well as the winner. `placement_decision` already returns `SelectBestNode`'s ranking, so the corrected runner-up line is what that tool shows. `HeadroomMB` on the explanation stays the pressure-adjusted value.

### Operator inputs

One helper, `applyExplicitConstraints`, sets `Objective` and the trimmed OS and Arch on an inferred request. Empty after trim stores an empty string. These callers use it:

- `axis task place` and `axis placement explain`: new `--os` and `--arch` flags, default empty. `--objective` help lists `capacity` (default), `spread`, and `headroom`. Both commands already share `explainPlacementFromSnapshot`; extend that function so the flags reach the helper. `axis placement explain` calls it through `planTaskExplanation`, which must forward the new fields too.
- Agent tool `axis_place`: optional string fields `os` and `arch`, and the objective description lists headroom.
- MCP `placement_decision` and `simulate_workload_plan`: optional `os` and `arch` strings, and the objective description lists headroom. Tool count stays 27.
- HTTP `/v2/placement/dry-run` (GET and POST): query and JSON fields `os` and `arch`, beside the existing `objective`. A JSON value fills the field only when the query value is empty, matching objective.
- HTTP `/v2/batch/place`: request-level `os` and `arch`. A task-level value replaces the request value when it is non-empty after trim. A missing or whitespace-only task value keeps the request value. Objective stays on its current rule (`task.Objective == ""`, no trim). A whitespace task objective still drops the request objective after `ParseObjective`. This slice does not change that.

`InferRequirements` leaves both fields empty.

### Docs in the same implementation change

Update the placement paragraph in `AGENTS.md` so it names the OS and Arch filters and the `headroom` objective. Command count and MCP tool count stay as they are. In `docs/current-state.md`, record the same facts in item 4 and in the sentences that still say the explicit objective is only `spread`: the `axis task place` and `axis placement explain` command rows, the `internal/placement` maturity row, and the RAM-sharing bullet that names `allocatable_ram` and `spread`. `fastest`, `local`, and `preserve` remain. In the contract objective table, change the `headroom` note from a future policy to the live metric `post_placement_ram`, with the node-name tie-break. Add one sentence to the architecture-constraint row naming the two arch pairs.

## Alternatives

Exact arch equality is the contract's literal rule and was the first draft. It fails on this tree: a local `amd64` node and a remote `x86_64` node are the same class and would exclude each other. Normalizing `uname -m` inside the collectors would make new snapshots agree, and would also change every published arch string. This slice keeps collection stable and compares the two known pairs at the filter.

Reusing `Headroom()` as the objective would sort by the pressure-adjusted capacity tie-break and label it `headroom`. The contract's metric is the residual after placement. A second tie-break chain copied from capacity would make equal residuals pick the GPU node again, which makes the objective an alias of capacity whenever the reservation is constant.

Inferring OS from words in the description would close B4 for one phrasing and miss the next. The contract puts that inference with workload classification, which this slice leaves for later. Operators set the fields explicitly.

## Research

The rule is the placement selection contract, sections 4 and 5: OS and architecture are hard filters, and `headroom` ranks by allocatable RAM remaining after placement, in MB, separately from `capacity` ([placement-selection-contract.md](../../decisions/placement-selection-contract.md)). B4 records a platform-specific command placed on a node whose OS differed ([2026-07-25-truth-integrity-audit.md](../../evaluations/2026-07-25-truth-integrity-audit.md)).

Local collection stores `runtime.GOOS` and `runtime.GOARCH` (`internal/facts/local.go`). Remote collection stores lowercased `uname -s` and raw `uname -m` (`internal/facts/remote.go`, `internal/facts/remote_bundle.go`). Go's architecture names are documented at <https://go.dev/doc/install/source#environment>. `uname -m` reports the machine hardware name, <https://pubs.opengroup.org/onlinepubs/9699919799/utilities/uname.html>, which is `x86_64` or `aarch64` on the usual Linux hosts and `arm64` on the usual Darwin hosts.

No throughput change is claimed. The sort stays one comparison pipeline over the feasible set. The reservation is constant across nodes, so the residual order equals the allocatable order. The test below is the measurement: equal allocatable RAM, a GPU on one node, and `headroom` selecting the earlier node name.

## Tests

Use `./hack/hermetic-go-test.sh` on the packages touched. Cover at least:

- An empty OS and an empty Arch exclude nobody. A mismatch and an unobserved value produce the reason strings above. One node can carry both an OS reason and an arch reason. `ExplainPlacement` lists those nodes under `Excluded` with the reasons.
- `amd64` matches a node arch of `x86_64` and of `amd64`. `x86_64` matches `amd64`. `arm64` matches `aarch64`. `armv7l` does not match `arm64`. `Linux` does not match `linux`.
- `InferRequirements` on a description that mentions `darwin` and `arm64` leaves OS and Arch empty.
- On the existing tied-allocatable fixture (alpha and beta, equal allocatable RAM, CUDA GPU and preferred backend on beta), capacity still selects beta. `headroom` selects alpha. The metric name is `post_placement_ram`, the value is allocatable minus `ReservationMBForRequirements`, the unit is `MB`, provenance is `derived`, source is `explicit`, and `decisive_by` is `node_name`. The runner-up reasoning line names `post_placement_ram` and the residual, and it does not name `allocatable_ram`.
- Batch override: a whitespace task `os` keeps the request `os`, and a non-empty task `os` replaces it. A whitespace task `objective` still follows the existing objective rule.
- With unequal allocatable RAM, `headroom` selects the same node as capacity, the metric value is the residual, and `decisive_by` is `post_placement_ram`.
- `ParseObjective("Headroom")` returns headroom. `ParseObjective("preserve")` returns the updated error. An empty objective still resolves to default capacity.
- Under `headroom`, an eligible candidate's `Metric` equals the residual helper, and `HeadroomMB` still equals the pressure-adjusted helper.
- `applyExplicitConstraints` trims OS and Arch, and a whitespace-only value becomes empty.
- `spread` and default capacity tests already in `placement_test.go` still pass.

## Review

Kind: spec
Reviewer: fresh-context subagent
Model: xAI Grok
Base: af000a94ce578ace8157d8ed765e8b29f0c1a7c8
Head: 6f804168e04276c6c95d41995037f9769d359cd9
Date: 2026-12-18
Verdict: approve-with-changes

1. Major: the runner-up line still uses the capacity metric. buildSuccessDecision must use the same residual helper, and a test must see post_placement_ram on that line. Fixed in 41a0fc9d.
2. Minor: the batch OS override was described as the objective rule. Trim a task value and let a non-empty value replace the request; leave objective on its current empty-string check. Fixed in 41a0fc9d.
3. Minor: current-state command, package, and RAM-sharing sentences still name only spread. Update those rows in the same doc change. Fixed in 41a0fc9d.

Note: Cross-family review was not run. agy weekly quota for Claude and GPT was exhausted and Gemini was critical on 2026-12-18, so this block is a fresh Grok session of the authoring family. The dry-run route in the resolved spec is /v2/placement/dry-run, checked at internal/api/v2.go:32.

Kind: diff
Reviewer: fresh-context subagent (01a28b38-b9f7-77b2-a3d3-2eecfb9a429a)
Model: xAI Grok
Base: f4cce6f0ac93e7ccc7ec637f311c8b9b22825f08
Head: 4ba69874b250f6b51a90fce132f9057e2814a8bd
Date: 2026-12-18
Verdict: approve-with-changes

1. Important: the axis_place description and schema grew by 306 bytes, and TestNoCompactionThrashAtSmallBudget then saw 0 summarizer calls on a 9000-token budget because the protected tail stays over the usable 7875. Keep the schema and retune the characterization. Fixed in ea5e0123.

Note: Cross-family review was not run. agy weekly quota for Claude and GPT was exhausted and Gemini was critical on 2026-12-18. This block is fresh Grok session 01a28b38-b9f7-77b2-a3d3-2eecfb9a429a.

Kind: diff
Reviewer: fresh-context subagent (01a28b38-b9f7-77b2-a3d3-2efa9b2c2a52)
Model: xAI Grok
Base: f4cce6f0ac93e7ccc7ec637f311c8b9b22825f08
Head: 4ba69874b250f6b51a90fce132f9057e2814a8bd
Date: 2026-12-18
Verdict: approve-with-changes

1. Major: the longer axis_place schema makes shouldCompact stay false for all 20 rounds of TestNoCompactionThrashAtSmallBudget, so the hermetic agent tests fail. Raise that test's MaxTokens until one compaction fits and a second does not, and correct the 7310-token comment. Fixed in ea5e0123.
2. Minor: the contract consequences section still said a future headroom objective will rank by residual after the objective table called post_placement_ram live. State that headroom is the live ordering, higher wins, then node name. Fixed in ea5e0123.

Note: Cross-family review was not run. agy weekly quota for Claude and GPT was exhausted and Gemini was critical on 2026-12-18. This block is fresh Grok session 01a28b38-b9f7-77b2-a3d3-2efa9b2c2a52.
