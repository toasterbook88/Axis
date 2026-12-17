package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// Stable leaf names for the combined 39 + 12 local fault matrix.
func TestRecoveryClient(t *testing.T) {
	t.Run("01", func(t *testing.T) { checkDelivery(t, "request") })
	t.Run("02", func(t *testing.T) { checkDelivery(t, "reply"); checkDelivery(t, "conflict") })
	t.Run("03", func(t *testing.T) { checkDelivery(t, "refusal") })
	t.Run("04", func(t *testing.T) { checkDelivery(t, "status") })
	t.Run("05", checkClientReopen)
	t.Run("06", func(t *testing.T) { checkIssuerReopen(t, false) })
	t.Run("07", func(t *testing.T) { checkIssuerReopen(t, true) })
	t.Run("08", checkPreparedRace)
	t.Run("09", checkCancelRace)
	t.Run("10", checkWriterDeadline)
	t.Run("11", checkEvidence)
	t.Run("12", checkBudgets)
}

func trustedTrial() RecoveryEvidence {
	return RecoveryEvidence{Authorized: true, ClockTrusted: true}
}

func checkDelivery(t *testing.T, fault string) {
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, "")
	r := trialTerms()
	if fault == "refusal" {
		r.RAMMB = 1 << 20
	}
	var calls []string
	var saved leaseIntent
	var committed []byte
	post := c.post
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		var a leaseAction
		if err := json.Unmarshal(data, &a); err != nil {
			t.Fatal(err)
		}
		calls = append(calls, a.Action)
		switch a.Action {
		case "prepare":
			return post(ctx, data)
		case "grant":
			var err error
			saved, err = c.load(r.ID)
			if err != nil || !bytes.Equal(data, saved.action("grant")) {
				t.Fatalf("bad intent: %v", err)
			}
			if fault == "request" {
				return 0, nil
			}
			code, _ := post(ctx, data)
			if fault == "refusal" {
				if code != 400 {
					t.Fatalf("refusal=%d", code)
				}
			} else if code != 201 {
				t.Fatalf("grant=%d", code)
			}
			committed = trialImage(t, b)
			if fault == "conflict" {
				return 409, []byte(`{"state":"reconciliation_required"}`)
			}
			return 0, nil
		case "status":
			if !bytes.Equal(data, saved.action("status")) {
				t.Fatal("queried different pair")
			}
			if fault == "status" {
				if len(calls) == 3 {
					return 0, nil
				}
				if len(calls) == 4 {
					post(ctx, data)
					return 0, nil
				}
			}
			return post(ctx, data)
		default:
			t.Fatalf("unexpected action %q", a.Action)
			return 0, nil
		}
	}
	got, err := c.Start(t.Context(), r)
	want := []string{"prepare", "grant", "status"}
	if fault == "status" {
		want = append(want, "status", "status")
	}
	if !slices.Equal(calls, want) || got.Polls != len(want)-2 || got.WouldResend != (fault == "request") {
		t.Fatalf("fault %s, calls=%v result=%+v err=%v", fault, calls, got, err)
	}
	if committed != nil && !bytes.Equal(committed, trialImage(t, b)) {
		t.Fatal("status mutated ledger")
	}
	switch fault {
	case "request":
		if err != nil || got.State != "prepared" || len(l.Entries()) != 0 {
			t.Fatalf("before delivery: %+v %v", got, err)
		}
	case "refusal":
		if !errors.Is(err, reservation.ErrReconcile) || got.State != "reconciliation_required" || len(l.Entries()) != 0 {
			t.Fatalf("consumed refusal: %+v %v", got, err)
		}
	default:
		if err != nil || got.State != "active" || !saved.matches(got.Entry) || len(l.Entries()) != 1 || l.Summary().TotalReservedMB != r.RAMMB {
			t.Fatalf("lost reply: %+v %v", got, err)
		}
	}
}

func trialImage(t *testing.T, b reservation.IssuerBinding) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(b.Directory, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checkClientReopen(t *testing.T) {
	for _, sent := range []bool{false, true} {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		want := "prepared"
		if sent {
			if code, _ := c.post(t.Context(), i.action("grant")); code != 201 {
				t.Fatal(code)
			}
			want = "active"
		}
		before := trialImage(t, b)
		reopened := trialClient(t, l, c.dir)
		calls := 0
		post := reopened.post
		reopened.post = func(ctx context.Context, data []byte) (int, []byte) {
			calls++
			if !bytes.Equal(data, i.action("status")) {
				t.Fatal("reopen tried a write or changed the pair")
			}
			return post(ctx, data)
		}
		got, err := reopened.Recover(t.Context(), i.Terms.ID, trustedTrial())
		if err != nil || got.State != want || got.WouldResend == sent || calls != 1 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatalf("reopen sent=%v: %+v %v calls=%d", sent, got, err, calls)
		}
		if _, err := reopened.Start(t.Context(), i.Terms); err == nil || calls != 1 {
			t.Fatal("re-prepared on restart")
		}
	}
}

