package api

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

func TestGrantPilotLimits(t *testing.T) {
	t.Run("cancel-at-handoff", checkCancelAtHandoff)
	t.Run("delayed-caller", func(t *testing.T) { checkRetryDeadline(t, true, true) })
	t.Run("late-status", checkLatePilotStatus)
	t.Run("caller", func(t *testing.T) { checkRetryDeadline(t, true, false) })
	t.Run("admission", func(t *testing.T) { checkRetryDeadline(t, false, false) })
	t.Run("other-owner", checkRetryOwners)
}

// A delayed reply can leave less time for admission than for inspection.
// Preserve the real status in both cases without extending write authority.
func checkLatePilotStatus(t *testing.T) {
	for _, committed := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			_, l := replayIssuer(t, replayStore(t))
			c := trialClient(t, l, "")
			post := c.post
			until := time.Now().Add(admissionLimit)
			requests, grants := 0, 0
			c.post = func(ctx context.Context, data []byte) (int, []byte) {
				requests++
				// Leave the issuer preparation valid past the client deadline.
				time.Sleep(100 * time.Millisecond)
				return post(ctx, data)
			}
			send := func(ctx context.Context, data []byte) (int, []byte, error) {
				grants++
				if grants != 1 {
					t.Fatal("late grant")
				}
				if committed {
					if code, _ := post(ctx, data); code != 201 {
						t.Fatal(code)
					}
				}
				time.Sleep(time.Until(until) - 50*time.Millisecond)
				return 0, nil, errGrantLost
			}
			r := trialTerms()
			got, err := c.start(t.Context(), r, grantPilot{optIn: true, enabled: func() bool { return true }, send: send})
			if requests != 2 || grants != 1 || got.Polls != 1 || got.WouldResend {
				t.Fatalf("requests=%d grants=%d got=%+v", requests, grants, got)
			}
			if committed {
				if err != nil || got.State != "active" || len(l.Entries()) != 1 {
					t.Fatalf("hidden charge: %+v %v", got, err)
				}
			} else if err == nil || got.State != "prepared" || len(l.Entries()) != 0 {
				t.Fatalf("late pending pair: %+v %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(c.path(r.ID), "retry")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("late spend")
			}
		})
	}
}

// Decouple the caller's Done from notification to derived contexts.
type slowNotification struct{ context.Context }

func (slowNotification) Value(any) any { return nil }
func (s slowNotification) AfterFunc(f func()) func() bool {
	return context.AfterFunc(s.Context, func() { time.Sleep(250 * time.Millisecond); f() })
}

func checkCancelAtHandoff(t *testing.T) {
	for _, atSync := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			defer time.Sleep(time.Second)
			_, l := replayIssuer(t, replayStore(t))
			c := trialClient(t, l, "")
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, spent := 0, false
			c.write = func(name string, data []byte) error {
				if err := writeDurable(name, data); err != nil {
					return err
				}
				if filepath.Base(name) == "spend.sha256" {
					spent = true
					if atSync {
						cancel()
					}
				}
				return nil
			}
			p := grantPilot{optIn: true, enabled: func() bool {
				if spent && !atSync {
					cancel()
				}
				return true
			}, send: func(ctx context.Context, data []byte) (int, []byte, error) {
				calls++
				if calls == 1 {
					return 0, nil, errGrantLost
				}
				code, body := c.post(ctx, data)
				return code, body, nil
			}}
			_, err := c.start(slowNotification{parent}, trialTerms(), p)
			if !spent || !errors.Is(err, context.Canceled) || calls != 1 || len(l.Entries()) != 0 {
				t.Fatalf("atSync=%v calls=%d charges=%d err=%v", atSync, calls, len(l.Entries()), err)
			}
		})
	}
}

