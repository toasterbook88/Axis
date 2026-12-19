package main

import (
	"context"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

func TestPlaceAndExplainAdvertiseOSArchAndHeadroom(t *testing.T) {
	commands := []struct {
		name string
		run  func() (string, string, string)
	}{
		{
			name: "task place",
			run: func() (string, string, string) {
				cmd := taskPlaceCmd()
				if err := cmd.ParseFlags([]string{"--os", "linux", "--arch", "amd64", "--objective", "headroom"}); err != nil {
					t.Fatal(err)
				}
				osName, err := cmd.Flags().GetString("os")
				if err != nil {
					t.Fatal(err)
				}
				archName, err := cmd.Flags().GetString("arch")
				if err != nil {
					t.Fatal(err)
				}
				return osName, archName, cmd.Flags().Lookup("objective").Usage
			},
		},
		{
			name: "placement explain",
			run: func() (string, string, string) {
				cmd := newPlacementExplainCommand("explain", "explain")
				if err := cmd.ParseFlags([]string{"--os", "darwin", "--arch", "arm64"}); err != nil {
					t.Fatal(err)
				}
				osName, err := cmd.Flags().GetString("os")
				if err != nil {
					t.Fatal(err)
				}
				archName, err := cmd.Flags().GetString("arch")
				if err != nil {
					t.Fatal(err)
				}
				return osName, archName, cmd.Flags().Lookup("objective").Usage
			},
		},
	}
	for _, tc := range commands {
		t.Run(tc.name, func(t *testing.T) {
			osName, archName, usage := tc.run()
			if osName == "" || archName == "" {
				t.Fatalf("flags did not parse: os=%q arch=%q", osName, archName)
			}
			if !strings.Contains(usage, "headroom") || !strings.Contains(usage, "capacity (default)") || !strings.Contains(usage, "spread") || !strings.Contains(usage, "fastest") {
				t.Fatalf("objective help = %q", usage)
			}
		})
	}
}

func TestExplainPlacementFromSnapshotForwardsOS(t *testing.T) {
	restore := stubPlacementState(t, &state.ClusterState{Nodes: map[string]state.NodeState{}}, nil)
	defer restore()

	linuxNode := nodeComplete("linux-box", 4096, "low", "git")
	linuxNode.OS = "linux"
	darwinNode := nodeComplete("darwin-box", 9000, "low", "git")
	darwinNode.OS = "darwin"
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{darwinNode, linuxNode}}

	got, _, _, err := explainPlacementFromSnapshot(context.Background(), "analyze a git repo", nil, "", "linux", "", snap, "live", "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Decision.Node != "linux-box" {
		t.Fatalf("os filter selected %q", got.Decision.Node)
	}

	open, _, _, err := explainPlacementFromSnapshot(context.Background(), "analyze a git repo", nil, "", "   ", "", snap, "live", "")
	if err != nil {
		t.Fatal(err)
	}
	if open.Decision.Node != "darwin-box" {
		t.Fatalf("whitespace os filtered the larger node, selected %q", open.Decision.Node)
	}
}
