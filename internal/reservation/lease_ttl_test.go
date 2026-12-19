package reservation

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestSnapshotGrantBoundsTTL(t *testing.T) {
	setupTestLedger(t, DefaultLimits())
	snapshot := func() *models.ClusterSnapshot {
		now := time.Now()
		return &models.ClusterSnapshot{Timestamp: now, Nodes: []models.NodeFacts{{
			Name: "node", Status: models.StatusComplete, CollectedAt: now, Resources: &models.Resources{RAMTotalMB: 8192},
		}}}
	}
	req := Entry{ID: "lease", Node: "node", RAMMB: 64}

	// A ledger that cannot load shows that the refusal comes first.
	corrupt := []byte("not a ledger")
	if err := os.MkdirAll(filepath.Dir(Path()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(), corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReserveFromSnapshot(t.Context(), req, snapshot(), time.Minute, MaxLeaseTTL+time.Second); err == nil || err.Error() != "invalid lease duration" {
		t.Fatalf("over-long TTL: %v", err)
	}
	if !bytes.Equal(corrupt, readLedgerBytes(t)) {
		t.Fatal("refusal changed the ledger")
	}

	if err := os.WriteFile(Path(), []byte(`{"entries":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReserveFromSnapshot(t.Context(), req, snapshot(), time.Minute, MaxLeaseTTL)
	if err != nil {
		t.Fatalf("maximum TTL refused: %v", err)
	}
	if ttl := got.ExpiresAt.Sub(got.CreatedAt); ttl != MaxLeaseTTL {
		t.Fatalf("stored TTL %v, want %v", ttl, MaxLeaseTTL)
	}
}

func TestOrdinaryGrantBoundsCallerExpiry(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.now = func() time.Time { return capacityTime }
	l.SetNodeCapacity("node", 8192)
	if _, err := l.ReserveHTTP(t.Context(), Entry{ID: "no-expiry", Node: "node", RAMMB: 64}); err != nil {
		t.Fatalf("zero expiry refused: %v", err)
	}
	before := readLedgerBytes(t)

	req := Entry{ID: "lease", Node: "node", RAMMB: 64, ExpiresAt: capacityTime.Add(MaxLeaseTTL + time.Second)}
	if _, err := l.ReserveContext(t.Context(), req); err == nil || !strings.Contains(err.Error(), "exceeds the 24h0m0s maximum") {
		t.Fatalf("over-long expiry: %v", err)
	}
	if !bytes.Equal(before, readLedgerBytes(t)) || len(l.Entries()) != 1 {
		t.Fatal("refusal changed the ledger")
	}

	// The same ID still works, so the refusal did not spend it.
	req.ExpiresAt = capacityTime.Add(MaxLeaseTTL)
	got, err := l.ReserveContext(t.Context(), req)
	if err != nil {
		t.Fatalf("maximum expiry refused: %v", err)
	}
	if !got.ExpiresAt.Equal(req.ExpiresAt) {
		t.Fatalf("expiry %v, want %v", got.ExpiresAt, req.ExpiresAt)
	}
}

// The clock can step back between the check that precedes spending the ID and
// admission, which would otherwise stretch a caller-set expiry past the cap.
func TestCallerExpiryBoundSurvivesClockStep(t *testing.T) {
	l := setupTestLedger(t, DefaultLimits())
	l.SetNodeCapacity("node", 8192)
	stepped := false
	l.now = func() time.Time {
		// The lock file holds the spent IDs, so it grows between the two reads.
		if info, err := os.Stat(Path() + ".lock"); err == nil && info.Size() > 0 {
			stepped = true
			return capacityTime.Add(-2 * time.Second)
		}
		return capacityTime
	}
	_, err := l.ReserveContext(t.Context(), Entry{ID: "lease", Node: "node", RAMMB: 64, ExpiresAt: capacityTime.Add(MaxLeaseTTL)})
	if !stepped {
		t.Fatal("the clock never stepped back")
	}
	if err == nil || !strings.Contains(err.Error(), "exceeds the 24h0m0s maximum") || len(l.Entries()) != 0 {
		t.Fatalf("error %v, entries %v", err, l.Entries())
	}
}
