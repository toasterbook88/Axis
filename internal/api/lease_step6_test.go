package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestStep6GrantOutcome(t *testing.T) {
	for _, code := range []int{0, 400, 401, 403, 409, 500, 201} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			if code == 0 {
				// Pair the bare-zero negative below with an enabled, typed loss.
				checkPilotDelivery(t, "success")
			}
			_, l := replayIssuer(t, replayStore(t))
			c := trialClient(t, l, "")
			post := c.post
			calls := 0
			c.post = func(ctx context.Context, b []byte) (int, []byte) {
				calls++
				var a leaseAction
				if err := json.Unmarshal(b, &a); err != nil {
					t.Fatal(err)
				}
				if calls > 3 || a.Action != []string{"prepare", "grant", "status"}[calls-1] {
					t.Fatalf("unexpected request %s #%d", a.Action, calls)
				}
				if calls == 2 {
					// Synthetic grant-only failure before delivery. Status remains real.
					switch code {
					case 0:
						return 0, nil
					case 409:
						return code, []byte("{\"state\":\"reconciliation_required\"}")
					default:
						return code, []byte("{}")
					}
				}
				return post(ctx, b)
			}
			got, err := c.start(t.Context(), trialTerms(), grantPilot{
				optIn: true, enabled: func() bool { return true },
				send: func(ctx context.Context, b []byte) (int, []byte, error) {
					code, body := c.post(ctx, b)
					return code, body, nil
				},
			})
			if _, e := os.Stat(filepath.Join(c.path(trialTerms().ID), "retry")); !errors.Is(e, os.ErrNotExist) {
				t.Fatal("spent without typed loss")
			}
			t.Logf("injected grant HTTP %d (0=untyped), real status=%s, shadow=%v reason=%s err=%v calls=%d entries=%d", code, got.State, got.WouldResend, got.Reason, err, calls, len(l.Entries()))
			if err != nil || got.State != "prepared" || got.WouldResend || calls != 3 || len(l.Entries()) != 0 {
				t.Fatal("unanticipated observation")
			}
		})
	}
}

type beforeSendContext struct {
	context.Context
	beforeErr func()
}

func (ctx beforeSendContext) Err() error {
	ctx.beforeErr()
	return ctx.Context.Err()
}
func TestStep6RecoverBeforeOriginal(t *testing.T) {
	_, l := replayIssuer(t, replayStore(t))
	c := trialClient(t, l, "")
	other := trialClient(t, l, c.dir)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := trialTerms()
	// Just after ready publication but before Start can offer the grant.
	var seen bool
	barrier := beforeSendContext{ctx, func() {
		if _, e := os.Stat(filepath.Join(c.path(r.ID), "ready")); e == nil && !seen {
			got, err := other.Recover(t.Context(), r.ID, trustedTrial())
			t.Logf("other client before original: state=%s shadow=%v err=%v", got.State, got.WouldResend, err)
			if err != nil || got.State != "prepared" || !got.WouldResend {
				t.Fatalf("unexpected observation: %+v %v", got, err)
			}
			seen = true
			cancel()
		}
	}}
	post := c.post
	calls := 0
	c.post = func(ctx context.Context, b []byte) (int, []byte) { calls++; return post(ctx, b) }
	_, err := c.Start(barrier, r)
	if !seen || !errors.Is(err, context.Canceled) || calls != 1 || len(l.Entries()) != 0 {
		t.Fatalf("seen=%v calls=%d err=%v", seen, calls, err)
	}
	t.Log("Start canceled after prepare, no grant attempted and no charge")
}

func TestStep6ShadowSuppressed(t *testing.T) {
	for _, fault := range []string{"cancel", "failure-after-sync"} {
		t.Run(fault, func(t *testing.T) {
			_, l := replayIssuer(t, replayStore(t))
			c := trialClient(t, l, "")
			i, err := c.prepare(t.Context(), trialTerms())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c.write = func(path string, b []byte) error {
				if err := writeDurable(path, b); err != nil {
					return err
				}
				if filepath.Base(path) == "suggestion.json" {
					if fault == "cancel" {
						cancel()
					} else {
						return errors.New("synthetic failure after sync")
					}
				}
				return nil
			}
			got, err := c.Recover(ctx, i.Terms.ID, trustedTrial())
			if err == nil || got.WouldResend {
				t.Fatal("expected suppression")
			}
			read := func(name string) (d shadowDecision) {
				b, e := os.ReadFile(filepath.Join(c.path(i.Terms.ID), name+".json"))
				if e != nil || json.Unmarshal(b, &d) != nil {
					t.Fatalf("reading %s: %v", name, e)
				}
				return d
			}
			positive := read("suggestion")
			if !positive.WouldResend {
				t.Fatal("expected a visible positive suggestion")
			}
			if fault == "cancel" {
				stop := read("stop")
				if stop.WouldResend || stop.Reason != "canceled" || !errors.Is(err, context.Canceled) {
					t.Fatal("wrong stop record")
				}
			} else if _, e := os.Stat(filepath.Join(c.path(i.Terms.ID), "stop.json")); !errors.Is(e, os.ErrNotExist) || got.Reason != "shadow_write_failed" {
				t.Fatal("expected lone suggestion")
			}
			again, e := trialClient(t, l, c.dir).Recover(t.Context(), i.Terms.ID, trustedTrial())
			t.Logf("persisted=%v returned=%v reason=%s reopened=%s", positive.WouldResend, got.WouldResend, got.Reason, again.Reason)
			if e != nil || again.WouldResend || again.Reason != "suggestion_spent" || len(l.Entries()) != 0 {
				t.Fatalf("reopen: %+v %v", again, e)
			}
		})
	}
}

