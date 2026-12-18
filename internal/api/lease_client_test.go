package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func trialTerms() LeaseTerms {
	return LeaseTerms{V2ReservationRequest: V2ReservationRequest{
		ID: "client-ref", Node: "one", RAMMB: 128, Description: "trial",
	}, TTLSeconds: 60}
}

func trialClient(t *testing.T, l *reservation.Ledger, dir string) *LocalLeaseClient {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	c, err := NewLocalLeaseClient(l, dir)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLeaseIntentBeforeGrant(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	r := trialTerms()
	post := c.post
	calls := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		calls++
		if calls == 2 {
			i, err := trialClient(t, l, c.dir).load(r.ID)
			if err != nil || i.Terms != r || !bytes.Equal(i.action("grant"), data) {
				t.Fatalf("intent missing before grant: %+v %v", i, err)
			}
		}
		return post(ctx, data)
	}
	got, err := c.Start(t.Context(), r)
	if err != nil || got.State != "active" || calls != 2 {
		t.Fatalf("initial result: %+v calls=%d err=%v", got, calls, err)
	}
	r.RAMMB++
	if _, err := c.Start(t.Context(), r); !errors.Is(err, reservation.ErrReconcile) || calls != 2 {
		t.Fatal("reclaimed a used reference")
	}
	name := filepath.Join(c.path(r.ID), "intent.json")
	if err := os.WriteFile(name, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.load(r.ID); err == nil {
		t.Fatal("accepted a torn receipt")
	}
}

func checkFailedIntent(t *testing.T) {
	t.Helper()
	for _, stage := range []string{"before-file", "after-rename", "checksum", "checksum-rename", "write-error"} {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		r := trialTerms()
		calls := 0
		post := c.post
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			calls++
			if calls > 1 {
				t.Fatalf("%s: request after failed write", stage)
			}
			return post(ctx, data)
		}
		fail := errors.New("injected persistence failure")
		c.write = func(path string, data []byte) error {
			if stage == "before-file" || (stage == "checksum" && filepath.Ext(path) == ".sha256") {
				return fail
			}
			if stage == "write-error" {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeDurable(path, data); err != nil {
				return err
			}
			if stage == "after-rename" || (stage == "checksum-rename" && filepath.Ext(path) == ".sha256") {
				return fail
			}
			return nil
		}
		if _, err := c.Start(t.Context(), r); err == nil || calls != 1 {
			t.Fatalf("%s: err=%v calls=%d", stage, err, calls)
		}
		reopened := trialClient(t, l, c.dir)
		if _, err := reopened.load(r.ID); err == nil {
			t.Fatalf("%s: trusted incomplete receipt", stage)
		}
		if got, err := reopened.Recover(t.Context(), r.ID, trustedTrial()); err == nil || got.WouldResend || got.Polls != 0 {
			t.Fatalf("%s: recovered incomplete intent %+v", stage, got)
		}
		if _, err := reopened.Start(t.Context(), r); err == nil || len(l.Entries()) != 0 {
			t.Fatalf("%s: new charge", stage)
		}
	}
}

func TestLeaseIntentFailures(t *testing.T) { checkFailedIntent(t) }

func TestLeaseRecoveryStatus(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	r := trialTerms()
	post := c.post
	calls := 0
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		calls++
		code, body := post(ctx, data)
		if calls == 2 {
			if code != 201 {
				t.Fatalf("grant=%d", code)
			}
			return 409, []byte(`{"state":"reconciliation_required"}`)
		}
		return code, body
	}
	got, err := c.Start(t.Context(), r)
	if err != nil || got.State != "active" || calls != 3 {
		t.Fatalf("grant conflict: %+v %v calls=%d", got, err, calls)
	}
	i, err := c.load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		code int
		body string
	}{
		{200, `{"state":"reconciliation_required"}`},
		{409, `{"state":"reconciliation_required"}`},
		{409, `{"state":"prepared"}`},
		{200, `{"state":"active"}`},
		{200, `{"state":"active","entry":{"id":"other"}}`},
		{200, `{"state":"prepared","entry":{}}`},
		{200, `{"state":"prepared","state":"prepared"}`},
		{200, `{"state":"prepared","extra":true}`},
		{200, `{"state":"unexpected"}`},
		{200, `{`},
		{401, `{}`},
	} {
		reopened := trialClient(t, l, c.dir)
		n := 0
		reopened.post = func(ctx context.Context, data []byte) (int, []byte) {
			n++
			if !bytes.Equal(data, i.action("status")) {
				t.Fatal("wrong action or pair")
			}
			return bad.code, []byte(bad.body)
		}
		if got, err := reopened.Recover(t.Context(), r.ID, RecoveryEvidence{}); err == nil || got.State != "reconciliation_required" || n != 1 {
			t.Fatalf("accepted %+v: %+v %v, calls=%d", bad, got, err, n)
		}
	}
}

func TestLeaseRecoveryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"lost", "busy", "regression", "timeout", "canceled"} {
			ctx, cancel := context.WithCancel(t.Context())
			var times []time.Time
			c.post = func(ctx context.Context, data []byte) (int, []byte) {
				times = append(times, time.Now())
				if !bytes.Equal(i.action("status"), data) {
					t.Fatal("mutation while polling")
				}
				switch mode {
				case "lost":
					return 0, nil
				case "regression":
					if len(times) > 1 {
						return 200, []byte(`{"state":"prepared"}`)
					}
				case "timeout":
					<-ctx.Done()
					return 0, nil
				case "canceled":
					cancel()
				}
				return 200, []byte(`{"state":"in_progress"}`)
			}
			got, err := c.Recover(ctx, i.Terms.ID, RecoveryEvidence{Authorized: true, ClockTrusted: true})
			cancel()
			if mode == "timeout" || mode == "canceled" {
				data, readErr := os.ReadFile(filepath.Join(c.path(i.Terms.ID), "stop.json"))
				var rec shadowDecision
				if readErr != nil || persist.DecodeStrictJSON(data, &rec) != nil || rec.Reason != mode || rec.WouldResend {
					t.Errorf("missing %s stop: %+v %v", mode, rec, readErr)
				}
			}
			want := map[string]int{"lost": 4, "busy": 4, "regression": 2, "timeout": 1, "canceled": 1}[mode]
			if err == nil || got.WouldResend || len(times) != want || got.Polls != want {
				t.Fatalf("%s: %+v %v %v", mode, got, err, times)
			}
			for n := 1; n < len(times); n++ {
				delta := times[n].Sub(times[n-1])
				base := 10 * time.Millisecond << (n - 1)
				if delta < base || delta >= base+base/2 {
					t.Fatalf("delay %v, want [%v,%v)", delta, base, base+base/2)
				}
			}
		}
	})
}

func TestLeaseRecoveryFutureReply(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	r := trialTerms()
	post := c.post
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		code, body := post(ctx, data)
		if code == 201 {
			var e reservation.Entry
			if err := json.Unmarshal(body, &e); err != nil {
				t.Fatal(err)
			}
			e.CreatedAt = e.CreatedAt.Add(time.Minute)
			e.LastHeartbeat = e.CreatedAt
			e.ExpiresAt = e.CreatedAt.Add(time.Minute)
			body, _ = json.Marshal(e)
		}
		return code, body
	}
	got, err := c.Start(t.Context(), r)
	if err != nil || got.Polls != 1 || got.Entry == nil || got.Entry.LastHeartbeat.After(time.Now()) || got.WouldResend {
		t.Fatalf("trusted future grant reply: %+v %v", got, err)
	}
}

func TestLeaseRecoveryDamagedIntent(t *testing.T) {
	for _, at := range []string{"grant", "status", "record"} {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		r := trialTerms()
		damage := func() {
			if err := os.WriteFile(filepath.Join(c.path(r.ID), "intent.json"), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		post := c.post
		calls := 0
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			calls++
			if calls == 2 {
				if at == "grant" {
					damage()
				}
				return 0, nil
			}
			code, body := post(ctx, data)
			if calls == 3 && at == "status" {
				damage()
			}
			return code, body
		}
		c.write = func(path string, data []byte) error {
			if at == "record" && filepath.Base(path) == "suggestion.json" {
				damage()
			}
			return writeDurable(path, data)
		}
		got, err := c.Start(t.Context(), r)
		_, statErr := os.Stat(filepath.Join(c.path(r.ID), "suggestion.json"))
		if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || (at != "record" && !errors.Is(statErr, os.ErrNotExist)) || calls != 3 || len(l.Entries()) != 0 {
			t.Fatalf("%s: %+v %v calls=%d", at, got, err, calls)
		}
	}
}

func TestLeaseRecoveryDelayedStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		r := trialTerms()
		r.TTLSeconds = 1
		if _, err := c.Start(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		time.Sleep(900 * time.Millisecond)
		post := c.post
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			code, body := post(ctx, data)
			time.Sleep(200 * time.Millisecond)
			return code, body
		}
		got, err := c.Recover(t.Context(), r.ID, trustedTrial())
		data, readErr := os.ReadFile(filepath.Join(c.path(r.ID), "stop.json"))
		var rec shadowDecision
		if err != nil || readErr != nil || persist.DecodeStrictJSON(data, &rec) != nil || rec.State != "expired" || got.State != "expired" || got.WouldResend || got.Polls != 1 {
			t.Fatalf("delayed status: %+v record=%+v %v %v", got, rec, err, readErr)
		}
	})
}

