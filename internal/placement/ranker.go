// Package placement is STABLE — deterministic filter, rank, and select for task placement.
// It is part of the stable operator path.
package placement

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
	"github.com/toasterbook88/axis/internal/workload"
)

// pressureRank maps pressure strings to sort-order integers.
// Lower value = better (less pressure).
func pressureRank(p string) int {
	switch strings.ToLower(p) {
	case "none":
		return 0
	case "low":
		return 1
	case "medium":
		return 2
	case "high":
		return 3
	default:
		return 4
	}
}

// FilterCandidates returns nodes that meet all task requirements.
// Rules (all must pass):
//   - Status must be complete
//   - If MinFreeRAMMB > 0, node must have resources with enough free RAM
//   - If RequiredTools are set, node must satisfy all of them
func FilterCandidates(reqs models.TaskRequirements, nodes []models.NodeFacts, st *state.ClusterState) []models.NodeFacts {
	var out []models.NodeFacts
	for _, eval := range evaluateCandidates(reqs, nodes, st) {
		if eval.Eligible() {
			out = append(out, eval.Node)
		}
	}
	return out
}

func isBlockingFailure(class models.FailureClass) bool {
	switch class {
	case models.FailureExecCrash, models.FailureThermal, models.FailureBattery, models.FailureBackendMisfit:
		return true
	}
	return false
}

const (
	RankingMetricAllocRAM                = "allocatable_ram"
	RankingMetricReservationSkew         = "reservation_skew"
	RankingMetricPostPlacementRAM        = "post_placement_ram"
	RankingMetricPredictedCompletionTime = "predicted_completion_time"
	RankingMetricUnitMB                  = "MB"
	RankingMetricUnitStddev              = "stddev"
	RankingMetricUnitSeconds             = "s"
)

func PostPlacementRAM(n models.NodeFacts, reqs models.TaskRequirements) int64 {
	return allocatableRAM(n) - ReservationMBForRequirements(reqs)
}

func PostPlacementMetric(n models.NodeFacts, reqs models.TaskRequirements) models.RankingMetric {
	return models.RankingMetric{
		Name:       RankingMetricPostPlacementRAM,
		Value:      float64(PostPlacementRAM(n, reqs)),
		Unit:       RankingMetricUnitMB,
		Provenance: models.MetricProvenanceDerived,
	}
}

// CompletionTimeMetric is the fastest-objective ranking metric for a usable
// observation: its recorded wall time, in seconds.
func CompletionTimeMetric(obs *models.ExecutionObservation) models.RankingMetric {
	return models.RankingMetric{
		Name:       RankingMetricPredictedCompletionTime,
		Value:      float64(usableWallTimeMS(obs)) / 1000,
		Unit:       RankingMetricUnitSeconds,
		Provenance: models.MetricProvenanceEmpirical,
	}
}

// ObjectiveMetric returns the metric of an objective that needs no cluster
// state. fastest does (CompletionTimeMetric), so it returns no metric here
// rather than passing capacity off as a completion time.
func ObjectiveMetric(obj models.PlacementObjective, n models.NodeFacts, nodes []models.NodeFacts, reqs models.TaskRequirements) models.RankingMetric {
	switch obj {
	case models.PlacementObjectiveSpread:
		return SpreadMetric(n, nodes, reqs)
	case models.PlacementObjectiveHeadroom:
		return PostPlacementMetric(n, reqs)
	case models.PlacementObjectiveFastest:
		return models.RankingMetric{}
	default:
		return CapacityMetric(n)
	}
}

func CapacityMetric(n models.NodeFacts) models.RankingMetric {
	return models.RankingMetric{
		Name:       RankingMetricAllocRAM,
		Value:      float64(allocatableRAM(n)),
		Unit:       RankingMetricUnitMB,
		Provenance: models.MetricProvenanceDerived,
	}
}

// SpreadMetric is the spread-objective ranking metric: population stddev of
// cluster reservation shares after placing ReservationMBForRequirements on n.
func SpreadMetric(n models.NodeFacts, nodes []models.NodeFacts, reqs models.TaskRequirements) models.RankingMetric {
	idx := -1
	for i := range nodes {
		if nodes[i].Name == n.Name {
			idx = i
			break
		}
	}
	skew := 0.0
	if idx >= 0 {
		skew = resultingReservationSkew(idx, nodes, ReservationMBForRequirements(reqs))
	}
	return models.RankingMetric{
		Name:       RankingMetricReservationSkew,
		Value:      skew,
		Unit:       RankingMetricUnitStddev,
		Provenance: models.MetricProvenanceDerived,
	}
}

// resultingReservationSkew returns the population stddev of reservation shares
// across nodes after adding requestMB to the candidate at targetIdx.
func resultingReservationSkew(targetIdx int, nodes []models.NodeFacts, requestMB int64) float64 {
	n := len(nodes)
	if n == 0 || targetIdx < 0 || targetIdx >= n {
		return 0
	}
	if requestMB < 0 {
		requestMB = 0
	}
	reserved := make([]float64, n)
	var sum float64
	for i, node := range nodes {
		r := float64(reservedRAM(node))
		if i == targetIdx {
			r += float64(requestMB)
		}
		if r < 0 {
			r = 0
		}
		reserved[i] = r
		sum += r
	}
	if sum <= 0 {
		return 0
	}
	mean := 1.0 / float64(n)
	var variance float64
	for _, r := range reserved {
		d := (r / sum) - mean
		variance += d * d
	}
	return math.Sqrt(variance / float64(n))
}

