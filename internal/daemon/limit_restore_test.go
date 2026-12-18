package daemon

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/skills"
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

// A refresh that publishes while skills are unavailable withdraws admission.
// Canceling the next refresh restores only limits that were in force, so it
// must not reopen admission from that publication.
func TestCanceledPublishAfterSkillsUnavailableKeepsLimitsClear(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	node := models.NodeFacts{
		Name: "alpha", Status: models.StatusComplete,
		Identity: models.NewNodeIdentity("one", "fixture"), ReservationTargetID: "one",
		Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192},
	}
	d := New(time.Hour, func(context.Context) (*models.ClusterSnapshot, error) {
		n := node
		n.CollectedAt = time.Now()
		return &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{n}}, nil
	})
	d.SetSnapshotPath("")
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("healthy refresh: %v", err)
	}
	if d.ledger.AllocatableRAM("alpha") == 0 {
		t.Fatal("fixture has no allocatable RAM")
	}
	p := skills.Path()
	if err := os.MkdirAll(p, 0o700); err != nil { // a directory cannot load as a store
		t.Fatal(err)
	}
	_ = d.Refresh(context.Background())
	if d.snapshotPublished.Load() == nil || d.ledger.AllocatableRAM("alpha") != 0 {
		t.Fatalf("fixture: skills-unavailable refresh must publish and withdraw admission: allocatable=%d", d.ledger.AllocatableRAM("alpha"))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- d.Refresh(ctx) }()
	// The refresh holds publishMu from its admission clear until publication,
	// where it waits for d.mu.
	deadline := time.Now().Add(3 * time.Second)
	for d.publishMu.TryLock() {
		d.publishMu.Unlock()
		if time.Now().After(deadline) {
			d.mu.Unlock()
			t.Fatal("refresh did not reach the publication critical section")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(10 * time.Millisecond)
	cancel()
	d.mu.Unlock()
	select {
	case err := <-done:
		if got := d.ledger.AllocatableRAM("alpha"); got != 0 {
			t.Fatalf("canceled refresh reopened withdrawn admission: allocatable=%d err=%v", got, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not finish after cancel")
	}
}
