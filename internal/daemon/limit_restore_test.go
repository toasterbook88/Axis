package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// A canceled publish must put the previous admission limits back. The
// critical section clears them before the publication recheck, then restores
// only what publishRefresh returns. A prior collector error must not discard
// that snapshot, and the recheck must not replace the recorded error.
func TestCanceledPublishKeepsPriorLimits(t *testing.T) {
	for _, priorError := range []string{"", "previous collector failure"} {
		t.Run(priorError, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			node := models.NodeFacts{
				Name: "alpha", Status: models.StatusComplete, CollectedAt: time.Now(),
				Identity: models.NewNodeIdentity("one", "fixture"), ReservationTargetID: "one",
				Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192},
			}
			snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{node}}
			d := New(time.Hour, func(context.Context) (*models.ClusterSnapshot, error) {
				return snap, nil
			})
			d.SetSnapshotPath("")
			if d.ledgerUnavailable {
				t.Fatal("ledger unavailable")
			}
			d.snapshot = snap
			d.snapshotPublished.Store(snap)
			d.ledger.SetNodeLimits(snap.Nodes)
			before := d.ledger.AllocatableRAM("alpha")
			if before == 0 {
				t.Fatal("fixture has no allocatable RAM")
			}
			d.lastError = priorError
			d.mu.Lock()
			done := make(chan error, 1)
			go func() { done <- d.Refresh(ctx) }()
			deadline := time.Now().Add(3 * time.Second)
			for d.ledger.AllocatableRAM("alpha") == before {
				if time.Now().After(deadline) {
					d.mu.Unlock()
					t.Fatal("refresh did not reach the publication critical section")
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			d.mu.Unlock()
			select {
			case err := <-done:
				if d.ledger.AllocatableRAM("alpha") != before {
					t.Fatalf("prior error %q dropped limits after cancel: allocatable=%d want=%d err=%v", priorError, d.ledger.AllocatableRAM("alpha"), before, err)
				}
				if d.lastError != priorError {
					t.Fatalf("lastError changed from %q to %q", priorError, d.lastError)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("refresh did not finish after cancel")
			}
		})
	}
}

// No published snapshot means there is nothing to put back. The clear stands,
// and the earlier error text stays.
func TestCanceledPublishWithoutPriorSnapshotLeavesLimitsClear(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node := models.NodeFacts{
		Name: "alpha", Status: models.StatusComplete, CollectedAt: time.Now(),
		Identity: models.NewNodeIdentity("one", "fixture"), ReservationTargetID: "one",
		Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192},
	}
	snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{node}}
	d := New(time.Hour, func(context.Context) (*models.ClusterSnapshot, error) {
		return snap, nil
	})
	d.SetSnapshotPath("")
	d.snapshot = snap
	d.ledger.SetNodeLimits(snap.Nodes)
	before := d.ledger.AllocatableRAM("alpha")
	if before == 0 {
		t.Fatal("fixture has no allocatable RAM")
	}
	const priorError = "previous collector failure"
	d.lastError = priorError
	d.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- d.Refresh(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for d.ledger.AllocatableRAM("alpha") == before {
		if time.Now().After(deadline) {
			d.mu.Unlock()
			t.Fatal("refresh did not reach the publication critical section")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	d.mu.Unlock()
	select {
	case <-done:
		if got := d.ledger.AllocatableRAM("alpha"); got != 0 {
			t.Fatalf("missing snapshot restored limits: allocatable=%d", got)
		}
		if d.lastError != priorError {
			t.Fatalf("lastError changed from %q to %q", priorError, d.lastError)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not finish after cancel")
	}
}
