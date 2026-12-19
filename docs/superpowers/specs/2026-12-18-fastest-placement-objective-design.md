# Fastest placement objective

Date 2026-12-18. Base d7c169cb. Specifies the `fastest` ranking objective from the placement selection contract. `local` and `preserve` stay later, each as its own spec.

## Problem

`ParseObjective` accepts an empty string, `capacity`, `spread`, and `headroom`. Any other string, including `fastest`, returns `unknown placement objective %q (want capacity, spread, or headroom)` (`internal/placement/ranker.go`). `ResolveObjective` maps an unknown value back to default capacity. The contract's `fastest` row is still unimplemented.

The contract says `fastest` ranks by predicted completion time, in seconds. With a fresh empirical observation for the exact scope, use observed wall time. With capability probes but no observation, use a modeled estimate. With neither, fall back to `capacity` and say so. The fact plane does not hold memory bandwidth, storage read throughput, or tokens per second. None of those is derivable from `Resources` or `GPUInfo`.

What the tree has today is a different use of the same observation. `empiricalObservation` loads a fresh exact-scope `ExecutionObservation`, and the capacity tie-break prefers a successful run, then lower observed RSS, then lower observed VRAM, then lower `WallTimeMS`, then a higher sample count (`compareObservationPreference` in `internal/placement/empirical.go`). That comparator runs only after allocatable RAM ties. It is not a completion-time ranking, and RSS and VRAM are not completion time.

There is no probe producer. `internal/capability` on `d7c169cb` is the evidence journal for `axis capability`. It records pass, fail, and inconclusive trust levels. It is not a completion-time store, and nothing in AXIS reads a level to allow or refuse an action (`internal/capability/doc.go`). `cmd/axis/probe.go` is absent at that commit, and no Go file there contains `capabilities.json`. The only `capabilities.json` mentions are in `docs/decisions/capability-probe-contract.md`. A modeled estimate from probes cannot be computed in this tree. Do not wire `fastest` to those trust levels.

The capability probe contract says that absent, stale, or unstable records make `fastest` degrade to `headroom`, and that `headroom` remains the default. That cites rule P6. P6 says a degradation is stated. It does not name `headroom`. Acceptance S4 of the placement contract says a cluster with no probes degrades to `capacity` and states that. In this tree the default objective is `capacity`, and `headroom` is the live `post_placement_ram` objective. This spec follows S4.

## Non-goals

`local` and `preserve` stay unimplemented. Workload taxonomy does not grow, and this slice does not change the fields of an observation scope or which workload classes extract a model name. Tasks of one matched class still share a scope: two different `go-build` tasks on one node are one history. The `axis observations` table gains no new column; its JSON output encodes the record, so it gains `last_wall_time_ms`. The model-fit filter stays unimplemented. `spread`, `headroom`, and default `capacity` stay on their current comparison steps. `Headroom()` and `PlacementCandidateExplanation.HeadroomMB` keep their pressure-adjusted meaning.

No `axis probe` command, no `capabilities.json` store, and no reader of one. No modeled completion time. No estimate from `Resources`, `GPUInfo`, RAM, GPU score, resident-model locality, warmth, or reservation share. No automatic, scheduled, or placement-triggered probe. No hardware-specification table.

The section 5 introduction of `docs/decisions/placement-selection-contract.md` still says the first implementation exposes only `capacity`, and that `PlacementObjective` belongs on the placement request rather than on `TaskRequirements`. Both sentences are stale. Leave them.

No new command, flag, MCP tool, or HTTP route. Command count and MCP tool count stay as they are. `axis task context`, the TUI placement modal, A2A observe, and execution prepare gain no new inputs. No install, no version bump, no write to `ai.yaml` or `nodes.yaml`, and no Gitea push.

## Design

### Acceptance

Add `PlacementObjectiveFastest = "fastest"`. `ParseObjective` accepts it after the same trim and lowercasing it already applies to `headroom`. The unknown-objective error becomes `unknown placement objective %q (want capacity, spread, headroom, or fastest)`. `local` and `preserve` still fail that error. `ResolveObjective` returns fastest with source `explicit`. An unknown value still falls back to capacity inside `ResolveObjective`. An empty objective still resolves to default capacity.

### Usable completion time

