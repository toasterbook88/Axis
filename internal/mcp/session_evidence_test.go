package axismcp

import (
	"context"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/state"
	"testing"
	"time"
)

func TestEvidenceSessionRechecksBothPaths(t *testing.T) {
	start := time.Now().UTC()
	for _, placementRead := range []bool{false, true} {
		mode := "snapshot"
		if placementRead {
			mode = "placement"
		}
		t.Run(mode, func(t *testing.T) {
			now := start
			n := models.NodeFacts{Name: "one", Status: models.StatusComplete, CollectedAt: start.Add(-30 * time.Second), Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 7000, GPUs: []models.GPUInfo{{Model: "fixture"}}}, Tools: []models.ToolInfo{{Name: "compiler"}}, RAMAllocatableMB: 6000, RuntimeEvidence: models.RuntimeEvidence{ObservedAt: start.Add(-119 * time.Second), Coverage: models.RuntimeObserved}}
			source := &models.ClusterSnapshot{Timestamp: start, Nodes: []models.NodeFacts{n}, Summary: models.ClusterSummary{TotalRAMMB: 8192, TotalAllocatableMB: 6000, TotalReservedMB: 1024}}
			calls := 0
			defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
				calls++
				return source, "cache", nil
			})()
			defer stubMCPStateLoader(t, func() (*state.ClusterState, error) { return &state.ClusterState{}, nil })()
			c := NewSessionCache(2*time.Minute, true, "stub")
			c.now = func() time.Time { return now }
			read := func() *models.ClusterSnapshot {
				s, _, err := c.get(t.Context(), "one", placementRead)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			first := read()
			if len(first.Nodes[0].Tools) != 1 || len(first.Nodes[0].Resources.GPUs) != 1 {
				t.Fatal("positive evidence lost before deadline")
			}
			for _, age := range []time.Duration{time.Second, 2 * time.Second} {
				now = start.Add(age)
				next := read()
				if len(next.Nodes[0].Tools) != 0 || len(next.Nodes[0].Resources.GPUs) != 0 || !next.Nodes[0].CapacityEligible() {
					t.Fatal("runtime expiry should preserve only core capacity")
				}
				if !placement.SelectBestNode(models.TaskRequirements{}, next.Nodes, nil).OK || placement.SelectBestNode(models.TaskRequirements{RequiredTools: []string{"compiler"}}, next.Nodes, nil).OK {
					t.Fatal("mixed-age placement")
				}
			}
			now = start.Add(time.Minute)
			last := read()
			if calls != 1 || last.Summary.TotalRAMMB != 0 || last.Summary.TotalAllocatableMB != 0 || last.Summary.TotalReservedMB != 1024 || last.Nodes[0].CapacityEligible() {
				t.Fatalf("reads=%d summary=%+v", calls, last.Summary)
			}
			if !last.Nodes[0].CollectedAt.Equal(n.CollectedAt) || len(first.Nodes[0].Resources.GPUs) != 1 || len(source.Nodes[0].Tools) != 1 {
				t.Fatal("cache read changed its source")
			}
		})
	}
}
