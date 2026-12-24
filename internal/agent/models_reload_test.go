package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

// axis_models reports resident models, so like the other cluster tools it must
// read the runtime again instead of the view the session started with.
func TestAxisModelsReloadsClusterView(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AXIS_HOME", "")
	view := func(resident string) *RuntimeView {
		return &RuntimeView{Config: &config.Config{}, State: &state.ClusterState{}, Snapshot: &models.ClusterSnapshot{Nodes: []models.NodeFacts{{
			Name: "node-a", Status: models.StatusComplete,
			ResidentModels: []models.ResidentModel{{Name: resident, Runtime: "ollama"}},
		}}}}
	}
	a := New(Config{Model: "fake", Autonomy: AutonomyEdit, ToolContext: NewToolContext(view("model-at-start"),
		func(context.Context) (*RuntimeView, error) { return view("model-now"), nil })})
	var call chat.ToolCall
	call.Function.Name = "axis_models"
	call.Function.Arguments = []byte(`{}`)
	out, err := a.dispatchToolCall(t.Context(), call)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "model-now") || strings.Contains(out, "model-at-start") {
		t.Fatalf("want the models resident now, got:\n%s", out)
	}
}
