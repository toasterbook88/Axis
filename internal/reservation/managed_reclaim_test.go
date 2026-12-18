package reservation

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// A managed grant reads the committed ledger under its bound directory. If
// that read reclaims a stale ordinary lease, the reclamation must not be
// written by pathname before the grant re-checks the directory: a refused
// admission leaves the ledger byte-for-byte intact, and a granted hold
// persists the reclamation through the bound store.
func TestManagedReadReclaimsStaleLeasesWithoutAPathnameWrite(t *testing.T) {
	stale := func(t *testing.T) (*Ledger, []byte) {
		t.Helper()
		a, b := managedLedgers(t)
		b.now = func() time.Time { return capacityTime.Add(-24 * time.Hour) }
		node := managedFacts(managedNode, managedID)
		node.CollectedAt = b.now()
		b.SetNodeLimits([]models.NodeFacts{node})
		if _, err := b.Reserve(Entry{ID: "stale-ordinary", Node: managedNode, RAMMB: 100,
			ExpiresAt: capacityTime.Add(-23 * time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return a, readLedgerBytes(t)
	}
	t.Run("refused admission", func(t *testing.T) {
		a, before := stale(t)
		refuse := admissionProbe(func(context.Context, string, ManagedClaim) (ManagedObservation, error) {
			return ManagedObservation{}, errors.New("writer fence unavailable")
		})
		if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), refuse); !errors.Is(err, ErrManagedHold) {
			t.Fatalf("refused admission: %v", err)
		}
		if !bytes.Equal(before, readLedgerBytes(t)) {
			t.Fatal("a refused managed admission rewrote the ledger by pathname")
		}
	})
	t.Run("granted hold", func(t *testing.T) {
		a, before := stale(t)
		if !bytes.Contains(before, []byte("stale-ordinary")) {
			t.Fatal("fixture did not persist the stale lease")
		}
		if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), fixedObservation(t)); err != nil {
			t.Fatal(err)
		}
		if after := readLedgerBytes(t); bytes.Contains(after, []byte("stale-ordinary")) {
			t.Fatal("the granted hold did not persist the reclamation")
		}
	})
}

func TestManagedAdmissionReclaimsAStaleUnboundLease(t *testing.T) {
	unverified := models.NodeFacts{Name: "unverified", Status: models.StatusComplete, Resources: &models.Resources{RAMTotalMB: 8192}}
	setup := func(t *testing.T, expires time.Time) *Ledger {
		t.Helper()
		a, b := managedLedgers(t)
		b.now = func() time.Time { return capacityTime.Add(-24 * time.Hour) }
		if expires.After(capacityTime) {
			b.now = func() time.Time { return capacityTime }
		}
		unverified.CollectedAt = b.now()
		b.SetNodeLimits([]models.NodeFacts{managedFacts(managedNode, managedID), unverified})
		if _, err := b.Reserve(Entry{ID: "unbound-ordinary", Node: "unverified", RAMMB: 100, ExpiresAt: expires}); err != nil {
			t.Fatal(err)
		}
		return a
	}
	t.Run("stale lease is reclaimed by the grant", func(t *testing.T) {
		a := setup(t, capacityTime.Add(-23*time.Hour))
		if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), fixedObservation(t)); err != nil {
			t.Fatalf("a dead unbound lease blocked the grant: %v", err)
		}
		if bytes.Contains(readLedgerBytes(t), []byte("unbound-ordinary")) {
			t.Fatal("the grant did not persist the reclamation")
		}
		if got := a.Metrics().TotalReclaimedMB; got != 100 {
			t.Fatalf("reclaimed MB after the committed grant = %d, want 100", got)
		}
	})
	t.Run("live lease keeps admission unavailable", func(t *testing.T) {
		a := setup(t, capacityTime.Add(time.Hour))
		if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), fixedObservation(t)); !errors.Is(err, ErrManagedHold) {
			t.Fatalf("a live unbound lease must keep admission unavailable: %v", err)
		}
	})
	t.Run("refused admission counts nothing", func(t *testing.T) {
		a := setup(t, capacityTime.Add(-23*time.Hour))
		refuse := admissionProbe(func(context.Context, string, ManagedClaim) (ManagedObservation, error) {
			return ManagedObservation{}, errors.New("writer fence unavailable")
		})
		for range 3 {
			if _, err := a.ReserveManaged(t.Context(), testManagedClaim("one", deviceA, 500, 500), refuse); !errors.Is(err, ErrManagedHold) {
				t.Fatalf("refused admission: %v", err)
			}
		}
		if got := a.Metrics().TotalReclaimedMB; got != 0 {
			t.Fatalf("uncommitted reclamation was counted: %d MB", got)
		}
	})
}