// ResolveObjective returns the effective placement objective and whether it was
// the default or an explicit operator selection. Unknown values fall back to
// capacity as default so ranking stays deterministic; CLI/API validation rejects
// unknowns before they reach this helper.
func ResolveObjective(reqs models.TaskRequirements) (models.PlacementObjective, models.ObjectiveSource) {
	switch reqs.Objective {
	case "":
		return models.PlacementObjectiveCapacity, models.ObjectiveSourceDefault
	case models.PlacementObjectiveCapacity:
		return models.PlacementObjectiveCapacity, models.ObjectiveSourceExplicit
	case models.PlacementObjectiveSpread:
		return models.PlacementObjectiveSpread, models.ObjectiveSourceExplicit
	case models.PlacementObjectiveHeadroom:
		return models.PlacementObjectiveHeadroom, models.ObjectiveSourceExplicit
	case models.PlacementObjectiveFastest:
		return models.PlacementObjectiveFastest, models.ObjectiveSourceExplicit
	default:
		return models.PlacementObjectiveCapacity, models.ObjectiveSourceDefault
	}
}

// ParseObjective validates an operator-supplied objective string.
func ParseObjective(raw string) (models.PlacementObjective, error) {
	switch strings.TrimSpace(strings.ToLower(raw)) {
	case "", string(models.PlacementObjectiveCapacity):
		if strings.TrimSpace(raw) == "" {
			return "", nil
		}
		return models.PlacementObjectiveCapacity, nil
	case string(models.PlacementObjectiveSpread):
		return models.PlacementObjectiveSpread, nil
	case string(models.PlacementObjectiveHeadroom):
		return models.PlacementObjectiveHeadroom, nil
	case string(models.PlacementObjectiveFastest):
		return models.PlacementObjectiveFastest, nil
	default:
		return "", fmt.Errorf("unknown placement objective %q (want capacity, spread, headroom, or fastest)", raw)
	}
}

type rankKey struct {
	idx                     int
	node                    string
	allocatableRAM          int64
	empirical               *models.ExecutionObservation
	residentModelRank       int
	preferredBackendRank    int
	gpuScore                int
	headroom                int64
	postPlacementRAM        int64
	turboQuantRank          int
	unifiedMemoryRank       int
	pressureRank            int
	modelWarmthRank         int
	reservationRatio        float64
	clusterReservationShare float64
	reservationSkew         float64
}

// buildRankKeys captures the deterministic comparator inputs for ranking.
// Capacity priority order:
//  1. Highest allocatable RAM (ranking metric / headline)
//  2. Best exact-scope empirical observation (fresh only)
//  3. Resident model locality for the requested runtime
//  4. Preferred backend rank
//  5. GPU score
//  6. Highest effective headroom (free-with-state - requirement)
//  7. Highest TurboQuant rank when requested
//  8. Highest unified-memory suitability
//  9. Lowest RAM pressure (soft tie-break after hard blockers)
//  10. Highest resident-model warmth
//  11. Lowest reservation ratio
//  12. Lowest cluster reservation share
//  13. Node name ascending (stable tiebreak)
//
// Spread priority order:
//  1. Lowest resulting reservation-share stddev (ranking metric / headline)
//  2. Highest allocatable RAM
//  3. Lowest cluster reservation share
//  4. Node name ascending (stable tiebreak)
//
// Headroom priority order:
//  1. Highest post-placement residual RAM (allocatable minus this request)
//  2. Node name ascending (stable tiebreak)
//
// Fastest priority order, when every candidate has a usable completion time
// (otherwise the whole set uses the capacity order; see effectiveObjective):
//  1. Lowest observed wall time
//  2. Node name ascending (stable tiebreak)
//
// FitScore is intentionally not used as a sort key (placement-selection-contract §2).
func buildRankKeys(candidates []models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) []rankKey {
	// Precompute cluster-level constants once to avoid O(N) scans inside
	// the per-node loop and the comparator.
	clusterReserved := totalReservedFromNodes(candidates)
	requestMB := ReservationMBForRequirements(reqs)

	keys := make([]rankKey, len(candidates))
	for i, n := range candidates {
		share := 0.0
		if clusterReserved > 0 && n.RAMReservedMB > 0 {
			share = float64(n.RAMReservedMB) / float64(clusterReserved)
		}

		// Inline headroom computation using precomputed clusterReserved and
		// share to avoid redundant O(N) scans inside clusterPressurePenalty.
		minNeeded := effectiveMinFreeRAM(reqs, n)
		if minNeeded <= 0 {
			if hint := workload.PeakRAMHint(reqs.Workload.Class); hint > 0 {
				minNeeded = hint
			}
		}
		free := freeRAMWithState(n)
		var hr int64 = -1
		if free >= minNeeded {
			var penalty int64
			if minNeeded > 0 && n.RAMReservedMB > 0 && clusterReserved > 0 {
				penalty = max(int64(math.Round(share*float64(minNeeded)*1.5)), 0)
			}
			adjusted := max(free-penalty, 0)
			hr = adjusted - minNeeded
		}

		// Precompute empirical observations once before sorting so the comparator
		// uses a consistent snapshot. Calling time.Now() inside the comparator
		// could produce non-deterministic results if an observation crosses the
		// staleness boundary mid-sort, potentially violating strict weak ordering.
		keys[i] = rankKey{
			idx:                     i,
			node:                    n.Name,
			allocatableRAM:          allocatableRAM(n),
			postPlacementRAM:        allocatableRAM(n) - requestMB,
			empirical:               empiricalObservation(n, reqs, st),
			residentModelRank:       residentModelRank(n, reqs),
			preferredBackendRank:    preferredBackendRank(n, reqs),
			gpuScore:                gpuScore(n, reqs),
			headroom:                hr,
			turboQuantRank:          turboQuantRank(n),
			unifiedMemoryRank:       unifiedMemoryRank(n, reqs),
			pressureRank:            pressureRank(pressureOf(n)),
			modelWarmthRank:         modelWarmthRank(n, reqs),
			reservationRatio:        reservationRatio(n),
			clusterReservationShare: share,
			reservationSkew:         resultingReservationSkew(i, candidates, requestMB),
		}
	}
	return keys
}

