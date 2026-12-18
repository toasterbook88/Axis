package reservation

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func setupTestLedger(t *testing.T, limits Limits) *Ledger {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	return NewLedger(limits, nil)
}

func TestNewLedger(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	if l == nil {
		t.Fatal("NewLedger returned nil")
	}
	if len(l.Entries()) != 0 {
		t.Error("new ledger should have no entries")
	}
}

func TestReserve_Success(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384) // 16GB

	entry, err := l.Reserve(Entry{
		ID:           "exec-1",
		Node:         "node-a",
		OwnerExecID:  "task-1",
		OwnerSurface: "guarded-exec",
		RAMMB:        4096,
	})
	if err != nil {
		t.Fatalf("Reserve failed: %v", err)
	}
	if entry.ID != "exec-1" {
		t.Errorf("expected exec-1, got %s", entry.ID)
	}
	if len(l.Entries()) != 1 {
		t.Errorf("expected 1 entry, got %d", len(l.Entries()))
	}
}

func TestReserve_UnknownCapacityRejected(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())

	_, err := l.Reserve(Entry{
		ID:           "exec-1",
		Node:         "node-a",
		OwnerExecID:  "task-1",
		OwnerSurface: "guarded-exec",
		RAMMB:        1024,
	})
	if err == nil {
		t.Fatal("expected reserve to fail when node capacity is unknown")
	}
	if got := len(l.Entries()); got != 0 {
		t.Fatalf("expected 0 entries after failed reserve, got %d", got)
	}
}

func TestReserve_DuplicateID(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)

	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 1024})
	_, err := l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 1024})
	if err == nil {
		t.Error("duplicate ID should fail")
	}
}

func TestReserve_OvercommitRejection(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxOvercommitRatio = 1.0
	limits.SystemReserveMB = 1024
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 8192) // 8GB total, 7GB allocatable

	// Reserve 6GB — OK
	_, err := l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 6144})
	if err != nil {
		t.Fatalf("first reserve should succeed: %v", err)
	}

	// Reserve 2GB more — should fail (6144+2048 = 8192 > 7168 allocatable)
	_, err = l.Reserve(Entry{ID: "exec-2", Node: "node-a", RAMMB: 2048})
	if err == nil {
		t.Error("should reject overcommit")
	}
}

func TestReserve_MaxEntries(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxEntriesPerNode = 2
	limits.MaxOvercommitRatio = 0 // unlimited
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 16384)

	l.Reserve(Entry{ID: "e1", Node: "node-a", RAMMB: 100})
	l.Reserve(Entry{ID: "e2", Node: "node-a", RAMMB: 100})
	_, err := l.Reserve(Entry{ID: "e3", Node: "node-a", RAMMB: 100})
	if err == nil {
		t.Error("should reject when MaxEntriesPerNode exceeded")
	}
}

func TestRelease(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)
	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 4096})

	err := l.Release("exec-1")
	if err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if len(l.Entries()) != 0 {
		t.Error("should have 0 entries after release")
	}
}

func TestRelease_Unknown(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	err := l.Release("nonexistent")
	if err == nil {
		t.Error("releasing unknown entry should fail")
	}
}

func TestHeartbeat(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	current := base
	l.now = func() time.Time { return current }
	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 1024})

	current = current.Add(10 * time.Millisecond)
	err := l.Heartbeat("exec-1")
	if err != nil {
		t.Fatalf("Heartbeat failed: %v", err)
	}

	entries := l.Entries()
	if entries[0].LastHeartbeat.Before(entries[0].CreatedAt) {
		t.Error("heartbeat should be after created")
	}
}

func TestReclaim_StaleEntries(t *testing.T) {
	limits := DefaultLimits()
	limits.HeartbeatStaleWindow = 10 * time.Millisecond
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 16384)
	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 1024})

	time.Sleep(20 * time.Millisecond)
	reclaimed := l.Reclaim()
	if reclaimed != 1 {
		t.Errorf("expected 1 reclaimed, got %d", reclaimed)
	}
	if len(l.Entries()) != 0 {
		t.Error("stale entry should be removed")
	}
}

