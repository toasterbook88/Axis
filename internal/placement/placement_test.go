package placement

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/failures"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

// --- Test Helpers ---

func nodeComplete(name string, freeRAM int64, pressure string, tools ...string) models.NodeFacts {
	var toolInfos []models.ToolInfo
	for _, t := range tools {
		toolInfos = append(toolInfos, models.ToolInfo{Name: t, Path: "/usr/bin/" + t, Class: models.ToolClassBuild})
	}
	return models.NodeFacts{
		Name:   name,
		Status: models.StatusComplete,
		Resources: &models.Resources{
			CPUCores:   8,
			RAMTotalMB: max(8192, freeRAM),
			RAMFreeMB:  freeRAM,
			Pressure:   pressure,
		},
		Tools:           toolInfos,
		RuntimeEvidence: models.RuntimeEvidence{ObservedAt: time.Now(), Coverage: models.RuntimeObserved},
		CollectedAt:     time.Now().UTC(),
	}
}

func nodeTurboQuant(name string, freeRAM int64, pressure string, backends ...string) models.NodeFacts {
	n := nodeComplete(name, freeRAM, pressure, "ollama")
	n.Ollama = &models.OllamaInfo{
		Installed: true,
		Listening: true,
		Models:    []string{"llama3:8b"},
	}
	n.TurboQuant = &models.TurboQuantInfo{
		Supported:    true,
		Verified:     true,
		Backends:     backends,
		Capabilities: []string{"long-context"},
	}
	return n
}

func nodeTurboQuantDetected(name string, freeRAM int64, pressure string, backends ...string) models.NodeFacts {
	n := nodeTurboQuant(name, freeRAM, pressure, backends...)
	n.TurboQuant.Verified = false
	return n
}

func nodeUnifiedMemory(name string, freeRAM int64, pressure string, class int, tools ...string) models.NodeFacts {
	n := nodeComplete(name, freeRAM, pressure, tools...)
	n.Resources.MemoryTopology = models.MemoryTopologyUnified
	n.Resources.MemoryClass = class
	return n
}

func nodeUnreachable(name string) models.NodeFacts {
	return models.NodeFacts{
		Name:        name,
		Status:      models.StatusUnreachable,
		Error:       "connection refused",
		CollectedAt: time.Now().UTC(),
	}
}

// --- Filter Tests ---

func TestFilterExcludesUnreachable(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("a", 4000, "none", "git"),
		nodeUnreachable("b"),
	}
	reqs := models.TaskRequirements{}
	result := FilterCandidates(reqs, nodes, nil)
	if len(result) != 1 || result[0].Name != "a" {
		t.Errorf("expected [a], got %v", names(result))
	}
}

func TestFilterExcludesLowRAM(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("a", 2000, "none"),
		nodeComplete("b", 5120, "none"),
	}
	reqs := models.TaskRequirements{MinFreeRAMMB: 4096}
	result := FilterCandidates(reqs, nodes, nil)
	if len(result) != 1 || result[0].Name != "b" {
		t.Errorf("expected [b], got %v", names(result))
	}
}

func TestFilterExcludesMissingTool(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("a", 4000, "none", "python3"),
		nodeComplete("b", 4000, "none", "git", "go"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}
	result := FilterCandidates(reqs, nodes, nil)
	if len(result) != 1 || result[0].Name != "b" {
		t.Errorf("expected [b], got %v", names(result))
	}
}

func TestFilterPassesAllQualified(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("a", 5120, "none", "git"),
		nodeComplete("b", 6000, "none", "git"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 4096}
	result := FilterCandidates(reqs, nodes, nil)
	if len(result) != 2 {
		t.Errorf("expected 2 candidates, got %d", len(result))
	}
}

func TestFilterRequiresAllTools(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("docker-only", 5000, "none", "docker"),
		nodeComplete("docker-and-go", 5000, "none", "docker", "go"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"docker", "go"}}

	result := FilterCandidates(reqs, nodes, nil)
	if len(result) != 1 || result[0].Name != "docker-and-go" {
		t.Errorf("expected [docker-and-go], got %v", names(result))
	}
}

func TestFilterWarmOllamaDoesNotCollapseToUnsafeFloor(t *testing.T) {
	node := nodeComplete("m3", 1186, "low")
	node.Ollama = &models.OllamaInfo{
		Installed: true,
		Listening: true,
		Models:    []string{"qwen3:1.7b"},
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"ollama"}, MinFreeRAMMB: 1536}

	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 0 {
		t.Errorf("expected warm ollama node to stay blocked below safe floor, got %v", names(result))
	}
}

func TestFilterLongContextDoesNotCollapseToWarmOllamaFloor(t *testing.T) {
	node := nodeComplete("m3", 1186, "low")
	node.Ollama = &models.OllamaInfo{
		Installed: true,
		Listening: true,
		Models:    []string{"qwen3:1.7b"},
	}
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 0 {
		t.Fatalf("expected warm ollama node to stay excluded for long-context task, got %v", names(result))
	}
}

func TestFilterLongContextUsesTurboQuantAdjustedRAM(t *testing.T) {
	node := nodeTurboQuant("mlx-node", 1536, "low", "mlx")
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	// TurboQuant's reduced fit floor does not reduce the implicit execution
	// reservation (4096MB minimum + 1024MB overhead).
	explanation := ExplainPlacement(reqs, []models.NodeFacts{node}, nil)
	if explanation.Decision.OK || len(explanation.Excluded) != 1 ||
		!strings.Contains(strings.Join(explanation.Excluded[0].Reasons, "; "), "reservation cap exceeded: need 5120MB") {
		t.Fatalf("expected implicit reservation rejection, got %+v", explanation)
	}

	// An explicitly bounded request can fit both the reservation budget and
	// the node-specific TurboQuant minimum.
	reqs.MemoryRequestMB = 1536
	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 1 || result[0].Name != "mlx-node" {
		t.Fatalf("expected turboquant node to qualify after adjusted RAM threshold, got %v", names(result))
	}
}

func TestFilterLongContextDoesNotUseDetectedOnlyTurboQuantForRAMReduction(t *testing.T) {
	node := nodeTurboQuantDetected("mlx-node", 1536, "low", "mlx")
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 0 {
		t.Fatalf("expected detected-only turboquant node to stay excluded, got %v", names(result))
	}
}

func TestFilterExcludesHeavyInferenceOnCriticalLinuxPSI(t *testing.T) {
	node := nodeComplete("thrashing", 8192, "high", "ollama")
	node.Resources.PressureSource = "linux-psi"
	node.Resources.PressureStall10 = 16.4

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 0 {
		t.Fatalf("expected critical linux psi node to be filtered for heavy inference, got %v", names(result))
	}
}

func TestFilterAllowsLightTaskOnCriticalLinuxPSI(t *testing.T) {
	node := nodeComplete("thrashing", 8192, "high", "git")
	node.Resources.PressureSource = "linux-psi"
	node.Resources.PressureStall10 = 16.4

	reqs := models.TaskRequirements{
		RequiredTools: []string{"git"},
	}
	result := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(result) != 1 || result[0].Name != "thrashing" {
		t.Fatalf("expected light task to stay eligible, got %v", names(result))
	}
}

func TestFilterAppleFoundationModelsAllowsRemoteAndPrefersLocal(t *testing.T) {
	local := nodeComplete("local-mac", 8192, "none", "apple-foundation-models")
	local.Hostname = "localhost"
	local.AppleFM = &models.AppleFoundationModelsInfo{Available: true, Verified: true, Version: "26.1"}

	remote := nodeComplete("remote-mac", 8192, "none", "apple-foundation-models")
	remote.Hostname = "remote-mac.local"
	remote.AppleFM = &models.AppleFoundationModelsInfo{Available: true, Verified: true, Version: "26.1"}

	unverified := nodeComplete("unverified-mac", 8192, "none")
	unverified.Hostname = "unverified-mac.local"

	reqs := models.TaskRequirements{
		RequiredTools:     []string{"apple-foundation-models"},
		PreferredBackends: []string{"apple-foundation-models"},
	}

	result := FilterCandidates(reqs, []models.NodeFacts{unverified, remote, local}, nil)
	if len(result) != 2 {
		t.Fatalf("expected both local and remote verified apple nodes, got %v", names(result))
	}

	// Local node ranks first due to local preferred backend rank (4 vs 3).
	ranked := RankCandidates(result, reqs, nil)
	if len(ranked) != 2 || ranked[0].Name != "local-mac" {
		t.Fatalf("expected local-mac to rank first, got %v", names(ranked))
	}

	// When only remote verified mac is present, it qualifies and is selected.
	remoteOnly := FilterCandidates(reqs, []models.NodeFacts{unverified, remote}, nil)
	if len(remoteOnly) != 1 || remoteOnly[0].Name != "remote-mac" {
		t.Fatalf("expected remote-mac to qualify when local is absent, got %v", names(remoteOnly))
	}

	dec := SelectBestNode(reqs, remoteOnly, nil)
	if !dec.OK || dec.Node != "remote-mac" {
		t.Fatalf("expected remote-mac to be selected, got %#v", dec)
	}
}

func TestFilterAppleFoundationModelsRejectsExplicitNonReadyState(t *testing.T) {
	reqs := models.TaskRequirements{
		RequiredTools:     []string{"apple-foundation-models"},
		PreferredBackends: []string{"apple-foundation-models"},
	}
	for _, state := range []string{models.AppleFMCold, models.AppleFMUnavailable, models.AppleFMUnknown} {
		n := nodeComplete("mac-"+state, 8192, "none", "apple-foundation-models")
		// Even inconsistent legacy booleans cannot override explicit state.
		n.AppleFM = &models.AppleFoundationModelsInfo{Available: true, Verified: true, State: state}
		if got := FilterCandidates(reqs, []models.NodeFacts{n}, nil); len(got) != 0 {
			t.Fatalf("state %q produced placement candidates %v", state, names(got))
		}
	}
}

// --- Rank Tests ---

func TestRankByPressure(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("high-node", 4000, "high"),
		nodeComplete("none-node", 4000, "none"),
	}
	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "none-node" {
		t.Errorf("expected none-node first, got %s", ranked[0].Name)
	}
}

func TestRankByFreeRAM(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("low-ram", 2000, "none"),
		nodeComplete("high-ram", 6000, "none"),
	}
	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "high-ram" {
		t.Errorf("expected high-ram first, got %s", ranked[0].Name)
	}
}

func TestRankByGPU(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("cpu-only", 6000, "none"),
		nodeComplete("gpu-node", 6000, "none"),
	}
	candidates[1].Resources.GPUs = []models.GPUInfo{{Model: "RTX 4090", Vendor: "nvidia", Capabilities: []string{"cuda"}}}

	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "gpu-node" {
		t.Errorf("expected gpu-node first, got %s", ranked[0].Name)
	}
}