// comparisonStep is one entry in the single ordered comparison pipeline that
// both sorts candidates and identifies the decisive criterion. Each step knows
// how to order two rankKeys (sign: positive means a is preferred over b) and
// how to render a key's value for decisive-criterion reporting.
//
// This is the single source of truth for ranking order. sortCandidates and
// decisiveComparison both walk the same steps, so the reported decisive
// criterion can never drift from the order the sort actually used.
type comparisonStep struct {
	criterion models.RankingCriterion
	// compare returns >0 if a is preferred over b, <0 if b over a, 0 if tied.
	compare func(a, b rankKey) int
	// render renders a key's value for this criterion (used for tie-break
	// reporting). nil for the headline metric, which reports no tie-break.
	render func(k rankKey) string
}

// capacityHeadlineStep is the capacity ranking-metric step: allocatable RAM,
// reported with no tie-break value (already in PlacementRanking.Metric).
var capacityHeadlineStep = comparisonStep{
	criterion: models.RankingCriterionAllocatableCapacity,
	compare:   func(a, b rankKey) int { return cmpInt64(a.allocatableRAM, b.allocatableRAM) },
	render:    nil,
}

// spreadHeadlineStep is the spread ranking-metric step: resulting reservation
// share stddev (lower wins), reported with no tie-break value.
var spreadHeadlineStep = comparisonStep{
	criterion: models.RankingCriterionReservationSkew,
	compare:   func(a, b rankKey) int { return -cmpFloat64(a.reservationSkew, b.reservationSkew) }, // lower wins
	render:    nil,
}

// effectiveObjective returns the objective that orders this feasible set, and
// why when it is not the requested one. fastest needs a usable completion time
// on every candidate; if any lacks one, the whole set ranks by capacity. An
// unclassified workload has none: every unmatched description shares one scope,
// so its recorded times may belong to other tasks. The
// sort, decisiveComparison and every reported metric take the decision from
// here, so they cannot disagree.
func effectiveObjective(reqs models.TaskRequirements, keys []rankKey) (models.PlacementObjective, string) {
	obj, _ := ResolveObjective(reqs)
	if obj != models.PlacementObjectiveFastest || len(keys) == 0 {
		return obj, ""
	}
	if reqs.Workload.Class == "" || reqs.Workload.Class == models.ClassUnknown {
		return models.PlacementObjectiveCapacity,
			"workload is unclassified, so recorded times may belong to other tasks"
	}
	var missing []string
	for _, k := range keys {
		if usableWallTimeMS(k.empirical) == 0 {
			missing = append(missing, k.node)
		}
	}
	if len(missing) == 0 {
		return obj, ""
	}
	sort.Strings(missing)
	return models.PlacementObjectiveCapacity,
		"missing fresh successful completion time for " + strings.Join(missing, ", ")
}

// rankComparisonSteps returns the ordered comparison pipeline for the effective
// objective of the feasible set. The TurboQuant step is included only for capacity when the request
// prefers TurboQuant, so a gated step can never be reported as decisive (or
// affect ordering) when it was not part of the sort.
func rankComparisonSteps(reqs models.TaskRequirements, keys []rankKey) []comparisonStep {
	obj, _ := effectiveObjective(reqs, keys)
	switch obj {
	case models.PlacementObjectiveSpread:
		return spreadComparisonSteps()
	case models.PlacementObjectiveHeadroom:
		return headroomComparisonSteps()
	case models.PlacementObjectiveFastest:
		return []comparisonStep{fastestHeadlineStep}
	default:
		return capacityComparisonSteps(reqs)
	}
}

func headroomComparisonSteps() []comparisonStep {
	return []comparisonStep{headroomHeadlineStep}
}

var headroomHeadlineStep = comparisonStep{
	criterion: models.RankingCriterionPostPlacementRAM,
	compare:   func(a, b rankKey) int { return cmpInt64(a.postPlacementRAM, b.postPlacementRAM) },
	render:    nil,
}

// fastestHeadlineStep compares the integer milliseconds, not the rendered
// seconds, so a one-millisecond gap still decides.
var fastestHeadlineStep = comparisonStep{
	criterion: models.RankingCriterionPredictedCompletionTime,
	compare: func(a, b rankKey) int {
		return -cmpInt64(usableWallTimeMS(a.empirical), usableWallTimeMS(b.empirical)) // lower wins
	},
	render: nil,
}

func spreadComparisonSteps() []comparisonStep {
	return []comparisonStep{
		spreadHeadlineStep,
		comparisonStep{
			criterion: models.RankingCriterionAllocatableCapacity,
			compare:   func(a, b rankKey) int { return cmpInt64(a.allocatableRAM, b.allocatableRAM) },
			render:    func(k rankKey) string { return fmt.Sprintf("%dMB", k.allocatableRAM) },
		},
		comparisonStep{
			criterion: models.RankingCriterionClusterReservationShare,
			compare:   func(a, b rankKey) int { return -cmpFloat64(a.clusterReservationShare, b.clusterReservationShare) }, // lower wins
			render:    func(k rankKey) string { return fmt.Sprintf("%.6f", k.clusterReservationShare) },
		},
	}
}