func TestReclaim_ExpiredEntries(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var logs bytes.Buffer
	l := NewLedger(DefaultLimits(), slog.New(slog.NewJSONHandler(&logs, nil)))
	l.SetNodeCapacity("node-a", 16384)

	l.mu.Lock()
	l.entries["exec-1"] = &Entry{
		ID:            "exec-1",
		Node:          "node-a",
		RAMMB:         1024,
		CreatedAt:     time.Now(),
		LastHeartbeat: time.Now(),
		ExpiresAt:     time.Now().Add(-1 * time.Second), // already expired
	}
	l.mu.Unlock()

	reclaimed := l.Reclaim()
	if reclaimed != 1 {
		t.Errorf("expected 1 expired entry reclaimed, got %d", reclaimed)
	}
	assertMaintenanceReceipt(t, &logs, "ledger", "reservation", "exec-1", "expired", "reclaimed")

	data, err := os.ReadFile(Path())
	if err != nil {
		t.Fatalf("read persisted ledger: %v", err)
	}
	var persisted diskFormat
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("decode persisted ledger: %v", err)
	}
	if len(persisted.Entries) != 0 {
		t.Fatalf("persisted entries = %+v, want empty after receipt", persisted.Entries)
	}
}

func TestLoadEmitsReceiptAfterStartupReconciliation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Date(2026, time.September, 1, 12, 0, 0, 0, time.UTC)
	data, err := json.Marshal(diskFormat{Entries: []*Entry{{
		ID:            "exec-stale",
		Node:          "node-a",
		RAMMB:         512,
		CreatedAt:     now.Add(-10 * time.Minute),
		LastHeartbeat: now.Add(-10 * time.Minute),
	}}})
	if err != nil {
		t.Fatalf("marshal ledger fixture: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(Path()), 0o700); err != nil {
		t.Fatalf("create ledger directory: %v", err)
	}
	if err := os.WriteFile(Path(), data, 0o600); err != nil {
		t.Fatalf("write ledger fixture: %v", err)
	}

	var logs bytes.Buffer
	l := NewLedger(DefaultLimits(), slog.New(slog.NewJSONHandler(&logs, nil)))
	l.now = func() time.Time { return now }
	if err := l.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(l.Entries()) != 0 {
		t.Fatalf("startup reconciliation retained stale entries: %+v", l.Entries())
	}
	assertMaintenanceReceipt(t, &logs, "ledger", "reservation", "exec-stale", "stale", "reclaimed")
}

func TestReclaimDoesNotEmitSuccessReceiptWhenPersistenceFails(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var logs bytes.Buffer
	l := NewLedger(DefaultLimits(), slog.New(slog.NewJSONHandler(&logs, nil)))
	l.mu.Lock()
	l.entries["exec-expired"] = &Entry{
		ID:            "exec-expired",
		Node:          "node-a",
		RAMMB:         512,
		CreatedAt:     time.Now().Add(-time.Hour),
		LastHeartbeat: time.Now(),
		ExpiresAt:     time.Now().Add(-time.Minute),
	}
	l.mu.Unlock()
	if err := l.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	// The ledger file stays readable; only writing a new one fails.
	prevWrite := writeLedgerFile
	writeLedgerFile = func(string, []byte) error { return errors.New("disk full") }
	t.Cleanup(func() { writeLedgerFile = prevWrite })

	if reclaimed := l.Reclaim(); reclaimed != 1 {
		t.Fatalf("Reclaim() = %d, want 1 in-memory candidate", reclaimed)
	}
	if got := logs.String(); strings.Contains(got, `"msg":"maintenance receipt"`) {
		t.Fatalf("success receipt emitted despite persistence failure:\n%s", got)
	} else if !strings.Contains(got, "failed to persist ledger during reclaim") {
		t.Fatalf("persistence failure log missing:\n%s", got)
	}
}

// A ledger file that cannot be read stops Reclaim before it changes anything:
// reclaiming against a stale copy and writing it back could drop live leases.
func TestReclaimDoesNothingWhenTheLedgerCannotBeRead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(Path(), 0o700); err != nil {
		t.Fatalf("create directory at ledger path: %v", err)
	}
	var logs bytes.Buffer
	l := NewLedger(DefaultLimits(), slog.New(slog.NewJSONHandler(&logs, nil)))
	l.mu.Lock()
	l.entries["exec-expired"] = &Entry{ID: "exec-expired", Node: "node-a", RAMMB: 512,
		CreatedAt: time.Now().Add(-time.Hour), LastHeartbeat: time.Now(), ExpiresAt: time.Now().Add(-time.Minute)}
	l.mu.Unlock()

	if reclaimed := l.Reclaim(); reclaimed != 0 {
		t.Fatalf("Reclaim() = %d on an unreadable ledger, want 0", reclaimed)
	}
	if got := logs.String(); !strings.Contains(got, "failed to reload ledger for reclaim") {
		t.Fatalf("reload failure log missing:\n%s", got)
	}
	if len(l.Entries()) != 1 {
		t.Fatalf("in-memory entries changed: %v", l.Entries())
	}
}

