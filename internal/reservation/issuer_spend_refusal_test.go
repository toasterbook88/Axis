package reservation

import (
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestIssuerRefusedExpiryKeepsExplicitID(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	observeIssuer(l)
	req := Entry{ID: "explicit-once", Node: "alpha", RAMMB: 1000, ExpiresAt: time.Now().Add(-time.Second)}
	if _, err := l.Reserve(req); err == nil || len(l.Entries()) != 0 {
		t.Fatalf("past expiry admitted: err=%v entries=%d", err, len(l.Entries()))
	}
	req.ExpiresAt = time.Time{}
	if _, err := l.Reserve(req); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("same explicit ID after a refused spend: %v", err)
	}
}

func TestIssuerRefusedReverseKeepsExplicitID(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	base := time.Now().UTC().Add(time.Second)
	l.now = func() time.Time { return base }
	observeIssuer(l)
	l.now = func() time.Time { return base.Add(time.Second) }
	if _, err := l.Reserve(Entry{ID: "anchor", Node: "alpha", RAMMB: 100}); err != nil {
		t.Fatal(err)
	}
	l.now = func() time.Time { return base.Add(time.Millisecond) }
	req := Entry{ID: "explicit-once", Node: "alpha", RAMMB: 100}
	if _, err := l.Reserve(req); err == nil {
		t.Fatal("backward clock was admitted")
	}
	l.now = func() time.Time { return base.Add(2 * time.Second) }
	if _, err := l.Reserve(req); !errors.Is(err, ErrDuplicateID) {
		t.Fatalf("same explicit ID after a reversed spend: %v", err)
	}
}

// Observation evidence can lapse while the spend is staged. That refusal is
// neither a deadline nor a closed window, so the explicit ID stays spent.
func TestIssuerObservationExpiredKeepsExplicitID(t *testing.T) {
	for k := 1; k <= 12; k++ {
		b := issuerFixture(t)
		l := ownIssuer(t, b)
		base := time.Now().UTC().Add(time.Second)
		l.now = func() time.Time { return base }
		observeIssuer(l)
		calls := 0
		l.now = func() time.Time {
			calls++
			if calls > k {
				return base.Add(models.CoreMaxAge + time.Minute)
			}
			return base.Add(time.Second)
		}
		req := Entry{ID: "explicit-once", Node: "alpha", RAMMB: 100}
		_, err := l.Reserve(req)
		if err == nil || err.Error() != "reservation: observation expired during admission" {
			continue
		}
		later := base.Add(models.CoreMaxAge + 2*time.Minute)
		l.now = func() time.Time { return later }
		observeIssuer(l)
		if _, err := l.Reserve(req); !errors.Is(err, ErrDuplicateID) {
			t.Fatalf("same explicit ID after a post-spend observation refusal: %v", err)
		}
		return
	}
	t.Fatal("fixture never reached the post-spend observation refusal")
}
