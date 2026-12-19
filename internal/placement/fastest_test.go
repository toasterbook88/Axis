package placement

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

func fastestReqs() models.TaskRequirements {
	return models.TaskRequirements{
		RequiredTools: []string{"git"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassRepoAnalysis},
		Objective:     models.PlacementObjectiveFastest,
	}
}

// putObservation writes the ledger entry directly, because RecordObservation
// normalizes a zero wall time to 1ms.
func putObservation(st *state.ClusterState, node string, reqs models.TaskRequirements, wallMS int64, edit func(*models.ExecutionObservation)) {
	obs := models.ExecutionObservation{
		Scope:          ObservationScopeForRequirements(node, reqs),
		ObservedAt:     time.Now().UTC(),
		SampleCount:    1,
		LastSuccess:    true,
		WallTimeMS:     wallMS,
		LastWallTimeMS: wallMS,
	}
	if edit != nil {
		edit(&obs)
	}
	if st.Observations == nil {
		st.Observations = map[string]models.ExecutionObservation{}
	}
	st.Observations[state.ObservationKey(obs.Scope)] = obs
}

func withTestGPU(n models.NodeFacts) models.NodeFacts {
	n.Resources.GPUs = []models.GPUInfo{{Model: "Test GPU", Vendor: "nvidia", VRAMMB: 8192, Capabilities: []string{"cuda"}}}
	return n
}

func reasoningLine(t *testing.T, reasoning []string, substr string) string {
	t.Helper()
	for _, line := range reasoning {
		if strings.Contains(line, substr) {
			return line
		}
	}
	t.Fatalf("no reasoning line contains %q: %v", substr, reasoning)
	return ""
}

func requireDegraded(t *testing.T, decision models.PlacementDecision, names string) {
	t.Helper()
	if !decision.OK || decision.Ranking == nil {
		t.Fatalf("decision = %#v", decision)
	}
	want := "missing fresh successful completion time for " + names
	ranking := decision.Ranking
	if ranking.Objective != models.PlacementObjectiveFastest || ranking.Source != models.ObjectiveSourceExplicit {
		t.Fatalf("requested objective was lost: %#v", ranking)
	}
	if ranking.DegradedTo != models.PlacementObjectiveCapacity || ranking.Degradation != want {
		t.Fatalf("degraded_to=%q degradation=%q, want capacity and %q", ranking.DegradedTo, ranking.Degradation, want)
	}
	if ranking.Metric.Name != RankingMetricAllocRAM || ranking.Metric.Unit != RankingMetricUnitMB || ranking.Metric.Provenance != models.MetricProvenanceDerived {
		t.Fatalf("degraded metric = %#v", ranking.Metric)
	}
	if len(decision.Reasoning) < 2 || decision.Reasoning[1] != "fastest degraded to capacity: "+want {
		t.Fatalf("degradation does not follow the objective line: %v", decision.Reasoning)
	}
}

func requireNotDegraded(t *testing.T, decision models.PlacementDecision) {
	t.Helper()
	if !decision.OK || decision.Ranking == nil {
		t.Fatalf("decision = %#v", decision)
	}
	if decision.Ranking.DegradedTo != "" || decision.Ranking.Degradation != "" {
		t.Fatalf("unexpected degradation: %#v", decision.Ranking)
	}
	for _, line := range decision.Reasoning {
		if strings.Contains(line, "degraded") {
			t.Fatalf("unexpected degradation line %q", line)
		}
	}
}