func assertMaintenanceReceipt(t *testing.T, logs *bytes.Buffer, authority, objectType, objectID, oldValue, newValue string) {
	t.Helper()
	scanner := bufio.NewScanner(bytes.NewReader(logs.Bytes()))
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("decode log record: %v", err)
		}
		if record["msg"] != "maintenance receipt" {
			continue
		}
		for key, want := range map[string]string{
			"source_authority": authority,
			"object_type":      objectType,
			"object_id":        objectID,
			"old_value":        oldValue,
			"new_value":        newValue,
		} {
			if record[key] != want {
				t.Fatalf("%s = %#v, want %q (record=%v)", key, record[key], want, record)
			}
		}
		return
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan logs: %v", err)
	}
	t.Fatalf("maintenance receipt not found in logs:\n%s", logs.String())
}

func TestAllocatableRAM(t *testing.T) {
	limits := DefaultLimits()
	limits.SystemReserveMB = 1024
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 16384) // 16GB

	// Before any reservations
	alloc := l.AllocatableRAM("node-a")
	if alloc != 15360 { // 16384 - 1024
		t.Errorf("expected 15360 allocatable, got %d", alloc)
	}

	// Reserve 4GB
	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 4096})
	alloc = l.AllocatableRAM("node-a")
	if alloc != 11264 { // 15360 - 4096
		t.Errorf("expected 11264 allocatable, got %d", alloc)
	}
}

func TestAllocatableRAM_UnknownNode(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	alloc := l.AllocatableRAM("nonexistent")
	if alloc != 0 {
		t.Errorf("unknown node should return 0, got %d", alloc)
	}
}

func TestNodeSummary(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)
	l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 4096})
	reserveLegacyVRAM(l, Entry{ID: "exec-2", Node: "node-a", RAMMB: 2048, VRAMMB: 1024})

	s := l.NodeSummaryFor("node-a")
	if s.ReservedRAMMB != 6144 {
		t.Errorf("expected 6144 reserved, got %d", s.ReservedRAMMB)
	}
	if s.ReservedVRAMMB != 1024 {
		t.Errorf("expected 1024 VRAM, got %d", s.ReservedVRAMMB)
	}
	if s.ActiveEntries != 2 {
		t.Errorf("expected 2 active, got %d", s.ActiveEntries)
	}
}

func TestSummaryKeepsTargetHoldWhenIdentityIsCleared(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	node := models.NodeFacts{
		Name:                "node-a",
		Status:              models.StatusComplete,
		CollectedAt:         time.Now(),
		ReservationTargetID: "target-a",
		Identity:            &models.NodeIdentity{StableID: "target-a"},
		Resources:           &models.Resources{RAMTotalMB: 16384},
	}
	l.SetNodeLimits([]models.NodeFacts{node})
	if _, err := l.Reserve(Entry{ID: "e1", Node: "node-a", TargetStableID: "target-a", RAMMB: 4096}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	node.Identity = nil
	node.Status = models.StatusPartial
	l.SetNodeLimits([]models.NodeFacts{node})

	var reserved int64
	for _, ns := range l.Summary().Nodes {
		if ns.Node == "node-a" {
			reserved = ns.ReservedRAMMB
		}
	}
	if reserved != 4096 {
		t.Fatalf("summary dropped the hold after identity was cleared: %d", reserved)
	}
}

func TestSummaryKeepsTargetHoldWhenTwoNodesClaimTheTarget(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	nodeFacts := func(name string) models.NodeFacts {
		return models.NodeFacts{
			Name:                name,
			Status:              models.StatusComplete,
			CollectedAt:         time.Now(),
			ReservationTargetID: "target-a",
			Identity:            &models.NodeIdentity{StableID: "target-a"},
			Resources:           &models.Resources{RAMTotalMB: 16384},
		}
	}
	l.SetNodeLimits([]models.NodeFacts{nodeFacts("node-a")})
	if _, err := l.Reserve(Entry{ID: "e1", Node: "node-a", TargetStableID: "target-a", RAMMB: 4096}); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// A cloned host now reports the same identity.
	l.SetNodeLimits([]models.NodeFacts{nodeFacts("node-a"), nodeFacts("node-b")})

	reserved := map[string]int64{}
	for _, ns := range l.Summary().Nodes {
		reserved[ns.Node] = ns.ReservedRAMMB
	}
	if reserved["node-a"] != 4096 || reserved["node-b"] != 0 {
		t.Fatalf("summary lost or moved the hold when two nodes claimed its target: %v", reserved)
	}
}

func TestClusterSummary(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)
	l.SetNodeCapacity("node-b", 32768)
	l.Reserve(Entry{ID: "e1", Node: "node-a", RAMMB: 4096})
	l.Reserve(Entry{ID: "e2", Node: "node-b", RAMMB: 8192})

	cs := l.Summary()
	if cs.TotalReservedMB != 12288 {
		t.Errorf("expected 12288 total reserved, got %d", cs.TotalReservedMB)
	}
	if cs.ActiveEntries != 2 {
		t.Errorf("expected 2 active, got %d", cs.ActiveEntries)
	}
	if len(cs.Nodes) != 2 {
		t.Errorf("expected 2 nodes, got %d", len(cs.Nodes))
	}
}

