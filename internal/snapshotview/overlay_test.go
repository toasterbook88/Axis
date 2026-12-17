package snapshotview_test

import (
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshotview"
	"github.com/toasterbook88/axis/internal/state"
)

func baseNode(name string, freeRAM int64) models.NodeFacts {
	return models.NodeFacts{
		Name:   name,
		Status: models.StatusComplete,
		Resources: &models.Resources{
			RAMFreeMB:  freeRAM,
			RAMTotalMB: freeRAM * 2,
			CPUCores:   4,
		},
	}
}

func TestUniqueCapacityCountEachHoldOnce(t *testing.T) {
	a, b := baseNode("same", 8192), baseNode("same", 8192)
	a.Status, b.Status = models.StatusComplete, models.StatusComplete
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{a, b, {Name: "offline", Status: models.StatusUnreachable}}}
	snapshotview.ApplyReservationEntries(snap, nil, []reservation.Entry{
		{Node: "same", RAMMB: 1024}, {Node: "offline", RAMMB: 512}, {Node: "removed", RAMMB: 256},
	}, true)
	if snap.Summary.TotalReservedMB != 1792 || snap.Summary.TotalReservableMB != 0 || snap.Summary.TotalAllocatableMB != 0 {
		t.Fatalf("ambiguous or missing rows changed totals: %+v", snap.Summary)
	}
}

func TestUniqueCapacityLegacyStateChargesRemovedNodes(t *testing.T) {
	s := &models.ClusterSnapshot{Nodes: []models.NodeFacts{baseNode("ALPHA", 8192)}}
	st := &state.ClusterState{Nodes: map[string]state.NodeState{"alpha": {ReservedMB: 512}, "removed": {ReservedMB: 1024}}}
	snapshotview.ApplyReservationView(s, st, nil)
	if s.Summary.TotalReservedMB != 1536 || s.Nodes[0].RAMReservedMB != 512 {
		t.Fatalf("state-only charges: %+v", s.Summary)
	}
	snapshotview.ApplyReservationEntries(s, st, nil, true)
	if s.Summary.TotalReservedMB != 0 || s.Nodes[0].RAMReservedMB != 0 {
		t.Fatal("state overrode available ledger")
	}
}

func TestUniqueCapacityOverlayRevokesStaleTotalsAndBindings(t *testing.T) {
	a, b := baseNode("alpha", 8192), baseNode("beta", 8192)
	for _, n := range []*models.NodeFacts{&a, &b} {
		n.Identity = models.NewNodeIdentity("shared", "fixture")
		n.ReservationTargetID = "shared"
	}
	s := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{a, b}, ReservationTargets: map[string]string{"alpha": "shared", "beta": "shared"},
		Summary: models.ClusterSummary{TotalRAMMB: 32768, TotalFreeRAMMB: 16384},
	}
	snapshotview.ApplyReservationEntries(s, nil, nil, true)
	if s.Summary.TotalRAMMB != 0 || s.Summary.TotalFreeRAMMB != 0 || s.ReservationTargets["alpha"] != "" || s.ReservationTargets["beta"] != "" {
		t.Errorf("contradictory snapshot: %+v, targets=%v", s.Summary, s.ReservationTargets)
	}
}

func TestUniqueCapacityOverlayNameReuseAndRecovery(t *testing.T) {
	replacement := baseNode("ALPHA", 8192)
	replacement.ReservationTargetID = "new"
	replacement.Identity = models.NewNodeIdentity("new", "fixture")
	s := &models.ClusterSnapshot{Nodes: []models.NodeFacts{replacement}}
	entries := []reservation.Entry{{Node: "alpha", TargetStableID: "old", RAMMB: 3000}}
	snapshotview.ApplyReservationEntries(s, nil, entries, true)
	if s.Nodes[0].RAMReservedMB != 3000 || s.Summary.TotalAllocatableMB != 5192 {
		t.Errorf("charge lost on name reuse: %+v", s.Summary)
	}
	returned := baseNode("returned", 8192)
	returned.ReservationTargetID = "old"
	returned.Identity = models.NewNodeIdentity("old", "fixture")
	s.Nodes = append(s.Nodes, returned)
	snapshotview.ApplyReservationEntries(s, nil, entries, true)
	if s.Nodes[0].RAMReservedMB != 0 || s.Nodes[1].RAMReservedMB != 3000 || s.Summary.TotalReservedMB != 3000 {
		t.Fatal("charge did not move exactly once")
	}
}

