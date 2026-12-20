package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

func TestSummarizePlacementDecisionUsesStructuredRanking(t *testing.T) {
	dec := models.PlacementDecision{
		OK:   true,
		Node: "node-a",
		Ranking: &models.PlacementRanking{
			Objective: models.PlacementObjectiveCapacity,
			Source:    models.ObjectiveSourceDefault,
			Metric: models.RankingMetric{
				Name:       "allocatable_ram",
				Value:      0,
				Unit:       "MB",
				Provenance: models.MetricProvenanceDerived,
			},
			DecisiveBy: models.RankingCriterionOnlyCandidate,
		},
	}

	got := summarizePlacementDecision(dec)
	for _, want := range []string{"allocatable_ram = 0MB", "provenance: derived", "objective: capacity", "only_candidate"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q: %s", want, got)
		}
	}
}

// Whole-number rendering would show both candidates as 0s.
func TestSummarizePlacementKeepsSubSecondCompletionTimes(t *testing.T) {
	metric := func(value float64) models.RankingMetric {
		return models.RankingMetric{Name: "predicted_completion_time", Value: value, Unit: "s", Provenance: models.MetricProvenanceEmpirical}
	}
	got := summarizePlacementExplanation(models.PlacementExplanation{
		Decision: models.PlacementDecision{
			OK:      true,
			Node:    "node-a",
			Ranking: &models.PlacementRanking{Objective: models.PlacementObjectiveFastest, Metric: metric(0.1)},
		},
		Eligible: []models.PlacementCandidateExplanation{
			{Node: "node-a", Metric: metric(0.1)},
			{Node: "node-b", Metric: metric(0.2)},
		},
	})
	for _, want := range []string{"predicted_completion_time = 0.100s", "predicted_completion_time = 0.200s"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q: %s", want, got)
		}
	}
}

func TestAxisPlaceAdvertisesFastest(t *testing.T) {
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
	for _, def := range r.Defs() {
		if def.Function.Name != "axis_place" {
			continue
		}
		const want = "capacity (default), spread, headroom, or fastest"
		if !strings.Contains(def.Function.Description, want) || !strings.Contains(string(def.Function.Parameters), want) {
			t.Fatalf("axis_place does not list %q: %s %s", want, def.Function.Description, def.Function.Parameters)
		}
		return
	}
	t.Fatal("axis_place is not advertised")
}

func TestSummarizeSnapshotIncludesAge(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Timestamp: time.Now().Add(-35 * time.Second),
		Summary: models.ClusterSummary{
			TotalNodes:     2,
			ReachableNodes: 2,
		},
		Status: models.SnapshotHealthy,
	}

	got := summarizeSnapshot(snap)
	if !strings.Contains(got, "age: 35s") {
		t.Fatalf("expected snapshot summary to contain 'age: 35s', got: %s", got)
	}
}

func TestSummarizePlacementExplanationIncludesRunnerUpsAndExcluded(t *testing.T) {
	exp := models.PlacementExplanation{
		Decision: models.PlacementDecision{
			OK:       true,
			Node:     "lab-1",
			FitScore: 90,
			IsLocal:  true,
			Ranking: &models.PlacementRanking{
				Objective:  models.PlacementObjectiveCapacity,
				Source:     models.ObjectiveSourceDefault,
				DecisiveBy: "allocatable_ram",
				Metric: models.RankingMetric{
					Name:       "allocatable_ram",
					Value:      29398,
					Unit:       "MB",
					Provenance: models.MetricProvenanceDerived,
				},
			},
			Reasoning: []string{"Local node fits without network transfer"},
		},
		Eligible: []models.PlacementCandidateExplanation{
			{
				Node:       "lab-1",
				FitScore:   90,
				IsLocal:    true,
				HeadroomMB: 29398,
				Metric: models.RankingMetric{
					Name:  "allocatable_ram",
					Value: 29398,
					Unit:  "MB",
				},
			},
			{
				Node:       "lab-2",
				FitScore:   95,
				IsLocal:    false,
				HeadroomMB: 146038,
				Metric: models.RankingMetric{
					Name:  "allocatable_ram",
					Value: 146038,
					Unit:  "MB",
				},
			},
		},
		Excluded: []models.PlacementExclusion{
			{
				Node:    "lab-4",
				Reasons: []string{"insufficient RAM: 3122 MB free < 16384 MB required"},
			},
		},
	}

	got := summarizePlacementExplanation(exp)
	for _, want := range []string{
		"Placement: lab-1 (allocatable_ram = 29398MB",
		"Runner-up candidates:",
		"- lab-2: allocatable_ram = 146038MB",
		"Excluded nodes:",
		"- lab-4: insufficient RAM",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
}

func TestSummarizePlacementExplanationRendersExclusionsWhenNoNodeFits(t *testing.T) {
	exp := models.PlacementExplanation{
		Decision: models.PlacementDecision{
			OK: false,
		},
		Excluded: []models.PlacementExclusion{
			{
				Node:    "lab-4",
				Reasons: []string{"insufficient RAM: 3122 MB free < 16384 MB required"},
			},
			{
				Node:    "lab-5",
				Reasons: []string{"missing required tool: docker"},
			},
		},
	}

	got := summarizePlacementExplanation(exp)
	for _, want := range []string{
		"Placement: no suitable node found for this task.",
		"Excluded nodes:",
		"- lab-4: insufficient RAM",
		"- lab-5: missing required tool: docker",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Runner-up candidates:") {
		t.Fatalf("summary should not contain runner-ups when no node fits:\n%s", got)
	}
}

func TestSummarizeClusterModels(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name: "node-a",
				ResidentModels: []models.ResidentModel{
					{
						Name:        "qwen3-coder",
						Runtime:     "llama.cpp",
						Port:        8082,
						SizeVRAMMB:  8192,
						WarmthScore: 90,
					},
				},
				Ollama: &models.OllamaInfo{
					Installed: true,
					Version:   "0.5.12",
					Models:    []string{"llama3.2:latest"},
				},
			},
		},
	}
	cfg := &config.AIConfig{
		Backends: []config.AIBackendConfig{
			{
				Name:    "local-hub",
				Kind:    "openai-compatible",
				BaseURL: "http://127.0.0.1:4000/v1",
				Node:    "node-a",
			},
		},
		Roles: map[string]config.AIRoleConfig{
			"coder": {
				Model:  "qwen3-coder",
				Prefer: []string{"local-hub"},
			},
		},
	}

	got := summarizeClusterModels(snap, cfg, "")
	for _, want := range []string{
		"Active Resident Models",
		"qwen3-coder on node-a (llama.cpp, port 8082, 8192 MB VRAM, warmth: 90/100)",
		"Local Ollama Models",
		"node-a (1 models): llama3.2:latest",
		"Configured AI Roles",
		`role "coder" -> model "qwen3-coder"`,
		"AI Backends",
		"local-hub (openai-compatible, node: node-a, enabled)",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summarizeClusterModels missing %q:\n%s", want, got)
		}
	}

	// Filter by non-existent node
	filtered := summarizeClusterModels(snap, cfg, "non-existent")
	if !strings.Contains(filtered, "None currently resident") {
		t.Fatalf("expected 'None currently resident' when filtered, got:\n%s", filtered)
	}
}