func TestMetrics(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node-a", 16384)
	l.Reserve(Entry{ID: "e1", Node: "node-a", RAMMB: 4096})
	l.Release("e1")

	m := l.Metrics()
	if m.TotalReservedMB != 4096 {
		t.Errorf("expected 4096 total reserved, got %d", m.TotalReservedMB)
	}
	if m.TotalReleasedMB != 4096 {
		t.Errorf("expected 4096 total released, got %d", m.TotalReleasedMB)
	}
	if m.ActiveEntries != 0 {
		t.Errorf("expected 0 active, got %d", m.ActiveEntries)
	}
}

func TestEntry_IsStale(t *testing.T) {
	e := Entry{LastHeartbeat: time.Now().Add(-5 * time.Minute)}
	if !e.IsStale(time.Now(), 2*time.Minute) {
		t.Error("5min old heartbeat should be stale with 2min window")
	}
	if e.IsStale(time.Now(), 10*time.Minute) {
		t.Error("5min old heartbeat should not be stale with 10min window")
	}
}

func TestEntry_IsExpired(t *testing.T) {
	e := Entry{ExpiresAt: time.Now().Add(-1 * time.Second)}
	if !e.IsExpired(time.Now()) {
		t.Error("past expiry should be expired")
	}
	e.ExpiresAt = time.Time{} // zero value
	if e.IsExpired(time.Now()) {
		t.Error("zero expiry should not be expired")
	}
}

func TestLedgerLockTimeout(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := NewLedger(DefaultLimits(), nil)

	// Open the lock file on a separate file descriptor and acquire exclusive lock
	lockPath := Path() + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0755); err != nil {
		t.Fatalf("MkdirAll failed: %v", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatalf("OpenFile failed: %v", err)
	}
	defer f.Close()

	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatalf("Flock failed: %v", err)
	}

	// Try to Load() - it should fail due to the lock timeout (500ms)
	start := time.Now()
	err = l.Load()
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected Load to fail due to lock timeout")
	}

	if elapsed < 500*time.Millisecond {
		t.Errorf("expected timeout to take at least 500ms, took %v", elapsed)
	}

	// Release the lock
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("Flock unlock failed: %v", err)
	}

	// Now Load() should succeed
	if err := l.Load(); err != nil {
		t.Fatalf("Load failed after lock release: %v", err)
	}
}

func TestReserve_PerNodeSystemReserve(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxOvercommitRatio = 1.0
	limits.SystemReserveMB = 1024
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 8192) // 8GB total
	l.SetNodeReserve("node-a", 2048)  // per-node reserve: 2GB → 6GB allocatable

	// Reserve 5GB — OK (5GB < 6GB allocatable)
	_, err := l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 5120})
	if err != nil {
		t.Fatalf("first reserve should succeed: %v", err)
	}

	// Reserve 2GB more — should fail (5120+2048 = 7168 > 6144 allocatable)
	_, err = l.Reserve(Entry{ID: "exec-2", Node: "node-a", RAMMB: 2048})
	if err == nil {
		t.Error("should reject overcommit with per-node reserve")
	}
}

