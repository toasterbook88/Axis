package placement

import (
	"fmt"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

func TestPlatformConstraints(t *testing.T) {
	linuxNode := nodeComplete("linux-box", 4096, "none")
	linuxNode.OS = "linux"
	linuxNode.Arch = "amd64"
	darwinNode := nodeComplete("darwin-box", 4096, "none")
	darwinNode.OS = "darwin"
	darwinNode.Arch = "arm64"

	t.Run("empty constraints exclude nobody", func(t *testing.T) {
		got := ExplainPlacement(models.TaskRequirements{}, []models.NodeFacts{linuxNode, darwinNode}, nil)
		if len(got.Excluded) != 0 {
			t.Fatalf("empty OS and Arch excluded nodes: %#v", got.Excluded)
		}
	})

	t.Run("mismatch and unobserved", func(t *testing.T) {
		blank := nodeComplete("blank", 4096, "none")
		got := ExplainPlacement(models.TaskRequirements{OS: "linux", Arch: "amd64"}, []models.NodeFacts{darwinNode, blank}, nil)
		if !hasReason(reasonsFor(t, got, "darwin-box"), "os mismatch: need linux, have darwin") {
			t.Fatalf("darwin reasons: %v", reasonsFor(t, got, "darwin-box"))
		}
		if !hasReason(reasonsFor(t, got, "darwin-box"), "arch mismatch: need amd64, have arm64") {
			t.Fatalf("darwin arch reasons: %v", reasonsFor(t, got, "darwin-box"))
		}
		blankReasons := reasonsFor(t, got, "blank")
		if !hasReason(blankReasons, "os unobserved: need linux") || !hasReason(blankReasons, "arch unobserved: need amd64") {
			t.Fatalf("blank reasons: %v", blankReasons)
		}
	})

	t.Run("arch pairs and case", func(t *testing.T) {
		for _, arch := range []string{"x86_64", "amd64", " x86_64 "} {
			node := nodeComplete("box", 4096, "none")
			node.Arch = arch
			got := ExplainPlacement(models.TaskRequirements{Arch: "amd64"}, []models.NodeFacts{node}, nil)
			if !got.Decision.OK || len(got.Excluded) != 0 {
				t.Fatalf("amd64 should match %q: ok=%v excluded=%#v", arch, got.Decision.OK, got.Excluded)
			}
		}
		remote := nodeComplete("remote", 4096, "none")
		remote.Arch = "amd64"
		if got := ExplainPlacement(models.TaskRequirements{Arch: "x86_64"}, []models.NodeFacts{remote}, nil); !got.Decision.OK {
			t.Fatalf("x86_64 should match amd64: %#v", got.Excluded)
		}
		arm := nodeComplete("arm", 4096, "none")
		arm.Arch = "aarch64"
		if got := ExplainPlacement(models.TaskRequirements{Arch: "arm64"}, []models.NodeFacts{arm}, nil); !got.Decision.OK {
			t.Fatalf("arm64 should match aarch64: %#v", got.Excluded)
		}
		v7 := nodeComplete("v7", 4096, "none")
		v7.Arch = "armv7l"
		if !hasReason(reasonsFor(t, ExplainPlacement(models.TaskRequirements{Arch: "arm64"}, []models.NodeFacts{v7}, nil), "v7"), "arch mismatch: need arm64, have armv7l") {
			t.Fatal("armv7l matched arm64")
		}
		upper := nodeComplete("upper", 4096, "none")
		upper.OS = "linux"
		if !hasReason(reasonsFor(t, ExplainPlacement(models.TaskRequirements{OS: "Linux"}, []models.NodeFacts{upper}, nil), "upper"), "os mismatch: need Linux, have linux") {
			t.Fatal("Linux matched linux")
		}
		trimmed := nodeComplete("trimmed", 4096, "none")
		trimmed.OS = "linux"
		if got := ExplainPlacement(models.TaskRequirements{OS: " linux "}, []models.NodeFacts{trimmed}, nil); !got.Decision.OK {
			t.Fatalf("trimmed OS should match: %#v", got.Excluded)
		}
	})
}

func TestInferRequirementsLeavesPlatformEmpty(t *testing.T) {
	reqs := InferRequirements("compile this project on darwin arm64")
	if reqs.OS != "" || reqs.Arch != "" {
		t.Fatalf("inference set OS=%q Arch=%q", reqs.OS, reqs.Arch)
	}
}

func TestApplyExplicitConstraintsTrims(t *testing.T) {
	got := ApplyExplicitConstraints(models.TaskRequirements{}, models.PlacementObjectiveHeadroom, " linux ", "   ")
	if got.Objective != models.PlacementObjectiveHeadroom || got.OS != "linux" || got.Arch != "" {
		t.Fatalf("constraints = %#v", got)
	}
}

func TestOverrideTrimmed(t *testing.T) {
	if got := OverrideTrimmed(" linux ", "  "); got != "linux" {
		t.Fatalf("whitespace task kept %q", got)
	}
	if got := OverrideTrimmed("linux", "darwin"); got != "darwin" {
		t.Fatalf("non-empty task kept %q", got)
	}
}

func TestParseObjectiveHeadroom(t *testing.T) {
	got, err := ParseObjective("Headroom")
	if err != nil || got != models.PlacementObjectiveHeadroom {
		t.Fatalf("Headroom: %q %v", got, err)
	}
	if _, err := ParseObjective("preserve"); err == nil || err.Error() != `unknown placement objective "preserve" (want capacity, spread, headroom, or fastest)` {
		t.Fatalf("preserve error = %v", err)
	}
	obj, source := ResolveObjective(models.TaskRequirements{})
	if obj != models.PlacementObjectiveCapacity || source != models.ObjectiveSourceDefault {
		t.Fatalf("empty objective = %q %q", obj, source)
	}
}

func TestHeadroomSelectsNameWhenAllocatableTied(t *testing.T) {
	alpha, beta, nodes, base := tiedAllocatableHeadroomFixture(t)

	capacity := SelectBestNode(base, nodes, nil)
	if !capacity.OK || capacity.Node != "beta" {
		t.Fatalf("capacity node = %q ok=%v", capacity.Node, capacity.OK)
	}

	reqs := base
	reqs.Objective = models.PlacementObjectiveHeadroom
	decision := SelectBestNode(reqs, nodes, nil)
	if !decision.OK || decision.Node != "alpha" {
		t.Fatalf("headroom node = %q ok=%v reasoning=%v", decision.Node, decision.OK, decision.Reasoning)
	}
	residual := PostPlacementRAM(alpha, reqs)
	if residual != allocatableRAM(alpha)-ReservationMBForRequirements(reqs) {
		t.Fatalf("residual helper = %d", residual)
	}
	if decision.Ranking == nil {
		t.Fatal("missing ranking")
	}
	metric := decision.Ranking.Metric
	if metric.Name != RankingMetricPostPlacementRAM || metric.Unit != RankingMetricUnitMB || metric.Provenance != models.MetricProvenanceDerived {
		t.Fatalf("metric = %#v", metric)
	}
	if metric.Value != float64(residual) {
		t.Fatalf("metric value = %v, want %d", metric.Value, residual)
	}
	if decision.Ranking.Source != models.ObjectiveSourceExplicit || decision.Ranking.DecisiveBy != models.RankingCriterionNodeName {
		t.Fatalf("ranking = %#v", decision.Ranking)
	}
	if decision.Ranking.TieBreak == nil || decision.Ranking.TieBreak.WinnerValue != "alpha" || decision.Ranking.TieBreak.RunnerValue != "beta" {
		t.Fatalf("tie-break = %#v", decision.Ranking.TieBreak)
	}

	runnerResidual := PostPlacementRAM(beta, reqs)
	var sawRunner bool
	for _, line := range decision.Reasoning {
		if !strings.Contains(line, "runner-up") || !strings.Contains(line, "ranking metric:") {
			continue
		}
		sawRunner = true
		want := fmt.Sprintf("post_placement_ram = %.0fMB", float64(runnerResidual))
		if !strings.Contains(line, want) || strings.Contains(line, "allocatable_ram") {
			t.Fatalf("runner-up line = %q", line)
		}
	}
	if !sawRunner {
		t.Fatalf("missing runner-up line: %v", decision.Reasoning)
	}

	explanation := ExplainPlacement(reqs, nodes, nil)
	if explanation.Decision.Node != "alpha" {
		t.Fatalf("explain node = %q", explanation.Decision.Node)
	}
	for _, candidate := range explanation.Eligible {
		var node models.NodeFacts
		switch candidate.Node {
		case "alpha":
			node = alpha
		case "beta":
			node = beta
		default:
			t.Fatalf("unexpected eligible node %s", candidate.Node)
		}
		wantMetric := PostPlacementMetric(node, reqs)
		if candidate.Metric != wantMetric {
			t.Fatalf("%s metric = %#v, want %#v", candidate.Node, candidate.Metric, wantMetric)
		}
		if candidate.HeadroomMB != Headroom(node, nodes, reqs) {
			t.Fatalf("%s HeadroomMB = %d, helper = %d", candidate.Node, candidate.HeadroomMB, Headroom(node, nodes, reqs))
		}
		if candidate.HeadroomMB == int64(candidate.Metric.Value) {
			t.Fatalf("%s pressure-adjusted headroom equals the ranking residual", candidate.Node)
		}
	}
}

func TestHeadroomUsesResidualWhenAllocatableDiffers(t *testing.T) {
	alpha := nodeComplete("alpha", 8000, "none")
	alpha.RAMAllocatableMB = 8000
	beta := nodeComplete("beta", 3000, "none")
	beta.RAMAllocatableMB = 3000
	beta.Resources.GPUs = []models.GPUInfo{{
		Model:        "Test GPU",
		Vendor:       "nvidia",
		VRAMMB:       8192,
		Capabilities: []string{"cuda"},
	}}
	nodes := []models.NodeFacts{beta, alpha}
	base := models.TaskRequirements{PreferredBackends: []string{"cuda"}, MemoryRequestMB: 512}

	capacity := SelectBestNode(base, nodes, nil)
	reqs := base
	reqs.Objective = models.PlacementObjectiveHeadroom
	decision := SelectBestNode(reqs, nodes, nil)
	if !capacity.OK || !decision.OK || capacity.Node != "alpha" || decision.Node != "alpha" {
		t.Fatalf("capacity=%q headroom=%q", capacity.Node, decision.Node)
	}
	residual := PostPlacementRAM(alpha, reqs)
	if decision.Ranking == nil || decision.Ranking.DecisiveBy != models.RankingCriterionPostPlacementRAM || decision.Ranking.TieBreak != nil {
		t.Fatalf("ranking = %#v", decision.Ranking)
	}
	if decision.Ranking.Metric.Value != float64(residual) || decision.Ranking.Metric.Name != RankingMetricPostPlacementRAM {
		t.Fatalf("metric = %#v, residual %d", decision.Ranking.Metric, residual)
	}
	if decision.Ranking.Metric.Value == float64(allocatableRAM(alpha)) {
		t.Fatal("headroom metric reused allocatable RAM")
	}
}

func tiedAllocatableHeadroomFixture(t *testing.T) (alpha, beta models.NodeFacts, nodes []models.NodeFacts, base models.TaskRequirements) {
	t.Helper()
	alpha = nodeComplete("alpha", 5000, "none")
	alpha.Resources.RAMTotalMB = 16384
	alpha.RAMReservedMB = 1000

	beta = nodeComplete("beta", 7000, "none")
	beta.Resources.RAMTotalMB = 16384
	beta.RAMReservedMB = 3000
	beta.Resources.GPUs = []models.GPUInfo{{
		Model:        "Test GPU",
		Vendor:       "nvidia",
		VRAMMB:       8192,
		Capabilities: []string{"cuda"},
	}}
	if allocatableRAM(alpha) != allocatableRAM(beta) {
		t.Fatalf("fixture allocatable alpha=%d beta=%d", allocatableRAM(alpha), allocatableRAM(beta))
	}
	nodes = []models.NodeFacts{beta, alpha}
	base = models.TaskRequirements{PreferredBackends: []string{"cuda"}, MemoryRequestMB: 512}
	return alpha, beta, nodes, base
}

func reasonsFor(t *testing.T, explanation models.PlacementExplanation, name string) []string {
	t.Helper()
	for _, item := range explanation.Excluded {
		if item.Node == name {
			return item.Reasons
		}
	}
	t.Fatalf("%s was not excluded: %#v", name, explanation.Excluded)
	return nil
}

func hasReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}