func TestReservationOverlayChargesUnprovenTargetOnEntryNode(t *testing.T) {
	node := baseNode("partial", 8192)
	node.Status = models.StatusPartial
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{node}}
	snapshotview.ApplyReservationEntries(snap, nil, []reservation.Entry{{
		ID: "hold", Node: node.Name, TargetStableID: "unbound-target", RAMMB: 4096,
	}}, true)
	if snap.Nodes[0].RAMReservedMB != 4096 || snap.Nodes[0].RAMAllocatableMB != 0 || snap.Summary.TotalReservedMB != 4096 {
		t.Fatalf("unproven target hold was dropped: reserved=%d allocatable=%d total=%d",
			snap.Nodes[0].RAMReservedMB, snap.Nodes[0].RAMAllocatableMB, snap.Summary.TotalReservedMB)
	}
}

func TestReservationOverlayChargesAmbiguousTargetOnEntryNodeOnly(t *testing.T) {
	a, b := baseNode("node-a", 8192), baseNode("node-b", 8192)
	for _, node := range []*models.NodeFacts{&a, &b} {
		node.ReservationTargetID = "target-a"
		node.Identity = &models.NodeIdentity{StableID: "target-a"}
	}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{a, b}}
	snapshotview.ApplyReservationEntries(snap, nil, []reservation.Entry{{
		ID: "hold", Node: "node-a", TargetStableID: "target-a", RAMMB: 4096,
	}}, true)
	if snap.Nodes[0].RAMReservedMB != 4096 || snap.Nodes[1].RAMReservedMB != 0 || snap.Summary.TotalReservedMB != 4096 {
		t.Fatalf("ambiguous target hold was not kept on its node: a=%d b=%d total=%d",
			snap.Nodes[0].RAMReservedMB, snap.Nodes[1].RAMReservedMB, snap.Summary.TotalReservedMB)
	}
}

func TestReservationOverlayKeepsManagedChargeOnPhysicalTargetWithoutParentCredit(t *testing.T) {
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "parent-operation")
	old := baseNode("renamed", 8192)
	old.ReservationTargetID = "historical-target"
	old.Identity = &models.NodeIdentity{StableID: old.ReservationTargetID}
	replacement := baseNode("original-name", 8192)
	replacement.ReservationTargetID = "replacement-target"
	replacement.Identity = &models.NodeIdentity{StableID: replacement.ReservationTargetID}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{old, replacement}}
	entries := []reservation.Entry{
		{ID: "managed/parent-operation", OwnerExecID: "parent-operation", Node: replacement.Name, TargetStableID: old.ReservationTargetID,
			RAMMB: 4096, Managed: reservation.ManagedHold{Owner: reservation.ManagedOwner{OperationID: "parent-operation", Generation: 1}}},
		{ID: "ordinary", Node: replacement.Name, RAMMB: 512},
	}
	snapshotview.ApplyReservationEntries(snap, nil, entries, true)
	if snap.Nodes[0].RAMReservedMB != 4096 || snap.Nodes[1].RAMReservedMB != 512 || snap.Summary.TotalReservedMB != 4608 {
		t.Fatalf("unexpected reservation attribution after name reuse: %v, %v", snap.Nodes[0].RAMReservedMB, snap.Nodes[1].RAMReservedMB)
	}
}

// ── Clone ──────────────────────────────────────────────────────────────────

func TestCloneNil(t *testing.T) {
	if snapshotview.Clone(nil) != nil {
		t.Fatal("Clone(nil) should return nil")
	}
}

