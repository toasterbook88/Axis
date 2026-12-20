package reservation

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestUniqueCapacityRefusesAmbiguousTargetsWithoutChangingLedger(t *testing.T) {
	a := managedFacts("alpha", "shared")
	b := managedFacts("beta", "shared")
	b.Identity.StableID = " SHARED "
	partial := b
	partial.Status = models.StatusPartial
	partial.ReservationTargetID = ""
	unbound := a
	unbound.ReservationTargetID = ""
	mismatch := a
	mismatch.ReservationTargetID = "wrong"
	for name, rows := range map[string][]models.NodeFacts{
		"duplicate": {a, b}, "reverse": {b, a}, "partial": {a, partial},
		"same name":       {a, managedFacts(" ALPHA ", "other")},
		"missing binding": {unbound}, "wrong binding": {mismatch},
		"overlap": {a, managedFacts("alpha", "other"), b},
	} {
		t.Run(name, func(t *testing.T) {
			l := setupTestLedger(t, DefaultLimits())
			l.now = func() time.Time { return capacityTime }
			l.SetNodeLimits([]models.NodeFacts{a})
			if _, err := l.Reserve(Entry{ID: "old", Node: "alpha", RAMMB: 1024}); err != nil {
				t.Fatal(err)
			}
			before := readLedgerBytes(t)
			l.SetNodeLimits(rows)
			for _, n := range rows {
				if _, err := l.Reserve(Entry{ID: "new-" + n.Name, Node: n.Name, RAMMB: 64}); err == nil || l.AllocatableRAM(n.Name) != 0 {
					t.Errorf("ordinary capacity leaked to %q", n.Name)
				}
			}
			if !bytes.Equal(before, readLedgerBytes(t)) || l.Summary().TotalReservedMB != 1024 {
				t.Fatal("refusal changed commitments")
			}
			l.SetNodeLimits([]models.NodeFacts{b})
			if l.NodeSummaryFor("beta").ReservedRAMMB != 1024 {
				t.Fatal("existing hold did not follow recovered target")
			}
			if _, err := l.Reserve(Entry{ID: "new", Node: "beta", RAMMB: 64}); err != nil {
				t.Fatalf("recovery: %v", err)
			}
		})
	}
}

func TestUniqueCapacityNameReuseAndRecovery(t *testing.T) {
	l, _ := managedLedgers(t)
	if _, err := l.Reserve(Entry{ID: "old", Node: managedNode, RAMMB: 6000}); err != nil {
		t.Fatal(err)
	}
	replacement := managedFacts(managedNode, "replacement")
	for _, rows := range [][]models.NodeFacts{{replacement}, {replacement, managedFacts("left", managedID), managedFacts("right", managedID)}} {
		l.SetNodeLimits(rows)
		if got := l.NodeSummaryFor(managedNode); got.ReservedRAMMB != 6000 || l.AllocatableRAM(managedNode) != 1168 {
			t.Fatalf("old charge lost: %+v", got)
		}
		if _, err := l.Reserve(Entry{ID: "new", Node: managedNode, RAMMB: 6000}); err == nil {
			t.Fatal("replacement evaded unresolved charge")
		}
	}
	l.SetNodeLimits([]models.NodeFacts{replacement, managedFacts("returned", managedID)})
	if l.NodeSummaryFor(managedNode).ReservedRAMMB != 0 || l.NodeSummaryFor("returned").ReservedRAMMB != 6000 || l.Summary().TotalReservedMB != 6000 {
		t.Fatal("charge did not move exactly once")
	}
	if got := l.EntriesForNode("returned"); len(got) != 1 || got[0].ID != "old" || got[0].Node != managedNode || len(l.EntriesForNode(managedNode)) != 0 {
		t.Fatalf("listing disagrees with recovered charge: %+v", got)
	}
	if _, err := l.Reserve(Entry{ID: "new", Node: managedNode, RAMMB: 6000}); err != nil {
		t.Fatal(err)
	}
}

func TestGrantCancellationAndSnapshotExpiryWhileLocked(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node", 8192)
	req := Entry{ID: "one", Node: "node", RAMMB: 64}
	l.fileMu.Lock()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := l.ReserveContext(ctx, req); done <- err }()
	select {
	case err := <-done:
		l.fileMu.Unlock()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("local lock: %v", err)
		}
	case <-time.After(2 * time.Second):
		l.fileMu.Unlock()
		t.Fatal("local wait ignored deadline")
	}
	if err := l.LockFile(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer l.UnlockFile()
	snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{{Name: "node", Status: models.StatusComplete, Resources: &models.Resources{RAMTotalMB: 8192}}}}
	if _, err := ReserveFromSnapshot(t.Context(), req, snap, 40*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("snapshot expiry during writer wait: %v", err)
	}
	if len(l.Entries()) != 0 {
		t.Fatal("late mutation")
	}
}

func TestOrdinaryGrantRejectsUnboundVRAM(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeLimits([]models.NodeFacts{{
		Name: "gpu", CollectedAt: time.Now(), Status: models.StatusComplete,
		Resources: &models.Resources{RAMTotalMB: 32768, GPUs: []models.GPUInfo{{VRAMMB: 8192}}},
	}})
	if _, err := l.Reserve(Entry{Node: "gpu", ID: "ram", RAMMB: 64}); err != nil {
		t.Fatal(err)
	}
	before := readLedgerBytes(t)
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, id := range []string{"one", "two"} {
		go func() {
			<-start
			_, err := l.Reserve(Entry{Node: "gpu", ID: id, RAMMB: 64, VRAMMB: 6144})
			results <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err == nil {
			t.Error("ordinary VRAM grant without a device binding")
		}
	}
	if !bytes.Equal(before, readLedgerBytes(t)) || len(l.Entries()) != 1 {
		t.Error("refused grants changed the ledger")
	}
}

// Reproduce a pre-guard writer to exercise accounting for historical charges.
func reserveLegacyVRAM(l *Ledger, req Entry) (*Entry, error) {
	return l.reserve(context.Background(), Path(), req, grantWindow{}, nil, nil)
}