A usable completion time is the ledger's `LastWallTimeMS` for the exact scope, and only that.

The scope is `ObservationScopeForRequirements(node, reqs, "")`, the same call `empiricalObservation` makes, and the lookup is `empiricalObservation`, so a record older than `ObservationStaleAfter` (7 days, `ObservationIsFresh`) is absent. Three rules make that record a completion time:

1. **The recorder uses the lookup's scope.** Today `recordExecutionOutcome` (`internal/execution/guarded.go`) passes the selected tool into the scope and the lookup passes none. They agree when one tool is required. `go-build` requires `go` and `git`, so its runs are stored under tool `go` and looked up under an empty tool, and no amount of history is ever found. A script run has a second cause: `prepareRequirements` replaces the inferred tools with the script's own list, so `inspect repo` is prepared with `git` and `jq` while `axis task place` infers only `git`. A caller can do the same on the lookup side: `axis_place` appends `required_tools` and the GPU backends after inference, so the lookup asks for a scope no run is stored under. Therefore `placement.InferRequirements` computes the scope once from the description and carries it on the requirements as `TaskRequirements.ObservationScope` (not serialized). `ObservationScopeForRequirements` and the observed-RSS exclusion add the node to that scope; requirements built without inference still derive it from their fields. The recorder and every lookup use it, so added constraints filter nodes without changing which history belongs to the task. The `selectedTool` parameter goes away. A key changes only where the recorder and the lookup disagreed, so no record that a placement of its description finds today is lost; records under a changed key stay in the file, unmigrated. Newly matched records also reach the default objective's empirical tie-break and observed-RSS exclusion, which were meant to read them, so a `go-build` placement under `capacity` can move to another node or find no fit after this change.
2. **The time is one successful run, not the average.** `WallTimeMS` averages every run, failures included, so a node with nine 10 ms failures and one 60 s success reports about 6 s. `ExecutionObservation` gains `LastWallTimeMS` (`json:"last_wall_time_ms,omitempty"`, with the matching `yaml` tag its neighbours carry): the wall time of the most recent guarded run. `recordExecutionOutcome` sets it on success and on failure, and `mergeObservation` always takes the newer sample's value, including zero. It counts only when `LastSuccess` is true, so it is then the time of that successful run, and `ObservedAt` is that run's own time. `axis model start` records how long a server took to start, not how long a task took, so it leaves the field zero, and such a record is not a completion time. A record written before this field is missing until the next guarded run. `WallTimeMS` keeps its meaning for its existing readers.
3. **The workload is classified.** A description that matches no class shares one scope per node with every other unmatched description, so its history belongs to unrelated tasks. When `reqs.Workload.Class` is empty or `unknown`, no feasible node has a usable completion time.

The stored milliseconds are used as they are. Sample count, RSS, and VRAM are not part of the order.

The ranking metric name is `predicted_completion_time`, unit `s`, provenance `empirical`. Its value is `float64(LastWallTimeMS) / 1000`. Lower wins. The sort key is the integer `LastWallTimeMS`, not the float, so a one-millisecond gap cannot collapse. `FormatRankingMetricValue` prints unit `s` with three fractional digits (`1.500s`). Other units keep today's `%.0f` rendering, so capacity and headroom text stay whole MB. The agent `axis_place` summary (`internal/agent/summarize.go`) formats metrics with its own `%.0f`, which would print 0.1 s and 0.2 s both as `0s`, so it calls `FormatRankingMetricValue` instead. That also gives its spread values their fractional digits.

### When the time order is total

The time order is total when every feasible node has a usable completion time. This slice does not change `empiricalObservedRAMExclusionReason`. A fresh exact-scope observation whose `ObservedRSSMB` is greater than allocatable RAM still excludes that node, and the excluded node is outside the feasible set. A missing wall time does not exclude a node.

`rankComparisonSteps` for that case returns one step, `RankingCriterionPredictedCompletionTime` (`predicted_completion_time`), with `render: nil`, the same shape as the headroom headline. The existing terminal sort, node name ascending, stays outside that step list. When times differ, `decisive_by` is `predicted_completion_time` and `TieBreak` is nil. When they tie, the existing node-name path reports the two names. Capacity's later keys do not run. A slower node with more RAM, a GPU, a resident model, or a lower reservation share loses.