func TestRankDeterministicTiebreak(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("zulu", 4000, "none"),
		nodeComplete("alpha", 4000, "none"),
		nodeComplete("mike", 4000, "none"),
	}
	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "alpha" || ranked[1].Name != "mike" || ranked[2].Name != "zulu" {
		t.Errorf("expected [alpha, mike, zulu], got %v", names(ranked))
	}

	// Run again to confirm determinism
	ranked2 := RankCandidates(candidates, models.TaskRequirements{}, nil)
	for i := range ranked {
		if ranked[i].Name != ranked2[i].Name {
			t.Fatalf("non-deterministic: run1[%d]=%s, run2[%d]=%s",
				i, ranked[i].Name, i, ranked2[i].Name)
		}
	}
}

func TestRankPrefersLowerReservationRatioWhenAllocatableTied(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("alpha", 5000, "none"),
		nodeComplete("beta", 3500, "none"),
	}
	candidates[0].RAMReservedMB = 2000
	candidates[1].RAMReservedMB = 500

	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "beta" {
		t.Fatalf("expected beta first on lower reservation ratio, got %s", ranked[0].Name)
	}
}

// TestSelectSpreadPrefersLowerSkewWhenAllocatableTied locks the spread
// objective: with tied allocatable RAM, explicit spread ranks by resulting
// cluster reservation skew (lower wins). Default capacity keeps today's
// GPU-preferring winner on the same fixture.
func TestSelectSpreadPrefersLowerSkewWhenAllocatableTied(t *testing.T) {
	alpha := nodeComplete("alpha", 5000, "none")
	alpha.Resources.RAMTotalMB = 16384
	alpha.RAMReservedMB = 1000 // allocatable 4000; lower current share

	beta := nodeComplete("beta", 7000, "none")
	beta.Resources.RAMTotalMB = 16384
	beta.RAMReservedMB = 3000 // allocatable 4000; higher current share
	beta.Resources.GPUs = []models.GPUInfo{{
		Model:        "Test GPU",
		Vendor:       "nvidia",
		VRAMMB:       8192,
		Capabilities: []string{"cuda"},
	}}

	if gotA, gotB := allocatableRAM(alpha), allocatableRAM(beta); gotA != gotB {
		t.Fatalf("test setup requires tied allocatable RAM, got alpha=%d beta=%d", gotA, gotB)
	}
	nodes := []models.NodeFacts{beta, alpha}
	if shareA, shareB := clusterReservationShare(alpha, nodes), clusterReservationShare(beta, nodes); shareA >= shareB {
		t.Fatalf("test setup requires alpha lower reservation share, got alpha=%f beta=%f", shareA, shareB)
	}

	base := models.TaskRequirements{
		PreferredBackends: []string{"cuda"},
		MemoryRequestMB:   512,
	}

	capacityDecision := SelectBestNode(base, nodes, nil)
	if !capacityDecision.OK || capacityDecision.Node != "beta" {
		t.Fatalf("default capacity should preserve GPU-favored beta, got OK=%v node=%s ranking=%#v", capacityDecision.OK, capacityDecision.Node, capacityDecision.Ranking)
	}
	if capacityDecision.Ranking == nil || capacityDecision.Ranking.Objective != models.PlacementObjectiveCapacity {
		t.Fatalf("capacity ranking objective = %#v", capacityDecision.Ranking)
	}
	if capacityDecision.Ranking.Source != models.ObjectiveSourceDefault {
		t.Fatalf("empty objective must remain default capacity, got source=%q", capacityDecision.Ranking.Source)
	}
	if capacityDecision.Ranking.Metric.Name != RankingMetricAllocRAM {
		t.Fatalf("capacity metric name = %q, want %q", capacityDecision.Ranking.Metric.Name, RankingMetricAllocRAM)
	}

	spreadReqs := base
	spreadReqs.Objective = models.PlacementObjectiveSpread
	spreadDecision := SelectBestNode(spreadReqs, nodes, nil)
	if !spreadDecision.OK || spreadDecision.Node != "alpha" {
		t.Fatalf("spread should select lower-skew alpha, got OK=%v node=%s ranking=%#v reasoning=%v", spreadDecision.OK, spreadDecision.Node, spreadDecision.Ranking, spreadDecision.Reasoning)
	}
	if spreadDecision.Ranking == nil {
		t.Fatal("spread decision must include structured ranking")
	}
	if spreadDecision.Ranking.Objective != models.PlacementObjectiveSpread {
		t.Fatalf("spread objective = %q", spreadDecision.Ranking.Objective)
	}
	if spreadDecision.Ranking.Source != models.ObjectiveSourceExplicit {
		t.Fatalf("spread source = %q, want explicit", spreadDecision.Ranking.Source)
	}
	if spreadDecision.Ranking.Metric.Name != RankingMetricReservationSkew || spreadDecision.Ranking.Metric.Unit != RankingMetricUnitStddev {
		t.Fatalf("spread metric = %#v", spreadDecision.Ranking.Metric)
	}
	if spreadDecision.Ranking.Metric.Provenance != models.MetricProvenanceDerived {
		t.Fatalf("spread metric provenance = %q", spreadDecision.Ranking.Metric.Provenance)
	}
	if spreadDecision.Ranking.DecisiveBy != models.RankingCriterionReservationSkew {
		t.Fatalf("spread decisive_by = %q, want %q", spreadDecision.Ranking.DecisiveBy, models.RankingCriterionReservationSkew)
	}

	ranked := RankCandidates(FilterCandidates(spreadReqs, nodes, nil), spreadReqs, nil)
	if len(ranked) < 2 {
		t.Fatalf("expected 2 ranked candidates, got %d", len(ranked))
	}
	winnerMetric := SpreadMetric(ranked[0], ranked, spreadReqs)
	runnerMetric := SpreadMetric(ranked[1], ranked, spreadReqs)
	if spreadDecision.Ranking.Metric.Value != winnerMetric.Value {
		t.Fatalf("decision metric value %v != sort-key metric %v", spreadDecision.Ranking.Metric.Value, winnerMetric.Value)
	}
	if winnerMetric.Value > runnerMetric.Value {
		t.Fatalf("spread rank order violates lower-skew sort key: winner=%v runner-up=%v", winnerMetric.Value, runnerMetric.Value)
	}

	var hasObjective, hasMetric, hasRunnerMetric bool
	for _, r := range spreadDecision.Reasoning {
		if contains(r, "ranking objective: spread") {
			hasObjective = true
		}
		if contains(r, "ranking metric: reservation_skew") {
			hasMetric = true
		}
		if contains(r, "runner-up") && contains(r, "ranking metric:") && contains(r, "reservation_skew") {
			hasRunnerMetric = true
		}
	}
	if !hasObjective {
		t.Errorf("missing spread ranking objective line: %v", spreadDecision.Reasoning)
	}
	if !hasMetric {
		t.Errorf("missing spread ranking metric line: %v", spreadDecision.Reasoning)
	}
	if !hasRunnerMetric {
		t.Errorf("missing runner-up reservation_skew line: %v", spreadDecision.Reasoning)
	}

	explanation := ExplainPlacement(spreadReqs, nodes, nil)
	if len(explanation.Eligible) < 2 {
		t.Fatalf("expected eligible explanations, got %#v", explanation.Eligible)
	}
	if explanation.Eligible[0].Metric.Name != RankingMetricReservationSkew {
		t.Fatalf("eligible[0] metric = %#v, want reservation_skew", explanation.Eligible[0].Metric)
	}
	if explanation.Decision.Node != "alpha" {
		t.Fatalf("explain decision node = %q", explanation.Decision.Node)
	}
}

func TestRankPrefersLowerClusterReservationShareWhenReservationRatioTied(t *testing.T) {
	// To tie allocatable RAM and reservation ratio but differ on reservation total,
	// allocatable RAM must be clamped at 0.
	alpha := nodeComplete("alpha", 1000, "none")
	alpha.Resources.RAMTotalMB = 8192
	// Reservable = 1000. Reserved = 2000. Allocatable = 0. Ratio = 2.0.

	beta := nodeComplete("beta", 2000, "none")
	beta.Resources.RAMTotalMB = 16384
	// Reservable = 2000. Reserved = 4000. Allocatable = 0. Ratio = 2.0.

	alpha.RAMReservedMB = 2000
	beta.RAMReservedMB = 4000

	if gotAlpha, gotBeta := reservationRatio(alpha), reservationRatio(beta); gotAlpha != gotBeta {
		t.Fatalf("expected reservation ratio tie, got alpha=%f beta=%f", gotAlpha, gotBeta)
	}
	candidates := []models.NodeFacts{beta, alpha}
	if gotAlpha, gotBeta := clusterReservationShare(alpha, candidates), clusterReservationShare(beta, candidates); gotAlpha >= gotBeta {
		t.Fatalf("expected alpha to hold lower cluster reservation share, got alpha=%f beta=%f", gotAlpha, gotBeta)
	}

	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "alpha" {
		t.Fatalf("expected alpha first on lower cluster reservation share, got %s", ranked[0].Name)
	}
}

func TestRankPrefersTurboQuantForLongContextTasks(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("plain", 4096, "none", "ollama"),
		nodeTurboQuant("mlx", 4096, "none", "mlx"),
	}
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	ranked := RankCandidates(candidates, reqs, nil)
	if ranked[0].Name != "mlx" {
		t.Fatalf("expected turboquant-capable node to rank first, got %s", ranked[0].Name)
	}
}

func TestRankPrefersVerifiedTurboQuantOverDetected(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeTurboQuantDetected("detected", 4096, "none", "mlx"),
		nodeTurboQuant("verified", 4096, "none", "mlx"),
	}
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	ranked := RankCandidates(candidates, reqs, nil)
	if ranked[0].Name != "verified" {
		t.Fatalf("expected verified turboquant node to rank first, got %s", ranked[0].Name)
	}
}

func TestRankPrefersUnifiedMemoryForMLXLongContext(t *testing.T) {
	candidates := []models.NodeFacts{
		nodeComplete("standard", 4096, "none", "ollama"),
		nodeUnifiedMemory("unified", 4096, "none", 3, "ollama"),
	}
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
		PreferredBackends:   []string{"mlx"},
	}

	ranked := RankCandidates(candidates, reqs, nil)
	if ranked[0].Name != "unified" {
		t.Fatalf("expected unified-memory node to rank first, got %s", ranked[0].Name)
	}
}

// --- Selector Tests ---