func checkIssuerReopen(t *testing.T, sent bool) {
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, "")
	i, err := c.prepare(t.Context(), trialTerms())
	if err != nil {
		t.Fatal(err)
	}
	if sent {
		if code, _ := c.post(t.Context(), i.action("grant")); code != 201 {
			t.Fatal(code)
		}
	}
	before := trialImage(t, b)
	if err := l.CloseIssuer(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, l = replayIssuer(t, b)
	reopened := trialClient(t, l, c.dir)
	post := reopened.post
	code := 0
	reopened.post = func(ctx context.Context, data []byte) (int, []byte) {
		if !bytes.Equal(data, i.action("status")) {
			t.Fatal("wrong request on issuer restart")
		}
		result, body := post(ctx, data)
		code = result
		return result, body
	}
	got, err := reopened.Recover(t.Context(), i.Terms.ID, trustedTrial())
	if code != 200 || got.Polls != 1 || got.WouldResend || !bytes.Equal(before, trialImage(t, b)) {
		t.Fatalf("HTTP %d: %+v", code, got)
	}
	if sent {
		if err != nil || got.State != "active" || !i.matches(got.Entry) || len(l.Entries()) != 1 {
			t.Fatalf("committed: %+v %v", got, err)
		}
	} else if !errors.Is(err, reservation.ErrReconcile) || got.State != "reconciliation_required" || len(l.Entries()) != 0 {
		t.Fatalf("lost preparation: %+v %v", got, err)
	}
}

func checkWriterDeadline(t *testing.T) {
	checkClientDeadline(t)
	synctest.Test(t, func(t *testing.T) {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		before := trialImage(t, b)
		lock, err := os.OpenFile(filepath.Join(b.Directory, "ledger.json.lock"), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := persist.LockOpenedFileContext(t.Context(), lock); err != nil {
			t.Fatal(err)
		}
		// Enter takeLease 100 ms before expiry. Release the actual writer
		// after expiry but before its independent 500 ms lock timeout.
		time.Sleep(time.Until(i.Pair.Deadline) - 100*time.Millisecond)
		done := make(chan int, 1)
		go func() { code, _ := c.post(t.Context(), i.action("grant")); done <- code }()
		synctest.Wait()
		s, err := l.LeaseStatus(t.Context(), i.Pair.OperationID, i.Pair.LeaseID)
		if err != nil || s.State != "in_progress" {
			t.Fatalf("missing admission barrier: %+v %v", s, err)
		}
		time.Sleep(150 * time.Millisecond)
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if code := <-done; code != 409 {
			t.Fatalf("late grant HTTP %d", code)
		}
		got, err := c.Recover(t.Context(), i.Terms.ID, trustedTrial())
		if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || len(l.Entries()) != 0 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatalf("late admission: %+v %v", got, err)
		}
	})
}

func checkEvidence(t *testing.T) {
	checkLostQualification(t)
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	i, err := c.prepare(t.Context(), trialTerms())
	if err != nil {
		t.Fatal(err)
	}
	_, other := replayIssuer(t, replayStore(t))
	changed := trialClient(t, other, c.dir)
	changed.post = func(context.Context, []byte) (int, []byte) { t.Fatal("contacted a different issuer"); return 0, nil }
	if got, err := changed.Recover(t.Context(), i.Terms.ID, trustedTrial()); err == nil || got.WouldResend {
		t.Fatal("accepted changed store")
	}
	reopened := trialClient(t, l, c.dir)
	for _, e := range []RecoveryEvidence{{Authorized: true}, {ClockTrusted: true}} {
		got, err := reopened.Recover(t.Context(), i.Terms.ID, e)
		if err != nil || got.State != "prepared" || got.WouldResend {
			t.Fatalf("untrusted evidence: %+v %v", got, err)
		}
	}
	disk, err := reopened.load(i.Terms.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, now := range []time.Time{disk.Started.Add(-time.Millisecond), disk.Started.Add(admissionLimit - restartSkew), disk.Pair.Deadline} {
		w := disk.restartWindow(now, trustedTrial())
		if w.reason == "" || w.open() {
			t.Fatalf("unsafe restart time %v: %+v", now, w)
		}
	}
	if len(l.Entries()) != 0 || len(other.Entries()) != 0 {
		t.Fatal("unexpected admission")
	}
}

func checkBudgets(t *testing.T) {
	checkFailedIntent(t)
	checkShadowOwners(t)
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	i, err := c.prepare(t.Context(), trialTerms())
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		if !bytes.Equal(data, i.action("status")) {
			t.Fatal("poll budget caused a write")
		}
		calls++
		return 0, nil
	}
	got, err := c.Recover(t.Context(), i.Terms.ID, trustedTrial())
	if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || got.Reason != "poll_limit" || calls != 4 || len(l.Entries()) != 0 {
		t.Fatalf("poll budget: %+v %v calls=%d", got, err, calls)
	}
}

