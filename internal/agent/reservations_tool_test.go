package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/state"
)

// Leases taken over HTTP or MCP live only in the ledger, the authority that
// axis reservations list and the placement overlays read.
func TestAxisReservationsReadsLedger(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AXIS_HOME", "")
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	// Rows left by an older AXIS. They must not answer for the ledger.
	st := &state.ClusterState{Nodes: map[string]state.NodeState{"node-old": {ActiveTasks: 1, ReservedMB: 512}}}
	reg := NewToolRegistry(NewToolContext(&RuntimeView{Ledger: ledger, State: st}, nil))
	list := func() string {
		t.Helper()
		out, err := reg.Execute(context.Background(), "axis_reservations", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := list(); got != "No active reservations." {
		t.Errorf("an empty ledger is an observed zero, got %q", got)
	}

	ledger.SetNodeCapacity("node-a", 32768)
	for _, e := range []reservation.Entry{
		{ID: "lease-b", Node: "node-a", RAMMB: 1024},
		{ID: "lease-a", Node: "node-a", RAMMB: 2048, OwnerSurface: "mcp", LastHeartbeat: time.Now()},
	} {
		if _, err := ledger.Reserve(e); err != nil {
			t.Fatal(err)
		}
	}
	got := list()
	for _, want := range []string{"Active reservations for 1 nodes", "- node-a: 2 reservations, 3072 MB reserved", "lease-a: 2048 MB, active, owner mcp"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "node-old") || strings.Index(got, "lease-a") > strings.Index(got, "lease-b") {
		t.Errorf("want ledger entries only, in ID order:\n%s", got)
	}
	if sum := formatToolResultSummary("axis_reservations", got); sum != "axis_reservations: found 1 nodes with active reservations" {
		t.Errorf("summary = %q", sum)
	}
}