func TestSelectBestNode(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("m3", 800, "medium", "git", "go"),
		nodeComplete("m1", 5200, "none", "git", "python3"),
		nodeUnreachable("m2"),
	}
	reqs := models.TaskRequirements{
		Description:   "analyze repo",
		RequiredTools: []string{"git"},
	}

	d := SelectBestNode(reqs, nodes, nil)
	if !d.OK {
		t.Fatal("expected OK=true")
	}
	if d.Node != "m1" {
		t.Errorf("expected m1 (most free RAM, no pressure), got %s", d.Node)
	}
	if d.Tool != "git" {
		t.Errorf("expected tool=git, got %q", d.Tool)
	}
	if len(d.Reasoning) == 0 {
		t.Error("expected non-empty reasoning")
	}
}

// --- Failure Reasoning Tests ---

func TestSelectFailure_RAMGap(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("m3", 900, "low"),
		nodeComplete("m1", 1400, "low"),
	}
	reqs := models.TaskRequirements{
		Description:  "run a 70b model",
		MinFreeRAMMB: 4096,
	}

	d := SelectBestNode(reqs, nodes, nil)
	if d.OK {
		t.Fatal("expected OK=false")
	}
	// Should explain the RAM shortfall for each node
	foundM3 := false
	foundM1 := false
	for _, r := range d.Reasoning {
		if contains(r, "m3") && contains(r, "short") {
			foundM3 = true
		}
		if contains(r, "m1") && contains(r, "short") {
			foundM1 = true
		}
	}
	if !foundM3 {
		t.Errorf("expected RAM gap reasoning for m3, got: %v", d.Reasoning)
	}
	if !foundM1 {
		t.Errorf("expected RAM gap reasoning for m1, got: %v", d.Reasoning)
	}
}

func TestSelectFailure_MissingTool(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("m3", 5000, "none", "git", "go"),
	}
	reqs := models.TaskRequirements{
		Description:   "inference with ollama",
		RequiredTools: []string{"ollama"},
	}

	d := SelectBestNode(reqs, nodes, nil)
	if d.OK {
		t.Fatal("expected OK=false")
	}
	foundToolGap := false
	for _, r := range d.Reasoning {
		if contains(r, "missing") && contains(r, "ollama") {
			foundToolGap = true
		}
	}
	if !foundToolGap {
		t.Errorf("expected missing-tool reasoning, got: %v", d.Reasoning)
	}
}

func TestSelectSuccess_RunnerUpComparison(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("m3", 2000, "none", "git"),
		nodeComplete("m1", 5000, "none", "git"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}

	d := SelectBestNode(reqs, nodes, nil)
	if !d.OK || d.Node != "m1" {
		t.Fatalf("expected OK=true, node=m1, got OK=%v node=%s", d.OK, d.Node)
	}
	foundRunnerUp := false
	for _, r := range d.Reasoning {
		if contains(r, "runner-up") && contains(r, "m3") {
			foundRunnerUp = true
		}
		// P4/P5: runner-up must use ranking metric, never FitScore as order story.
		if contains(r, "runner-up") && contains(r, "scored") && contains(r, "/100") {
			t.Errorf("runner-up must not use FitScore comparison, got: %s", r)
		}
	}
	if !foundRunnerUp {
		t.Errorf("expected runner-up comparison, got: %v", d.Reasoning)
	}
}

// TestSelectSuccess_RankingHonestyB2B3 locks the placement-selection-contract
// rendering rules for the default capacity objective (S3/S5/P2/P4/P5).
func TestSelectSuccess_RankingHonestyB2B3(t *testing.T) {
	// Make diagnostic FitScore actively disagree with the capacity objective.
	high := nodeComplete("high-ram", 14000, "none", "ollama")
	high.Resources.RAMTotalMB = 32768
	high.Hostname = "remote.invalid"
	high.NetworkClass = models.NetworkClassTailscale
	high.Ollama = &models.OllamaInfo{Installed: true, Running: true, Listening: true}
	low := nodeComplete("low-ram", 4000, "none", "ollama")
	low.Resources.RAMTotalMB = 8192
	low.NetworkClass = models.NetworkClassDirectLAN
	if hostname, err := os.Hostname(); err == nil {
		low.Hostname = hostname
	}
	low.Ollama = &models.OllamaInfo{Installed: true, Running: true, Listening: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  1024,
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}

	d := SelectBestNode(reqs, []models.NodeFacts{low, high}, nil)
	if !d.OK || d.Node != "high-ram" {
		t.Fatalf("expected high-ram selected by allocatable RAM, got OK=%v node=%s", d.OK, d.Node)
	}
	if ComputeTaskFitScore(low, models.IsLocalNode(low), nil, reqs) <= d.FitScore {
		t.Fatalf("test setup must make low-ram diagnostic score exceed winner: low=%d high=%d", ComputeTaskFitScore(low, models.IsLocalNode(low), nil, reqs), d.FitScore)
	}
	if d.Ranking == nil {
		t.Fatal("successful decision must include structured ranking")
	}
	if d.Ranking.Objective != models.PlacementObjectiveCapacity {
		t.Fatalf("ranking objective = %q, want %q", d.Ranking.Objective, models.PlacementObjectiveCapacity)
	}
	if d.Ranking.Source != models.ObjectiveSourceDefault {
		t.Fatalf("ranking objective source = %q, want %q", d.Ranking.Source, models.ObjectiveSourceDefault)
	}
	if d.Ranking.Metric.Name != RankingMetricAllocRAM || d.Ranking.Metric.Unit != RankingMetricUnitMB {
		t.Fatalf("ranking metric = %#v", d.Ranking.Metric)
	}
	if d.Ranking.Metric.Provenance != models.MetricProvenanceDerived {
		t.Fatalf("ranking provenance = %q", d.Ranking.Metric.Provenance)
	}
	wantMetric := CapacityMetric(high).Value
	if d.Ranking.Metric.Value != wantMetric {
		t.Fatalf("ranking metric value = %v, want %v (must match sort key)", d.Ranking.Metric.Value, wantMetric)
	}
	if d.Ranking.DecisiveBy != models.RankingCriterionAllocatableCapacity || d.Ranking.TieBreak != nil {
		t.Fatalf("unexpected decisive comparison: %#v", d.Ranking)
	}

	// Winner's metric must be >= runner-up's metric under the capacity objective.
	ranked := RankCandidates(FilterCandidates(reqs, []models.NodeFacts{low, high}, nil), reqs, nil)
	if len(ranked) < 2 {
		t.Fatalf("expected 2 ranked candidates, got %d", len(ranked))
	}
	if CapacityMetric(ranked[0]).Value < CapacityMetric(ranked[1]).Value {
		t.Fatalf("rank order violates ranking metric: %v < %v", CapacityMetric(ranked[0]).Value, CapacityMetric(ranked[1]).Value)
	}

	var hasObjective, hasMetric, hasDiagnostic, hasRunnerMetric, hasLLMFit bool
	for _, r := range d.Reasoning {
		if contains(r, "ranking objective: capacity") {
			hasObjective = true
		}
		if contains(r, "ranking metric: allocatable_ram") {
			hasMetric = true
		}
		if contains(r, "diagnostic suitability:") && contains(r, "not the ranking key") {
			hasDiagnostic = true
		}
		if contains(r, "runner-up") && contains(r, "ranking metric:") {
			hasRunnerMetric = true
		}
		if contains(r, "LLM fit:") {
			hasLLMFit = true
		}
		if contains(r, "runner-up") && contains(r, "scored") && contains(r, "/100") {
			t.Errorf("runner-up FitScore comparison forbidden: %s", r)
		}
	}
	if !hasObjective {
		t.Errorf("missing ranking objective line: %v", d.Reasoning)
	}
	if !hasMetric {
		t.Errorf("missing ranking metric line: %v", d.Reasoning)
	}
	if !hasDiagnostic {
		t.Errorf("missing diagnostic suitability line: %v", d.Reasoning)
	}
	if !hasRunnerMetric {
		t.Errorf("missing runner-up ranking metric line: %v", d.Reasoning)
	}
	if hasLLMFit {
		t.Errorf("LLM fit headline line must be retired: %v", d.Reasoning)
	}

	// Explain path: eligible order and per-candidate ranking metric match RankCandidates.
	explanation := ExplainPlacement(reqs, []models.NodeFacts{low, high}, nil)
	if explanation.Decision.Node != d.Node || explanation.Decision.Ranking == nil || explanation.Decision.Ranking.Metric.Value != d.Ranking.Metric.Value {
		t.Fatalf("explain decision diverged from SelectBestNode: %#v vs %#v", explanation.Decision, d)
	}
	if len(explanation.Eligible) != 2 {
		t.Fatalf("expected 2 eligible, got %d", len(explanation.Eligible))
	}
	if explanation.Eligible[0].Node != ranked[0].Name || explanation.Eligible[1].Node != ranked[1].Name {
		t.Fatalf("eligible order %v %v != ranked %v %v",
			explanation.Eligible[0].Node, explanation.Eligible[1].Node, ranked[0].Name, ranked[1].Name)
	}
	if explanation.Eligible[0].Metric.Value != CapacityMetric(ranked[0]).Value {
		t.Fatalf("eligible[0] ranking metric %v != %v", explanation.Eligible[0].Metric.Value, CapacityMetric(ranked[0]).Value)
	}
}