`rankingMetricFor`, each `ExplainPlacement` candidate's `Metric`, the runner-up line in `buildSuccessDecision`, and every `ranked_candidates[].ranking_metric` from `simulateWorkloadPlanTool` (`internal/mcp/server.go`, the loop that calls `ObjectiveMetric` after `RankCandidates`) use that completion-time metric, for the winner, the runner-up, and each ranked candidate. `ObjectiveMetric` does not take cluster state and must not grow a silent branch that returns capacity for `fastest`. The completion-time metric is a separate helper that takes the usable observation. On the degraded path the same call sites use the capacity metric, including each simulate candidate.

On a non-degraded fastest decision, omit the capacity-era prose that says a tie-break favored the winner: `empirical history favored`, `resident model locality favored`, and `lower cluster reservation share favored`. Those comparators are not the sort. Keep the objective line, the metric line, the decisive-criterion line, the runner-up metric line, and the diagnostic suitability line.

### When the time order is not total

If any feasible node lacks a usable completion time, the whole feasible set ranks by the capacity comparison steps, including that objective's later keys and the node-name terminal sort. The outcome matches `capacity` for the same feasible set. Missing times are not sent to the end of the list, and nodes that do have a time are not ranked by it while others are ranked by RAM. The two units do not share a sort.

The requested objective stays `fastest` and the source stays `explicit`, so the operator can see what was asked. `PlacementRanking` gains two omitempty fields:

- `DegradedTo PlacementObjective` (`json:"degraded_to,omitempty"`)
- `Degradation string` (`json:"degradation,omitempty"`)

On this path `DegradedTo` is `capacity`. `Degradation` is `missing fresh successful completion time for <names>`, where `<names>` is the feasible nodes that lack a usable time, sorted by node name ascending, joined with a comma and a space. For an unclassified workload `Degradation` is instead `workload is unclassified, so recorded times may belong to other tasks`, because running the task again would not help. The metric is the capacity metric (`allocatable_ram`, MB, derived), for the winner, the runner-up, and every eligible explanation row. `decisive_by` follows the capacity steps. A single feasible node still reports `only_candidate`. It still sets `DegradedTo` and `Degradation` when that node lacks a usable time, and it still uses the completion-time metric when the node has one.

`buildSuccessDecision` adds one reasoning line, immediately after the objective line: `fastest degraded to capacity: <Degradation>`. The capacity-era favored sentences stay on this path, because the sort is the capacity sort. Decisions for `capacity`, `spread`, and `headroom` leave both new fields empty.

`axis task place` text prints every reasoning line, so that sentence is visible there. Two other text printers do not print reasoning unless it has a `warning:` prefix, or they print objective and metric without the degradation fields. On a degraded decision both must show the degradation:

- `printPlacementExplanationText` (`cmd/axis/placement.go`) adds `degraded_to=<objective> (<Degradation>)` to the Ranked-by line when `DegradedTo` is set.
- `printExecutionRanking` (`cmd/axis/task.go`) adds the same clause to its Ranking line when `DegradedTo` is set.

JSON already carries the struct. This is not a new input on task context, the TUI, or execution prepare.

The degradation decision is one function of the feasible rank keys, used by the sort, by `decisiveComparison`, and by `ExplainPlacement`. `rankComparisonSteps` today sees only the requirements. It has to see this decision too, or the reported criterion can drift from the sort.

### Operator inputs

No new flag. `--objective fastest` reaches the existing `ParseObjective` call. The help text on these surfaces changes from `capacity (default), spread, or headroom` to `capacity (default), spread, headroom, or fastest`:

- `axis task place` and `axis placement explain` (`cmd/axis/task.go`, `cmd/axis/placement.go`)
- Agent tool `axis_place`, both the prose description and the objective property (`internal/agent/tools.go`)
- MCP `placement_decision` and `simulate_workload_plan` (`internal/mcp/server.go`)

HTTP `/v2/placement/dry-run` and `/v2/batch/place` already pass the objective string through `ParseObjective`. They grow no new field. A whitespace task objective keeps today's batch rule.

`TestNoCompactionThrashAtSmallBudget` expects exactly one summarizer call. If the `axis_place` description growth changes that count, shorten the added words or retune the test in the same change.