func TestCloneEmptySnapshot(t *testing.T) {
	orig := &models.ClusterSnapshot{}
	got := snapshotview.Clone(orig)
	if got == nil {
		t.Fatal("Clone returned nil for non-nil input")
	}
	if got == orig {
		t.Fatal("Clone returned same pointer")
	}
}

func TestCloneIsDeepCopy(t *testing.T) {
	orig := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name: "alpha",
				Resources: &models.Resources{
					RAMFreeMB: 4096,
					GPUs:      []models.GPUInfo{{Model: "RTX 4090", Vendor: "nvidia"}},
				},
				Addresses: []models.NetworkAddress{{Kind: "lan", Address: "10.0.0.1"}},
				Tools:     []models.ToolInfo{{Name: "ollama"}},
				Ollama:    &models.OllamaInfo{Models: []string{"llama3"}},
				TurboQuant: &models.TurboQuantInfo{
					Backends:     []string{"metal"},
					Capabilities: []string{"fp16"},
				},
				Labels: map[string]string{"os": "linux"},
			},
		},
		Warnings:    []models.Warning{{Message: "low disk"}},
		Publication: &models.PublicationEnvelope{ID: "pub-original"},
		Vantage:     &models.VantageInfo{NodeName: "alpha", StableID: "stable-alpha"},
	}

	clone := snapshotview.Clone(orig)

	// Mutate clone's slices — original must be unchanged.
	clone.Nodes[0].Resources.GPUs[0].Model = "MUTATED"
	clone.Nodes[0].Addresses[0].Address = "0.0.0.0"
	clone.Nodes[0].Tools[0].Name = "MUTATED"
	clone.Nodes[0].Ollama.Models[0] = "MUTATED"
	clone.Nodes[0].TurboQuant.Backends[0] = "MUTATED"
	clone.Nodes[0].TurboQuant.Capabilities[0] = "MUTATED"
	clone.Nodes[0].Labels["os"] = "MUTATED"
	clone.Warnings[0].Message = "MUTATED"
	clone.Publication.ID = "MUTATED"
	clone.Vantage.NodeName = "MUTATED"

	if orig.Nodes[0].Resources.GPUs[0].Model != "RTX 4090" {
		t.Error("Clone mutated original GPU slice")
	}
	if orig.Nodes[0].Addresses[0].Address != "10.0.0.1" {
		t.Error("Clone mutated original Addresses slice")
	}
	if orig.Nodes[0].Tools[0].Name != "ollama" {
		t.Error("Clone mutated original Tools slice")
	}
	if orig.Nodes[0].Ollama.Models[0] != "llama3" {
		t.Error("Clone mutated original Ollama models")
	}
	if orig.Nodes[0].TurboQuant.Backends[0] != "metal" {
		t.Error("Clone mutated original TurboQuant backends")
	}
	if orig.Nodes[0].TurboQuant.Capabilities[0] != "fp16" {
		t.Error("Clone mutated original TurboQuant capabilities")
	}
	if orig.Nodes[0].Labels["os"] != "linux" {
		t.Error("Clone mutated original Labels")
	}
	if orig.Warnings[0].Message != "low disk" {
		t.Error("Clone mutated original Warnings slice")
	}
	if orig.Publication.ID != "pub-original" {
		t.Error("Clone mutated original Publication envelope")
	}
	if orig.Vantage.NodeName != "alpha" {
		t.Error("Clone mutated original Vantage")
	}
}

func TestCloneNodeWithNilOptionals(t *testing.T) {
	orig := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{Name: "bare", Resources: nil, Ollama: nil, TurboQuant: nil},
		},
	}
	clone := snapshotview.Clone(orig)
	if clone.Nodes[0].Resources != nil {
		t.Error("expected nil Resources in clone")
	}
	if clone.Nodes[0].Ollama != nil {
		t.Error("expected nil Ollama in clone")
	}
	if clone.Nodes[0].TurboQuant != nil {
		t.Error("expected nil TurboQuant in clone")
	}
}

