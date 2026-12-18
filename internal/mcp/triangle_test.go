package axismcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestUniqueCapacityMCPRefusesDuplicateProvers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := models.NodeFacts{Name: "alpha", Status: models.StatusComplete, CollectedAt: time.Now(), Identity: models.NewNodeIdentity("shared", "fixture"), ReservationTargetID: "shared", Resources: &models.Resources{RAMTotalMB: 8192}}
	b := a
	b.Name = "beta"
	defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{a, b}}, "cache", nil
	})()
	req := toolRequest(map[string]any{"node": "alpha", "owner_exec_id": "owner", "owner_surface": "test", "ram_mb": 64})
	res, err := triangleRequestLeaseTool(t.Context(), req, true, "stub")
	if err != nil || !res.IsError {
		t.Fatalf("ambiguous target: %v, %v", res, err)
	}
	if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
		t.Fatalf("refusal wrote ledger: %v", err)
	}
}

func TestLeaseReclaimsOnlyWithGrant(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := reservation.NewLedger(reservation.DefaultLimits(), nil)
	l.SetNodeCapacity("fixture", 8192)
	if _, err := l.Reserve(reservation.Entry{Node: "fixture", ID: "expired", RAMMB: 7168, ExpiresAt: time.Now().Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(reservation.Path())
	if err != nil {
		t.Fatal(err)
	}
	defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{{Name: "fixture", Status: models.StatusComplete, CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192}}}}, "cache", nil
	})()
	for _, ram := range []int{9000, 1024} {
		req := toolRequest(map[string]any{"node": "fixture", "id": "new", "owner_exec_id": "owner", "owner_surface": "test", "ram_mb": ram})
		res, err := triangleRequestLeaseTool(t.Context(), req, true, "stub")
		if err != nil || res.IsError != (ram == 9000) {
			t.Fatalf("request %d: %v, %v", ram, res, err)
		}
		if ram == 9000 {
			after, err := os.ReadFile(reservation.Path())
			if err != nil || string(after) != string(before) {
				t.Fatalf("rejected request changed disk: %v", err)
			}
		}
	}
	rows, err := reservation.ReadDiskEntries()
	if err != nil || len(rows) != 1 || rows[0].ID != "new" {
		t.Fatalf("unexpected committed leases: %v, %v", rows, err)
	}
}

func TestLeaseObservationOutsideWriterLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	restore := stubCachedSnapshotFetcher(t, func(ctx context.Context, _ string) (*models.ClusterSnapshot, string, error) {
		other := reservation.NewLedger(reservation.DefaultLimits(), nil)
		if err := other.LockFile(ctx); err != nil {
			t.Fatalf("writer held during observation: %v", err)
		}
		other.UnlockFile()
		return &models.ClusterSnapshot{
			Timestamp: time.Now(),
			Nodes:     []models.NodeFacts{{Name: "fixture", Status: models.StatusComplete, CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192}}},
		}, "cache", nil
	})
	defer restore()
	req := toolRequest(map[string]any{"node": "fixture", "owner_exec_id": "owner", "owner_surface": "test", "ram_mb": 64, "vram_mb": 0})
	res, err := triangleRequestLeaseTool(ctx, req, true, "stub")
	if err != nil || res.IsError {
		t.Fatalf("fresh RAM-only request refused: %v, %v", res, err)
	}
}

