package reservation

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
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