func TestClonePreservesScalarFields(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	orig := &models.ClusterSnapshot{
		Timestamp: ts,
		Summary:   models.ClusterSummary{TotalReservableMB: 8192, TotalAllocatableMB: 8192},
	}
	clone := snapshotview.Clone(orig)
	if !clone.Timestamp.Equal(orig.Timestamp) {
		t.Errorf("Timestamp not preserved: got %v, want %v", clone.Timestamp, orig.Timestamp)
	}
	if clone.Summary.TotalAllocatableMB != 8192 {
		t.Error("Summary not preserved in clone")
	}
	if clone.Summary.TotalReservableMB != 8192 {
		t.Error("Reservable summary not preserved in clone")
	}
}

func TestCloneSeparatesNodeSlice(t *testing.T) {
	orig := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{baseNode("a", 1024), baseNode("b", 2048)},
	}
	clone := snapshotview.Clone(orig)
	// Appending to clone must not affect original length.
	clone.Nodes = append(clone.Nodes, baseNode("c", 512))
	if len(orig.Nodes) != 2 {
		t.Errorf("appending to clone affected original: len=%d", len(orig.Nodes))
	}
}

// ── ApplyReservationView ───────────────────────────────────────────────────

func TestApplyReservationViewNilSnapshot(t *testing.T) {
	// Must not panic.
	snapshotview.ApplyReservationView(nil, nil, nil)
	snapshotview.ApplyReservationView(nil, &state.ClusterState{}, nil)
}

func TestApplyReservationViewNilState(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{baseNode("alpha", 4096)},
	}
	snapshotview.ApplyReservationView(snap, nil, nil)
	n := snap.Nodes[0]
	if n.RAMReservedMB != 0 {
		t.Errorf("RAMReservedMB: got %d, want 0", n.RAMReservedMB)
	}
	if n.ReservableRAM() != 4096 {
		t.Errorf("ReservableRAM: got %d, want 4096", n.ReservableRAM())
	}
	if n.RAMAllocatableMB != 4096 {
		t.Errorf("RAMAllocatableMB: got %d, want 4096", n.RAMAllocatableMB)
	}
}

func TestApplyReservationViewWithReservation(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{baseNode("alpha", 8192)},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {ReservedMB: 2048},
		},
	}
	snapshotview.ApplyReservationView(snap, st, nil)
	n := snap.Nodes[0]
	if n.RAMReservedMB != 2048 {
		t.Errorf("RAMReservedMB: got %d, want 2048", n.RAMReservedMB)
	}
	if n.ReservableRAM() != 8192 {
		t.Errorf("ReservableRAM: got %d, want 8192", n.ReservableRAM())
	}
	if n.RAMAllocatableMB != 6144 {
		t.Errorf("RAMAllocatableMB: got %d, want 6144", n.RAMAllocatableMB)
	}
}

func TestApplyReservationViewAllocatableFloorZero(t *testing.T) {
	// When reserved > free RAM, allocatable must not go negative.
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{baseNode("alpha", 1024)},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {ReservedMB: 4096},
		},
	}
	snapshotview.ApplyReservationView(snap, st, nil)
	if got := snap.Nodes[0].ReservableRAM(); got != 1024 {
		t.Errorf("reservable should floor at 1024, got %d", got)
	}
	if snap.Nodes[0].RAMAllocatableMB != 0 {
		t.Errorf("allocatable should floor at 0, got %d", snap.Nodes[0].RAMAllocatableMB)
	}
}

func TestApplyReservationViewKeepsSystemReserveOutOfAllocatablePool(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:   "alpha",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  7900,
				},
			},
		},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {ReservedMB: 512},
		},
	}

	snapshotview.ApplyReservationView(snap, st, nil)

	if got := snap.Nodes[0].RAMAllocatableMB; got != 6656 {
		t.Fatalf("RAMAllocatableMB: got %d, want 6656", got)
	}
	if got := snap.Nodes[0].ReservableRAM(); got != 7168 {
		t.Fatalf("ReservableRAM: got %d, want 7168", got)
	}
}

