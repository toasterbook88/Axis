package main

import (
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

func TestBuildContextBlockDistinguishesEmptyFromIneligible(t *testing.T) {
	if got := buildContextBlock(&models.ClusterSnapshot{}, models.TaskRequirements{}, "t", "daemon-cache", nil, nil); got != "No nodes found in cluster." {
		t.Fatalf("empty snapshot: %q", got)
	}

	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{
		{Name: "alpha", Status: models.StatusUnreachable},
		{Name: "beta", Status: models.StatusPartial, Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 4096}},
		{Name: "gamma", Status: models.StatusComplete, CapacityConflict: "duplicate stable ID",
			Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 4096}},
	}}
	got := buildContextBlock(snap, models.TaskRequirements{}, "t", "daemon-cache", nil, nil)
	if strings.Contains(got, "No nodes found") {
		t.Fatalf("observed nodes reported as an empty cluster: %q", got)
	}
	for _, want := range []string{"3 nodes observed", "alpha: unreachable", "beta: partial", "gamma: identity conflict: duplicate stable ID"} {
		if !strings.Contains(got, want) {
			t.Errorf("context block missing %q: %q", want, got)
		}
	}
}

func TestBuildContextBlockBoundsIneligibleListing(t *testing.T) {
	var nodes []models.NodeFacts
	for _, name := range []string{"n01", "n02", "n03", "n04", "n05", "n06", "n07", "n08", "n09", "n10", "n11", "n12"} {
		nodes = append(nodes, models.NodeFacts{Name: name, Status: models.StatusUnreachable})
	}
	got := buildContextBlock(&models.ClusterSnapshot{Nodes: nodes}, models.TaskRequirements{}, "t", "daemon-cache", nil, nil)
	if !strings.Contains(got, "n10: unreachable") || strings.Contains(got, "n11:") || !strings.Contains(got, "and 2 more") {
		t.Fatalf("listing not bounded to 10 nodes: %q", got)
	}
}
