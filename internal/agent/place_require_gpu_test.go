package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

// The parameter is documented as "requirement that the node must have a
// dedicated GPU", so a larger node without one must not win.
func TestAxisPlaceRequireGPUExcludesNodesWithoutOne(t *testing.T) {
	node := func(name string, freeMB int64, gpus ...models.GPUInfo) models.NodeFacts {
		return models.NodeFacts{
			Name: name, Hostname: name + ".example.com", Status: models.StatusComplete,
			Resources: &models.Resources{RAMTotalMB: 65536, RAMFreeMB: freeMB, Pressure: "none", CPUCores: 8, GPUs: gpus},
		}
	}
	cpu := node("cpu", 60000)
	display := node("display", 50000, models.GPUFromString("Intel Corporation UHD Graphics 630"), models.GPUFromString("ASPEED Technology, Inc. ASPEED Graphics Family"))
	place := func(args string, nodes ...models.NodeFacts) string {
		t.Helper()
		r := NewToolRegistry(NewToolContext(&RuntimeView{Snapshot: &models.ClusterSnapshot{Nodes: nodes}}, nil))
		out, err := r.Execute(context.Background(), "axis_place", json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const required, optional = `{"description":"render the clip","require_gpu":true}`, `{"description":"render the clip"}`
	const reason = "no cuda, metal or rocm GPU observed"

	for _, model := range []string{"NVIDIA GeForce RTX 4090", "Apple M3 Pro", "AMD Radeon RX 7900"} {
		gpu := node("gpu", 30000, models.GPUFromString(model))
		if out := place(required, cpu, display, gpu); !strings.Contains(out, "Placement: gpu ") || strings.Count(out, reason) != 2 {
			t.Errorf("%s: want the GPU node, with both others excluded:\n%s", model, out)
		}
	}
	if out := place(required, cpu, display); strings.Contains(out, "Placement: cpu ") || strings.Contains(out, "Placement: display ") {
		t.Errorf("placed although no node has a GPU:\n%s", out)
	}
	if out := place(optional, cpu, display); !strings.Contains(out, "Placement: cpu ") || strings.Contains(out, reason) {
		t.Errorf("without require_gpu nothing is excluded for its GPU:\n%s", out)
	}
}
