package reservation

import (
	"errors"
	"testing"
	"time"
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