func TestApplyReservationViewSummaryTotals(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			baseNode("alpha", 8192),
			baseNode("beta", 4096),
		},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {ReservedMB: 1024},
			"beta":  {ReservedMB: 512},
		},
	}
	snapshotview.ApplyReservationView(snap, st, nil)

	wantReserved := int64(1024 + 512)
	wantReservable := int64(8192 + 4096)
	wantAllocatable := int64((8192 - 1024) + (4096 - 512))

	if snap.Summary.TotalReservableMB != wantReservable {
		t.Errorf("TotalReservableMB: got %d, want %d", snap.Summary.TotalReservableMB, wantReservable)
	}
	if snap.Summary.TotalReservedMB != wantReserved {
		t.Errorf("TotalReservedMB: got %d, want %d", snap.Summary.TotalReservedMB, wantReserved)
	}
	if snap.Summary.TotalAllocatableMB != wantAllocatable {
		t.Errorf("TotalAllocatableMB: got %d, want %d", snap.Summary.TotalAllocatableMB, wantAllocatable)
	}
}

func TestApplyReservationViewSkipsNodesWithoutResources(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{Name: "nodata"},
			baseNode("beta", 2048),
		},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"beta": {ReservedMB: 512},
		},
	}
	snapshotview.ApplyReservationView(snap, st, nil)

	if snap.Nodes[0].Resources != nil {
		t.Error("expected nil resources on first node to remain nil")
	}
	if snap.Nodes[1].RAMAllocatableMB != 1536 {
		t.Errorf("beta allocatable: got %d, want 1536", snap.Nodes[1].RAMAllocatableMB)
	}
	if snap.Nodes[1].ReservableRAM() != 2048 {
		t.Errorf("beta reservable: got %d, want 2048", snap.Nodes[1].ReservableRAM())
	}
}

func TestApplyReservationViewUnknownNodeGetsZeroReservation(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{baseNode("gamma", 4096)},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{}, // gamma not present
	}
	snapshotview.ApplyReservationView(snap, st, nil)
	if snap.Nodes[0].RAMReservedMB != 0 {
		t.Error("node not in state should get zero reservation")
	}
	if got := snap.Nodes[0].ReservableRAM(); got != 4096 {
		t.Errorf("expected 4096 reservable, got %d", got)
	}
	if snap.Nodes[0].RAMAllocatableMB != 4096 {
		t.Errorf("expected 4096 allocatable, got %d", snap.Nodes[0].RAMAllocatableMB)
	}
}

func TestApplyReservationViewEmptyNodes(t *testing.T) {
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{}}
	snapshotview.ApplyReservationView(snap, nil, nil)
	if snap.Summary.TotalReservableMB != 0 || snap.Summary.TotalReservedMB != 0 || snap.Summary.TotalAllocatableMB != 0 {
		t.Error("empty node list should produce zero totals")
	}
}

func TestApplyReservationViewLedgerIsAuthoritativeIncludingZero(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			baseNode("ledger-zero", 4096),
			baseNode("ledger-reserved", 4096),
		},
	}
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"ledger-zero":     {ReservedMB: 1024},
			"ledger-reserved": {ReservedMB: 2048},
		},
	}

	limits := reservation.DefaultLimits()
	limits.SystemReserveMB = 0
	t.Setenv("HOME", t.TempDir())
	ledger := reservation.NewLedger(limits, nil)
	ledger.SetNodeCapacity("ledger-zero", 4096)
	ledger.SetNodeCapacity("ledger-reserved", 4096)
	if _, err := ledger.Reserve(reservation.Entry{
		ID:    "ledger-reservation",
		Node:  "ledger-reserved",
		RAMMB: 512,
	}); err != nil {
		t.Fatalf("reserve from ledger: %v", err)
	}

	snapshotview.ApplyReservationView(snap, st, ledger)

	if got := snap.Nodes[0].RAMReservedMB; got != 0 {
		t.Fatalf("authoritative ledger zero replaced by stale state reservation: got %d, want 0", got)
	}
	if got := snap.Nodes[0].RAMAllocatableMB; got != 4096 {
		t.Fatalf("ledger-zero allocatable: got %d, want 4096", got)
	}
	if got := snap.Nodes[1].RAMReservedMB; got != 512 {
		t.Fatalf("ledger reservation: got %d, want 512", got)
	}
	if got := snap.Summary.TotalReservedMB; got != 512 {
		t.Fatalf("summary reserved: got %d, want 512", got)
	}
}

