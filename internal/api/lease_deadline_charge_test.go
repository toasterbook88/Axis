package api

import (
	"context"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
)

// Poll can qualify a prepared pair, the original grant can commit after that
// check, and the shadow record can run after the admission window has closed.
// The committed charge must still be reported and must not be a resend.
func TestClosedWindowHidesCommittedCharge(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	post := c.post
	verify := c.verify
	intent, err := c.prepare(t.Context(), trialTerms())
	if err != nil {
		t.Fatal(err)
	}
	grant := intent.action("grant")
	passed := make(chan struct{})
	gate := make(chan struct{})
	calls := 0
	c.verify = func(ctx context.Context, fingerprint string, pair reservation.LeasePreparation) error {
		calls++
		err := verify(ctx, fingerprint, pair)
		if calls == 1 {
			if err != nil {
				t.Errorf("qualification: %v", err)
			}
			close(passed)
			<-gate
			return nil
		}
		return err
	}
	gotCh := make(chan LeaseObservation, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := c.observe(t.Context(), intent, leaseWindow{until: time.Now().Add(-time.Second)})
		gotCh <- got
		errCh <- err
	}()
	<-passed
	code, body := post(t.Context(), grant)
	if code != 201 {
		t.Fatalf("original delivery: %d %s", code, body)
	}
	close(gate)
	got := <-gotCh
	obsErr := <-errCh
	entries := l.Entries()
	if len(entries) != 1 || obsErr != nil || got.State != "active" || got.Entry == nil || got.Entry.ID != entries[0].ID || got.WouldResend {
		t.Fatalf("observation=%+v err=%v entries=%d calls=%d", got, obsErr, len(entries), calls)
	}
}
