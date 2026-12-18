package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/toasterbook88/axis/internal/reservation"
)

// Queue the original in the transport, lose its reply and let the real
// client finish its prepared poll. Only the test can deliver queued bytes.
func queuedGrant(t *testing.T, c *LocalLeaseClient) (leaseIntent, []byte) {
	t.Helper()
	post := c.post
	defer func() { c.post = post }()
	var queued []byte
	calls := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		calls++
		if calls == 2 {
			queued = bytes.Clone(data)
			return 0, nil
		}
		if calls > 3 {
			t.Fatal("automatic retry")
		}
		return post(ctx, data)
	}
	r := trialTerms()
	got, err := c.Start(t.Context(), r)
	if err != nil || got.State != "prepared" || !got.WouldResend || calls != 3 {
		t.Fatalf("before delivery: %+v %v calls=%d", got, err, calls)
	}
	i, err := c.load(r.ID)
	if err != nil || !bytes.Equal(queued, i.action("grant")) {
		t.Fatalf("wrong queued pair: %v", err)
	}
	return i, queued
}

func countTrialGrants(t *testing.T) *atomic.Int32 {
	var grants atomic.Int32
	reservation.SetEventEmitter(func(name string, _ map[string]any) {
		if name == "reservation.granted" {
			grants.Add(1)
		}
	})
	t.Cleanup(func() { reservation.SetEventEmitter(nil) })
	return &grants
}

func checkPreparedRace(t *testing.T) {
	for _, simultaneous := range []bool{false, true} {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		events := countTrialGrants(t)
		i, original := queuedGrant(t, c)
		// Cross real handles from two pending operations. Neither crossed
		// request may admit a lease or consume the original preparation.
		other, err := l.PrepareLease(t.Context(), reservation.Entry{ID: "unrelated", Node: "one", RAMMB: 128}, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range []leaseAction{
			{"grant", other.OperationID, i.Pair.LeaseID},
			{"grant", i.Pair.OperationID, other.LeaseID},
		} {
			body, _ := json.Marshal(a)
			if code, _ := c.post(t.Context(), body); code != 409 {
				t.Fatalf("crossed pair: %d", code)
			}
		}
		if err := l.CancelLease(other.OperationID, other.LeaseID); err != nil {
			t.Fatal(err)
		}
		if len(l.Entries()) != 0 || events.Load() != 0 {
			t.Fatal("charge before delivery")
		}

		start := make(chan struct{})
		first := make(chan int, 1)
		go func() { <-start; code, _ := c.post(t.Context(), original); first <- code }()
		close(start)
		var committed []byte
		var a int
		if !simultaneous {
			// The original commits *after* prepared but *before* the resend.
			a = <-first
			if a != 201 {
				t.Fatalf("original: %d", a)
			}
			committed = trialImage(t, b)
		}
		second, _ := c.post(t.Context(), i.action("grant"))
		if simultaneous {
			a = <-first
		}
		if !(a == 201 && second == 409 || a == 409 && second == 201) {
			t.Fatalf("original=%d resend=%d", a, second)
		}
		image := trialImage(t, b)
		if committed != nil && !bytes.Equal(committed, image) {
			t.Fatal("late resend changed the durable charge")
		}
		entries := l.Entries()
		if len(entries) != 1 || !i.matches(&entries[0]) || l.Summary().TotalReservedMB != i.Terms.RAMMB || events.Load() != 1 {
			t.Fatalf("issuer entries=%+v grants=%d", entries, events.Load())
		}
		if err := l.CloseIssuer(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, reopened := replayIssuer(t, b)
		disk := reopened.Entries()
		if len(disk) != 1 || !i.matches(&disk[0]) || !disk[0].ExpiresAt.Equal(entries[0].ExpiresAt) || !bytes.Equal(image, trialImage(t, b)) || events.Load() != 1 {
			t.Fatalf("reopened entries=%+v grants=%d", disk, events.Load())
		}
	}
}

func checkCancelRace(t *testing.T) {
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, "")
	events := countTrialGrants(t)
	i, _ := queuedGrant(t, c)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := c.Recover(ctx, i.Terms.ID, trustedTrial()); !errors.Is(err, context.Canceled) || got.WouldResend {
		t.Fatalf("canceled recovery: %+v %v", got, err)
	}
	before := trialImage(t, b)
	canceled := make(chan int, 1)
	go func() { code, _ := c.post(t.Context(), i.action("cancel")); canceled <- code }()
	grant, _ := c.post(t.Context(), i.action("grant"))
	stop := <-canceled
	if stop == 200 {
		if grant != 409 || len(l.Entries()) != 0 || events.Load() != 0 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatalf("grant after cancellation: %d", grant)
		}
	} else if stop != 409 || grant != 201 || len(l.Entries()) != 1 || l.Summary().TotalReservedMB != i.Terms.RAMMB || events.Load() != 1 {
		t.Fatalf("cancel=%d grant=%d entries=%+v events=%d", stop, grant, l.Entries(), events.Load())
	}
}
