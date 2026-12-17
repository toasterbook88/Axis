package reservation

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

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
		Name: "gpu", Status: models.StatusComplete,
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
