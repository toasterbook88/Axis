package placement

import (
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

func TestRankCandidatesPrefersFreshEmpiricalObservationWhenAllocatableTied(t *testing.T) {
	alpha := nodeComplete("alpha", 6000, "none", "git")
	beta := nodeComplete("beta", 6000, "none", "git")
	reqs := models.TaskRequirements{
		RequiredTools: []string{"git"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassRepoAnalysis},
	}
	st := &state.ClusterState{
		Observations: map[string]models.ExecutionObservation{},
	}
	st.RecordObservation(models.ExecutionObservation{
		Scope:       ObservationScopeForRequirements("alpha", reqs),
		ObservedAt:  time.Now().UTC(),
		SampleCount: 1,
		LastSuccess: true,
		WallTimeMS:  6000,
	})
	st.RecordObservation(models.ExecutionObservation{
		Scope:       ObservationScopeForRequirements("beta", reqs),
		ObservedAt:  time.Now().UTC(),
		SampleCount: 1,
		LastSuccess: true,
		WallTimeMS:  1500,
	})

	ranked := RankCandidates([]models.NodeFacts{alpha, beta}, reqs, st)
	if ranked[0].Name != "beta" {
		t.Fatalf("expected beta first on faster fresh empirical history, got %s", ranked[0].Name)
	}
}

func TestRankCandidatesIgnoresStaleObservations(t *testing.T) {
	alpha := nodeComplete("alpha", 6000, "none", "git")
	beta := nodeComplete("beta", 6000, "none", "git")
	reqs := models.TaskRequirements{
		RequiredTools: []string{"git"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassRepoAnalysis},
	}
	st := &state.ClusterState{
		Observations: map[string]models.ExecutionObservation{},
	}
	st.RecordObservation(models.ExecutionObservation{
		Scope:       ObservationScopeForRequirements("beta", reqs),
		ObservedAt:  time.Now().UTC().Add(-(state.ObservationStaleAfter + time.Minute)),
		SampleCount: 1,
		LastSuccess: true,
		WallTimeMS:  1,
	})

	ranked := RankCandidates([]models.NodeFacts{beta, alpha}, reqs, st)
	if ranked[0].Name != "alpha" {
		t.Fatalf("expected stale observation to be ignored and alphabetical tie-break to win, got %s", ranked[0].Name)
	}
}

func TestRankCandidatesPrefersResidentModelLocality(t *testing.T) {
	cold := nodeComplete("cold", 6000, "none", "ollama")
	warm := nodeComplete("warm", 6000, "none", "ollama")
	warm.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	warm.ResidentModels = []models.ResidentModel{
		{Name: "llama3:8b", Runtime: "ollama", Source: "ollama-ps"},
	}

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}

	ranked := RankCandidates([]models.NodeFacts{cold, warm}, reqs, nil)
	if ranked[0].Name != "warm" {
		t.Fatalf("expected resident ollama model locality to win, got %s", ranked[0].Name)
	}
}

// Explicit non-loaded rows are not resident-model locality.
func TestResidentModelRankIgnoresNonServingStates(t *testing.T) {
	n := nodeComplete("n", 6000, "none", "llama-server")
	n.ResidentModels = []models.ResidentModel{
		{Name: "gone", Runtime: "llama.cpp", State: models.ModelCatalogDown},
		{Name: "warming", Runtime: "llama.cpp", State: models.ModelCatalogLoading},
		{Name: "listed", Runtime: "llama.cpp", State: models.ModelCatalogListed},
		{Name: "ok", Runtime: "llama.cpp", State: models.ModelCatalogLoaded},
	}
	reqs := models.TaskRequirements{RequiredTools: []string{"llama-server"}, Workload: models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference}}
	if got := residentModelRank(n, reqs); got != 1 {
		t.Fatalf("rank = %d, want 1 (only loaded row included)", got)
	}
}

