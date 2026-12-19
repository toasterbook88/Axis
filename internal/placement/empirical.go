package placement

import (
	"fmt"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func observationBackend(reqs models.TaskRequirements, tool string) string {
	if len(reqs.PreferredBackends) > 0 {
		return strings.TrimSpace(reqs.PreferredBackends[0])
	}
	switch {
	case strings.EqualFold(tool, "apple-foundation-models"):
		return "apple-foundation-models"
	case strings.EqualFold(tool, "ollama"):
		return "ollama"
	case strings.EqualFold(tool, "llama-server"):
		return "llama.cpp"
	default:
		return ""
	}
}

func inferredToolForObservation(reqs models.TaskRequirements) string {
	if len(reqs.RequiredTools) == 1 {
		return strings.TrimSpace(reqs.RequiredTools[0])
	}
	for _, tool := range reqs.RequiredTools {
		switch {
		case strings.EqualFold(tool, "apple-foundation-models"):
			return tool
		case strings.EqualFold(tool, "ollama"):
			return tool
		case strings.EqualFold(tool, "llama-server"):
			return tool
		}
	}
	return ""
}

// ObservationScopeForRequirements normalizes the exact empirical scope used by
// guarded execution recording and placement lookup.
//
// ModelName is populated by extracting a model name from reqs.Description only
// for inference-related workload classes. Non-inference workloads leave ModelName
// empty — preserving backward compatibility and avoiding false positives from
// flags like -m in git commit messages.
//
// Requirements from InferRequirements carry their scope, and only the node is
// added to it.
func ObservationScopeForRequirements(node string, reqs models.TaskRequirements) models.ObservationScope {
	if reqs.ObservationScope != nil {
		scope := *reqs.ObservationScope
		scope.Node = strings.TrimSpace(node)
		return scope
	}
	tool := inferredToolForObservation(reqs)
	return models.ObservationScope{
		Node:      strings.TrimSpace(node),
		Workload:  reqs.Workload.Class,
		Backend:   observationBackend(reqs, tool),
		Tool:      tool,
		ModelName: inferenceModelName(reqs),
	}
}

// inferenceModelName extracts a model name from the task description when the
// workload is inference-related. Returns "" for all other workload classes to
// avoid false positives from generic -m flags (e.g. git commit -m "...").
func inferenceModelName(reqs models.TaskRequirements) string {
	switch reqs.Workload.Class {
	case models.ClassLocalLLMInference, models.ClassLongContextInference,
		models.ClassAppleIntelligence, models.ClassLlamaServer:
		return ExtractModelName(reqs.Description)
	default:
		return ""
	}
}

func freshObservation(n models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) (*models.ExecutionObservation, bool) {
	if st == nil {
		return nil, false
	}
	obs, ok := st.Observation(ObservationScopeForRequirements(n.Name, reqs))
	if !ok || obs == nil || !state.ObservationIsFresh(*obs, time.Now().UTC()) {
		return nil, false
	}
	return obs, true
}

// freshObservationForScope retrieves and freshness-validates an observation for a
// fully-assembled scope. Callers in hot loops can precompute constant scope fields
// (workload, backend, tool, model name) once and vary only the Node field per
// iteration, avoiding repeated regex-based model-name extraction.
func freshObservationForScope(scope models.ObservationScope, st *state.ClusterState) (*models.ExecutionObservation, bool) {
	if st == nil {
		return nil, false
	}
	obs, ok := st.Observation(scope)
	if !ok || obs == nil || !state.ObservationIsFresh(*obs, time.Now().UTC()) {
		return nil, false
	}
	return obs, true
}

func empiricalObservation(n models.NodeFacts, reqs models.TaskRequirements, st *state.ClusterState) *models.ExecutionObservation {
	obs, ok := freshObservation(n, reqs, st)
	if !ok {
		return nil
	}
	return obs
}

// usableWallTimeMS returns the latest run's wall time when it counts as a
// completion time (that run succeeded, time recorded), and 0 when it does not.
func usableWallTimeMS(obs *models.ExecutionObservation) int64 {
	if obs == nil || !obs.LastSuccess || obs.LastWallTimeMS <= 0 {
		return 0
	}
	return obs.LastWallTimeMS
}

func compareOptionalLower(a, b int64) int {
	switch {
	case a > 0 && b > 0 && a != b:
		if a < b {
			return 1
		}
		return -1
	default:
		return 0
	}
}

func compareObservationPreference(a, b *models.ExecutionObservation) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a != nil && b == nil:
		return 1
	case a == nil && b != nil:
		return -1
	}
	if a.LastSuccess != b.LastSuccess {
		if a.LastSuccess {
			return 1
		}
		return -1
	}
	if cmp := compareOptionalLower(a.ObservedRSSMB, b.ObservedRSSMB); cmp != 0 {
		return cmp
	}
	if cmp := compareOptionalLower(a.ObservedVRAMMB, b.ObservedVRAMMB); cmp != 0 {
		return cmp
	}
	if a.WallTimeMS != b.WallTimeMS {
		if a.WallTimeMS < b.WallTimeMS {
			return 1
		}
		return -1
	}
	if a.SampleCount != b.SampleCount {
		if a.SampleCount > b.SampleCount {
			return 1
		}
		return -1
	}
	return 0
}

