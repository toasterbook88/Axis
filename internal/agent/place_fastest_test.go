package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/state"
)

// Constraints the caller adds filter nodes. They must not hide the history
// recorded for the same description.
func TestPlaceFastestKeepsHistoryWithAddedConstraints(t *testing.T) {
	node := func(name string, freeMB int64) models.NodeFacts {
		return models.NodeFacts{
			Name: name, Hostname: name + ".example.com", Status: models.StatusComplete,
			Resources: &models.Resources{RAMTotalMB: 32768, RAMFreeMB: freeMB, Pressure: "none", CPUCores: 8,
				GPUs: []models.GPUInfo{{Model: "Test GPU", Vendor: "nvidia", VRAMMB: 8192, Capabilities: []string{"cuda"}}}},
			Tools: []models.ToolInfo{{Name: "git", Path: "/usr/bin/git"}, {Name: "go", Path: "/usr/bin/go"}},
		}
	}
	for _, task := range []string{"inspect repo", "go build the repo"} {
		st := &state.ClusterState{}
		for name, ms := range map[string]int64{"quick": 100, "roomy": 900} {
			st.RecordObservation(models.ExecutionObservation{
				Scope:      placement.ObservationScopeForRequirements(name, placement.InferRequirements(task)),
				ObservedAt: time.Now().UTC(), LastSuccess: true, WallTimeMS: ms, LastWallTimeMS: ms,
			})
		}
		r := NewToolRegistry(NewToolContext(&RuntimeView{
			Snapshot: &models.ClusterSnapshot{Nodes: []models.NodeFacts{node("quick", 8000), node("roomy", 16000)}},
			State:    st,
		}, nil))
		for _, extra := range []string{``, `,"required_tools":["git"]`, `,"required_tools":["go"]`, `,"require_gpu":true`, `,"prefer_local":true`} {
			t.Run(task+extra, func(t *testing.T) {
				res, err := r.Execute(context.Background(), "axis_place", json.RawMessage(`{"description":"`+task+`","objective":"fastest"`+extra+`}`))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(res, "Placement: quick (predicted_completion_time = 0.100s") || strings.Contains(res, "degraded") {
					t.Fatalf("added constraint hid recorded times:\n%s", res)
				}
			})
		}
	}
}