### Docs in the same implementation change

Update the placement paragraph in `AGENTS.md` so it names `fastest`: a fresh successful exact-scope wall time, in seconds, lower wins, then node name; otherwise the capacity order, with the degradation stated. Command count and MCP tool count stay as they are.

In `docs/authority-observations.md`, state the `fastest` exception to observations being only a tie-breaker, and the `LastWallTimeMS` merge rule.

In `docs/current-state.md`, add `fastest` to the `axis task place` and `axis placement explain` objective lists, to the `internal/placement` maturity row, and to the RAM-sharing bullet that lists `spread` and `headroom`. The same file says that guarded runs are recorded under the scope placement looks up, that multi-tool classes such as `go-build` therefore now reach the capacity tie-break and the observed-RSS exclusion, and that a completion time is the last guarded run of the same workload class. Item 4 says the empirical tier of `fastest` is live, the probe estimate is not, and `local` and `preserve` remain before workload taxonomy.

In the placement contract, change two `fastest` sentences and leave the section 5 introduction. The introduction is the pair that says the first implementation exposes only `capacity`, and that `PlacementObjective` belongs on the placement request rather than on `TaskRequirements`. The other paragraph, `fastest` degrades explicitly, currently says that capability probes with no observation use a modeled estimate. Change that paragraph so a missing fresh successful exact-scope wall time on any feasible node degrades the whole set to `capacity` and says so, and that the probed estimate is not implemented. Change the objective-table note to the same rule. S4 already matches this degradation.

In the capability probe contract, replace the §8 sentence that degrades `fastest` to `headroom` and the §11 sentence that calls `headroom` the default. The degradation target is `capacity`, per S4, and the default objective is `capacity`. Add one sentence that the 2026-07-25 text named `headroom`. Leave C9 and the §8 sentence that an unprobed node is reported as unprobed. This slice has no probe record, so it does not say `unprobed`. Its degradation string names missing completion times. The unprobed report arrives with the probe producer. Do not implement probes in this change.

## Alternatives

Ranking nodes that have a wall time ahead of nodes that lack one treats a missing observation as slow. The capability contract forbids penalizing an unprobed node, and a missing observation is the same situation while no probe store exists. A two-key sort, seconds for some nodes and MB for others, is not one ranking metric.

Degrading to `headroom` follows the capability contract's §8 wording and contradicts S4. It also answers a residual-RAM question. `headroom` is already an explicit objective. This slice does not reopen it.

Shipping `axis probe` and a modeled estimate in this spec would add a command and a state file, and would have to invent the arithmetic before any probe record exists. The placement contract forbids presenting an estimate the data cannot support. The probe command stays on the capability probe contract until an operator-invoked producer exists.

Passing the selected tool into the lookup as well would also make the scopes agree, but the tool is chosen per node after ranking, so the lookup would have to predict it. An average over successes only would smooth noise, at the cost of a second counter and of old runs weighing as much as recent ones; the last run is one field, and its age is the record's own `ObservedAt`. Excluding the unmatched class at recording time would also take its history from the capacity tie-break and the observed-RSS exclusion.

Reusing `compareObservationPreference` would let RSS and VRAM outrank wall time. The contract's metric is completion time.

## Research

The rule is the placement selection contract, sections 5, 7, and 8, plus acceptance S4: `fastest` is predicted completion time in seconds, probes are operator-invoked and are not derivable from `Resources` or `GPUInfo`, and no probes means `capacity` with the degradation stated ([placement-selection-contract.md](../../decisions/placement-selection-contract.md)). The capability probe contract rejects a hardware table and a synthetic benchmark, measures only a model and backend already present, and records the honest limit that those timings do not predict builds or I/O ([capability-probe-contract.md](../../decisions/capability-probe-contract.md)). Its §8 `headroom` fallback mis-cites P6. P6, in the placement contract's rendering table, requires the degradation to be stated and names no objective.

`empiricalObservation` and `ObservationScopeForRequirements` are in `internal/placement/empirical.go`. `ObservationStaleAfter` is 7 days and `ObservationIsFresh` compares `ObservedAt` to that window (`internal/state/observations.go`). `WallTimeMS` is the weighted average written by `internal/state/observations.go`. `rankComparisonSteps` selects capacity, spread, or headroom and does not take the candidate set (`internal/placement/ranker.go`). `FormatRankingMetricValue` prints non-stddev metrics with `%.0f` (`internal/placement/selector.go`), which would round distinct sub-second gaps to the same whole number.