func residentRuntimePreference(reqs models.TaskRequirements) string {
	switch {
	case requiresAppleFoundationModels(reqs):
		return "apple-foundation-models"
	case requiresTool(reqs.RequiredTools, "ollama"):
		return "ollama"
	case requiresTool(reqs.RequiredTools, "llama-server"):
		return "llama.cpp"
	}
	for _, backend := range reqs.PreferredBackends {
		switch strings.ToLower(strings.TrimSpace(backend)) {
		case "mlx":
			return "mlx"
		case "ollama":
			return "ollama"
		case "llama.cpp", "llama-server":
			return "llama.cpp"
		}
	}
	return ""
}

func relevantResidentModels(n models.NodeFacts, reqs models.TaskRequirements) []models.ResidentModel {
	if len(n.ResidentModels) == 0 {
		return nil
	}
	runtime := residentRuntimePreference(reqs)
	if runtime == "" {
		return nil
	}
	var relevant []models.ResidentModel
	for _, model := range n.ResidentModels {
		if strings.EqualFold(model.Runtime, runtime) && model.Serving() {
			relevant = append(relevant, model)
		}
	}
	return relevant
}

// residentModelRank returns a higher score for nodes with a relevant
// resident model already loaded. Currently a count; reserved for
// future qualitative scoring (warmth is layered on as a separate
// modelWarmthRank tiebreaker in ranker.go, not folded into this).
func residentModelRank(n models.NodeFacts, reqs models.TaskRequirements) int {
	return len(relevantResidentModels(n, reqs))
}

// modelWarmthRank returns a bounded rank ∈ {0, 1, 2} for the warmth
// of the relevant resident model on a node: 0 = cold (unknown, expired,
// or zero), 1 = warm (>0.5), 2 = hot (>0.9). When no relevant model is
// loaded, returns 0. Used as a tiebreaker at position 10 in
// RankCandidates — never a primary signal.
func modelWarmthRank(n models.NodeFacts, reqs models.TaskRequirements) int {
	relevant := relevantResidentModels(n, reqs)
	if len(relevant) == 0 {
		return 0
	}
	best := 0.0
	for _, m := range relevant {
		if m.WarmthScore > best {
			best = m.WarmthScore
		}
	}
	return warmthToRank(best)
}

// warmthToRank maps a continuous [0, 1] score to a 0/1/2 rank.
// Boundaries: 0 = cold, 1 = warm (>0.5), 2 = hot (>0.9).
func warmthToRank(score float64) int {
	switch {
	case score > 0.9:
		return 2
	case score > 0.5:
		return 1
	default:
		return 0
	}
}

func residentModelReason(n models.NodeFacts, reqs models.TaskRequirements) string {
	modelsForReq := relevantResidentModels(n, reqs)
	if len(modelsForReq) == 0 {
		return ""
	}
	names := make([]string, 0, minInt(len(modelsForReq), 3))
	for _, model := range modelsForReq {
		names = append(names, model.Name)
		if len(names) == 3 {
			break
		}
	}
	runtime := firstNonEmpty(modelsForReq[0].Runtime, residentRuntimePreference(reqs))
	return fmt.Sprintf("resident model locality: %s via %s already loaded", strings.Join(names, ", "), runtime)
}

func empiricalReason(obs *models.ExecutionObservation) string {
	if obs == nil {
		return ""
	}
	parts := []string{
		fmt.Sprintf("empirical history: %d run(s), avg %dms", obs.SampleCount, obs.WallTimeMS),
	}
	if obs.ObservedRSSMB > 0 {
		parts = append(parts, fmt.Sprintf("observed RSS %dMB", obs.ObservedRSSMB))
	}
	if obs.ObservedVRAMMB > 0 {
		parts = append(parts, fmt.Sprintf("observed VRAM %dMB", obs.ObservedVRAMMB))
	}
	if obs.ModelName != "" {
		parts = append(parts, fmt.Sprintf("model %s", obs.ModelName))
	}
	if !obs.LastSuccess {
		parts = append(parts, "last run unsuccessful")
	}
	return strings.Join(parts, ", ")
}