func TestStep6ForcedIssuerOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := replayStore(t)
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, "")
		events := countTrialGrants(t)
		i, original := queuedGrant(t, c)
		before := trialImage(t, b)
		lock, err := os.OpenFile(filepath.Join(b.Directory, "ledger.json.lock"), os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := persist.LockOpenedFileContext(t.Context(), lock); err != nil {
			t.Fatal(err)
		}
		done := make(chan int, 1)
		go func() { code, _ := c.post(t.Context(), original); done <- code }()
		synctest.Wait()
		s, err := l.LeaseStatus(t.Context(), i.Pair.OperationID, i.Pair.LeaseID)
		if err != nil || s.State != "in_progress" {
			t.Fatalf("missing barrier: %+v %v", s, err)
		}
		// This explicit, unconditional test injection can only reach the issuer
		// while the original owns the pending pair but cannot commit.
		code, body := c.post(t.Context(), i.action("grant"))
		var reply struct{ State string }
		if code != 409 || json.Unmarshal(body, &reply) != nil || reply.State != "reconciliation_required" {
			t.Fatalf("overlap: %d %s", code, body)
		}
		if !errors.Is(l.CancelLease(i.Pair.OperationID, i.Pair.LeaseID), reservation.ErrReconcile) {
			t.Fatal("cancel consumed busy pair")
		}
		select {
		case <-done:
			t.Fatal("original finished early")
		default:
		}
		if events.Load() != 0 || !bytes.Equal(before, trialImage(t, b)) {
			t.Fatal("charged while blocked")
		}
		if err := lock.Close(); err != nil {
			t.Fatal(err)
		}
		if code := <-done; code != 201 {
			t.Fatalf("original: %d", code)
		}
		entries := l.Entries()
		if len(entries) != 1 || !i.matches(&entries[0]) || l.Summary().TotalReservedMB != i.Terms.RAMMB || events.Load() != 1 {
			t.Fatal("charge/event mismatch")
		}
		image := trialImage(t, b)
		if err := l.CloseIssuer(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, reopened := replayIssuer(t, b)
		disk := reopened.Entries()
		if len(disk) != 1 || !i.matches(&disk[0]) || !disk[0].ExpiresAt.Equal(entries[0].ExpiresAt) || !bytes.Equal(image, trialImage(t, b)) || events.Load() != 1 {
			t.Fatal("reopen changed commitment")
		}
		t.Logf("while in_progress duplicate=%d %s; original=201; events=1 charge=%d MB; expiry and durable image unchanged on restart", code, reply.State, i.Terms.RAMMB)
	})
}

// Kill only this probe's isolated subprocess. The handler and issuer share
// its lifetime, so a restart loses the uncommitted preparation too.
func TestStep6CrashAfterSuggestion(t *testing.T) {
	if journal := os.Getenv("STEP6_CHILD_JOURNAL"); journal != "" {
		var b reservation.IssuerBinding
		if err := json.Unmarshal([]byte(os.Getenv("STEP6_CHILD_BINDING")), &b); err != nil {
			t.Fatal(err)
		}
		_, l := replayIssuer(t, b)
		c := trialClient(t, l, journal)
		post, verify := c.post, c.verify
		n, checks := 0, 0
		c.verify = func(ctx context.Context, issuer string, p reservation.LeasePreparation) error {
			checks++
			return verify(ctx, issuer, p)
		}
		c.post = func(ctx context.Context, data []byte) (int, []byte) {
			n++
			if n == 2 {
				i, err := c.load(trialTerms().ID)
				if err != nil || !bytes.Equal(data, i.action("grant")) {
					t.Fatal("missing original")
				}
				return 0, nil
			}
			return post(ctx, data)
		}
		c.write = func(path string, data []byte) error {
			if err := writeDurable(path, data); err != nil {
				return err
			}
			if filepath.Base(path) == "suggestion.json" {
				if n != 3 || checks != 1 {
					t.Fatalf("wrong kill point %d %d", n, checks)
				}
				fmt.Println("synced after first verify and before final verify")
				if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				t.Fatal("survived")
			}
			return nil
		}
		c.Start(t.Context(), trialTerms())
		t.Fatal("unreached kill point")
	}
	b := replayStore(t)
	journal := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(journal, 0700); err != nil {
		t.Fatal(err)
	}
	binding, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStep6CrashAfterSuggestion$")
	cmd.Env = append(os.Environ(), "STEP6_CHILD_JOURNAL="+journal, "STEP6_CHILD_BINDING="+string(binding))
	output, err := cmd.CombinedOutput()
	var ex *exec.ExitError
	if !errors.As(err, &ex) || ex.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || !bytes.Contains(output, []byte("synced after first verify and before final verify")) {
		t.Fatalf("exit %v %s", err, output)
	}
	_, l := replayIssuer(t, b)
	c := trialClient(t, l, journal)
	i, err := c.load(trialTerms().ID)
	if err != nil {
		t.Fatal(err)
	}
	dir := c.path(i.Terms.ID)
	var d shadowDecision
	raw, err := os.ReadFile(filepath.Join(dir, "suggestion.json"))
	if err != nil || json.Unmarshal(raw, &d) != nil || !d.WouldResend {
		t.Fatal("missing positive record")
	}
	if _, err := os.Stat(filepath.Join(dir, "stop.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected stop")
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
	if !errors.Is(err, reservation.ErrReconcile) || got.State != "reconciliation_required" || got.WouldResend || calls != 1 || len(l.Entries()) != 0 {
		t.Fatalf("bad recovery %+v %v", got, err)
	}
	if _, err := c.Start(t.Context(), i.Terms); err == nil || calls != 1 {
		t.Fatal("reused claim")
	}
	t.Log("confirmed child SIGKILL after sync, lone positive before final verification, reopened with reconciliation_required, one status, zero grants and zero charges")
}