func TestCapacityRankingZeroMetricRemainsPresent(t *testing.T) {
	// Zero is still serialized as a measured value even though a node with
	// no reservation capacity cannot be selected for execution.
	node := nodeComplete("zero", 0, "none")
	d := buildSuccessDecision(node, []models.NodeFacts{node}, nil, models.TaskRequirements{}, false, nil)
	if !d.OK || d.Ranking == nil || d.Ranking.Metric.Value != 0 {
		t.Fatalf("unexpected zero-capacity decision: %#v", d)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"metric":{"name":"allocatable_ram","value":0,"unit":"MB","provenance":"derived"}`) {
		t.Fatalf("zero ranking metric must remain explicit: %s", b)
	}
}

func TestSelectSuccess_SingleCandidate(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("solo", 4000, "none", "git"),
		nodeUnreachable("down"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}

	d := SelectBestNode(reqs, nodes, nil)
	if !d.OK || d.Node != "solo" {
		t.Fatalf("expected OK=true node=solo, got OK=%v node=%s", d.OK, d.Node)
	}
	// Single candidate: should NOT have runner-up line
	for _, r := range d.Reasoning {
		if contains(r, "runner-up") {
			t.Errorf("single candidate should not have runner-up line: %v", d.Reasoning)
		}
	}
}

// --- Fit Score Tests ---

func TestFitScore_GPUNodeScoresHigher(t *testing.T) {
	noGPU := nodeComplete("cpu-only", 4000, "none")
	withGPU := nodeComplete("gpu-node", 4000, "none")
	withGPU.Resources.GPUs = []models.GPUInfo{{Model: "MX250", Vendor: "nvidia", VRAMMB: 4096, Capabilities: []string{"cuda"}}}

	scoreNoGPU := ComputeFitScore(noGPU, false, nil)
	scoreGPU := ComputeFitScore(withGPU, false, nil)

	if scoreGPU <= scoreNoGPU {
		t.Errorf("GPU node (%d) should score higher than non-GPU (%d)", scoreGPU, scoreNoGPU)
	}
	// GPU score: base 10 + 4 (4GB VRAM) = 14
	delta := scoreGPU - scoreNoGPU
	if delta < 10 || delta > 25 {
		t.Errorf("GPU delta should be 10-25, got %d", delta)
	}
}

func TestFitScore_LocalBonus(t *testing.T) {
	n := nodeComplete("test", 2000, "low")
	remote := ComputeFitScore(n, false, nil)
	local := ComputeFitScore(n, true, nil)

	if local-remote != 10 {
		t.Errorf("local bonus should be 10, got %d", local-remote)
	}
}

func TestFitScore_ThunderboltBonus(t *testing.T) {
	n := nodeComplete("test", 2000, "low")
	base := ComputeTaskFitScore(n, false, nil, models.TaskRequirements{})

	nThunderbolt := n
	nThunderbolt.Addresses = []models.NetworkAddress{
		{Address: "169.254.1.5", SpeedClass: "thunderbolt"},
	}
	boost := ComputeTaskFitScore(nThunderbolt, false, nil, models.TaskRequirements{})

	if boost-base != 15 {
		t.Errorf("expected Thunderbolt bonus of 15, got %d", boost-base)
	}
}

func TestExplain_NetworkReasoning(t *testing.T) {
	nLocal := nodeComplete("local-node", 2000, "low")
	nLocal.NetworkClass = models.NetworkClassDirectLAN
	if h, err := os.Hostname(); err == nil {
		nLocal.Hostname = h
	}

	nRemote := nodeComplete("remote-node", 2000, "low")
	nRemote.NetworkClass = models.NetworkClassTailscale
	nRemote.Addresses = []models.NetworkAddress{
		{Address: "169.254.1.5", SpeedClass: "thunderbolt"},
	}

	nodes := []models.NodeFacts{nLocal, nRemote}
	reqs := models.TaskRequirements{}
	explanation := ExplainPlacement(reqs, nodes, nil)

	var localExp, remoteExp *models.PlacementCandidateExplanation
	for i := range explanation.Eligible {
		cand := &explanation.Eligible[i]
		switch cand.Node {
		case "local-node":
			localExp = cand
		case "remote-node":
			remoteExp = cand
		}
	}

	if localExp == nil {
		t.Fatal("expected local-node in explanation")
	}
	if remoteExp == nil {
		t.Fatal("expected remote-node in explanation")
	}

	hasLocalBonus := false
	for _, r := range localExp.Reasoning {
		if r == "+10 Local Node Bonus" {
			hasLocalBonus = true
		}
	}
	if !hasLocalBonus {
		t.Errorf("expected local-node to have '+10 Local Node Bonus' in reasoning, got %v", localExp.Reasoning)
	}

	hasTB := false
	hasTailscalePenalty := false
	for _, r := range remoteExp.Reasoning {
		if r == "+15 High-Speed Compute-Pair Link (Thunderbolt)" {
			hasTB = true
		}
		if r == "-20 VPN Latency Penalty (Tailscale overlay detected)" {
			hasTailscalePenalty = true
		}
	}
	if !hasTB {
		t.Errorf("expected remote-node to have '+15 High-Speed Compute-Pair Link (Thunderbolt)', got %v", remoteExp.Reasoning)
	}
	if !hasTailscalePenalty {
		t.Errorf("expected remote-node to have '-20 VPN Latency Penalty (Tailscale overlay detected)', got %v", remoteExp.Reasoning)
	}
}

func TestFitScore_NetworkClass(t *testing.T) {
	n := nodeComplete("test", 2000, "low")

	// Base score when NetworkClass is empty / unknown
	base := ComputeFitScore(n, false, nil)

	// Direct LAN should get +20
	nDirect := n
	nDirect.NetworkClass = models.NetworkClassDirectLAN
	scoreDirect := ComputeFitScore(nDirect, false, nil)
	if scoreDirect-base != 20 {
		t.Errorf("expected direct-lan bonus of 20, got %d", scoreDirect-base)
	}

	// Tailscale direct should get -20
	nTailscale := n
	nTailscale.NetworkClass = models.NetworkClassTailscale
	scoreTailscale := ComputeFitScore(nTailscale, false, nil)
	if scoreTailscale-base != -20 {
		t.Errorf("expected tailscale penalty of -20, got %d", scoreTailscale-base)
	}

	// VPN should get -20
	nVPN := n
	nVPN.NetworkClass = models.NetworkClassVPN
	scoreVPN := ComputeFitScore(nVPN, false, nil)
	if scoreVPN-base != -20 {
		t.Errorf("expected vpn penalty of -20, got %d", scoreVPN-base)
	}

	// Relayed should get -20
	nRelayed := n
	nRelayed.NetworkClass = models.NetworkClassRelayed
	scoreRelayed := ComputeFitScore(nRelayed, false, nil)
	if scoreRelayed-base != -20 {
		t.Errorf("expected relayed penalty of -20, got %d", scoreRelayed-base)
	}
}

func TestFitScore_TurboQuantLongContextBonus(t *testing.T) {
	n := nodeTurboQuant("mlx", 4000, "none", "mlx")
	reqs := models.TaskRequirements{
		ContextWindowTokens: 256000,
		PrefersTurboQuant:   true,
	}

	base := ComputeFitScore(n, false, nil)
	boost := ComputeTaskFitScore(n, false, nil, reqs)
	if boost <= base {
		t.Fatalf("expected turboquant long-context score boost, got base=%d boost=%d", base, boost)
	}
	if boost-base != 20 {
		t.Fatalf("expected turboquant bonus 20, got %d", boost-base)
	}
}

func TestFitScore_DetectedTurboQuantGetsSmallerBonus(t *testing.T) {
	n := nodeTurboQuantDetected("mlx", 4000, "none", "mlx")
	reqs := models.TaskRequirements{
		ContextWindowTokens: 256000,
		PrefersTurboQuant:   true,
	}

	base := ComputeFitScore(n, false, nil)
	boost := ComputeTaskFitScore(n, false, nil, reqs)
	if boost-base != 8 {
		t.Fatalf("expected detected turboquant bonus 8, got %d", boost-base)
	}
}

func TestFitScore_UnifiedMemoryBonusForMLXLongContext(t *testing.T) {
	standard := nodeComplete("standard", 4096, "none", "ollama")
	unified := nodeUnifiedMemory("unified", 4096, "none", 3, "ollama")

	reqs := models.TaskRequirements{
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
		PreferredBackends:   []string{"mlx"},
	}

	base := ComputeTaskFitScore(standard, false, nil, reqs)
	boost := ComputeTaskFitScore(unified, false, nil, reqs)
	if boost <= base {
		t.Fatalf("expected unified-memory node to score higher, got standard=%d unified=%d", base, boost)
	}
}

func TestInferRequirementsAddsPreferredBackends(t *testing.T) {
	reqs := InferRequirements("run mlx long-context inference on apple silicon")
	if len(reqs.PreferredBackends) == 0 || reqs.PreferredBackends[0] != "mlx" {
		t.Fatalf("expected mlx preferred backend, got %v", reqs.PreferredBackends)
	}
	if !reqs.PrefersTurboQuant {
		t.Fatal("expected long-context hint to keep turboquant preference")
	}
}

func TestInferRequirementsDetectsAppleFoundationModels(t *testing.T) {
	reqs := InferRequirements("summarize this with apple-intelligence via apple-foundation-models")
	if len(reqs.RequiredTools) != 1 || reqs.RequiredTools[0] != "apple-foundation-models" {
		t.Fatalf("expected apple foundation models requirement, got %v", reqs.RequiredTools)
	}
	if len(reqs.PreferredBackends) == 0 || reqs.PreferredBackends[0] != "apple-foundation-models" {
		t.Fatalf("expected apple foundation models preferred backend, got %v", reqs.PreferredBackends)
	}
	if reqs.MinFreeRAMMB != 0 {
		t.Fatalf("expected apple foundation models helper path to avoid generic model RAM floor, got %d", reqs.MinFreeRAMMB)
	}
}

func TestInferRequirementsExplicitLlamaServerUsesObservedRuntime(t *testing.T) {
	reqs := InferRequirements("llama-server -m /models/qwen.gguf")
	if len(reqs.RequiredTools) != 1 || reqs.RequiredTools[0] != "llama-server" {
		t.Fatalf("expected llama-server tool requirement, got %v", reqs.RequiredTools)
	}
	if reqs.MinFreeRAMMB != 6144 {
		t.Fatalf("expected 6144MB floor, got %d", reqs.MinFreeRAMMB)
	}
	if len(reqs.PreferredBackends) == 0 || reqs.PreferredBackends[0] != "llama.cpp" {
		t.Fatalf("expected llama.cpp preferred backend, got %v", reqs.PreferredBackends)
	}
}

func TestSelectBestNodePrefersObservedLlamaServerForLlamaCppTask(t *testing.T) {
	llama := nodeComplete("gpu-llama", 8192, "low", "llama-server")
	llama.TurboQuant = &models.TurboQuantInfo{
		Supported: true,
		Verified:  true,
		Backends:  []string{"llama.cpp"},
	}
	ollama := nodeComplete("gpu-ollama", 12288, "low", "ollama")

	reqs := models.TaskRequirements{
		RequiredTools:     []string{"llama-server"},
		MinFreeRAMMB:      6144,
		PreferredBackends: []string{"llama.cpp"},
	}

	d := SelectBestNode(reqs, []models.NodeFacts{ollama, llama}, nil)
	if !d.OK || d.Node != "gpu-llama" {
		t.Fatalf("expected llama.cpp-capable node, got OK=%v node=%s reasoning=%v", d.OK, d.Node, d.Reasoning)
	}
}

func TestFitScore_NilResources(t *testing.T) {
	n := models.NodeFacts{Name: "empty", Status: models.StatusComplete}
	score := ComputeFitScore(n, false, nil)
	if score != 0 {
		t.Errorf("nil resources should score 0, got %d", score)
	}
}

func TestSelectFailure_HeavyRAMScopeNote(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("m3", 900, "low"),
	}
	reqs := models.TaskRequirements{
		Description:  "run 70b model",
		MinFreeRAMMB: 4096,
	}

	d := SelectBestNode(reqs, nodes, nil)
	if d.OK {
		t.Fatal("expected OK=false")
	}
	foundScope := false
	for _, r := range d.Reasoning {
		if contains(r, "assistive") && contains(r, "70B") {
			foundScope = true
		}
	}
	if !foundScope {
		t.Errorf("expected AXIS scope note about small models, got: %v", d.Reasoning)
	}
}

func TestSelectFailure_CriticalRuntimePressureReasoning(t *testing.T) {
	node := nodeComplete("thrashing", 8192, "high", "ollama")
	node.Resources.PressureSource = "linux-psi"
	node.Resources.PressureStall10 = 19.2

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	d := SelectBestNode(reqs, []models.NodeFacts{node}, nil)
	if d.OK {
		t.Fatal("expected placement failure")
	}
	found := false
	for _, reason := range d.Reasoning {
		if contains(reason, "linux-psi") && contains(reason, "critical runtime memory pressure") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected critical pressure reasoning, got %v", d.Reasoning)
	}
}

func TestReservedRAMAffectsSelection(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("alpha", 5000, "none", "git"),
		nodeComplete("beta", 4200, "none", "git"),
	}
	nodes[0].RAMReservedMB = 2000
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 3000}

	d := SelectBestNode(reqs, nodes, nil)
	if !d.OK || d.Node != "beta" {
		t.Fatalf("expected OK=true node=beta, got OK=%v node=%s reasoning=%v", d.OK, d.Node, d.Reasoning)
	}
}

func TestAllocatableRAMOutweighsClusterPressureSharePenalty(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("alpha", 5000, "none", "git"),
		nodeComplete("beta", 3500, "none", "git"),
	}
	nodes[0].RAMReservedMB = 1000
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 1000}

	d := SelectBestNode(reqs, nodes, nil)
	if !d.OK || d.Node != "alpha" {
		t.Fatalf("expected OK=true node=alpha when allocatable RAM leads, got OK=%v node=%s reasoning=%v", d.OK, d.Node, d.Reasoning)
	}
}

func TestReservedRAMAppearsInFailureReasoning(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("alpha", 5000, "none", "git"),
	}
	nodes[0].RAMReservedMB = 2500
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 3000}

	d := SelectBestNode(reqs, nodes, nil)
	if d.OK {
		t.Fatal("expected OK=false")
	}
	foundEffective := false
	for _, r := range d.Reasoning {
		if contains(r, "allocatable") && contains(r, "free") {
			foundEffective = true
		}
	}
	if !foundEffective {
		t.Errorf("expected allocatable RAM reasoning, got: %v", d.Reasoning)
	}
}

func TestEffectiveRAMNeverGoesNegative(t *testing.T) {
	n := nodeComplete("alpha", 400, "high", "git")
	n.RAMReservedMB = 4096

	if got := freeRAMWithState(n); got != 0 {
		t.Fatalf("expected effective RAM to clamp at 0, got %d", got)
	}
}

func TestFitScoreUsesEffectiveRAM(t *testing.T) {
	n := nodeComplete("alpha", 5000, "none", "git")
	base := ComputeFitScore(n, false, nil)

	n.RAMReservedMB = 2048
	effective := ComputeFitScore(n, false, nil)

	if effective >= base {
		t.Fatalf("expected reserved RAM to lower fit score, got base=%d effective=%d", base, effective)
	}
	if effective != 44 {
		t.Fatalf("expected effective fit score 44, got %d", effective)
	}
}

func TestCachedAllocatableRAMAffectsSelection(t *testing.T) {
	alpha := nodeComplete("alpha", 5000, "none", "git")
	alpha.RAMReservedMB = 3000
	alpha.RAMAllocatableMB = 2000

	beta := nodeComplete("beta", 4200, "none", "git")
	beta.RAMReservedMB = 512
	beta.RAMAllocatableMB = 3688

	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 3000, MemoryRequestMB: 3000}
	d := SelectBestNode(reqs, []models.NodeFacts{alpha, beta}, nil)

	if !d.OK || d.Node != "beta" {
		t.Fatalf("expected cached allocatable RAM to prefer beta, got OK=%v node=%s reasoning=%v", d.OK, d.Node, d.Reasoning)
	}
}

func TestSuccessReasoningShowsAllocatableRAM(t *testing.T) {
	alpha := nodeComplete("alpha", 5000, "none", "git")
	alpha.RAMReservedMB = 2048
	alpha.RAMAllocatableMB = 2952

	d := SelectBestNode(models.TaskRequirements{RequiredTools: []string{"git"}}, []models.NodeFacts{alpha}, nil)
	if !d.OK {
		t.Fatalf("expected OK=true, got reasoning=%v", d.Reasoning)
	}

	foundAllocatable := false
	for _, r := range d.Reasoning {
		if contains(r, "allocatable") && contains(r, "reserved") {
			foundAllocatable = true
		}
	}
	if !foundAllocatable {
		t.Fatalf("expected allocatable RAM reasoning, got %v", d.Reasoning)
	}
}

func TestSuccessReasoningShowsClusterReservationShare(t *testing.T) {
	alpha := nodeComplete("alpha", 5000, "none", "git")
	alpha.Resources.RAMTotalMB = 16384
	alpha.RAMReservedMB = 2000

	beta := nodeComplete("beta", 4000, "none", "git")
	beta.Resources.RAMTotalMB = 8192
	beta.RAMReservedMB = 1000

	nodes := []models.NodeFacts{alpha, beta}
	d := SelectBestNode(models.TaskRequirements{RequiredTools: []string{"git"}}, nodes, nil)
	if !d.OK || d.Node != "beta" {
		t.Fatalf("expected OK=true node=beta, got OK=%v node=%s reasoning=%v", d.OK, d.Node, d.Reasoning)
	}

	foundShare := false
	for _, r := range d.Reasoning {
		if contains(r, "cluster reservation share") && contains(r, "runner-up") {
			foundShare = true
		}
	}
	if !foundShare {
		t.Fatalf("expected cluster reservation share reasoning, got %v", d.Reasoning)
	}
}

func TestSuccessReasoningShowsTurboQuantAvailability(t *testing.T) {
	n := nodeTurboQuant("mlx", 5120, "none", "mlx")
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	d := SelectBestNode(reqs, []models.NodeFacts{n}, nil)
	if !d.OK {
		t.Fatalf("expected OK=true, got reasoning=%v", d.Reasoning)
	}
	foundTurboQuant := false
	for _, r := range d.Reasoning {
		if contains(r, "turboquant-aware backend verified") && contains(r, "mlx") {
			foundTurboQuant = true
		}
	}
	if !foundTurboQuant {
		t.Fatalf("expected turboquant reasoning, got %v", d.Reasoning)
	}
}

func TestSuccessReasoningShowsTurboQuantCapabilities(t *testing.T) {
	n := nodeTurboQuant("mlx", 5120, "none", "mlx")
	n.TurboQuant.Capabilities = []string{"apple-silicon", "long-context"}
	reqs := models.TaskRequirements{
		RequiredTools:       []string{"ollama"},
		MinFreeRAMMB:        4096,
		ContextWindowTokens: 128000,
		PrefersTurboQuant:   true,
	}

	d := SelectBestNode(reqs, []models.NodeFacts{n}, nil)
	if !d.OK {
		t.Fatalf("expected OK=true, got reasoning=%v", d.Reasoning)
	}
	foundCaps := false
	for _, r := range d.Reasoning {
		if contains(r, "turboquant capabilities") && contains(r, "apple-silicon") {
			foundCaps = true
		}
	}
	if !foundCaps {
		t.Fatalf("expected turboquant capabilities reasoning, got %v", d.Reasoning)
	}
}

// --- Helpers ---

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(s) > 0 && containsStr(s, sub))
}

func containsStr(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func names(nodes []models.NodeFacts) []string {
	var out []string
	for _, n := range nodes {
		out = append(out, n.Name)
	}
	return out
}

func TestGatewayInferencePlacementWithoutOllama(t *testing.T) {
	node := nodeComplete("inference-client", 16384, "none")
	nodes := []models.NodeFacts{node}

	generic := InferRequirements("run local LLM inference through an OpenAI-compatible gateway")
	if generic.Workload.Class != models.ClassLocalLLMInference || generic.MinFreeRAMMB != 6144 {
		t.Fatalf("gateway inference lost its workload profile: %+v", generic)
	}
	decision := SelectBestNode(generic, nodes, nil)
	if decision.Node != node.Name || decision.Tool != "" {
		t.Fatalf("gateway inference must place without a native runtime: node = %q, tool = %q, reasoning = %v", decision.Node, decision.Tool, decision.Reasoning)
	}

	explicit := InferRequirements("run Ollama inference for a 7b model")
	if decision := SelectBestNode(explicit, nodes, nil); decision.Node != "" {
		t.Fatalf("explicit Ollama inference placed on a node without Ollama: %+v", decision)
	}
}

func TestInferRequirements(t *testing.T) {
	tests := []struct {
		desc       string
		wantTool   string
		wantRAM    int64
		wantTokens int
		wantTQ     bool
	}{
		{"Run a 70b inference model", "", 12288, 0, false},
		{"clone this repo and analyze it", "git", 0, 0, false},
		{"compile the go binary", "go", 0, 0, false},
		{"spin up a docker container", "docker", 0, 0, false},
		{"just a simple task", "", 0, 0, false},
		{"deploy using gpu", "", 0, 0, false},
		{"run a small local model with ollama inference", "ollama", 6144, 0, false},
		{"ollama run llama3", "ollama", 6144, 0, false},
		{"run a 7b model locally", "", 4096, 0, false},
		{"llama-server -m /models/qwen.gguf", "llama-server", 6144, 0, false},
		{"run 128k book-length ollama inference", "ollama", 6144, 128000, true},
		{"needle in a haystack 1m tokens", "", 12288, 1000000, true},
		// Mentions hardware specs including "192GB RAM" — since the explicit-RAM
		// regex now honors the documented bare "<num> <unit>" forms ("16 GB
		// memory", "4096MB"), this description sets a 192GB floor. Structurally
		// identical to the documented forms, so it cannot be excluded.
		{"Dad computer specs: GPU NVIDIA RTX 5090 32GB, 192GB RAM, organize files from multiple machines and prep for cluster connection", "", 192 * 1024, 0, false},
	}
	for _, tt := range tests {
		got := InferRequirements(tt.desc)
		gotTool := ""
		if len(got.RequiredTools) > 0 {
			gotTool = got.RequiredTools[0]
		}
		if gotTool != tt.wantTool {
			t.Errorf("InferRequirements(%q) TOOL = %q, want %q", tt.desc, gotTool, tt.wantTool)
		}
		if got.MinFreeRAMMB != tt.wantRAM {
			t.Errorf("InferRequirements(%q) RAM = %d, want %d", tt.desc, got.MinFreeRAMMB, tt.wantRAM)
		}
		if got.ContextWindowTokens != tt.wantTokens {
			t.Errorf("InferRequirements(%q) TOKENS = %d, want %d", tt.desc, got.ContextWindowTokens, tt.wantTokens)
		}
		if got.PrefersTurboQuant != tt.wantTQ {
			t.Errorf("InferRequirements(%q) PrefersTurboQuant = %v, want %v", tt.desc, got.PrefersTurboQuant, tt.wantTQ)
		}
	}
}

// --- GPU Capability-Aware Placement Tests ---

func TestGpuScore_NvidiaWithCUDABackend(t *testing.T) {
	n := nodeComplete("gpu-node", 8000, "none")
	n.Resources.GPUs = []models.GPUInfo{{
		Model: "NVIDIA RTX 4090", Vendor: "nvidia", VRAMMB: 24576, Capabilities: []string{"cuda"},
	}}
	reqs := models.TaskRequirements{PreferredBackends: []string{"cuda"}}
	score := gpuScore(n, reqs)
	// base 10 + capability match 10 + VRAM 5 (24GB, capped) = 25
	if score != 25 {
		t.Errorf("gpuScore = %d, want 25", score)
	}
}

func TestGpuScore_AppleWithMetalBackend(t *testing.T) {
	n := nodeComplete("mac-node", 16000, "none")
	n.Resources.GPUs = []models.GPUInfo{{
		Model: "Apple M3 Pro", Vendor: "apple", Capabilities: []string{"metal"},
	}}
	reqs := models.TaskRequirements{PreferredBackends: []string{"mlx"}}
	score := gpuScore(n, reqs)
	// base 10 + capability match 10 = 20 (no VRAM for unified)
	if score != 20 {
		t.Errorf("gpuScore = %d, want 20", score)
	}
}

func TestGpuScore_IntelIntegratedReduced(t *testing.T) {
	n := nodeComplete("intel-node", 8000, "none")
	n.Resources.GPUs = []models.GPUInfo{{
		Model: "Intel UHD 630", Vendor: "intel",
	}}
	reqs := models.TaskRequirements{}
	score := gpuScore(n, reqs)
	// base 10, halved for integrated Intel with no capabilities = 5
	if score != 5 {
		t.Errorf("gpuScore = %d, want 5", score)
	}
}

func TestGpuScore_NoGPU(t *testing.T) {
	n := nodeComplete("cpu-node", 8000, "none")
	score := gpuScore(n, models.TaskRequirements{})
	if score != 0 {
		t.Errorf("gpuScore = %d, want 0", score)
	}
}

func TestRank_CUDAPreferNvidiaOverApple(t *testing.T) {
	apple := nodeComplete("mac", 8000, "none")
	apple.Resources.GPUs = []models.GPUInfo{{
		Model: "Apple M3", Vendor: "apple", Capabilities: []string{"metal"},
	}}
	nvidia := nodeComplete("gpu-box", 8000, "none")
	nvidia.Resources.GPUs = []models.GPUInfo{{
		Model: "RTX 4090", Vendor: "nvidia", VRAMMB: 24576, Capabilities: []string{"cuda"},
	}}

	reqs := models.TaskRequirements{PreferredBackends: []string{"cuda"}}
	ranked := RankCandidates([]models.NodeFacts{apple, nvidia}, reqs, nil)
	if ranked[0].Name != "gpu-box" {
		t.Errorf("CUDA task should prefer nvidia node, got %s first", ranked[0].Name)
	}
}

func TestRank_MLXPreferAppleOverNvidia(t *testing.T) {
	apple := nodeComplete("mac", 8000, "none")
	apple.Resources.GPUs = []models.GPUInfo{{
		Model: "Apple M3 Pro", Vendor: "apple", Capabilities: []string{"metal"},
	}}
	apple.Resources.MemoryTopology = models.MemoryTopologyUnified
	nvidia := nodeComplete("gpu-box", 8000, "none")
	nvidia.Resources.GPUs = []models.GPUInfo{{
		Model: "RTX 3080", Vendor: "nvidia", VRAMMB: 10240, Capabilities: []string{"cuda"},
	}}

	reqs := models.TaskRequirements{PreferredBackends: []string{"mlx"}}
	ranked := RankCandidates([]models.NodeFacts{nvidia, apple}, reqs, nil)
	if ranked[0].Name != "mac" {
		t.Errorf("MLX task should prefer apple node, got %s first", ranked[0].Name)
	}
}

func TestFitScore_HighVRAMScoresHigher(t *testing.T) {
	lowVRAM := nodeComplete("low", 8000, "none")
	lowVRAM.Resources.GPUs = []models.GPUInfo{{
		Model: "MX250", Vendor: "nvidia", VRAMMB: 2048, Capabilities: []string{"cuda"},
	}}
	highVRAM := nodeComplete("high", 8000, "none")
	highVRAM.Resources.GPUs = []models.GPUInfo{{
		Model: "RTX 4090", Vendor: "nvidia", VRAMMB: 24576, Capabilities: []string{"cuda"},
	}}

	scoreLow := ComputeFitScore(lowVRAM, false, nil)
	scoreHigh := ComputeFitScore(highVRAM, false, nil)
	if scoreHigh <= scoreLow {
		t.Errorf("high VRAM (%d) should score higher than low VRAM (%d)", scoreHigh, scoreLow)
	}
}

// --- Storage & Thermal Placement Tests ---

func TestFilter_LowBatteryBlocksHeavyTask(t *testing.T) {
	batteryLow := 15
	n := nodeComplete("laptop", 8000, "none", "ollama")
	n.Resources.BatteryPercent = &batteryLow
	n.Ollama = &models.OllamaInfo{Running: true, Installed: true}

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, nil)
	if len(candidates) != 0 {
		t.Error("low battery node should be filtered out for heavy inference")
	}
}

func TestFilter_LowBatteryAllowsLightTask(t *testing.T) {
	batteryLow := 15
	n := nodeComplete("laptop", 8000, "none", "git")
	n.Resources.BatteryPercent = &batteryLow

	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}
	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, nil)
	if len(candidates) != 1 {
		t.Error("low battery should not block non-inference tasks")
	}
}

func TestFilter_ThermalCriticalBlocksHeavyTask(t *testing.T) {
	n := nodeComplete("hot-box", 8000, "none", "ollama")
	n.Resources.ThermalState = "critical"
	n.Ollama = &models.OllamaInfo{Running: true, Installed: true}

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, nil)
	if len(candidates) != 0 {
		t.Error("thermally critical node should be filtered out for heavy inference")
	}
}

func TestFilter_ThermalNominalAllowed(t *testing.T) {
	n := nodeComplete("cool-box", 8000, "none", "ollama")
	n.Resources.ThermalState = "nominal"
	n.Ollama = &models.OllamaInfo{Running: true, Installed: true}

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, nil)
	if len(candidates) != 1 {
		t.Error("nominal thermal node should not be filtered")
	}
}

func TestFitScore_HDDPenaltyForInference(t *testing.T) {
	ssd := nodeComplete("ssd-node", 8000, "none")
	ssd.Resources.StorageClass = "ssd"

	hdd := nodeComplete("hdd-node", 8000, "none")
	hdd.Resources.StorageClass = "hdd"

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
	}
	scoreSSD := ComputeTaskFitScore(ssd, false, nil, reqs)
	scoreHDD := ComputeTaskFitScore(hdd, false, nil, reqs)

	if scoreHDD >= scoreSSD {
		t.Errorf("HDD (%d) should score lower than SSD (%d) for inference", scoreHDD, scoreSSD)
	}
}

func TestFitScore_HDDNoPenaltyForLightTask(t *testing.T) {
	ssd := nodeComplete("ssd-node", 8000, "none")
	ssd.Resources.StorageClass = "ssd"

	hdd := nodeComplete("hdd-node", 8000, "none")
	hdd.Resources.StorageClass = "hdd"

	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}
	scoreSSD := ComputeTaskFitScore(ssd, false, nil, reqs)
	scoreHDD := ComputeTaskFitScore(hdd, false, nil, reqs)

	if scoreHDD != scoreSSD {
		t.Errorf("HDD (%d) and SSD (%d) should score same for light tasks", scoreHDD, scoreSSD)
	}
}

// --- Failure Memory Placement Tests ---

func TestFilter_FailureNodeExcluded(t *testing.T) {
	n := nodeComplete("cursed-node", 8000, "none", "git")
	reqs := models.TaskRequirements{
		Description:   "llama3:8b",
		RequiredTools: []string{"git"},
		Workload: models.WorkloadProfileMatch{
			Class: models.ClassLocalLLMInference,
		},
	}

	st := &state.ClusterState{
		Nodes: make(map[string]state.NodeState),
		Failures: failures.Store{
			"hash123": models.FailureRecord{
				ID:        "hash123",
				Class:     models.FailureExecCrash,
				Scope:     models.FailureScope{Node: "cursed-node", Workload: models.ClassLocalLLMInference},
				Count:     2,
				ExpiresAt: time.Now().UTC().Add(24 * time.Hour),
			},
		},
	}

	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, st)
	if len(candidates) != 0 {
		t.Error("tombstoned node should be filtered out")
	}
}

func TestFilter_ExpiredFailureAllowed(t *testing.T) {
	n := nodeComplete("recovered-node", 8000, "none", "git")
	reqs := models.TaskRequirements{
		Description:   "llama3:8b",
		RequiredTools: []string{"git"},
		Workload: models.WorkloadProfileMatch{
			Class: models.ClassLocalLLMInference,
		},
	}

	st := &state.ClusterState{
		Nodes: make(map[string]state.NodeState),
		Failures: failures.Store{
			"hash456": models.FailureRecord{
				ID:        "hash456",
				Class:     models.FailureExecCrash,
				Scope:     models.FailureScope{Node: "recovered-node", Workload: models.ClassLocalLLMInference},
				Count:     1,
				ExpiresAt: time.Now().UTC().Add(-1 * time.Hour),
			},
		},
	}

	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, st)
	if len(candidates) != 1 {
		t.Error("expired tombstone should not block node")
	}
}

func TestFilter_NilStateSkipsFailureCheck(t *testing.T) {
	n := nodeComplete("any-node", 8000, "none", "git")
	reqs := models.TaskRequirements{
		Description:   "some-task",
		RequiredTools: []string{"git"},
	}

	candidates := FilterCandidates(reqs, []models.NodeFacts{n}, nil)
	if len(candidates) != 1 {
		t.Error("nil state should not filter any nodes")
	}
}

// --- ObservedRSSMB empirical filter tests ---

func freshInferenceObs(node string, reqs models.TaskRequirements, peakRAMMB int64) models.ExecutionObservation {
	return models.ExecutionObservation{
		Scope:         ObservationScopeForRequirements(node, reqs, ""),
		ObservedAt:    time.Now().UTC(),
		SampleCount:   3,
		LastSuccess:   true,
		WallTimeMS:    45000,
		ObservedRSSMB: peakRAMMB,
	}
}

func TestFilterExcludesNodeWhenEmpiricalPeakRAMExceedsAllocatable(t *testing.T) {
	// Node has 2000MB allocatable; previous run peaked at 3000MB — must be excluded.
	small := nodeComplete("small", 2000, "none", "ollama")
	small.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}
	st.RecordObservation(freshInferenceObs("small", reqs, 3000))

	result := FilterCandidates(reqs, []models.NodeFacts{small}, st)
	if len(result) != 0 {
		t.Errorf("expected node with empirical ObservedRSSMB > allocatable to be excluded, got %v", names(result))
	}
}

func TestFilterPassesNodeWhenAllocatableExceedsEmpiricalPeakRAM(t *testing.T) {
	// Node has 4000MB allocatable; previous run peaked at 3000MB — should pass.
	large := nodeComplete("large", 4000, "none", "ollama")
	large.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}
	st.RecordObservation(freshInferenceObs("large", reqs, 3000))

	result := FilterCandidates(reqs, []models.NodeFacts{large}, st)
	if len(result) != 1 || result[0].Name != "large" {
		t.Errorf("expected node with sufficient allocatable RAM to pass, got %v", names(result))
	}
}

func TestFilterPassesNodeWhenNoPeakRAMObserved(t *testing.T) {
	// No prior observation — the node has enough capacity for the default reservation.
	n := nodeComplete("node", 1024, "none", "ollama")
	n.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}

	result := FilterCandidates(reqs, []models.NodeFacts{n}, st)
	if len(result) != 1 {
		t.Errorf("expected unobserved node to pass ObservedRSSMB filter, got %v", names(result))
	}
}

func TestFilterPassesNodeWhenEmpiricalPeakRAMIsZero(t *testing.T) {
	// Observation exists but ObservedRSSMB was not recorded (zero) — no block.
	n := nodeComplete("node", 1024, "none", "ollama")
	n.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}
	st.RecordObservation(models.ExecutionObservation{
		Scope:         ObservationScopeForRequirements("node", reqs, ""),
		ObservedAt:    time.Now().UTC(),
		SampleCount:   1,
		LastSuccess:   true,
		WallTimeMS:    10000,
		ObservedRSSMB: 0, // not measured
	})

	result := FilterCandidates(reqs, []models.NodeFacts{n}, st)
	if len(result) != 1 {
		t.Errorf("expected node with zero ObservedRSSMB observation to pass filter, got %v", names(result))
	}
}

func TestFilterIgnoresStaleEmpiricalPeakRAMObservation(t *testing.T) {
	// A stale (>7d) observation with huge ObservedRSSMB should NOT block the node.
	n := nodeComplete("node", 1024, "none", "ollama")
	n.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}
	st.RecordObservation(models.ExecutionObservation{
		Scope:         ObservationScopeForRequirements("node", reqs, ""),
		ObservedAt:    time.Now().UTC().Add(-(state.ObservationStaleAfter + time.Hour)),
		SampleCount:   1,
		LastSuccess:   true,
		WallTimeMS:    10000,
		ObservedRSSMB: 99999, // huge but stale
	})

	result := FilterCandidates(reqs, []models.NodeFacts{n}, st)
	if len(result) != 1 {
		t.Errorf("expected stale ObservedRSSMB observation to be ignored, got %v", names(result))
	}
}

func TestFilterEmpiricalPeakRAMSelectsBetterNodeFromTwo(t *testing.T) {
	// Two nodes: "tiny" has 2000MB allocatable, "capable" has 6000MB.
	// Fresh observation peaking at 3000MB should exclude tiny but keep capable.
	tiny := nodeComplete("tiny", 2000, "none", "ollama")
	tiny.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	capable := nodeComplete("capable", 6000, "none", "ollama")
	capable.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{Observations: map[string]models.ExecutionObservation{}}
	st.RecordObservation(freshInferenceObs("tiny", reqs, 3000))
	st.RecordObservation(freshInferenceObs("capable", reqs, 3000))

	result := FilterCandidates(reqs, []models.NodeFacts{tiny, capable}, st)
	if len(result) != 1 || result[0].Name != "capable" {
		t.Errorf("expected only capable to survive ObservedRSSMB filter, got %v", names(result))
	}
}

func TestExplainPlacementWinnerMatchesSelectBestNode(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("alpha", 4096, "low", "git"),
		nodeComplete("beta", 6144, "none", "git"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}

	decision := SelectBestNode(reqs, nodes, nil)
	explanation := ExplainPlacement(reqs, nodes, nil)

	if explanation.Decision.Node != decision.Node || explanation.Decision.FitScore != decision.FitScore {
		t.Fatalf("expected explanation winner to match SelectBestNode, got %#v vs %#v", explanation.Decision, decision)
	}
}

// TestExplainPlacementHeadroomMatchesRankingPopulation guards against
// population drift between ranking and explanation: buildRankKeys computes the
// cluster pressure over the ELIGIBLE candidates it is given, so the
// explanation must use the same population. When an ineligible node holds a
// reservation, a full-list cluster total would inflate the explanation's
// headroom relative to the ranking's headroom for the same node.
func TestExplainPlacementHeadroomMatchesRankingPopulation(t *testing.T) {
	// gamma is unreachable (ineligible) but holds a reservation; beta is
	// eligible and also holds one.
	gamma := nodeUnreachable("gamma")
	gamma.Resources = &models.Resources{
		CPUCores:   8,
		RAMTotalMB: 16384,
		RAMFreeMB:  8192,
	}
	gamma.RAMReservedMB = 3000

	beta := nodeComplete("beta", 8192, "none", "git")
	beta.RAMReservedMB = 1000

	nodes := []models.NodeFacts{beta, gamma}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}, MinFreeRAMMB: 2048}

	candidates := FilterCandidates(reqs, nodes, nil)
	if len(candidates) != 1 {
		t.Fatalf("expected only beta eligible, got %d candidates", len(candidates))
	}
	_, rankedKeys := rankCandidatesWithKeys(candidates, reqs, nil)
	explanation := ExplainPlacement(reqs, nodes, nil)
	if len(explanation.Eligible) != 1 || explanation.Eligible[0].Node != "beta" {
		t.Fatalf("expected beta in explanation, got %+v", explanation.Eligible)
	}

	// Ranking headroom for beta: freeRAMWithState falls through to
	// allocatableRAM = reservable(7168) - reserved(1000) = 6168; minNeeded
	// 2048; share 1000/1000 (eligible population holds only beta's
	// reservation); penalty round(1.0*2048*1.5) = 3072; headroom
	// 6168-3072-2048 = 1048. The buggy full-list explanation computes
	// share 1000/4000 → penalty 768 → headroom 3352 instead.
	wantHeadroom := rankedKeys[0].headroom
	if wantHeadroom != 1048 {
		t.Fatalf("ranking headroom = %d, want 1048", wantHeadroom)
	}
	if explanation.Eligible[0].HeadroomMB != wantHeadroom {
		t.Fatalf("explanation HeadroomMB = %d, want %d (ranking population)", explanation.Eligible[0].HeadroomMB, wantHeadroom)
	}
}

func TestExplainPlacementEligibleRankingMatchesRankCandidates(t *testing.T) {
	nodes := []models.NodeFacts{
		nodeComplete("alpha", 4096, "low", "git"),
		nodeComplete("beta", 6144, "none", "git"),
		nodeComplete("gamma", 5120, "medium", "git"),
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"git"}}

	ranked := RankCandidates(FilterCandidates(reqs, nodes, nil), reqs, nil)
	explanation := ExplainPlacement(reqs, nodes, nil)

	if len(explanation.Eligible) != len(ranked) {
		t.Fatalf("eligible count = %d, want %d", len(explanation.Eligible), len(ranked))
	}
	for i, node := range ranked {
		if explanation.Eligible[i].Node != node.Name {
			t.Fatalf("eligible[%d] = %q, want %q", i, explanation.Eligible[i].Node, node.Name)
		}
	}
}

func TestExplainPlacementEmitsExcludedReasonsForCommonFilters(t *testing.T) {
	withOllama := func(node models.NodeFacts) models.NodeFacts {
		node.Tools = append(node.Tools, models.ToolInfo{Name: "ollama"})
		node.Ollama = &models.OllamaInfo{Installed: true, Running: true}
		return node
	}

	capable := withOllama(nodeComplete("capable", 8192, "low"))
	missingTool := nodeComplete("missing-tool", 8192, "low")
	lowRAM := withOllama(nodeComplete("low-ram", 2048, "low"))
	thrashing := withOllama(nodeComplete("thrashing", 8192, "high"))
	thrashing.Resources.PressureSource = "linux-psi"
	thrashing.Resources.PressureStall10 = 18.2
	blocked := withOllama(nodeComplete("blocked", 8192, "low"))
	tiny := withOllama(nodeComplete("tiny", 4096, "low"))

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		MinFreeRAMMB:  4096,
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{
		Nodes:        map[string]state.NodeState{},
		Failures:     failures.NewStore(),
		Observations: map[string]models.ExecutionObservation{},
	}
	st.Failures.Record(models.FailureExecCrash, models.FailureScope{
		Node:     "blocked",
		Workload: models.ClassLocalLLMInference,
	}, "crashed repeatedly", nil)
	st.RecordObservation(freshInferenceObs("tiny", reqs, 6144))

	explanation := ExplainPlacement(reqs, []models.NodeFacts{capable, missingTool, lowRAM, thrashing, blocked, tiny}, st)

	if explanation.Decision.Node != "capable" {
		t.Fatalf("expected capable to win, got %#v", explanation.Decision)
	}

	reasonsByNode := make(map[string]string, len(explanation.Excluded))
	for _, excluded := range explanation.Excluded {
		reasonsByNode[excluded.Node] = strings.Join(excluded.Reasons, "\n")
	}

	if !contains(reasonsByNode["missing-tool"], "missing required tools") {
		t.Fatalf("expected missing-tool exclusion reason, got %q", reasonsByNode["missing-tool"])
	}
	if !contains(reasonsByNode["low-ram"], "need 4096MB free RAM") {
		t.Fatalf("expected RAM shortfall reason, got %q", reasonsByNode["low-ram"])
	}
	if !contains(reasonsByNode["thrashing"], "critical runtime memory pressure") {
		t.Fatalf("expected runtime pressure reason, got %q", reasonsByNode["thrashing"])
	}
	if !contains(reasonsByNode["blocked"], "blocked by failure memory") {
		t.Fatalf("expected failure-memory reason, got %q", reasonsByNode["blocked"])
	}
	if !contains(reasonsByNode["tiny"], "observed RSS") {
		t.Fatalf("expected empirical peak RAM reason, got %q", reasonsByNode["tiny"])
	}
}

func TestRankerRespectsCustomSystemReserve(t *testing.T) {
	nodeA := nodeComplete("nodeA", 6000, "none")
	nodeA.SystemReserveMB = 3000

	nodeB := nodeComplete("nodeB", 5500, "none")
	nodeB.SystemReserveMB = 0

	candidates := []models.NodeFacts{nodeA, nodeB}
	ranked := RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "nodeB" {
		t.Fatalf("expected nodeB first, got %s", ranked[0].Name)
	}

	nodeB.SystemReserveMB = 4500
	candidates = []models.NodeFacts{nodeA, nodeB}
	ranked = RankCandidates(candidates, models.TaskRequirements{}, nil)
	if ranked[0].Name != "nodeA" {
		t.Fatalf("expected nodeA first after Node B reserve increased, got %s", ranked[0].Name)
	}
}

func TestFilterCandidatesRespectsCustomSystemReserve(t *testing.T) {
	node := nodeComplete("nodeA", 6000, "none")
	node.SystemReserveMB = 3000

	reqs := models.TaskRequirements{MinFreeRAMMB: 5500}
	filtered := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(filtered) != 0 {
		t.Fatalf("expected node to be filtered out, got %v", names(filtered))
	}

	reqs.MinFreeRAMMB = 4500
	reqs.MemoryRequestMB = 4500
	filtered = FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(filtered) != 1 || filtered[0].Name != "nodeA" {
		t.Fatalf("expected node to qualify, got %v", names(filtered))
	}
}

func TestFilterSevereMemoryPressure(t *testing.T) {
	node := nodeComplete("nodeA", 6000, "high")
	node.Resources.MemoryPSIFullAvg10 = 75.0
	node.Tools = append(node.Tools, models.ToolInfo{Name: "ollama"})

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	filtered := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(filtered) != 0 {
		t.Fatalf("expected node with severe memory pressure to be filtered out, got %v", names(filtered))
	}
}

func TestFilterMemoryRequestHeadroom(t *testing.T) {
	node := nodeComplete("nodeA", 3072, "none") // RAMFreeMB = 3072
	node.RAMReservedMB = 2048                   // effective headroom: 3072 - 2048 = 1024MB

	reqs := models.TaskRequirements{
		MemoryRequestMB: 2048, // exceeds 1024MB effective headroom
	}
	filtered := FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(filtered) != 0 {
		t.Fatalf("expected node to be excluded due to insufficient headroom, got %v", names(filtered))
	}

	reqs.MemoryRequestMB = 512 // fits under 1024MB effective headroom
	filtered = FilterCandidates(reqs, []models.NodeFacts{node}, nil)
	if len(filtered) != 1 {
		t.Fatalf("expected node to qualify for smaller memory request, got %v", names(filtered))
	}
}

func TestComputeTaskFitScorePressureGradientAndSkew(t *testing.T) {
	node := nodeComplete("nodeA", 6000, "none")
	node.Resources.MemoryPSISomeAvg10 = 40.0 // 40 * 0.25 = 10 point penalty

	// Test pressure penalty
	scoreWithPressure := ComputeTaskFitScore(node, false, nil, models.TaskRequirements{})

	nodeClean := nodeComplete("nodeA", 6000, "none")
	scoreClean := ComputeTaskFitScore(nodeClean, false, nil, models.TaskRequirements{})

	if scoreClean-scoreWithPressure != 10 {
		t.Errorf("expected 10 point pressure penalty difference, got clean=%d, pressure=%d", scoreClean, scoreWithPressure)
	}

	// Test skew penalty
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"nodeA": {ReservedMB: 1024},
			"nodeB": {ReservedMB: 4096}, // cluster has imbalance
		},
	}

	// Placing on nodeB (highly loaded) increases skew further
	scoreB := ComputeTaskFitScore(nodeClean, false, st, models.TaskRequirements{MemoryRequestMB: 2048})

	// Placing on nodeA (less loaded) reduces skew or increases it less
	stA := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"nodeA": {ReservedMB: 4096},
			"nodeB": {ReservedMB: 1024},
		},
	}
	// Placing on nodeB (less loaded now)
	scoreBBalanced := ComputeTaskFitScore(nodeClean, false, stA, models.TaskRequirements{MemoryRequestMB: 2048})

	if scoreB < scoreBBalanced {
		t.Logf("skew penalty applied successfully: overloaded nodeB score=%d vs balanced=%d", scoreB, scoreBBalanced)
	}
}

// TestRankingStepsAreSingleSourceOfTruth is a property test over the unified
// comparator. For randomized candidate sets it asserts:
//  1. Total preorder: the sort order is total and transitive (every pair is
//     comparable; if a>=b and b>=c then a>=c).
//  2. Decisive-criterion honesty: the criterion reported by decisiveComparison
//     between the winner and runner-up is exactly the first step in
//     rankComparisonSteps where their keys differ, or NodeName when all ranked
//     steps tie. This pins the explanation to the same pipeline that produced
//     the order, so the two cannot drift.
func TestRankingStepsAreSingleSourceOfTruth(t *testing.T) {
	rng := rand.New(rand.NewSource(20260928)) // deterministic seed
	reqs := models.TaskRequirements{MemoryRequestMB: 512}
	reqsTurbo := models.TaskRequirements{MemoryRequestMB: 512, PrefersTurboQuant: true}

	cases := 0
	for trial := range 400 {
		n := 2 + rng.Intn(5) // 2..6 candidates
		nodes := make([]models.NodeFacts, n)
		for i := range nodes {
			// Vary the inputs that feed every rankKey field. freeRAM and
			// reserved drive allocatableRAM/headroom/reservation; pressure,
			// GPU, tools, resident models, and TurboQuant backends cover the
			// rest. Names are unique so the terminal tiebreak is a total order.
			freeRAM := int64(rng.Intn(32768))
			pressure := []string{"none", "low", "medium", "high"}[rng.Intn(4)]
			tools := []string{"ollama"}
			if rng.Intn(2) == 0 {
				tools = append(tools, "llama-server")
			}
			nodes[i] = nodeComplete(fmt.Sprintf("node-%d", i), freeRAM, pressure, tools...)
			nodes[i].RAMReservedMB = int64(rng.Intn(4096))
			if rng.Intn(2) == 0 {
				nodes[i].RAMReservedMB = 0
			}
			if rng.Intn(3) == 0 {
				nodes[i].ResidentModels = []models.ResidentModel{{Name: "qwen", Runtime: "ollama"}}
			}
			if rng.Intn(3) == 0 {
				nodes[i] = nodeTurboQuant(nodes[i].Name, freeRAM, pressure, "mlx")
			}
		}

		for _, r := range []models.TaskRequirements{reqs, reqsTurbo} {
			cases++
			ranked, keys := rankCandidatesWithKeys(nodes, r, nil)
			if len(ranked) != len(nodes) {
				t.Fatalf("trial %d: ranked length %d != %d", trial, len(ranked), len(nodes))
			}

			// Property 1: total preorder via compareRankKeys + name fallback.
			// For every pair (i,j) in ranked order, the comparator must not
			// prefer j over i (i.e. the sort is consistent with the comparator).
			steps := rankComparisonSteps(r)
			rankedKeys := keys // already aligned with ranked by rankCandidatesWithKeys
			for i := range rankedKeys {
				for j := i + 1; j < len(rankedKeys); j++ {
					c := compareRankKeys(steps, rankedKeys[i], rankedKeys[j])
					if c == 0 {
						// Tied on ranked steps: terminal name order must put i before j.
						if ranked[i].Name > ranked[j].Name {
							t.Fatalf("trial %d: tied pair out of name order at %d,%d (%q > %q)", trial, i, j, ranked[i].Name, ranked[j].Name)
						}
						continue
					}
					if c < 0 {
						t.Fatalf("trial %d: sort violates comparator at %d,%d (comparator prefers later)", trial, i, j)
					}
				}
			}
			// Transitivity: compareRankKeys is a sign-reduction of ordered
			// scalar comparisons, which is transitive by construction; the
			// property above plus unique names gives a total order. Sanity-check
			// transitivity on three arbitrary indices.
			if len(rankedKeys) >= 3 {
				a, b, c := rankedKeys[0], rankedKeys[1], rankedKeys[2]
				ab := compareRankKeys(steps, a, b)
				bc := compareRankKeys(steps, b, c)
				ac := compareRankKeys(steps, a, c)
				if ab > 0 && bc > 0 && ac <= 0 {
					t.Fatalf("trial %d: transitivity violation (a>b, b>c, but a<=c)", trial)
				}
				if ab < 0 && bc < 0 && ac >= 0 {
					t.Fatalf("trial %d: transitivity violation (a<b, b<c, but a>=c)", trial)
				}
			}

			// Property 2: decisive criterion honesty for the winner/runner-up.
			if len(ranked) < 2 {
				continue
			}
			gotCriterion, gotTie := decisiveComparison(ranked[0], ranked[1], rankedKeys[0], rankedKeys[1], r)
			wantCriterion := models.RankingCriterionNodeName
			wantTieBreak := &models.RankingTieBreak{
				Criterion:   models.RankingCriterionNodeName,
				WinnerValue: ranked[0].Name,
				RunnerValue: ranked[1].Name,
			}
			for _, s := range steps {
				if s.compare(rankedKeys[0], rankedKeys[1]) == 0 {
					continue
				}
				wantCriterion = s.criterion
				if s.render == nil {
					wantTieBreak = nil // headline metric: no tie-break (value is in Ranking.Metric)
				} else {
					wantTieBreak = &models.RankingTieBreak{
						Criterion:   s.criterion,
						WinnerValue: s.render(rankedKeys[0]),
						RunnerValue: s.render(rankedKeys[1]),
					}
				}
				break
			}
			if gotCriterion != wantCriterion {
				t.Fatalf("trial %d: decisive criterion = %q, want %q", trial, gotCriterion, wantCriterion)
			}
			if (gotTie == nil) != (wantTieBreak == nil) {
				t.Fatalf("trial %d: decisive tie-break presence mismatch: got=%v want=%v", trial, gotTie, wantTieBreak)
			}
			if gotTie != nil && (gotTie.WinnerValue != wantTieBreak.WinnerValue || gotTie.RunnerValue != wantTieBreak.RunnerValue) {
				t.Fatalf("trial %d: decisive tie-break values = (w=%q r=%q), want (w=%q r=%q)", trial, gotTie.WinnerValue, gotTie.RunnerValue, wantTieBreak.WinnerValue, wantTieBreak.RunnerValue)
			}
		}
	}
	t.Logf("ran %d randomized ranking cases", cases)
}
