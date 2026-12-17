package api

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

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
	for _, stage := range []string{"before-file", "after-rename", "checksum", "write-error"} {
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
			if stage == "after-rename" {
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
		if _, err := reopened.Start(t.Context(), r); err == nil || len(l.Entries()) != 0 {
			t.Fatalf("%s: new charge", stage)
		}
	}
}

func TestLeaseIntentFailures(t *testing.T) { checkFailedIntent(t) }