func capacityComparisonSteps(reqs models.TaskRequirements) []comparisonStep {
	steps := make([]comparisonStep, 0, 13)
	steps = append(steps, capacityHeadlineStep)
	steps = append(steps,
		comparisonStep{
			criterion: models.RankingCriterionEmpiricalHistory,
			compare:   func(a, b rankKey) int { return compareObservationPreference(a.empirical, b.empirical) },
			render:    func(k rankKey) string { return formatObservationRank(k.empirical) },
		},
		comparisonStep{
			criterion: models.RankingCriterionResidentModel,
			compare:   func(a, b rankKey) int { return cmpInt(a.residentModelRank, b.residentModelRank) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.residentModelRank) },
		},
		comparisonStep{
			criterion: models.RankingCriterionPreferredBackend,
			compare:   func(a, b rankKey) int { return cmpInt(a.preferredBackendRank, b.preferredBackendRank) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.preferredBackendRank) },
		},
		comparisonStep{
			criterion: models.RankingCriterionGPU,
			compare:   func(a, b rankKey) int { return cmpInt(a.gpuScore, b.gpuScore) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.gpuScore) },
		},
		comparisonStep{
			criterion: models.RankingCriterionResidualHeadroom,
			compare:   func(a, b rankKey) int { return cmpInt64(a.headroom, b.headroom) },
			render:    func(k rankKey) string { return fmt.Sprintf("%dMB", k.headroom) },
		},
	)
	if reqs.PrefersTurboQuant {
		steps = append(steps, comparisonStep{
			criterion: models.RankingCriterionTurboQuant,
			compare:   func(a, b rankKey) int { return cmpInt(a.turboQuantRank, b.turboQuantRank) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.turboQuantRank) },
		})
	}
	steps = append(steps,
		comparisonStep{
			criterion: models.RankingCriterionUnifiedMemory,
			compare:   func(a, b rankKey) int { return cmpInt(a.unifiedMemoryRank, b.unifiedMemoryRank) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.unifiedMemoryRank) },
		},
		comparisonStep{
			criterion: models.RankingCriterionPressure,
			compare:   func(a, b rankKey) int { return -cmpInt(a.pressureRank, b.pressureRank) }, // lower pressure wins
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.pressureRank) },
		},
		comparisonStep{
			criterion: models.RankingCriterionModelWarmth,
			compare:   func(a, b rankKey) int { return cmpInt(a.modelWarmthRank, b.modelWarmthRank) },
			render:    func(k rankKey) string { return fmt.Sprintf("%d", k.modelWarmthRank) },
		},
		comparisonStep{
			criterion: models.RankingCriterionReservationRatio,
			compare:   func(a, b rankKey) int { return -cmpFloat64(a.reservationRatio, b.reservationRatio) }, // lower wins
			render:    func(k rankKey) string { return fmt.Sprintf("%.6f", k.reservationRatio) },
		},
		comparisonStep{
			criterion: models.RankingCriterionClusterReservationShare,
			compare:   func(a, b rankKey) int { return -cmpFloat64(a.clusterReservationShare, b.clusterReservationShare) }, // lower wins
			render:    func(k rankKey) string { return fmt.Sprintf("%.6f", k.clusterReservationShare) },
		},
	)
	return steps
}

// compareRankKeys returns >0 if a is preferred over b under the capacity
// objective, <0 if b over a, and 0 if tied on every step except the terminal
// node-name tiebreak. The node-name step is the final total order and is
// applied here so callers that need a strict ordering (sort) get one; callers
// that only need the decisive criterion (decisiveComparison) stop before it.
func compareRankKeys(steps []comparisonStep, a, b rankKey) int {
	for _, s := range steps {
		if c := s.compare(a, b); c != 0 {
			return c
		}
	}
	return 0
}