func TestLeaseRequestRejectsLossyDefaults(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{
			{Name: "fixture", Status: models.StatusComplete, CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192}},
		}}, "cache", nil
	})()
	server := NewServer(true, "stub", nil)
	call := func(fields string) {
		request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"triangle_request_lease","arguments":{"node":"fixture","owner_exec_id":"exec","owner_surface":"test",%s}}}`, fields)
		server.HandleMessage(t.Context(), json.RawMessage(request))
	}
	for _, bad := range []string{`"id":null`, `"id":123`, `"id":{}`, `"id":"broken\ud800"`, `"duration_seconds":9223372036854775810`, `"duration_seconds":9223372037`, `"duration_seconds":1.25`, `"description":false`} {
		call(`"ram_mb":64,` + bad)
		if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
			t.Fatalf("invalid request wrote a grant: %s", bad)
		}
	}
	call(`"ram_mb":64.5`)
	if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
		t.Fatal("fractional RAM was rounded")
	}
	for _, seconds := range []int{20, 21, 21} {
		call(fmt.Sprintf(`"ram_mb":64,"duration_seconds":%d`, seconds))
	}
	if rows, err := reservation.ReadDiskEntries(); err != nil || len(rows) != 2 {
		t.Fatalf("duration-aware replay: %d entries, %v", len(rows), err)
	}
}

func TestLeaseVRAMJSONNumber(t *testing.T) {
	defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{
			{Name: "fixture", Status: models.StatusComplete, CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192}},
		}}, "cache", nil
	})()
	server := NewServer(true, "stub", nil)
	for _, vram := range []string{"0", "0.0", "-0e42", "0.5", "1e-400", "-1e-400", "null", `"0"`, "6144"} {
		t.Run(vram, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"triangle_request_lease","arguments":{"node":"fixture","id":"lease","owner_exec_id":"exec","owner_surface":"test","ram_mb":64,"vram_mb":%s}}}`, vram)
			response := server.HandleMessage(t.Context(), json.RawMessage(request))
			wantGrant := vram == "0" || vram == "0.0" || vram == "-0e42"
			if wantGrant {
				if rows, err := reservation.ReadDiskEntries(); err != nil || len(rows) != 1 {
					t.Fatalf("zero refused: %v, %v", response, err)
				}
			} else if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
				t.Errorf("invalid VRAM reached ledger: %s", vram)
			}
		})
	}
}

func TestLeaseRefusesUnprovenInputs(t *testing.T) {
	for _, tc := range []struct {
		name  string
		vram  any
		stamp time.Time
	}{
		{"device required", 6144, time.Now()},
		{"fraction", 0.5, time.Now()},
		{"wrong type", "bad", time.Now()},
		{"missing time", 0, time.Time{}},
		{"future time", 0, time.Now().Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			restore := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
				return &models.ClusterSnapshot{
					Timestamp: tc.stamp,
					Nodes:     []models.NodeFacts{{Name: "fixture", Status: models.StatusComplete, CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192}}},
				}, "cache", nil
			})
			defer restore()
			req := toolRequest(map[string]any{"node": "fixture", "owner_exec_id": "owner", "owner_surface": "test", "ram_mb": 64, "vram_mb": tc.vram})
			res, err := triangleRequestLeaseTool(t.Context(), req, true, "stub")
			if err != nil || !res.IsError {
				t.Fatalf("expected refusal: %v, %v", res, err)
			}
			if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
				t.Fatalf("unexpected ledger after refusal: %v", err)
			}
		})
	}
}

