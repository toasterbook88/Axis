package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

func TestServiceExecMismatchDoctorCheck(t *testing.T) {
	dir := t.TempDir()
	canonical := filepath.Join(dir, "usr-local-bin-axis")
	other := filepath.Join(dir, "stale-local-axis")
	link := filepath.Join(dir, "symlink-axis")

	if err := os.WriteFile(canonical, []byte("bin"), 0o755); err != nil {
		t.Fatalf("write canonical: %v", err)
	}
	if err := os.WriteFile(other, []byte("old"), 0o755); err != nil {
		t.Fatalf("write other: %v", err)
	}
	if err := os.Symlink(canonical, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	// Symlink resolving to the same target must NOT warn.
	if got := serviceExecMismatchDoctorCheck(canonical, link); got != nil {
		t.Fatalf("expected nil for symlink to same binary, got %+v", *got)
	}

	// Distinct resolved files must warn and name both paths.
	got := serviceExecMismatchDoctorCheck(canonical, other)
	if got == nil {
		t.Fatal("expected warning for distinct resolved binaries")
	}
	if got.Status != "warn" || got.Name != "Daemon Service Binary" {
		t.Fatalf("unexpected check: %+v", *got)
	}
	if !strings.Contains(got.Message, canonical) || !strings.Contains(got.Message, other) {
		t.Fatalf("expected both paths in message, got: %s", got.Message)
	}
}

func TestStaleLANEndpointDoctorChecks(t *testing.T) {
	prevLocal := doctorNodeIsLocal
	doctorNodeIsLocal = func(n config.NodeConfig) bool { return n.Name == "local-node" }
	t.Cleanup(func() { doctorNodeIsLocal = prevLocal })

	cfg := &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "local-node", Hostname: "10.0.0.1"},
			{
				Name:     "stale-peer",
				Hostname: "10.0.0.99",
				Endpoints: []config.NodeEndpoint{
					{Name: "lan", Hostname: "10.0.0.99"},
					{Name: "tailscale", Hostname: "198.51.100.20"},
				},
			},
			{
				Name:     "fresh-peer",
				Hostname: "10.0.0.42",
				Endpoints: []config.NodeEndpoint{
					{Name: "lan", Hostname: "10.0.0.42"},
				},
			},
		},
	}

	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:   "stale-peer",
				Status: models.StatusComplete,
				Addresses: []models.NetworkAddress{
					{Address: "10.0.0.43", Kind: "ipv4"},
					{Address: "198.51.100.20", Kind: "ipv4"},
				},
			},
			{
				Name:   "fresh-peer",
				Status: models.StatusComplete,
				Addresses: []models.NetworkAddress{
					{Address: "10.0.0.42", Kind: "ipv4"},
				},
			},
		},
	}

	checks := staleLANEndpointDoctorChecks(cfg, snap)
	if len(checks) != 1 {
		t.Fatalf("expected 1 stale LAN check, got %d: %+v", len(checks), checks)
	}
	if checks[0].Name != "Stale LAN endpoint: stale-peer" || checks[0].Status != "warn" {
		t.Fatalf("unexpected check: %+v", checks[0])
	}
	if !strings.Contains(checks[0].Message, "10.0.0.99") || !strings.Contains(checks[0].Message, "10.0.0.43") {
		t.Fatalf("expected stale and observed IPs in message, got: %s", checks[0].Message)
	}
}

func TestRosterDriftDoctorChecks(t *testing.T) {
	dir := t.TempDir()
	peerFile := filepath.Join(dir, "peer-a.json")
	matchFile := filepath.Join(dir, "peer-match.json")

	writePeer := func(path string, names []string) {
		t.Helper()
		nodes := make([]models.NodeFacts, 0, len(names))
		for _, nm := range names {
			nodes = append(nodes, models.NodeFacts{Name: nm, Status: models.StatusComplete})
		}
		status, ok := envelopeDisposition("live", 0)
		payload := map[string]any{
			"schema_version": machineOutputSchemaV1,
			"command":        "status",
			"ok":             ok,
			"status":         status,
			"warnings":       []any{},
			"data": map[string]any{
				"source":   "live",
				"snapshot": models.ClusterSnapshot{Nodes: nodes},
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal peer: %v", err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatalf("write peer: %v", err)
		}
	}

	writePeer(peerFile, []string{"alpha", "beta", "gamma"})
	writePeer(matchFile, []string{"alpha", "beta"})

	cfg := &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "alpha", Hostname: "198.51.100.1"},
			{Name: "beta", Hostname: "198.51.100.2"},
		},
	}

	checks := rosterDriftDoctorChecks(cfg, []string{peerFile, matchFile})
	if len(checks) != 2 {
		t.Fatalf("expected 2 checks, got %d", len(checks))
	}
	if checks[0].Status != "warn" || !strings.Contains(checks[0].Message, "missing locally: gamma") {
		t.Fatalf("expected drift warning naming gamma, got: %+v", checks[0])
	}
	if checks[1].Status != "pass" {
		t.Fatalf("expected pass for matching peer roster, got: %+v", checks[1])
	}
}
