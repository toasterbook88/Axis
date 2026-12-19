package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/state"
)

func TestTextPrintersShowFastestDegradation(t *testing.T) {
	const task = "analyze a git repo"
	const clause = "degraded_to=capacity (missing fresh successful completion time for beta)"
	reqs := placement.InferRequirements(task)
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{
		nodeComplete("alpha", 4096, "low", "git"),
		nodeComplete("beta", 8000, "low", "git"),
	}}
	for _, tc := range []struct {
		name     string
		timed    []string
		degraded bool
	}{
		{"degraded", []string{"alpha"}, true},
		{"not degraded", []string{"alpha", "beta"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &state.ClusterState{Nodes: map[string]state.NodeState{}}
			for _, node := range tc.timed {
				st.RecordObservation(models.ExecutionObservation{
					Scope:          placement.ObservationScopeForRequirements(node, reqs),
					LastSuccess:    true,
					WallTimeMS:     100,
					LastWallTimeMS: 100,
				})
			}
			restore := stubPlacementState(t, st, nil)
			defer restore()

			explanation, source, age, err := explainPlacementFromSnapshot(context.Background(), task, nil, models.PlacementObjectiveFastest, "", "", snap, "live", "")
			if err != nil {
				t.Fatal(err)
			}
			var explained, executed bytes.Buffer
			if err := printPlacementExplanationText(&explained, explanation, source, age); err != nil {
				t.Fatal(err)
			}
			printExecutionRanking(&executed, explanation.Decision.Ranking)
			for name, text := range map[string]string{"explain": explained.String(), "execution": executed.String()} {
				if tc.degraded && !strings.Contains(text, clause) {
					t.Fatalf("%s text is missing %q:\n%s", name, clause, text)
				}
				if !tc.degraded && strings.Contains(text, "degraded_to") {
					t.Fatalf("%s text reports a degradation:\n%s", name, text)
				}
			}
		})
	}
}