func TestLeaseRecoveryUnsettledPreparation(t *testing.T) {
	for _, fault := range []string{"ledger.json", "ledger.json.releasing", "canceled"} {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		post := c.post
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			code, body := post(ctx, data)
			if fault == "canceled" {
				if err := l.CancelLease(i.Pair.OperationID, i.Pair.LeaseID); err != nil {
					t.Fatal(err)
				}
			} else {
				image := trialImage(t, b)
				if fault == "ledger.json" {
					image = []byte("broken")
				}
				if err := os.WriteFile(filepath.Join(b.Directory, fault), image, 0600); err != nil {
					t.Fatal(err)
				}
			}
			return code, body
		}
		got, err := c.Recover(t.Context(), i.Terms.ID, trustedTrial())
		_, statErr := os.Stat(filepath.Join(c.path(i.Terms.ID), "suggestion.json"))
		if !errors.Is(err, reservation.ErrReconcile) || got.WouldResend || !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s after status: %+v err=%v", fault, got, err)
		}
		if fault == "ledger.json.releasing" {
			if _, err := os.Stat(filepath.Join(b.Directory, fault)); err != nil {
				t.Error("settled release during status")
			}
		}
	}
}

func TestLeaseRecoveryFinalVerification(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	i, err := c.prepare(t.Context(), trialTerms())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	c.verify = func(ctx context.Context, id string, p reservation.LeasePreparation) error {
		calls++
		err := l.VerifyPreparation(ctx, id, p)
		if calls == 2 {
			cancel()
		}
		return err
	}
	got, err := c.Recover(ctx, i.Terms.ID, trustedTrial())
	if calls != 2 || got.WouldResend || !errors.Is(err, context.Canceled) {
		t.Fatalf("final verification calls=%d: %+v %v", calls, got, err)
	}
	data, readErr := os.ReadFile(filepath.Join(c.path(i.Terms.ID), "stop.json"))
	var rec shadowDecision
	if readErr != nil || persist.DecodeStrictJSON(data, &rec) != nil || rec.Reason != "canceled" || rec.WouldResend {
		t.Fatalf("final cancellation: %+v %v", rec, readErr)
	}
	got, err = trialClient(t, l, c.dir).Recover(t.Context(), i.Terms.ID, trustedTrial())
	if err != nil || got.WouldResend || got.Reason != "suggestion_spent" {
		t.Fatalf("slot not spent: %+v %v", got, err)
	}
}

func TestLeaseRecoveryDelayedSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		r := trialTerms()
		r.TTLSeconds = 1
		post := c.post
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			code, body := post(ctx, data)
			if code == 201 {
				time.Sleep(time.Second)
			}
			return code, body
		}
		got, err := c.Start(t.Context(), r)
		if err != nil || got.WouldResend || got.State != "expired" || got.Polls != 1 || len(l.Entries()) != 1 {
			t.Fatalf("delayed grant: %+v %v", got, err)
		}
	})
}

func TestLeaseRecoveryInterruptedShadow(t *testing.T) {
	for _, fault := range []string{"sync", "cancel"} {
		_, l := replayIssuer(t, replayStore(t))
		c := trialClient(t, l, "")
		i, err := c.prepare(t.Context(), trialTerms())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		c.write = func(path string, data []byte) error {
			if err := writeDurable(path, data); err != nil {
				return err
			}
			if fault == "sync" {
				return errors.New("uncertain directory sync")
			}
			cancel()
			return nil
		}
		got, err := c.Recover(ctx, i.Terms.ID, trustedTrial())
		cancel()
		if err == nil || got.WouldResend {
			t.Fatalf("%s: %+v %v", fault, got, err)
		}
		got, err = trialClient(t, l, c.dir).Recover(t.Context(), i.Terms.ID, trustedTrial())
		if err != nil || got.WouldResend || got.Reason != "suggestion_spent" || len(l.Entries()) != 0 {
			t.Fatalf("reopen after %s: %+v %v", fault, got, err)
		}
	}
}

func TestLeaseRecoveryInactive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, state := range []string{"expired", "stale", "reconciliation_required"} {
			b := replayStore(t)
			_, l := replayIssuer(t, b)
			c := trialClient(t, l, "")
			r := trialTerms()
			if state == "stale" {
				r.TTLSeconds = 0
			}
			first, err := c.Start(t.Context(), r)
			if err != nil {
				t.Fatal(err)
			}
			image := trialImage(t, b)
			if state == "reconciliation_required" {
				if err := os.WriteFile(filepath.Join(b.Directory, "ledger.json.releasing"), image, 0600); err != nil {
					t.Fatal(err)
				}
			} else {
				time.Sleep(3 * time.Minute)
			}
			got, err := c.Recover(t.Context(), r.ID, trustedTrial())
			if got.WouldResend || got.State != state || got.Polls != 1 || !bytes.Equal(image, trialImage(t, b)) {
				t.Fatalf("%s: %+v %v", state, got, err)
			}
			if state == "reconciliation_required" {
				if !errors.Is(err, reservation.ErrReconcile) || got.Entry != nil {
					t.Fatal("unsettled release")
				}
			} else if err != nil || got.Entry == nil || got.Entry.ID != first.Entry.ID || !got.Entry.ExpiresAt.Equal(first.Entry.ExpiresAt) {
				t.Fatal("lost or extended inactive charge")
			}
		}
	})
}