func TestApplyReservationViewParentInheritance(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:   "node-a",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  8192,
				},
				SystemReserveMB: 0,
			},
		},
	}

	// Create a Ledger and set capacity
	limits := reservation.DefaultLimits()
	limits.SystemReserveMB = 0
	t.Setenv("HOME", t.TempDir())
	ledger := reservation.NewLedger(limits, nil)
	ledger.SetNodeCapacity("node-a", 8192)

	// Reserve parent reservation of 4096MB
	_, err := ledger.Reserve(reservation.Entry{
		ID:           "parent-id",
		Node:         "node-a",
		RAMMB:        4096,
		OwnerExecID:  "parent-id",
		OwnerSurface: "test",
	})
	if err != nil {
		t.Fatalf("failed to reserve: %v", err)
	}

	// Without AXIS_EXECUTION_PARENT_ID, reservation should be applied normally
	snapshotview.ApplyReservationView(snap, nil, ledger)
	if snap.Nodes[0].RAMReservedMB != 4096 {
		t.Errorf("expected 4096MB reserved, got %d", snap.Nodes[0].RAMReservedMB)
	}
	if snap.Nodes[0].RAMAllocatableMB != 3072 {
		t.Errorf("expected 3072MB allocatable, got %d", snap.Nodes[0].RAMAllocatableMB)
	}

	// With AXIS_EXECUTION_PARENT_ID set to parent-id, reservation should be inherited (subtracted)
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "parent-id")
	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"node-a": {ReservedMB: 2048},
		},
	}
	snapshotview.ApplyReservationView(snap, st, ledger)
	if snap.Nodes[0].RAMReservedMB != 0 {
		t.Errorf("expected 0MB reserved after parent subtraction, got %d", snap.Nodes[0].RAMReservedMB)
	}
	if snap.Nodes[0].RAMAllocatableMB != 7168 {
		t.Errorf("expected 7168MB allocatable after parent subtraction, got %d", snap.Nodes[0].RAMAllocatableMB)
	}
}

func TestApplyReservationEntriesUsesFrozenLedgerRead(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	limits := reservation.DefaultLimits()
	limits.SystemReserveMB = 0
	ledger := reservation.NewLedger(limits, nil)
	ledger.SetNodeCapacity("node-a", 4096)
	if _, err := ledger.Reserve(reservation.Entry{ID: "exec-1", Node: "node-a", RAMMB: 512}); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	frozen := ledger.Entries()
	if err := ledger.Release("exec-1"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{baseNode("node-a", 4096)}}
	snapshotview.ApplyReservationEntries(snap, nil, frozen, true)
	if got := snap.Nodes[0].RAMReservedMB; got != 512 {
		t.Fatalf("frozen reservation view changed after live ledger mutation: got %d, want 512", got)
	}
}