func checkShadowOwners(t *testing.T) {
	b := replayStore(t)
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := trialTerms()
	calls := 0
	post := c.post
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		calls++
		if calls == 2 {
			i, err := c.load(r.ID)
			if err != nil || !bytes.Equal(data, i.action("grant")) {
				t.Fatal("expected one initial grant")
			}
			cancel() // interrupt the client before automatic inquiry
			return 0, nil
		}
		return post(ctx, data)
	}
	if got, err := c.Start(ctx, r); !errors.Is(err, context.Canceled) || calls != 2 || got.WouldResend {
		t.Fatalf("lost initial request: %+v %v calls=%d", got, err, calls)
	}
	before := trialImage(t, b)
	i, err := c.load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	var polls atomic.Int32
	owner := func() *LocalLeaseClient {
		client := trialClient(t, l, c.dir)
		send := client.post
		client.post = func(ctx context.Context, data []byte) (int, []byte) {
			polls.Add(1)
			if !bytes.Equal(data, i.action("status")) {
				t.Error("shadow owner attempted mutation")
				return 0, nil
			}
			return send(ctx, data)
		}
		return client
	}
	start := make(chan struct{})
	results := make(chan LeaseObservation, 2)
	for range 2 {
		client := owner()
		go func() {
			<-start
			got, err := client.Recover(t.Context(), r.ID, trustedTrial())
			if err != nil || got.State != "prepared" {
				t.Errorf("owner: %+v %v", got, err)
			}
			results <- got
		}()
	}
	close(start)
	a, d := <-results, <-results
	if a.WouldResend == d.WouldResend {
		t.Fatalf("expected exactly one suggestion: %+v %+v", a, d)
	}
	got, err := owner().Recover(t.Context(), r.ID, trustedTrial())
	if err != nil || got.WouldResend || got.Reason != "suggestion_spent" || polls.Load() != 3 || !bytes.Equal(before, trialImage(t, b)) || len(l.Entries()) != 0 {
		t.Fatalf("reopened: %+v err=%v polls=%d", got, err, polls.Load())
	}
	for _, name := range []string{"suggestion.json", "stop.json"} {
		path := filepath.Join(c.path(r.ID), name)
		data, err := os.ReadFile(path)
		var rec shadowDecision
		if err != nil || !privatePath(path, false) || persist.DecodeStrictJSON(data, &rec) != nil || rec.WouldResend != (name == "suggestion.json") || rec.State != "prepared" || rec.Polls != 1 || rec.At.IsZero() {
			t.Fatalf("shadow record %s: %+v err=%v", name, rec, err)
		}
	}
}

// Delay preparation so the client limit precedes the server limit. A grant
// blocked on the writer must honor the earlier, monotonic client deadline.
func checkClientDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		r := trialTerms()
		start := time.Now()
		post := c.post
		calls := 0
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			calls++
			switch calls {
			case 1:
				time.Sleep(300 * time.Millisecond)
			case 2:
				lock, err := os.OpenFile(filepath.Join(b.Directory, "ledger.json.lock"), os.O_RDWR, 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := persist.LockOpenedFileContext(t.Context(), lock); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Until(start.Add(admissionLimit)) - 100*time.Millisecond)
				go func() {
					time.Sleep(200 * time.Millisecond)
					if err := lock.Close(); err != nil {
						t.Error(err)
					}
				}()
			}
			return post(ctx, data)
		}
		got, err := c.Start(t.Context(), r)
		if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || got.Polls != 1 || calls != 3 || len(l.Entries()) != 0 {
			t.Fatalf("after client limit: got=%+v err=%v calls=%d charges=%d", got, err, calls, len(l.Entries()))
		}
	})
}

func checkLostQualification(t *testing.T) {
	for _, part := range []string{"directory", "permissions", "ledger.json.issuer", "ledger.json.lock"} {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		if part == "directory" {
			if err := os.Rename(b.Directory, b.Directory+".retired"); err != nil {
				t.Fatal(err)
			}
			if _, err := reservation.ProvisionIssuerStore(b.Directory); err != nil {
				t.Fatal(err)
			}
		} else if part == "permissions" {
			if err := os.Chmod(b.Directory, 0750); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(filepath.Join(b.Directory, part), nil, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := c.Recover(t.Context(), i.Terms.ID, trustedTrial())
		_, statErr := os.Stat(filepath.Join(c.path(i.Terms.ID), "suggestion.json"))
		if err == nil || got.WouldResend || !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("lost %s: %+v err=%v suggestion stat=%v", part, got, err, statErr)
		}
	}
}