Checked on `d7c169cb`: `git cat-file -e` finds `internal/capability` and does not find `cmd/axis/probe.go` (exit 128). `git grep capabilities.json` over `*.go` at that commit prints nothing. `git log origin/main -- docs/superpowers/specs/*fastest*` and `git log --all --diff-filter=A -- docs/superpowers/specs/*fastest*` printed no path. That is this clone's history for that path, not a search of uncommitted notes outside the repository.

No throughput change is claimed. The sort stays one comparison pipeline over the feasible set. The test below is the measurement: the node with the lower wall time wins while holding less allocatable RAM.

## Tests

Use `./hack/hermetic-go-test.sh` on the packages touched. Cover at least:

- `ParseObjective` accepts `fastest`, `FASTEST`, and a padded `fastest`. `local` and `preserve` still fail, and the error lists `capacity, spread, headroom, or fastest`. An empty objective still resolves to default capacity. `spread` and `headroom` still resolve as they do now.
- Two feasible nodes, same request, both with a fresh successful exact-scope observation. The lower `LastWallTimeMS` wins even though that node has less allocatable RAM and no GPU. `DegradedTo` and `Degradation` are empty. The metric name is `predicted_completion_time`, the unit is `s`, the provenance is `empirical`, and the value is the milliseconds divided by 1000. `decisive_by` is `predicted_completion_time`. The runner-up line uses the same metric. The rendered value for 1500 ms is `1.500s`.
- Equal wall times select the earlier node name, including when the later name has the GPU. `TieBreak` is the node-name tie-break.
- One feasible node lacks a usable time and has more allocatable RAM. The other has a usable time and less RAM. The winner is the larger-RAM node, the same node `capacity` selects. A sort that preferred nodes with a wall time would select the other node, and this test fails on that sort. `DegradedTo` is `capacity`. `Degradation` names only the node that lacks the time. The winner, the runner-up, and every eligible explanation metric are `allocatable_ram`. The reasoning contains `fastest degraded to capacity:`.
- Through `recordExecutionOutcome`, not a hand-built scope: record one successful `go-build` run on each of two nodes, then rank with `fastest`. The faster node wins with no degradation. This fails while the recorder passes the selected tool.
- Through `prepareRequirements` in script mode and then `recordExecutionOutcome`: a `git` script run for `inspect repo` is found by the lookup for that description. This fails if the recorder uses the script's tool list.
- `axis_place` with `fastest` and a recorded time on each node selects the faster node with no degradation when the call also passes an already inferred tool, an extra tool, or `require_gpu`.
- Default objective, through `recordExecutionOutcome`: a `go-build` run whose observed RSS exceeds the larger node's allocatable RAM excludes that node, and with equal RAM the node with a recorded success wins the empirical tie-break.
- Through `recordExecutionOutcome`: one node has nine 10 ms failures and then a 60 s success, the other has one 10 s success. The second node wins, and the first reports `60.000s`.
- A failure after a success makes the node missing. A later `axis model start` sample for the same scope also makes it missing.
- `class` `unknown` and an empty class degrade with the unclassified reason even when every feasible node has a fresh successful record in that scope.
- A state file without `last_wall_time_ms` loads, and its records are missing for `fastest`, with the `missing fresh successful completion time` reason, while the capacity tie-break still reads them.
- A fresh observation with `LastSuccess` false, a fresh observation with `LastWallTimeMS` of 0, and an observation older than 7 days are each missing. A set where every feasible node is missing degrades, and the reason lists every feasible name in ascending order.
- One feasible node with a usable time reports `only_candidate` and the completion-time metric, with no degradation. One feasible node without a usable time reports `only_candidate`, the capacity metric, and the degradation.
- A non-degraded fastest decision does not contain `empirical history favored`, `resident model locality favored`, or `lower cluster reservation share favored`.
- An ineligible node's observation does not count. The feasible set is what the degradation decision sees.
- `capacity`, `spread`, and `headroom` decisions still leave `degraded_to` and `degradation` empty, and the existing spread and headroom tests still pass.
- The objective help strings listed above contain `fastest`. `TestNoCompactionThrashAtSmallBudget` still sees exactly one summarizer call.
- With `fastest` and a usable time on every feasible node, each `simulate_workload_plan` `ranked_candidates[].ranking_metric` name equals the decision metric name, `predicted_completion_time`. With one feasible node missing a time, those candidate metrics and the decision metric are `allocatable_ram`.
- Degraded `axis placement explain` text contains `degraded_to=capacity` and the degradation sentence. `printExecutionRanking` text contains the same clause. A non-degraded decision prints neither.