func TestTriangleTools(t *testing.T) {
	// Isolate user's actual ~/.axis/ledger.json
	t.Setenv("HOME", t.TempDir())

	// Stub currentSnapshot to return a snapshot with the target node
	restoreFetch := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Timestamp: time.Now(),
			Nodes: []models.NodeFacts{
				{
					Name:   "test-node",
					Status: models.StatusComplete, CollectedAt: time.Now(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  6144,
					},
				},
			},
		}, "cache", nil
	})
	defer restoreFetch()

	s := NewServer(true, "http://localhost:42425", nil)
	if s == nil {
		t.Fatal("expected non-nil server")
	}

	// 1. Test triangle_request_lease
	reqJson := `{"node":"test-node","owner_exec_id":"session-1","owner_surface":"Grok","ram_mb":1024,"duration_seconds":60,"description":"test lease"}`
	var args map[string]any
	if err := json.Unmarshal([]byte(reqJson), &args); err != nil {
		t.Fatalf("failed to parse args: %v", err)
	}

	req := mcpproto.CallToolRequest{}
	req.Params.Name = "triangle_request_lease"
	req.Params.Arguments = args

	result, err := triangleRequestLeaseTool(context.Background(), req, true, "http://localhost:42425")
	if err != nil {
		t.Fatalf("triangleRequestLeaseTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success, got error result: %v", result.StructuredContent)
	}

	// Parse reserved entry
	var reserved map[string]any
	data, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("failed to marshal result: %v", err)
	}
	if err := json.Unmarshal(data, &reserved); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	leaseID, ok := reserved["id"].(string)
	if !ok || leaseID == "" {
		t.Fatal("expected non-empty lease ID")
	}
	if reserved["node"] != "test-node" {
		t.Errorf("expected test-node, got %v", reserved["node"])
	}

	// 2. Test triangle_heartbeat_lease
	heartbeatArgs := map[string]any{"id": leaseID}
	heartbeatReq := mcpproto.CallToolRequest{}
	heartbeatReq.Params.Name = "triangle_heartbeat_lease"
	heartbeatReq.Params.Arguments = heartbeatArgs

	hbResult, err := triangleHeartbeatLeaseTool(context.Background(), heartbeatReq)
	if err != nil {
		t.Fatalf("triangleHeartbeatLeaseTool: %v", err)
	}
	if hbResult.IsError {
		t.Fatalf("expected heartbeat success, got error result")
	}

	// 3. Test triangle_release_lease
	releaseArgs := map[string]any{"id": leaseID}
	releaseReq := mcpproto.CallToolRequest{}
	releaseReq.Params.Name = "triangle_release_lease"
	releaseReq.Params.Arguments = releaseArgs

	relResult, err := triangleReleaseLeaseTool(context.Background(), releaseReq)
	if err != nil {
		t.Fatalf("triangleReleaseLeaseTool: %v", err)
	}
	if relResult.IsError {
		t.Fatalf("expected release success, got error result")
	}
}

// Heartbeat must not reclaim unrelated stale siblings: destructiveHint=false
// means TTL refresh only, so LoadReadOnly precedes Heartbeat.
func TestTriangleHeartbeatLease_DoesNotReclaimStaleSibling(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	axisDir := filepath.Join(home, ".axis")
	if err := os.MkdirAll(axisDir, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	stale := now.Add(-10 * time.Minute)
	raw, err := json.MarshalIndent(map[string]any{
		"entries": []map[string]any{
			{
				"id":             "lease-fresh",
				"node":           "node-a",
				"owner_exec_id":  "sess-fresh",
				"owner_surface":  "test",
				"ram_mb":         256,
				"created_at":     now,
				"last_heartbeat": now,
				"description":    "active",
			},
			{
				"id":             "lease-stale",
				"node":           "node-a",
				"owner_exec_id":  "sess-stale",
				"owner_surface":  "test",
				"ram_mb":         256,
				"created_at":     stale,
				"last_heartbeat": stale,
				"description":    "stale sibling",
			},
		},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(axisDir, "ledger.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	hbReq := mcpproto.CallToolRequest{}
	hbReq.Params.Name = "triangle_heartbeat_lease"
	hbReq.Params.Arguments = map[string]any{"id": "lease-fresh"}
	res, err := triangleHeartbeatLeaseTool(context.Background(), hbReq)
	if err != nil || res.IsError {
		t.Fatalf("heartbeat: err=%v result=%v", err, res)
	}

	data, err := os.ReadFile(filepath.Join(axisDir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, "lease-stale") {
		t.Fatalf("stale sibling reclaimed by heartbeat: %s", body)
	}
	if !strings.Contains(body, "lease-fresh") {
		t.Fatalf("fresh lease missing after heartbeat: %s", body)
	}
}

func TestTriangleTools_DefaultDuration(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	restoreFetch := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Timestamp: time.Now(),
			Nodes: []models.NodeFacts{
				{
					Name:   "test-node",
					Status: models.StatusComplete, CollectedAt: time.Now(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  6144,
					},
				},
			},
		}, "cache", nil
	})
	defer restoreFetch()

	args := map[string]any{
		"node":             "test-node",
		"owner_exec_id":    "session-1",
		"owner_surface":    "Grok",
		"ram_mb":           1024,
		"duration_seconds": 0, // should fallback to default 120
	}
	req := mcpproto.CallToolRequest{}
	req.Params.Name = "triangle_request_lease"
	req.Params.Arguments = args

	res, err := triangleRequestLeaseTool(context.Background(), req, true, "http://localhost:42425")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsError {
		t.Fatalf("expected success with default duration, got error: %v", res.StructuredContent)
	}

	var reserved map[string]any
	data, _ := json.Marshal(res.StructuredContent)
	json.Unmarshal(data, &reserved)

	expiresAtStr, ok := reserved["expires_at"].(string)
	if !ok || expiresAtStr == "" {
		t.Fatal("expected expires_at to be present")
	}
	expiresAt, err := time.Parse(time.RFC3339Nano, expiresAtStr)
	if err != nil {
		expiresAt, err = time.Parse(time.RFC3339, expiresAtStr)
		if err != nil {
			t.Fatalf("failed to parse expires_at: %v", err)
		}
	}

	diff := time.Until(expiresAt)
	if diff < 110*time.Second || diff > 130*time.Second {
		t.Errorf("expected expires_at to be ~120s in the future, got diff: %v", diff)
	}
}

func TestTriangleTools_StaleSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	// Stub currentSnapshot to return a stale snapshot
	restoreFetch := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Timestamp: time.Now().Add(-1 * time.Minute), // stale
			Nodes: []models.NodeFacts{
				{
					Name:   "test-node",
					Status: models.StatusComplete, CollectedAt: time.Now(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  6144,
					},
				},
			},
		}, "cache", nil
	})
	defer restoreFetch()

	args := map[string]any{
		"node":             "test-node",
		"owner_exec_id":    "session-1",
		"owner_surface":    "Grok",
		"ram_mb":           1024,
		"duration_seconds": 30,
	}
	req := mcpproto.CallToolRequest{}
	req.Params.Name = "triangle_request_lease"
	req.Params.Arguments = args

	res, err := triangleRequestLeaseTool(context.Background(), req, true, "http://localhost:42425")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError {
		t.Fatal("expected error due to stale snapshot")
	}
}