func TestParseObjectiveFastest(t *testing.T) {
	for _, raw := range []string{"fastest", "FASTEST", "  fastest "} {
		got, err := ParseObjective(raw)
		if err != nil || got != models.PlacementObjectiveFastest {
			t.Fatalf("ParseObjective(%q) = %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"local", "preserve"} {
		want := fmt.Sprintf("unknown placement objective %q (want capacity, spread, headroom, or fastest)", raw)
		if _, err := ParseObjective(raw); err == nil || err.Error() != want {
			t.Fatalf("ParseObjective(%q) error = %v, want %q", raw, err, want)
		}
	}
	for _, tc := range []struct {
		in     models.PlacementObjective
		want   models.PlacementObjective
		source models.ObjectiveSource
	}{
		{"", models.PlacementObjectiveCapacity, models.ObjectiveSourceDefault},
		{"unknown", models.PlacementObjectiveCapacity, models.ObjectiveSourceDefault},
		{models.PlacementObjectiveSpread, models.PlacementObjectiveSpread, models.ObjectiveSourceExplicit},
		{models.PlacementObjectiveHeadroom, models.PlacementObjectiveHeadroom, models.ObjectiveSourceExplicit},
		{models.PlacementObjectiveFastest, models.PlacementObjectiveFastest, models.ObjectiveSourceExplicit},
	} {
		if got, source := ResolveObjective(models.TaskRequirements{Objective: tc.in}); got != tc.want || source != tc.source {
			t.Fatalf("ResolveObjective(%q) = %q, %q", tc.in, got, source)
		}
	}
}

func TestFastestSelectsLowerWallTimeOverCapacity(t *testing.T) {
	quick := nodeComplete("quick", 4000, "none", "git")
	roomy := withTestGPU(nodeComplete("roomy", 8000, "none", "git"))
	nodes := []models.NodeFacts{roomy, quick}
	reqs := fastestReqs()
	st := &state.ClusterState{}
	putObservation(st, "quick", reqs, 1500, nil)
	putObservation(st, "roomy", reqs, 1501, nil) // one millisecond must decide

	capacityReqs := reqs
	capacityReqs.Objective = ""
	if got := SelectBestNode(capacityReqs, nodes, st); got.Node != "roomy" {
		t.Fatalf("fixture: capacity selected %q", got.Node)
	}

	decision := SelectBestNode(reqs, nodes, st)
	requireNotDegraded(t, decision)
	if decision.Node != "quick" {
		t.Fatalf("fastest selected %q: %v", decision.Node, decision.Reasoning)
	}
	ranking := decision.Ranking
	want := models.RankingMetric{Name: "predicted_completion_time", Value: 1.5, Unit: "s", Provenance: models.MetricProvenanceEmpirical}
	if ranking.Metric != want {
		t.Fatalf("metric = %#v, want %#v", ranking.Metric, want)
	}
	if got := FormatRankingMetricValue(ranking.Metric); got != "1.500s" {
		t.Fatalf("rendered metric = %q", got)
	}
	if ranking.Objective != models.PlacementObjectiveFastest || ranking.Source != models.ObjectiveSourceExplicit {
		t.Fatalf("ranking = %#v", ranking)
	}
	if ranking.DecisiveBy != models.RankingCriterionPredictedCompletionTime || ranking.TieBreak != nil {
		t.Fatalf("decisive=%q tie=%#v", ranking.DecisiveBy, ranking.TieBreak)
	}
	if line := reasoningLine(t, decision.Reasoning, "runner-up \"roomy\" ranking metric:"); !strings.Contains(line, "predicted_completion_time = 1.501s (empirical)") {
		t.Fatalf("runner-up line = %q", line)
	}

	explanation := ExplainPlacement(reqs, nodes, st)
	if len(explanation.Eligible) != 2 || explanation.Eligible[0].Node != "quick" {
		t.Fatalf("explanation order = %#v", explanation.Eligible)
	}
	for i, value := range []float64{1.5, 1.501} {
		want.Value = value
		if got := explanation.Eligible[i].Metric; got != want {
			t.Fatalf("candidate %d metric = %#v, want %#v", i, got, want)
		}
	}
}

func TestFastestTieSelectsNodeName(t *testing.T) {
	alpha := nodeComplete("alpha", 4000, "none", "git")
	beta := withTestGPU(nodeComplete("beta", 8000, "none", "git"))
	reqs := fastestReqs()
	st := &state.ClusterState{}
	putObservation(st, "alpha", reqs, 2000, nil)
	putObservation(st, "beta", reqs, 2000, nil)

	decision := SelectBestNode(reqs, []models.NodeFacts{beta, alpha}, st)
	requireNotDegraded(t, decision)
	tie := decision.Ranking.TieBreak
	if decision.Node != "alpha" || decision.Ranking.DecisiveBy != models.RankingCriterionNodeName ||
		tie == nil || tie.Criterion != models.RankingCriterionNodeName || tie.WinnerValue != "alpha" || tie.RunnerValue != "beta" {
		t.Fatalf("node=%q ranking=%#v tie=%#v", decision.Node, decision.Ranking, tie)
	}
}

func TestFastestDegradesWhenAnyFeasibleNodeLacksTime(t *testing.T) {
	timed := nodeComplete("timed", 4000, "none", "git")
	untimed := nodeComplete("untimed", 8000, "none", "git")
	nodes := []models.NodeFacts{timed, untimed}
	reqs := fastestReqs()
	st := &state.ClusterState{}
	putObservation(st, "timed", reqs, 100, nil)

	decision := SelectBestNode(reqs, nodes, st)
	requireDegraded(t, decision, "untimed")
	capacityReqs := reqs
	capacityReqs.Objective = models.PlacementObjectiveCapacity
	capacity := SelectBestNode(capacityReqs, nodes, st)
	if decision.Node != "untimed" || decision.Node != capacity.Node {
		t.Fatalf("degraded=%q capacity=%q", decision.Node, capacity.Node)
	}
	if decision.Ranking.Metric != capacity.Ranking.Metric || decision.Ranking.DecisiveBy != models.RankingCriterionAllocatableCapacity {
		t.Fatalf("degraded ranking = %#v, capacity ranking = %#v", decision.Ranking, capacity.Ranking)
	}
	if line := reasoningLine(t, decision.Reasoning, "runner-up \"timed\" ranking metric:"); !strings.Contains(line, "allocatable_ram = ") {
		t.Fatalf("runner-up line = %q", line)
	}
	explanation := ExplainPlacement(reqs, nodes, st)
	if len(explanation.Eligible) != 2 || explanation.Eligible[0].Node != "untimed" {
		t.Fatalf("explanation order = %#v", explanation.Eligible)
	}
	for _, candidate := range explanation.Eligible {
		if candidate.Metric.Name != RankingMetricAllocRAM {
			t.Fatalf("%s metric = %#v", candidate.Node, candidate.Metric)
		}
	}
}

// When allocatable RAM ties, the degraded set must still report the later
// capacity key that decided the sort, not fall through to the node name.
func TestFastestDegradedUsesLaterCapacityKeys(t *testing.T) {
	alpha := nodeComplete("alpha", 4000, "none", "git")
	beta := nodeComplete("beta", 4000, "none", "git")
	reqs := fastestReqs()
	st := &state.ClusterState{}
	putObservation(st, "beta", reqs, 100, nil)

	decision := SelectBestNode(reqs, []models.NodeFacts{alpha, beta}, st)
	requireDegraded(t, decision, "alpha")
	if decision.Node != "beta" || decision.Ranking.DecisiveBy != models.RankingCriterionEmpiricalHistory || decision.Ranking.TieBreak == nil {
		t.Fatalf("node=%q ranking=%#v", decision.Node, decision.Ranking)
	}
	reasoningLine(t, decision.Reasoning, "capacity tied; empirical_history")
}

func TestFastestUnusableObservationsAreMissing(t *testing.T) {
	reqs := fastestReqs()
	nodes := []models.NodeFacts{
		nodeComplete("zero", 4000, "none", "git"),
		nodeComplete("stale", 4000, "none", "git"),
		nodeComplete("failed", 4000, "none", "git"),
		nodeComplete("absent", 4000, "none", "git"),
	}
	st := &state.ClusterState{}
	putObservation(st, "zero", reqs, 0, nil)
	putObservation(st, "stale", reqs, 100, func(o *models.ExecutionObservation) {
		o.ObservedAt = time.Now().UTC().Add(-(state.ObservationStaleAfter + time.Minute))
	})
	putObservation(st, "failed", reqs, 100, func(o *models.ExecutionObservation) { o.LastSuccess = false })

	requireDegraded(t, SelectBestNode(reqs, nodes, st), "absent, failed, stale, zero")
	requireDegraded(t, SelectBestNode(reqs, nodes, nil), "absent, failed, stale, zero")

	// Each kind alone also degrades a set whose other node has a time.
	timed := nodeComplete("timed", 4000, "none", "git")
	putObservation(st, "timed", reqs, 100, nil)
	for _, node := range nodes {
		t.Run(node.Name, func(t *testing.T) {
			requireDegraded(t, SelectBestNode(reqs, []models.NodeFacts{timed, node}, st), node.Name)
		})
	}
}

func TestFastestOnlyCandidate(t *testing.T) {
	reqs := fastestReqs()
	nodes := []models.NodeFacts{nodeComplete("solo", 4000, "none", "git")}

	degraded := SelectBestNode(reqs, nodes, nil)
	requireDegraded(t, degraded, "solo")
	if degraded.Ranking.DecisiveBy != models.RankingCriterionOnlyCandidate {
		t.Fatalf("ranking = %#v", degraded.Ranking)
	}

	st := &state.ClusterState{}
	putObservation(st, "solo", reqs, 250, nil)
	timed := SelectBestNode(reqs, nodes, st)
	requireNotDegraded(t, timed)
	if timed.Ranking.DecisiveBy != models.RankingCriterionOnlyCandidate || timed.Ranking.Metric.Name != RankingMetricPredictedCompletionTime || timed.Ranking.Metric.Value != 0.25 {
		t.Fatalf("ranking = %#v", timed.Ranking)
	}
}

func TestFastestOmitsCapacityFavoredProse(t *testing.T) {
	favored := []string{"empirical history favored", "resident model locality favored", "lower cluster reservation share favored"}
	alpha := nodeComplete("alpha", 5000, "none", "git")
	alpha.Resources.RAMTotalMB = 16384
	alpha.RAMReservedMB = 1000
	alpha.ResidentModels = []models.ResidentModel{{Name: "test-model", Runtime: "ollama"}}
	beta := nodeComplete("beta", 7000, "none", "git")
	beta.Resources.RAMTotalMB = 16384
	beta.RAMReservedMB = 3000
	nodes := []models.NodeFacts{beta, alpha}

	reqs := fastestReqs()
	reqs.PreferredBackends = []string{"ollama"}
	st := &state.ClusterState{}
	putObservation(st, "alpha", reqs, 100, nil)
	putObservation(st, "beta", reqs, 200, nil)

	// The degraded path and capacity keep the sentences; that also proves the
	// fixture would produce them.
	untimed := nodeComplete("untimed", 3000, "none", "git")
	degraded := SelectBestNode(reqs, append([]models.NodeFacts{untimed}, nodes...), st)
	requireDegraded(t, degraded, "untimed")
	for _, sentence := range favored {
		reasoningLine(t, degraded.Reasoning, sentence)
	}

	decision := SelectBestNode(reqs, nodes, st)
	requireNotDegraded(t, decision)
	if decision.Node != "alpha" {
		t.Fatalf("selected %q", decision.Node)
	}
	for _, line := range decision.Reasoning {
		for _, sentence := range favored {
			if strings.Contains(line, sentence) {
				t.Fatalf("fastest reasoning contains %q", line)
			}
		}
	}
	for _, kept := range []string{"ranking objective: fastest (explicit)", "ranking metric: predicted_completion_time = 0.100s (empirical)", "decisive criterion: predicted_completion_time", "diagnostic suitability:"} {
		reasoningLine(t, decision.Reasoning, kept)
	}
}

func TestFastestIgnoresIneligibleNodes(t *testing.T) {
	reqs := fastestReqs()
	alpha := nodeComplete("alpha", 4000, "none", "git")
	beta := nodeComplete("beta", 8000, "none", "git")
	noTool := nodeComplete("no-tool", 8000, "none")
	tooBig := nodeComplete("too-big", 4000, "none", "git")
	nodes := []models.NodeFacts{alpha, beta, noTool, tooBig}

	st := &state.ClusterState{}
	putObservation(st, "alpha", reqs, 100, nil)
	putObservation(st, "beta", reqs, 200, nil)
	putObservation(st, "too-big", reqs, 1, func(o *models.ExecutionObservation) { o.ObservedRSSMB = 100000 })
	decision := SelectBestNode(reqs, nodes, st)
	requireNotDegraded(t, decision)
	if decision.Node != "alpha" {
		t.Fatalf("selected %q", decision.Node)
	}

	// A time on an ineligible node does not stand in for a feasible one.
	st = &state.ClusterState{}
	putObservation(st, "alpha", reqs, 100, nil)
	putObservation(st, "no-tool", reqs, 100, nil)
	requireDegraded(t, SelectBestNode(reqs, nodes[:3], st), "beta")
}

func TestOtherObjectivesNeverDegrade(t *testing.T) {
	nodes := []models.NodeFacts{nodeComplete("alpha", 4000, "none", "git"), nodeComplete("beta", 8000, "none", "git")}
	for _, objective := range []models.PlacementObjective{"", models.PlacementObjectiveCapacity, models.PlacementObjectiveSpread, models.PlacementObjectiveHeadroom} {
		reqs := fastestReqs()
		reqs.Objective = objective
		requireNotDegraded(t, SelectBestNode(reqs, nodes, nil))
	}
}

// Every unmatched description shares one scope, so its history cannot predict
// this task even when it is fresh and successful on every node.
func TestFastestUnclassifiedWorkloadDegrades(t *testing.T) {
	const want = "workload is unclassified, so recorded times may belong to other tasks"
	nodes := []models.NodeFacts{nodeComplete("quick", 4000, "none", "git"), nodeComplete("roomy", 8000, "none", "git")}
	for _, class := range []models.WorkloadClass{"", models.ClassUnknown} {
		t.Run("class="+string(class), func(t *testing.T) {
			reqs := fastestReqs()
			reqs.Workload.Class = class
			st := &state.ClusterState{}
			putObservation(st, "quick", reqs, 100, nil)
			putObservation(st, "roomy", reqs, 200, nil)
			d := SelectBestNode(reqs, nodes, st)
			if !d.OK || d.Node != "roomy" || d.Ranking.DegradedTo != models.PlacementObjectiveCapacity || d.Ranking.Degradation != want {
				t.Fatalf("node=%q ranking=%#v", d.Node, d.Ranking)
			}
			reasoningLine(t, d.Reasoning, "fastest degraded to capacity: "+want)
			for _, c := range ExplainPlacement(reqs, nodes, st).Eligible {
				if c.Metric.Name != RankingMetricAllocRAM {
					t.Fatalf("%s metric = %#v", c.Node, c.Metric)
				}
			}
		})
	}
}