## Review

Kind: spec
Reviewer: fresh-context subagent (01a28c17-69b4-7d91-9bed-ae5cfaff8655)
Model: xAI Grok
Base: d7c169cb78488063b25256e0a8a011322cc7b513
Head: 046941dca9329b42846d74d913749a20a43e6c5e
Date: 2026-12-18
Verdict: approve-with-changes

1. Major: simulate_workload_plan still calls ObjectiveMetric, so a fastest candidate metric stays allocatable_ram, and the explain text printer drops reasoning that lacks a warning prefix, so a degradation is invisible there. Point the simulate loop at the same helper and print degraded_to on the Ranked-by line and in printExecutionRanking. Fixed in 6dd07be102a02b1b90f28ea61ba4e02e82a51d05.
2. Minor: the spec said an observation does not exclude a node. empiricalObservedRAMExclusionReason still drops a node whose fresh ObservedRSSMB exceeds allocatable RAM. This slice leaves that filter in place, and a missing wall time still does not exclude. Fixed in 6dd07be102a02b1b90f28ea61ba4e02e82a51d05.
3. Minor: the research line said this tree has no capability package. internal/capability is the axis capability evidence journal, not a completion-time store. cmd/axis/probe.go is absent and no Go file reads capabilities.json. Fixed in 6dd07be102a02b1b90f28ea61ba4e02e82a51d05.
4. Minor: the objective-table edit left the paragraph that still requires a modeled estimate when probes exist and no observation does. Change that paragraph in the same doc edit. The section 5 introduction stays. Fixed in 6dd07be102a02b1b90f28ea61ba4e02e82a51d05.

Questions:
- Capability-probe contract C9 still wants an unprobed node reported as unprobed. verified: the corrected spec leaves that sentence for the probe producer and names missing exact-scope observations instead.

Note: Cross-family review was not run. agy usage at 2026-12-19T02:17:24Z reported Claude and GPT weekly remaining 0, reset 2026-12-19T18:34:39Z, and Gemini weekly remaining under 1 percent, level critical. This block is fresh Grok session 01a28c17-69b4-7d91-9bed-ae5cfaff8655, the authoring family.

Kind: spec
Reviewer: fresh-context Claude subagent
Model: Anthropic Claude (same family as the author of this amendment)
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: 38928dace3a15f10e072222fa2ad59a5b30b6d46
Date: 2026-12-19
Verdict: approve-with-changes

1. Major: an empty selected tool fixes `go-build` but loses script-mode `git` and `docker` history that placement finds today, because `prepareRequirements` replaces the inferred tools. fixed in 9221be50 (the recorder infers the scope from the description; a script-mode test is required).
2. Minor: the degradation sentence said an observation was missing when only its completion time was. fixed in 9221be50 (it names the completion time).
3. Minor: the effect on the default objective had no test and no docs entry. fixed in 9221be50 (both required).

Questions:
- Is one last run per class a good enough prediction? open: it needs same-class variance over real recorded runs, which is operator state. The non-goals and docs say the time is the last run of the class.
- Is the new `last_wall_time_ms` key in `axis observations list --format json` intended? verified: yes, the non-goals now say so.
- Does any surface emit these records as YAML? verified: `cmd/axis/main.go` marshals output with `yaml.Marshal`, so the field carries a `yaml` tag.

Kind: diff
Reviewer: fresh-context Claude subagent
Model: Anthropic Claude
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: ce5d1c3b3cbe5d2621400f118d2300546cc540c9
Date: 2026-12-19
Verdict: approve-with-changes