func TestSummarizeNodeFactsWithResidentAndOllama(t *testing.T) {
	node := models.NodeFacts{
		Name:     "node-a",
		OS:       "linux",
		Arch:     "amd64",
		Hostname: "node-a.local",
		Role:     "primary",
		Resources: &models.Resources{
			CPUCores:    8,
			CPUModel:    "AMD Ryzen",
			RAMTotalMB:  16384,
			RAMFreeMB:   8192,
			DiskTotalGB: 500,
			DiskFreeGB:  250,
			GPUs: []models.GPUInfo{
				{Model: "RTX 5060", Vendor: "NVIDIA", VRAMMB: 8192},
			},
		},
		ResidentModels: []models.ResidentModel{
			{
				Name:       "chat-27b",
				Runtime:    "llama.cpp",
				Port:       8082,
				SizeVRAMMB: 16384,
			},
		},
		Ollama: &models.OllamaInfo{
			Installed: true,
			Version:   "0.5.12",
			Models:    []string{"llama3.2:latest"},
		},
		Tools: []models.ToolInfo{
			{Name: "docker"},
			{Name: "git"},
		},
		Status: models.StatusComplete,
	}

	got := summarizeNodeFacts(node)
	for _, want := range []string{
		"Node: node-a (linux/amd64, node-a.local)",
		"Role: primary",
		"CPU: 8 cores (AMD Ryzen)",
		"RAM: 16384 MB total, 8192 MB free",
		"GPU: RTX 5060 (NVIDIA, 8192 MB VRAM)",
		"Resident models (1):",
		"- chat-27b (llama.cpp, port 8082, 16384 MB VRAM)",
		"Ollama: 0.5.12 (1 models: llama3.2:latest)",
		"Tools: docker, git",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("summarizeNodeFacts missing %q:\n%s", want, got)
		}
	}
}

func TestSummarizeNodeFactsPowerAndThermalEvidence(t *testing.T) {
	tests := []struct {
		name        string
		power       string
		battery     *int
		thermal     string
		noResources bool
		want        []string
		wantAbsent  []string
	}{
		{
			name:       "unknown readings are explicit",
			want:       []string{"Power: not observed", "Thermal: not observed"},
			wantAbsent: []string{"Battery:"},
		},
		{
			name:        "missing resources are explicit",
			noResources: true,
			want:        []string{"Power: not observed", "Thermal: not observed"},
		},
		{
			name:  "unknown power source remains unknown",
			power: "unknown",
			want:  []string{"Power: unknown", "Thermal: not observed"},
		},
		{
			name:    "nominal thermal and AC power",
			power:   "ac",
			thermal: "nominal",
			want:    []string{"Power: ac", "Thermal: nominal"},
		},
		{
			name:    "critical thermal and battery power",
			power:   "battery",
			battery: new(23),
			thermal: "critical",
			want:    []string{"Power: battery", "Battery: 23%", "Thermal: critical"},
		},
		{
			name:    "zero percent battery remains visible",
			power:   "battery",
			battery: new(0),
			thermal: "nominal",
			want:    []string{"Power: battery", "Battery: 0%", "Thermal: nominal"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := models.NodeFacts{}
			if !tt.noResources {
				node.Resources = &models.Resources{
					PowerSource: tt.power, BatteryPercent: tt.battery, ThermalState: tt.thermal,
				}
			}
			got := summarizeNodeFacts(node)
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Errorf("summary missing %q:\n%s", want, got)
				}
			}
			for _, absent := range tt.wantAbsent {
				if strings.Contains(got, absent) {
					t.Errorf("summary unexpectedly contains %q:\n%s", absent, got)
				}
			}
		})
	}
}