func checkRetryDeadline(t *testing.T, caller, delayed bool) {
	synctest.Test(t, func(t *testing.T) {
		defer time.Sleep(time.Second)
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		before := trialImage(t, b)
		events := countTrialGrants(t)
		ctx := t.Context()
		until := time.Now().Add(admissionLimit)
		if caller {
			until = time.Now().Add(time.Second)
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, until)
			if delayed {
				ctx = slowNotification{ctx}
			}
			defer cancel()
		}
		// Keep the issuer deadline later than both client limits.
		post := c.post
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			time.Sleep(300 * time.Millisecond)
			c.post = post
			return post(ctx, data)
		}
		attempts := 0
		send := func(ctx context.Context, data []byte) (int, []byte, error) {
			attempts++
			if attempts == 1 {
				time.Sleep(time.Until(until) - 100*time.Millisecond)
				return 0, nil, errGrantLost
			}
			if d, ok := ctx.Deadline(); !ok || !d.Equal(until) {
				t.Fatalf("retry deadline %v, want %v", d, until)
			}
			i, err := c.load(trialTerms().ID)
			if err != nil {
				t.Fatal(err)
			}
			lock, err := os.OpenFile(filepath.Join(b.Directory, "ledger.json.lock"), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := persist.LockOpenedFileContext(ctx, lock); err != nil {
				t.Fatal(err)
			}
			done := make(chan int, 1)
			go func() { code, _ := post(ctx, data); done <- code }()
			synctest.Wait()
			s, err := l.LeaseStatus(ctx, i.Pair.OperationID, i.Pair.LeaseID)
			if err != nil || s.State != "in_progress" {
				t.Fatalf("retry did not reach writer: %+v %v", s, err)
			}
			time.Sleep(150 * time.Millisecond)
			if err := lock.Close(); err != nil {
				t.Fatal(err)
			}
			if code := <-done; code == 201 || (!delayed && !errors.Is(ctx.Err(), context.DeadlineExceeded)) {
				t.Fatalf("late retry HTTP %d, context %v", code, ctx.Err())
			}
			return 0, nil, errGrantLost
		}
		got, err := c.start(ctx, trialTerms(), grantPilot{optIn: true, enabled: func() bool { return true }, send: send})
		if attempts != 2 || err == nil || got.WouldResend || events.Load() != 0 || len(l.Entries()) != 0 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatalf("late retry: attempts=%d got=%+v err=%v", attempts, got, err)
		}
	})
}

func checkRetryOwners(t *testing.T) {
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, "")
	other := trialClient(t, l, c.dir)
	events := countTrialGrants(t)
	r := trialTerms()
	var queued []byte
	attempts := 0
	send := func(ctx context.Context, data []byte) (int, []byte, error) {
		attempts++
		if attempts == 1 {
			queued = bytes.Clone(data)
			i, err := c.load(r.ID)
			if err != nil {
				t.Fatal(err)
			}
			// The original is still in flight. The competing owner may
			// observe the pair but cannot claim it or write to the issuer.
			post := other.post
			other.post = func(ctx context.Context, data []byte) (int, []byte) {
				if !bytes.Equal(data, i.action("status")) {
					t.Error("competing owner issued a mutation")
					return 0, nil
				}
				return post(ctx, data)
			}
			failed := make(chan error, 1)
			go func() {
				_, err := other.Start(t.Context(), r)
				failed <- err
			}()
			got, err := other.Recover(t.Context(), r.ID, trustedTrial())
			if <-failed == nil || err != nil || got.State != "prepared" || len(l.Entries()) != 0 {
				t.Fatalf("competing owner: %+v %v", got, err)
			}
			return 0, nil, errGrantLost
		}
		if !bytes.Equal(data, queued) {
			t.Fatal("changed pair")
		}
		// Complete the original after final verification but before
		// delivering the retry. The retry must reconcile the winner.
		if code, _ := c.post(ctx, queued); code != 201 {
			t.Fatalf("original HTTP %d", code)
		}
		before := trialImage(t, b)
		code, body := c.post(ctx, data)
		if code != 409 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatalf("competing retry HTTP %d", code)
		}
		return code, body, nil
	}
	got, err := c.start(t.Context(), r, grantPilot{optIn: true, enabled: func() bool { return true }, send: send})
	if err != nil || attempts != 2 || got.State != "active" || got.Polls != 2 || got.WouldResend ||
		len(l.Entries()) != 1 || events.Load() != 1 || l.Summary().TotalReservedMB != r.RAMMB {
		t.Fatalf("original won: attempts=%d got=%+v err=%v", attempts, got, err)
	}
}