1. Major: multi-tool runs such as `go-build` are recorded under the selected tool and looked up without one, so `fastest` always degrades for them. fixed in a9eebe5d (the recorder infers the scope from the description; `TestRecordedMultiToolRunsRankFastest`).
2. Major: `WallTimeMS` averages failed runs, so a node that fails fast can win. fixed in a9eebe5d (`LastWallTimeMS`; `TestFailedRunsDoNotCountAsCompletionTime`).
3. Major: unmatched descriptions share the `unknown` scope, so unrelated tasks' times are ranked. fixed in a9eebe5d (`TestFastestUnclassifiedWorkloadDegrades`).

Questions:
- Is a class-wide time useful? open: it needs same-class variance over real recorded runs, which is operator state.
- Can `axis model start` timings mix with guarded llama-server task times? verified: they share a scope, but a start leaves `LastWallTimeMS` at zero, so it is never ranked as a completion time (asserted in `cmd/axis/model_observation_test.go`).

Kind: diff
Reviewer: fresh-context headless Grok session
Model: xAI Grok
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: ce5d1c3b3cbe5d2621400f118d2300546cc540c9
Date: 2026-12-19
Verdict: revise

1. Major: `fastest` ignores `go-build` wall times that execution just recorded. fixed in a9eebe5d.
2. Minor: the placement contract's degradation paragraph said observation instead of usable wall time. fixed in a9eebe5d.

Questions:
- Does a full guarded `go-build` run store the key the probe assumed? open: no full `RunGuarded` `go-build` was run. `TestRecordedMultiToolRunsRankFastest` covers the real recorder with the tool placement selects.
- Does the llama-server scope of `axis model start` match the lookup? verified: by reading. The profile requires only `llama-server`, so the lookup infers that tool and the `llama.cpp` backend.

Kind: diff
Reviewer: second fresh-context Claude subagent
Model: Anthropic Claude
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: a9eebe5de68bb4d055ce6ecd8ea55efdcab70712
Date: 2026-12-19
Verdict: approve-with-changes

1. Major: `axis_place` with `required_tools` or `require_gpu` looked up a scope no run is stored under, so `fastest` reported recorded times as missing. fixed in 3c7e12f6 (the inferred scope is carried on the requirements; `TestPlaceFastestKeepsHistoryWithAddedConstraints`).
2. Minor: `docs/authority-observations.md` called observations only a tie-breaker and omitted the `LastWallTimeMS` merge rule. fixed in 3c7e12f6.

Questions:
- What failed in the reviewer's first `make coverage` run? open: the output was not kept and the rerun passed. `make ci-preflight`, which includes the coverage gate, passed on a9eebe5d.
- Is the last run of a class a good enough prediction? open: it needs same-class variance over real recorded runs, which is operator state.

Kind: diff
Reviewer: third fresh-context Claude subagent
Model: Anthropic Claude
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: 16a5091e8e62c4cdfb4b582f8bc42dc9d511a601
Date: 2026-12-19
Verdict: approve-with-changes

1. Minor: the observed-RSS exclusion replaced the carried scope's model name with one re-read from a description that `prefer_local` changes, so it could miss recorded history. fixed in b7c2c7c4 (`TestObservedRSSExclusionUsesTheInferredScope`).

Questions:
- Is the last run of a class a good enough prediction? open: it needs same-class variance over real recorded runs, which is operator state.
- Does SSH overhead in a remote run's wall time matter for sub-second tasks? open: it needs the same short task timed on real local and remote nodes.

Note: The reviewer ran a `go-build` and a script task through `RunGuarded` with stubbed shells, reloaded the state from disk, and confirmed that `fastest` ranked both without degradation. That settles the earlier question about a full guarded `go-build` run, for local runs.

Kind: diff
Reviewer: second fresh-context headless Grok session
Model: xAI Grok
Base: 8ccaa519089bb0d8d49b70cee88c33c2f1096528
Head: 16a5091e8e62c4cdfb4b582f8bc42dc9d511a601
Date: 2026-12-19
Verdict: approve

Questions:
- Does the last successful guarded run of a class predict the next? open: it needs same-class variance over real recorded runs, which is operator state.
- Do preflight, race, coverage and lint pass? verified: `make ci-preflight` passed on 16a5091e.

Note: The reviewer reported no findings.