func TestReserve_PerNodeSystemReserveFallsBackToGlobal(t *testing.T) {
	limits := DefaultLimits()
	limits.MaxOvercommitRatio = 1.0
	limits.SystemReserveMB = 1024
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 8192) // 8GB total, no per-node reserve set → 7168 allocatable

	// Reserve exactly 7168 — OK (ratio == 1.0)
	_, err := l.Reserve(Entry{ID: "exec-1", Node: "node-a", RAMMB: 7168})
	if err != nil {
		t.Fatalf("reserve at exact limit should succeed: %v", err)
	}

	// Reserve 1MB more — should fail
	_, err = l.Reserve(Entry{ID: "exec-2", Node: "node-a", RAMMB: 1})
	if err == nil {
		t.Error("should reject overcommit past exact limit")
	}
}

func TestAllocatableRAM_PerNodeReserve(t *testing.T) {
	limits := DefaultLimits()
	limits.SystemReserveMB = 1024
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 16384) // 16GB
	l.SetNodeReserve("node-a", 4096)   // per-node reserve: 4GB → 12GB allocatable

	alloc := l.AllocatableRAM("node-a")
	if alloc != 12288 { // 16384 - 4096
		t.Errorf("expected 12288 allocatable with per-node reserve, got %d", alloc)
	}
}

func TestSetNodeReserve_ClearsOnZeroOrNegative(t *testing.T) {
	limits := DefaultLimits()
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 8192)
	l.SetNodeReserve("node-a", 2048)

	if l.systemReserveFor("node-a") != 2048 {
		t.Fatalf("expected per-node reserve 2048, got %d", l.systemReserveFor("node-a"))
	}

	l.SetNodeReserve("node-a", 0)
	if l.systemReserveFor("node-a") != limits.SystemReserveMB {
		t.Fatalf("expected fallback to global reserve %d, got %d", limits.SystemReserveMB, l.systemReserveFor("node-a"))
	}
}

func TestReserve_ParentReservationInheritance(t *testing.T) {
	limits := DefaultLimits()
	limits.SystemReserveMB = 0
	l := setupTestLedger(t, limits)
	l.SetNodeCapacity("node-a", 8192)

	// Create parent reservation of 6000MB
	parentReq := Entry{
		ID:           "parent-exec-id",
		Node:         "node-a",
		RAMMB:        6000,
		OwnerExecID:  "parent-exec-id",
		OwnerSurface: "test",
	}
	parentEntry, err := l.Reserve(parentReq)
	if err != nil {
		t.Fatalf("failed to reserve parent: %v", err)
	}
	if parentEntry == nil {
		t.Fatal("expected parent entry to be created")
	}

	// Try to create another reservation of 3000MB on node-a, should fail
	childReq := Entry{
		ID:           "child-exec-id",
		Node:         "node-a",
		RAMMB:        3000,
		OwnerSurface: "test",
	}
	_, err = l.Reserve(childReq)
	if err == nil {
		t.Fatal("expected reservation of 3000MB to fail (6000 + 3000 > 8192)")
	}

	// Set AXIS_EXECUTION_PARENT_ID to parent-exec-id
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "parent-exec-id")

	// Try again, should succeed because parent reservation (6000MB) is deducted
	childEntry, err := l.Reserve(childReq)
	if err != nil {
		t.Fatalf("expected child reservation to succeed, got error: %v", err)
	}
	if childEntry == nil {
		t.Fatal("expected child entry to be created")
	}

	// Clean env, delete reservations, try again with OwnerExecID match
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "")
	err = l.Release("child-exec-id")
	if err != nil {
		t.Fatalf("release child failed: %v", err)
	}
	err = l.Release("parent-exec-id")
	if err != nil {
		t.Fatalf("release parent failed: %v", err)
	}

	// Re-add parent with ID = "some-id", OwnerExecID = "parent-exec-id"
	parentReq.ID = "some-id"
	parentReq.OwnerExecID = "parent-exec-id"
	_, err = l.Reserve(parentReq)
	if err != nil {
		t.Fatalf("failed to reserve parent: %v", err)
	}

	// Try child of 3000MB without parent env, should fail
	childReq.ID = "second-child"
	_, err = l.Reserve(childReq)
	if err == nil || !strings.Contains(err.Error(), "overcommit") {
		t.Fatal("expected reservation of 3000MB to fail")
	}

	// Set AXIS_EXECUTION_PARENT_ID to parent-exec-id (matches OwnerExecID)
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "parent-exec-id")
	childEntry, err = l.Reserve(childReq)
	if err != nil {
		t.Fatalf("expected child reservation to succeed by matching OwnerExecID, got error: %v", err)
	}
	if childEntry == nil {
		t.Fatal("expected child entry to be created")
	}
}