func TestSelectBestNodeReasoningMentionsEmpiricalAndResidentModelSignals(t *testing.T) {
	alpha := nodeComplete("alpha", 6000, "none", "ollama")
	alpha.Ollama = &models.OllamaInfo{Installed: true, Running: true}
	alpha.ResidentModels = []models.ResidentModel{
		{Name: "llama3:8b", Runtime: "ollama", Source: "ollama-ps"},
	}
	beta := nodeComplete("beta", 6000, "none", "ollama")

	reqs := models.TaskRequirements{
		RequiredTools: []string{"ollama"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLocalLLMInference},
	}
	st := &state.ClusterState{
		Observations: map[string]models.ExecutionObservation{},
	}
	st.RecordObservation(models.ExecutionObservation{
		Scope:       ObservationScopeForRequirements("alpha", reqs),
		ObservedAt:  time.Now().UTC(),
		SampleCount: 2,
		LastSuccess: true,
		WallTimeMS:  1200,
	})

	decision := SelectBestNode(reqs, []models.NodeFacts{beta, alpha}, st)
	reasoning := strings.Join(decision.Reasoning, "\n")
	if !strings.Contains(reasoning, "empirical history:") {
		t.Fatalf("expected empirical reasoning, got %v", decision.Reasoning)
	}
	if !strings.Contains(reasoning, "resident model locality:") {
		t.Fatalf("expected resident model reasoning, got %v", decision.Reasoning)
	}
}

func TestRankCandidatesPrefersLlamaServerResidentModelLocality(t *testing.T) {
	cold := nodeComplete("cold", 6000, "none", "llama-server")
	warm := nodeComplete("warm", 6000, "none", "llama-server")
	warm.ResidentModels = []models.ResidentModel{
		{Name: "llama3:8b-q4", Runtime: "llama.cpp", Source: "proc-cmdline"},
	}

	reqs := models.TaskRequirements{
		RequiredTools: []string{"llama-server"},
		Workload:      models.WorkloadProfileMatch{Class: models.ClassLlamaServer},
	}

	ranked := RankCandidates([]models.NodeFacts{cold, warm}, reqs, nil)
	if ranked[0].Name != "warm" {
		t.Fatalf("expected llama-server resident model locality to win, got %s", ranked[0].Name)
	}
}

func TestRankCandidatesPrefersLlamaCppBackendResidentModelLocality(t *testing.T) {
	cold := nodeComplete("cold", 6000, "none", "llama-server")
	warm := nodeComplete("warm", 6000, "none", "llama-server")
	warm.ResidentModels = []models.ResidentModel{
		{Name: "mistral:7b-q4", Runtime: "llama.cpp", Source: "proc-cmdline"},
	}

	// Task specifies preferred backend rather than a required tool.
	reqs := models.TaskRequirements{
		PreferredBackends: []string{"llama.cpp"},
		Workload:          models.WorkloadProfileMatch{Class: models.ClassLlamaServer},
	}

	ranked := RankCandidates([]models.NodeFacts{cold, warm}, reqs, nil)
	if ranked[0].Name != "warm" {
		t.Fatalf("expected llama.cpp preferred backend to surface resident model locality, got %s", ranked[0].Name)
	}
}

// axis_place appends " local" for prefer_local. "ollama run local" would then
// read as a model name, and the exclusion would look up another scope than the
// one the run was recorded under.
func TestObservedRSSExclusionUsesTheInferredScope(t *testing.T) {
	node := nodeComplete("solo", 30000, "none", "ollama")
	reqs := InferRequirements("run inference via ollama run")
	st := &state.ClusterState{}
	st.RecordObservation(models.ExecutionObservation{
		Scope: ObservationScopeForRequirements("solo", reqs), LastSuccess: true, ObservedRSSMB: 900000,
	})
	for _, suffix := range []string{"", " local"} {
		changed := reqs
		changed.Description += suffix
		reason, blocked := empiricalObservedRAMExclusionReason(node, changed, st, 30000, inferenceModelName(changed))
		if !blocked {
			t.Errorf("suffix %q: recorded RSS did not exclude the node (reason %q)", suffix, reason)
		}
	}
}