// cmpInt / cmpInt64 / cmpFloat64 return the sign of a-b.
func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func cmpInt64(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func cmpFloat64(a, b float64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

func rankCandidatesWithKeys(candidates []models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) ([]models.NodeFacts, []rankKey) {
	keys := buildRankKeys(candidates, reqs, st)
	steps := rankComparisonSteps(reqs, keys)

	sort.SliceStable(keys, func(i, j int) bool {
		if c := compareRankKeys(steps, keys[i], keys[j]); c != 0 {
			return c > 0
		}
		// Terminal total order: node name ascending. This is intentionally
		// outside the steps slice so decisiveComparison can detect "tied on
		// every ranked criterion" and report the name tiebreak itself.
		return candidates[keys[i].idx].Name < candidates[keys[j].idx].Name
	})

	ranked := make([]models.NodeFacts, len(keys))
	rankedKeys := make([]rankKey, len(keys))
	for i, k := range keys {
		ranked[i] = candidates[k.idx]
		rankedKeys[i] = k
	}

	return ranked, rankedKeys
}

func RankCandidates(candidates []models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) []models.NodeFacts {
	ranked, _ := RankCandidatesWithMetrics(candidates, reqs, st)
	return ranked
}

// RankCandidatesWithMetrics is RankCandidates plus the ranking metric of each
// returned node, at the same index. The metrics come from the keys the sort
// used, so a degraded fastest ranking reports capacity metrics throughout.
func RankCandidatesWithMetrics(candidates []models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) ([]models.NodeFacts, []models.RankingMetric) {
	eligible := make([]models.NodeFacts, 0, len(candidates))
	for _, n := range models.DecisionView(candidates, time.Now()) {
		if n.CapacityEligible() {
			eligible = append(eligible, n)
		}
	}
	ranked, rankedKeys := rankCandidatesWithKeys(eligible, reqs, st)
	obj, _ := effectiveObjective(reqs, rankedKeys)
	metrics := make([]models.RankingMetric, len(ranked))
	for i := range ranked {
		metrics[i] = rankingMetricFor(obj, i, ranked, rankedKeys, reqs)
	}
	return ranked, metrics
}

// decisiveComparison walks the same ordered steps used by the sort and returns
// the first criterion that distinguished winner from runner-up, plus rendered
// values for tie-break reporting. The headline step (allocatable RAM) reports
// no tie-break because its value is already in PlacementRanking.Metric. If
// every ranked step ties, the node-name terminal tiebreak is reported.
//
// rankedKeys is the whole ranked set, winner first: the steps depend on it.
func decisiveComparison(winner, runner models.NodeFacts, rankedKeys []rankKey, reqs models.TaskRequirements) (models.RankingCriterion, *models.RankingTieBreak) {
	winnerKey, runnerKey := rankedKeys[0], rankedKeys[1]
	steps := rankComparisonSteps(reqs, rankedKeys)
	for _, s := range steps {
		if s.compare(winnerKey, runnerKey) == 0 {
			continue
		}
		if s.render == nil {
			return s.criterion, nil
		}
		return s.criterion, &models.RankingTieBreak{
			Criterion:   s.criterion,
			WinnerValue: s.render(winnerKey),
			RunnerValue: s.render(runnerKey),
		}
	}
	return models.RankingCriterionNodeName, &models.RankingTieBreak{
		Criterion:   models.RankingCriterionNodeName,
		WinnerValue: winner.Name,
		RunnerValue: runner.Name,
	}
}

func formatObservationRank(obs *models.ExecutionObservation) string {
	if obs == nil {
		return "none"
	}
	return fmt.Sprintf("success=%t,observed_rss=%dMB,observed_vram=%dMB,wall=%dms,samples=%d",
		obs.LastSuccess, obs.ObservedRSSMB, obs.ObservedVRAMMB, obs.WallTimeMS, obs.SampleCount)
}

func hasTool(n models.NodeFacts, name string) bool {
	for _, t := range n.Tools {
		if strings.EqualFold(t.Name, name) {
			return true
		}
	}
	return false
}

func requiresTool(tools []string, name string) bool {
	for _, tool := range tools {
		if strings.EqualFold(tool, name) {
			return true
		}
	}
	return false
}

func prefersBackend(backends []string, name string) bool {
	for _, backend := range backends {
		if strings.EqualFold(backend, name) {
			return true
		}
	}
	return false
}

func requiresAppleFoundationModels(reqs models.TaskRequirements) bool {
	return requiresTool(reqs.RequiredTools, "apple-foundation-models") || prefersBackend(reqs.PreferredBackends, "apple-foundation-models")
}

func appleFoundationModelsReady(n models.NodeFacts) bool {
	if n.AppleFM == nil || !n.AppleFM.Available || !n.AppleFM.Verified || !hasTool(n, "apple-foundation-models") {
		return false
	}
	// State is additive. Preserve older snapshots with no state, but never let
	// legacy booleans override an explicit cold, unavailable, or unknown probe.
	return n.AppleFM.State == "" || n.AppleFM.State == models.AppleFMReady
}

func pressureOf(n models.NodeFacts) string {
	if n.Resources == nil {
		return "high"
	}
	return n.Resources.Pressure
}

func reservedRAM(n models.NodeFacts) int64 {
	if n.RAMReservedMB > 0 {
		return n.RAMReservedMB
	}
	return 0
}

func allocatableRAM(n models.NodeFacts) int64 {
	if !n.CapacityEligible() {
		return 0
	}
	if n.RAMAllocatableMB > 0 {
		return n.RAMAllocatableMB
	}
	return models.AllocatableRAMMBWithConfig(n.Resources.RAMTotalMB, n.Resources.RAMFreeMB, n.RAMReservedMB, n.SystemReserveMB)
}

func reservableRAM(n models.NodeFacts) int64 {
	if n.Resources == nil {
		return 0
	}
	return n.ReservableRAM()
}

func reservationRatio(n models.NodeFacts) float64 {
	reservable := reservableRAM(n)
	if reservable <= 0 {
		return 1.0
	}
	return float64(n.RAMReservedMB) / float64(reservable)
}

func clusterReservationShare(n models.NodeFacts, nodes []models.NodeFacts) float64 {
	clusterReserved := totalReservedFromNodes(nodes)
	if clusterReserved <= 0 {
		return 0
	}

	reserved := n.RAMReservedMB
	if reserved <= 0 {
		return 0
	}
	return float64(reserved) / float64(clusterReserved)
}

// gpuScore returns a weighted GPU score considering VRAM and capabilities.
// Discrete GPUs with more VRAM score higher. Integrated-only GPUs (Intel) get reduced scores.
func gpuScore(n models.NodeFacts, reqs models.TaskRequirements) int {
	if n.Resources == nil || len(n.Resources.GPUs) == 0 {
		return 0
	}
	best := 0
	for _, gpu := range n.Resources.GPUs {
		score := 10 // base score for any GPU

		// Capability match with preferred backends
		for _, backend := range reqs.PreferredBackends {
			switch strings.ToLower(backend) {
			case "cuda":
				if gpu.HasCapability("cuda") {
					score += 10
				}
			case "metal", "mlx":
				if gpu.HasCapability("metal") {
					score += 10
				}
			case "rocm":
				if gpu.HasCapability("rocm") {
					score += 10
				}
			}
		}

		// VRAM bonus: 1 pt per GB, capped at 5
		if gpu.VRAMMB > 0 {
			vramPts := min(gpu.VRAMMB/1024, 5)
			score += vramPts
		}

		// Penalty for integrated-only GPUs (Intel without discrete capabilities)
		if gpu.Vendor == "intel" && len(gpu.Capabilities) == 0 {
			score = score / 2
		}

		if score > best {
			best = score
		}
	}
	return best
}

// ComputeFitScore returns 0-100 indicating small-model suitability.
// Scoring breakdown:
//   - Allocatable RAM: up to 30 pts (1 pt per 256MB, capped at 30)
//   - Pressure:    up to 25 pts (none=25, low=20, medium=10, high=0)
//   - GPU present: +25 pts
//   - CPU cores:   up to 10 pts (1 pt per core, capped at 10)
//   - Local node:  +10 pts (no SSH hop = lower latency)
//   - TurboQuant-capable long-context backend: +15..25 pts for long-context asks
//   - Unified-memory topology bonus: +8..16 pts for mlx/long-context asks
//
// Max: capped at 100
func ComputeFitScore(n models.NodeFacts, isLocal bool, st *state.ClusterState) int {
	return ComputeTaskFitScore(n, isLocal, st, models.TaskRequirements{})
}

// ComputeTaskFitScore returns 0-100 indicating task-specific placement fit.
func ComputeTaskFitScore(n models.NodeFacts, isLocal bool, st *state.ClusterState, reqs models.TaskRequirements) int {
	if n.Resources == nil {
		return 0
	}

	score := 0

	// Allocatable RAM: 1pt per 256MB, cap 30
	adjusted := freeRAMWithState(n)
	ramPts := min(int(adjusted/256), 30)
	score += ramPts

	// Pressure
	switch strings.ToLower(n.Resources.Pressure) {
	case "none":
		score += 25
	case "low":
		score += 20
	case "medium":
		score += 10
	}

	// Gradient penalty (up to -25 points) for memory pressure
	somePressure := n.Resources.MemoryPSISomeAvg10
	if somePressure <= 0 && n.Resources.PressureSource == "linux-psi" {
		somePressure = n.Resources.PressureStall10
	}
	psiPenalty := min(int(somePressure*0.25), 25)
	score -= psiPenalty

	// Check load average relative to CPU cores (up to -15 points)
	if n.Resources.CPUCores > 0 {
		loadRatio := n.Resources.Load1M / float64(n.Resources.CPUCores)
		if loadRatio > 1.5 {
			loadPenalty := min(int((loadRatio-1.5)*10), 15)
			score -= loadPenalty
		}
	}

	// Cluster Skew Penalty (up to -15 points) for nodes that increase skew
	if st != nil && len(st.Nodes) > 1 {
		taskMem := reqs.GetMemoryRequestMB()
		if taskMem <= 0 {
			taskMem = 1024 // default fallback
		}

		type nodeLease struct {
			name  string
			lease float64
		}
		var leases []nodeLease
		for name, ns := range st.Nodes {
			leases = append(leases, nodeLease{name: name, lease: float64(ns.ReservedMB)})
		}
		hasCurrent := false
		for _, l := range leases {
			if l.name == n.Name {
				hasCurrent = true
				break
			}
		}
		if !hasCurrent {
			leases = append(leases, nodeLease{name: n.Name, lease: float64(n.RAMReservedMB)})
		}

		currentVals := make([]float64, len(leases))
		for i, l := range leases {
			currentVals[i] = l.lease
		}
		currentSkew := stdDev(currentVals)

		futureVals := make([]float64, len(leases))
		for i, l := range leases {
			if l.name == n.Name {
				futureVals[i] = l.lease + float64(taskMem)
			} else {
				futureVals[i] = l.lease
			}
		}
		futureSkew := stdDev(futureVals)

		if futureSkew > currentSkew && futureSkew > 0 {
			skewDiff := futureSkew - currentSkew
			penalty := min(int(math.Round((skewDiff/futureSkew)*30.0)), 15)
			if penalty < 5 && skewDiff > 0 {
				penalty = 5
			}
			score -= penalty
		}
	}

	// GPU — capability-weighted score (up to 25 pts)
	gpuPts := min(gpuScore(n, reqs), 25)
	score += gpuPts

	// CPU: 1pt per core, cap 10
	cpuPts := min(n.Resources.CPUCores, 10)
	score += cpuPts

	// Local bonus
	if isLocal {
		score += 10
	} else if hasThunderboltLink(n) {
		score += 15
	}

	// Network class adjustment (Phase D)
	score += scoreNetworkClass(n)

	if reqs.PrefersTurboQuant {
		score += turboQuantFitBonus(n, reqs)
	}
	score += unifiedMemoryFitBonus(n, reqs)

	// HDD penalty for heavy inference tasks
	score -= storageClassPenalty(n, reqs)

	// Soft failure memory penalty
	if st != nil && st.Failures != nil {
		rec, ok := st.Failures.NarrowestMatch(models.FailureScope{
			Node:     n.Name,
			Workload: reqs.Workload.Class,
		})
		if ok && !isBlockingFailure(rec.Class) {
			score -= 10 * rec.Count // 10 point penalty per occurrence
		}
	}

	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}
	return score
}

func freeRAMWithState(n models.NodeFacts) int64 {
	if n.RAMAllocatableMB > 0 {
		return n.RAMAllocatableMB
	}
	return allocatableRAM(n)
}

// Headroom computes the effective free RAM headroom for a node after subtracting
// the task's minimum requirement and a cluster-pressure penalty. Returns -1 if
// the node cannot meet the minimum. Used by execution and explain surfaces.
func Headroom(n models.NodeFacts, nodes []models.NodeFacts, reqs models.TaskRequirements) int64 {
	minNeeded := effectiveMinFreeRAM(reqs, n)
	// When no explicit floor is set, use the profile's peak RAM hint as a
	// soft sizing signal so the ranker prefers nodes that can comfortably
	// handle the expected workload.
	if minNeeded <= 0 {
		if hint := workload.PeakRAMHint(reqs.Workload.Class); hint > 0 {
			minNeeded = hint
		}
	}
	free := freeRAMWithState(n)
	if free < minNeeded {
		return -1
	}

	penalty := clusterPressurePenalty(n, nodes, minNeeded)
	adjusted := max(free-penalty, 0)
	return adjusted - minNeeded
}

func effectiveMinFreeRAM(reqs models.TaskRequirements, n models.NodeFacts) int64 {
	minNeeded := reqs.MinFreeRAMMB
	if minNeeded <= 0 {
		return 0
	}
	if reqs.PrefersTurboQuant && turboQuantVerified(n) {
		minNeeded = turboQuantAdjustedMinFreeRAM(minNeeded)
	}
	return minNeeded
}

// MinFreeRAMForNode exposes the effective placement floor used for a node.
// Guarded execution reuses this to keep placement and last-second safety checks aligned.
func MinFreeRAMForNode(reqs models.TaskRequirements, n models.NodeFacts) int64 {
	return effectiveMinFreeRAM(reqs, n)
}

func turboQuantAdjustedMinFreeRAM(minNeeded int64) int64 {
	if minNeeded <= 0 {
		return 0
	}
	adjusted := (minNeeded + 5) / 6
	if adjusted < 1024 {
		return 1024
	}
	return adjusted
}

func blocksForRuntimePressure(reqs models.TaskRequirements, n models.NodeFacts) bool {
	if !heavyInferenceTask(reqs) || n.Resources == nil {
		return false
	}
	if n.Resources.MemoryPSIFullAvg10 > 70.0 {
		return true
	}
	switch strings.ToLower(n.Resources.PressureSource) {
	case "linux-psi":
		return n.Resources.PressureStall10 >= 15
	case "darwin-vm-pressure":
		return strings.EqualFold(n.Resources.Pressure, "high")
	default:
		return false
	}
}

// blocksForThermalOrBattery disqualifies nodes that are thermally throttled or
// critically low on battery for heavy inference tasks.
func blocksForThermalOrBattery(reqs models.TaskRequirements, n models.NodeFacts) bool {
	if !heavyInferenceTask(reqs) || n.Resources == nil {
		return false
	}
	// Battery below 20% blocks heavy tasks
	if n.Resources.BatteryPercent != nil && *n.Resources.BatteryPercent < 20 {
		return true
	}
	// Thermal throttle blocks heavy tasks
	switch strings.ToLower(n.Resources.ThermalState) {
	case "serious", "critical":
		return true
	}
	return false
}

// blocksForEmpiricalPeakRAM hard-excludes a node when a fresh empirical
// observation for this workload recorded a ObservedRSSMB that exceeds the node's
// current allocatable RAM. This prevents scheduling on nodes that are
// empirically too small for the workload even if no explicit MinFreeRAMMB was
// set by the caller.
//
// nodeAllocatableMB and modelName are precomputed by the caller (FilterCandidates)
// to avoid recomputing allocatableRAM and re-running regex extraction for every
// node in the loop.
//
// The check is intentionally conservative: it only fires when both (a) a fresh
// observation exists and (b) ObservedRSSMB > 0. Absent or stale observations leave
// the node eligible — we don't penalise nodes that haven't been observed yet.
// Profile-based PeakRAMHint is used as a soft ranking signal only (see
// RankCandidates), not a hard filter.

// storageClassPenalty reduces fit score for HDD nodes on heavy inference tasks.
func storageClassPenalty(n models.NodeFacts, reqs models.TaskRequirements) int {
	if n.Resources == nil || !heavyInferenceTask(reqs) {
		return 0
	}
	switch strings.ToLower(n.Resources.StorageClass) {
	case "hdd":
		return 15
	default:
		return 0
	}
}

func heavyInferenceTask(reqs models.TaskRequirements) bool {
	if reqs.ContextWindowTokens > 0 || reqs.PrefersTurboQuant {
		return true
	}
	if requiresTool(reqs.RequiredTools, "ollama") || requiresTool(reqs.RequiredTools, "llama-server") || requiresTool(reqs.RequiredTools, "apple-foundation-models") {
		return true
	}
	for _, backend := range reqs.PreferredBackends {
		switch strings.ToLower(backend) {
		case "llama.cpp", "mlx", "apple-foundation-models":
			return true
		}
	}
	return reqs.MinFreeRAMMB >= 4096
}

func prefersUnifiedMemory(reqs models.TaskRequirements) bool {
	if reqs.ContextWindowTokens > 0 || reqs.PrefersTurboQuant {
		return true
	}
	for _, backend := range reqs.PreferredBackends {
		if strings.EqualFold(backend, "mlx") {
			return true
		}
	}
	return false
}

func unifiedMemoryRank(n models.NodeFacts, reqs models.TaskRequirements) int {
	if !prefersUnifiedMemory(reqs) || n.Resources == nil || n.Resources.MemoryTopology != models.MemoryTopologyUnified {
		return 0
	}
	rank := 1
	if n.Resources.MemoryClass > 0 {
		rank += n.Resources.MemoryClass
	}
	if turboQuantVerified(n) {
		rank++
	}
	return rank
}

func unifiedMemoryFitBonus(n models.NodeFacts, reqs models.TaskRequirements) int {
	if !prefersUnifiedMemory(reqs) || n.Resources == nil || n.Resources.MemoryTopology != models.MemoryTopologyUnified {
		return 0
	}
	bonus := 8
	if n.Resources.MemoryClass > 0 {
		bonus += minInt(n.Resources.MemoryClass*2, 8)
	}
	if turboQuantVerified(n) {
		bonus += 2
	}
	return bonus
}

func turboQuantSupported(n models.NodeFacts) bool {
	return n.TurboQuant != nil && n.TurboQuant.Supported
}

func turboQuantVerified(n models.NodeFacts) bool {
	return n.TurboQuant != nil && n.TurboQuant.Supported && n.TurboQuant.Verified
}

func turboQuantRank(n models.NodeFacts) int {
	switch {
	case turboQuantVerified(n):
		return 2
	case turboQuantSupported(n):
		return 1
	default:
		return 0
	}
}

func turboQuantFitBonus(n models.NodeFacts, reqs models.TaskRequirements) int {
	if !turboQuantSupported(n) {
		return 0
	}

	switch {
	case reqs.ContextWindowTokens >= 1000000:
		if turboQuantVerified(n) {
			return 25
		}
		return 10
	case reqs.ContextWindowTokens >= 256000:
		if turboQuantVerified(n) {
			return 20
		}
		return 8
	default:
		if turboQuantVerified(n) {
			return 15
		}
		return 5
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func preferredBackendRank(n models.NodeFacts, reqs models.TaskRequirements) int {
	best := 0
	for _, backend := range reqs.PreferredBackends {
		rank := 0
		switch strings.ToLower(backend) {
		case "apple-foundation-models":
			if appleFoundationModelsReady(n) {
				if models.IsLocalNode(n) {
					rank = 4
				} else {
					rank = 3
				}
			}
		case "llama.cpp":
			switch {
			case hasTool(n, "llama-server") && turboQuantHasBackend(n, "llama.cpp"):
				rank = 3
			case hasTool(n, "llama-server"):
				rank = 2
			case turboQuantHasBackend(n, "llama.cpp"):
				rank = 1
			}
		case "mlx":
			switch {
			case turboQuantHasBackend(n, "mlx") && n.Resources != nil && n.Resources.MemoryTopology == models.MemoryTopologyUnified:
				rank = 3
			case turboQuantHasBackend(n, "mlx"):
				rank = 2
			case n.Resources != nil && n.Resources.MemoryTopology == models.MemoryTopologyUnified:
				rank = 1
			}
		}
		if rank > best {
			best = rank
		}
	}
	return best
}

func turboQuantHasBackend(n models.NodeFacts, backend string) bool {
	if n.TurboQuant == nil {
		return false
	}
	for _, candidate := range n.TurboQuant.Backends {
		if strings.EqualFold(candidate, backend) {
			return true
		}
	}
	return false
}

func turboQuantStatusLabel(n models.NodeFacts) string {
	if turboQuantVerified(n) {
		return "verified"
	}
	if turboQuantSupported(n) {
		return "detected"
	}
	return ""
}

func turboQuantCapabilities(n models.NodeFacts) string {
	if n.TurboQuant == nil || len(n.TurboQuant.Capabilities) == 0 {
		return ""
	}
	return strings.Join(n.TurboQuant.Capabilities, ", ")
}

func turboQuantBackends(n models.NodeFacts) string {
	if n.TurboQuant == nil || len(n.TurboQuant.Backends) == 0 {
		return ""
	}
	return strings.Join(n.TurboQuant.Backends, ", ")
}

func totalReservedFromNodes(nodes []models.NodeFacts) int64 {
	var sum int64
	for _, n := range nodes {
		if n.RAMReservedMB > 0 {
			sum += n.RAMReservedMB
		}
	}
	return sum
}

func clusterPressurePenalty(n models.NodeFacts, nodes []models.NodeFacts, requestMB int64) int64 {
	if requestMB <= 0 || n.RAMReservedMB <= 0 {
		return 0
	}

	clusterReserved := totalReservedFromNodes(nodes)
	if clusterReserved <= 0 {
		return 0
	}

	share := clusterReservationShare(n, nodes)
	penalty := int64(math.Round(share * float64(requestMB) * 1.5))
	if penalty < 0 {
		return 0
	}
	return penalty
}

func ollamaIsReady(n models.NodeFacts) bool {
	return n.Ollama != nil && n.Ollama.Running
}

func isOllamaBootstrapPossible(n models.NodeFacts) bool {
	return n.Ollama != nil && n.Ollama.Installed
}

func scoreNetworkClass(n models.NodeFacts) int {
	switch n.NetworkClass {
	case models.NetworkClassDirectLAN:
		return 20
	case models.NetworkClassTailscale:
		return -20
	case models.NetworkClassVPN:
		return -20
	case models.NetworkClassRelayed:
		return -20
	default:
		return 0
	}
}

func hasThunderboltLink(n models.NodeFacts) bool {
	for _, addr := range n.Addresses {
		if addr.SpeedClass == "thunderbolt" || strings.HasPrefix(addr.Address, "169.254.1.") {
			return true
		}
	}
	return false
}

func stdDev(vals []float64) float64 {
	if len(vals) <= 1 {
		return 0.0
	}
	var sum float64
	for _, v := range vals {
		sum += v
	}
	mean := sum / float64(len(vals))
	var variance float64
	for _, v := range vals {
		diff := v - mean
		variance += diff * diff
	}
	variance /= float64(len(vals))
	return math.Sqrt(variance)
}