// A caller mutating a cloned snapshot must not change the published one:
// Apple facts and resident provenance are pointers/maps, not values.
func TestCloneIsolatesAppleFMAndResidentProvenance(t *testing.T) {
	orig := &models.ClusterSnapshot{Nodes: []models.NodeFacts{{
		Name: "mac",
		AppleFM: &models.AppleFoundationModelsInfo{
			State: models.AppleFMReady, Model: "AFM 3 Core",
			Capabilities: []string{"toolCalling"},
			Provenance:   map[string]string{"state": "SystemLanguageModel.availability"},
		},
		ResidentModels: []models.ResidentModel{{
			Name: "a.gguf", Runtime: "llama.cpp", GPUIndices: []int{0},
			Provenance: map[string]string{"state": "GET /health 200"},
		}},
	}}}
	clone := snapshotview.Clone(orig)
	clone.Nodes[0].AppleFM.Model = "changed"
	clone.Nodes[0].AppleFM.Capabilities[0] = "changed"
	clone.Nodes[0].AppleFM.Provenance["state"] = "changed"
	clone.Nodes[0].ResidentModels[0].Provenance["state"] = "changed"
	clone.Nodes[0].ResidentModels[0].GPUIndices[0] = 9

	got := orig.Nodes[0]
	if got.AppleFM.Model != "AFM 3 Core" || got.AppleFM.Capabilities[0] != "toolCalling" || got.AppleFM.Provenance["state"] != "SystemLanguageModel.availability" {
		t.Fatalf("clone mutation reached published Apple facts: %+v", got.AppleFM)
	}
	if got.ResidentModels[0].Provenance["state"] != "GET /health 200" || got.ResidentModels[0].GPUIndices[0] != 0 {
		t.Fatalf("clone mutation reached published resident: %+v", got.ResidentModels[0])
	}
}

func TestCloneIsolatesLocalEndpoints(t *testing.T) {
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{{
		LocalEndpoints: &models.LocalEndpoints{Confirmed: []models.LocalEndpoint{{
			Port: 8000, Models: []models.LocalEndpointModel{{Name: "m"}}, Provenance: map[string]string{"models": "GET /v1/models 200"},
		}}},
	}}}
	clone := snapshotview.Clone(snap)
	ep := &clone.Nodes[0].LocalEndpoints.Confirmed[0]
	ep.Port, ep.Models[0].Name, ep.Provenance["models"] = 1, "changed", "changed"
	if got := snap.Nodes[0].LocalEndpoints.Confirmed[0]; got.Port != 8000 || got.Models[0].Name != "m" || got.Provenance["models"] != "GET /v1/models 200" {
		t.Fatalf("clone mutated the source endpoint: %+v", got)
	}
}

func TestCloneIsolatesPrivateCloudCompute(t *testing.T) {
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{{
		AppleFM: &models.AppleFoundationModelsInfo{PCC: &models.ApplePCCInfo{State: models.AppleFMReady, Capabilities: []string{"reasoning"}}},
	}}}
	clone := snapshotview.Clone(snap)
	clone.Nodes[0].AppleFM.PCC.State = "changed"
	clone.Nodes[0].AppleFM.PCC.Capabilities[0] = "changed"
	if p := snap.Nodes[0].AppleFM.PCC; p.State != models.AppleFMReady || p.Capabilities[0] != "reasoning" {
		t.Fatalf("clone mutated the source PCC: %+v", p)
	}
}

// The ranking figure placement uses is reservable RAM minus reservations. The
// eviction floor appears only in the reported resources fields, which
// docs/runbooks/resident-memory-services.md tells operators not to rely on.
func TestApplyReservationEntriesRankingFigureIgnoresEvictionFloor(t *testing.T) {
	node := models.NodeFacts{
		Name:            "node-a",
		Status:          models.StatusComplete,
		Resources:       &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 14000},
		SystemReserveMB: 5968,
	}
	node.PopulateMemoryMetrics()
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{node}}

	snapshotview.ApplyReservationEntries(snap, nil, []reservation.Entry{{Node: "node-a", RAMMB: 2000}}, true)

	got := snap.Nodes[0]
	if want := int64(16384 - 5968 - 2000); got.RAMAllocatableMB != want {
		t.Fatalf("ranking figure = %d, want total - system_reserve_mb - reserved = %d", got.RAMAllocatableMB, want)
	}
	if want := int64(16384 - 5968 - 16384/20); got.Resources.RAMAllocatableMB != want {
		t.Fatalf("reported resources figure = %d, want total - reserve - eviction floor = %d", got.Resources.RAMAllocatableMB, want)
	}
}
