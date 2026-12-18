package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/toasterbook88/axis/internal/reservation"
)

// Only the child owns the issuer and pilot. Reopen both from the parent
// without running any of the child's cleanup or close handlers.
func TestGrantPilotCrash(t *testing.T) {
	if point := os.Getenv("GRANT_PILOT_CRASH"); point != "" {
		var b reservation.IssuerBinding
		if err := json.Unmarshal([]byte(os.Getenv("GRANT_PILOT_BINDING")), &b); err != nil {
			t.Fatal(err)
		}
		_, l := replayIssuer(t, b)
		crashPilot(t, trialClient(t, l, os.Getenv("GRANT_PILOT_JOURNAL")), point)
		t.Fatal("did not reach crash point")
	}
	for _, point := range []string{"prepared", "spent", "committed"} {
		t.Run(point, func(t *testing.T) {
			b := replayStore(t)
			journal := filepath.Join(t.TempDir(), "journal")
			if err := os.Mkdir(journal, 0700); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(b)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestGrantPilotCrash$")
			cmd.Env = append(os.Environ(), "GRANT_PILOT_CRASH="+point, "GRANT_PILOT_BINDING="+string(raw), "GRANT_PILOT_JOURNAL="+journal)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || !bytes.Contains(out, []byte("kill at "+point)) {
				t.Fatalf("unexpected child exit %v %s", err, out)
			}
			image := trialImage(t, b)
			_, l := replayIssuer(t, b)
			c := trialClient(t, l, journal)
			i, err := c.load(trialTerms().ID)
			if err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(c.path(i.Terms.ID), "retry")
			if point == "prepared" {
				if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("early spend")
				}
			} else {
				proof, err := os.ReadFile(filepath.Join(dir, "spend.sha256"))
				data, marshalErr := json.Marshal(i)
				want := sha256.Sum256(data)
				if err != nil || marshalErr != nil || !bytes.Equal(proof, want[:]) {
					t.Fatal("missing or incorrect durable spend")
				}
			}
			post := c.post
			calls := 0
			c.post = func(ctx context.Context, data []byte) (int, []byte) {
				calls++
				if !bytes.Equal(data, i.action("status")) {
					t.Fatal("mutation on restart")
				}
				return post(ctx, data)
			}
			got, err := c.Recover(t.Context(), i.Terms.ID, trustedTrial())
			if point == "committed" {
				if err != nil || got.State != "active" || !i.matches(got.Entry) || len(l.Entries()) != 1 || l.Summary().TotalReservedMB != i.Terms.RAMMB {
					t.Fatalf("wrong recovered charge or expiry: %+v %v", got, err)
				}
			} else if !errors.Is(err, reservation.ErrReconcile) || got.State != "reconciliation_required" || len(l.Entries()) != 0 {
				t.Fatalf("unexpected recovery: %+v %v", got, err)
			}
			if _, err := c.Start(t.Context(), i.Terms); err == nil || got.WouldResend || calls != 1 || !bytes.Equal(image, trialImage(t, b)) {
				t.Fatal("restart changed the ledger or reused the claim")
			}
			t.Logf("SIGKILL at %s, one status, zero restart grants, state=%s", point, got.State)
		})
	}
}

func crashPilot(t *testing.T, c *LocalLeaseClient, point string) {
	kill := func(at string) {
		if point == at {
			fmt.Println("kill at " + at)
			if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			t.Fatal("survived")
		}
	}
	post := c.post
	var i leaseIntent
	var calls, grants int
	c.post = func(ctx context.Context, data []byte) (int, []byte) {
		calls++
		if calls == 1 {
			var a leaseAction
			if json.Unmarshal(data, &a) != nil || a.Action != "prepare" {
				t.Fatal("expected prepare")
			}
			return post(ctx, data)
		}
		if calls != 2 || grants != 1 || !bytes.Equal(data, i.action("status")) {
			t.Fatal("unexpected status sequence")
		}
		code, body := post(ctx, data)
		if got, err := i.classify(code, body); err != nil || got.State != "prepared" {
			t.Fatal("missing preparation")
		}
		kill("prepared")
		return code, body
	}
	c.write = func(path string, data []byte) error {
		if err := writeDurable(path, data); err != nil {
			return err
		}
		if filepath.Base(path) == "spend.sha256" {
			if calls != 2 || grants != 1 {
				t.Fatal("unexpected spend sequence")
			}
			kill("spent")
		}
		return nil
	}
	p := grantPilot{optIn: true, enabled: func() bool { return true }}
	p.send = func(ctx context.Context, data []byte) (int, []byte, error) {
		grants++
		if grants == 1 {
			var err error
			i, err = c.load(trialTerms().ID)
			if err != nil || calls != 1 || !bytes.Equal(data, i.action("grant")) {
				t.Fatal("unexpected original grant")
			}
			return 0, nil, errGrantLost
		}
		if grants != 2 || calls != 2 || !bytes.Equal(data, i.action("grant")) {
			t.Fatal("unexpected second grant")
		}
		code, body := post(ctx, data)
		if code != 201 {
			t.Fatalf("second grant HTTP %d", code)
		}
		kill("committed")
		return code, body, nil
	}
	c.start(t.Context(), trialTerms(), p)
}
