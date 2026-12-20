package axismcp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestListAndInspectReservations(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	axisDir := filepath.Join(home, ".axis")
	if err := os.MkdirAll(axisDir, 0o700); err != nil {
		t.Fatal(err)
	}

	stale := time.Now().UTC().Add(-10 * time.Minute)
	raw, err := json.MarshalIndent(map[string]any{
		"entries": []map[string]any{{
			"id":             "lease-keep",
			"node":           "node-a",
			"owner_exec_id":  "sess",
			"owner_surface":  "test",
			"ram_mb":         512,
			"created_at":     stale,
			"last_heartbeat": stale,
			"description":    "stale on purpose",
		}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(axisDir, "ledger.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	list := NewServer(false, "", nil).ListTools()["list_reservations"].Handler
	listReq := mcpproto.CallToolRequest{}
	listReq.Params.Arguments = map[string]any{}
	listRes, err := list(context.Background(), listReq)
	if err != nil || listRes.IsError {
		t.Fatalf("list: err=%v result=%v", err, listRes)
	}
	payload, _ := json.Marshal(listRes.StructuredContent)
	if !strings.Contains(string(payload), "lease-keep") {
		t.Fatalf("expected stale entry in list: %s", payload)
	}

	filtered := mcpproto.CallToolRequest{}
	filtered.Params.Arguments = map[string]any{"node": "node-a"}
	filtRes, err := list(context.Background(), filtered)
	if err != nil || filtRes.IsError {
		t.Fatalf("list filter: err=%v result=%v", err, filtRes)
	}
	filtPayload, _ := json.Marshal(filtRes.StructuredContent)
	if !strings.Contains(string(filtPayload), "lease-keep") {
		t.Fatalf("node-a filter should keep entry: %s", filtPayload)
	}

	other := mcpproto.CallToolRequest{}
	other.Params.Arguments = map[string]any{"node": "missing-node"}
	otherRes, err := list(context.Background(), other)
	if err != nil || otherRes.IsError {
		t.Fatalf("list empty filter: err=%v", err)
	}
	otherPayload, _ := json.Marshal(otherRes.StructuredContent)
	if strings.Contains(string(otherPayload), "lease-keep") {
		t.Fatalf("node filter should exclude entry: %s", otherPayload)
	}

	insp := mcpproto.CallToolRequest{}
	insp.Params.Arguments = map[string]any{"id": "lease-keep"}
	inspRes, err := inspectReservationTool(context.Background(), insp)
	if err != nil || inspRes.IsError {
		t.Fatalf("inspect: err=%v result=%v", err, inspRes)
	}

	missing := mcpproto.CallToolRequest{}
	missing.Params.Arguments = map[string]any{"id": "no-such"}
	missRes, err := inspectReservationTool(context.Background(), missing)
	if err != nil {
		t.Fatal(err)
	}
	if !missRes.IsError {
		t.Fatal("expected missing id error")
	}

	data, err := os.ReadFile(filepath.Join(axisDir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "lease-keep") {
		t.Fatalf("ledger missing stale entry after read tools: %s", data)
	}

	// Contrast: Load() would reclaim; ensure we did not.
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if err := ledger.LockFile(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer ledger.UnlockFile()
	if err := ledger.LoadReadOnly(); err != nil {
		t.Fatal(err)
	}
	if len(ledger.Entries()) != 1 {
		t.Fatalf("expected stale entry retained, got %d", len(ledger.Entries()))
	}
}

func TestReservationToolsRegisteredOutsideTriangle(t *testing.T) {
	s := NewServer(false, "", nil)
	tools := s.ListTools()
	if _, ok := tools["list_reservations"]; !ok {
		t.Fatal("missing list_reservations")
	}
	if _, ok := tools["inspect_reservation"]; !ok {
		t.Fatal("missing inspect_reservation")
	}
	if len(tools) != 27 {
		t.Fatalf("tool count = %d, want 27", len(tools))
	}
	req := tools["triangle_request_lease"]
	rel := tools["triangle_release_lease"]
	hb := tools["triangle_heartbeat_lease"]
	if req.Tool.Annotations.DestructiveHint == nil || !*req.Tool.Annotations.DestructiveHint {
		t.Fatal("triangle_request_lease should be destructive")
	}
	if rel.Tool.Annotations.DestructiveHint == nil || !*rel.Tool.Annotations.DestructiveHint {
		t.Fatal("triangle_release_lease should be destructive")
	}
	if hb.Tool.Annotations.DestructiveHint == nil || *hb.Tool.Annotations.DestructiveHint {
		t.Fatal("triangle_heartbeat_lease should set destructiveHint=false")
	}
	sim := tools["simulate_workload_plan"]
	props := sim.Tool.InputSchema.Properties
	if props != nil {
		if _, ok := props["cached"]; ok {
			t.Fatal("simulate_workload_plan must not advertise unused cached arg")
		}
	}
}