func TestTriangleTools_Locking(t *testing.T) {
	tempDir := t.TempDir()
	t.Setenv("HOME", tempDir)

	restoreFetch := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Timestamp: time.Now(),
			Nodes: []models.NodeFacts{
				{
					Name:   "test-node",
					Status: models.StatusComplete, CollectedAt: time.Now(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  6144,
					},
				},
			},
		}, "cache", nil
	})
	defer restoreFetch()

	// Pre-acquire the lock
	homeDir, _ := os.UserHomeDir()
	lockPath := filepath.Join(homeDir, ".axis", "ledger.json.lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("Flock: %v", err)
	}

	args := map[string]any{
		"node":             "test-node",
		"owner_exec_id":    "session-1",
		"owner_surface":    "Grok",
		"ram_mb":           1024,
		"duration_seconds": 30,
	}
	req := mcpproto.CallToolRequest{}
	req.Params.Name = "triangle_request_lease"
	req.Params.Arguments = args

	// Call tool, it should fail with lock timeout
	res, err := triangleRequestLeaseTool(context.Background(), req, true, "http://localhost:42425")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsError || !strings.Contains(toolResultText(t, res), "ledger lock") {
		t.Fatalf("expected lock contention, got %v", res)
	}
}

// The MCP lease tools build their own ledger; it must apply each node's
// system_reserve_mb, as the daemon's does.
func TestPopulateLedgerCapacityAppliesNodeSystemReserve(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{{
		Name:   "node-a",
		Status: models.StatusComplete, CollectedAt: time.Now(),
		Resources:       &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 14000},
		SystemReserveMB: 5968,
	}}}
	if _, err := reservation.ReserveFromSnapshot(t.Context(), reservation.Entry{ID: "first", Node: "node-a", RAMMB: 6000, OwnerExecID: "first", OwnerSurface: "test"}, snap, time.Minute); err != nil {
		t.Fatalf("first 6000 MB lease refused: %v", err)
	}
	if _, err := reservation.ReserveFromSnapshot(t.Context(), reservation.Entry{ID: "second", Node: "node-a", RAMMB: 6000, OwnerExecID: "second", OwnerSurface: "test"}, snap, time.Minute); err == nil {
		t.Fatal("second 6000 MB lease granted: the ledger ignored the node's system_reserve_mb")
	}
}
