package reservation

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

func issuerFixture(t *testing.T) IssuerBinding {
	t.Helper()
	b, err := ProvisionIssuerStore(filepath.Join(t.TempDir(), "trial"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ProvisionIssuerStore(b.Directory); err == nil {
		t.Fatal("reprovisioned existing store")
	}
	return b
}

func ownIssuer(t *testing.T, b IssuerBinding) *Ledger {
	t.Helper()
	l, err := OpenIssuer(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.CloseIssuer(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return l
}

func refuseContender(t *testing.T, b IssuerBinding) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	other, err := OpenIssuer(ctx, b)
	if err == nil {
		_ = other.CloseIssuer(t.Context())
		t.Fatal("concurrent owner acquired ledger")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected ownership lock contention, got %v", err)
	}
}

func observeIssuer(l *Ledger) {
	l.SetNodeLimits([]models.NodeFacts{{Name: "alpha", Identity: models.NewNodeIdentity("one", "fixture"), ReservationTargetID: "one", Status: models.StatusComplete, CollectedAt: l.now(), Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}})
}

func TestIssuerRequiresObservationSinceTakeover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := issuerFixture(t)
		first := ownIssuer(t, b)
		row := models.NodeFacts{Name: "alpha", Status: models.StatusComplete, CollectedAt: time.Now(),
			Identity: models.NewNodeIdentity("one", "fixture"), ReservationTargetID: "one",
			Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}
		first.SetNodeLimits([]models.NodeFacts{row})
		if err := first.CloseIssuer(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		next := ownIssuer(t, b)
		next.SetNodeLimits([]models.NodeFacts{row})
		req := Entry{ID: "next", Node: "alpha", RAMMB: 1000}
		if _, err := next.Reserve(req); err == nil {
			t.Fatal("replayed predecessor observation reopened admission")
		}
		observeIssuer(next)
		if _, err := next.Reserve(req); err != nil {
			t.Fatal(err)
		}
	})
}

func TestIssuerReleaseFailureDuringDrain(t *testing.T) {
	for _, failRecovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recoverySyncFailure=%t", failRecovery), func(t *testing.T) {
			b := issuerFixture(t)
			l := ownIssuer(t, b)
			observeIssuer(l)
			if _, err := l.Reserve(Entry{ID: "prior", Node: "alpha", RAMMB: 6000}); err != nil {
				t.Fatal(err)
			}
			syncDir := syncIssuerDirectory
			defer func() { syncIssuerDirectory = syncDir }()
			calls := 0
			failure := errors.New("final release sync failed")
			syncIssuerDirectory = func(root *os.Root) error {
				calls++
				if calls == 3 {
					l.SealIssuer()
					return failure
				}
				if calls > 3 && failRecovery {
					return errors.New("recovery sync failed")
				}
				return syncDir(root)
			}
			if err := l.Release("prior"); !errors.Is(err, failure) {
				t.Fatalf("unconfirmed release returned %v", err)
			}
			syncIssuerDirectory = syncDir
			if err := l.CloseIssuer(t.Context()); err != nil {
				t.Fatal(err)
			}
			if failRecovery {
				if next, err := OpenIssuer(t.Context(), b); err == nil {
					_ = next.CloseIssuer(t.Context())
					t.Fatal("unconfirmed recovery allowed automatic takeover")
				}
				return
			}
			next := ownIssuer(t, b)
			observeIssuer(next)
			if next.Summary().TotalReservedMB != 6000 {
				t.Fatal("shutdown discarded the unconfirmed charge")
			}
			if _, err := next.Reserve(Entry{ID: "other", Node: "alpha", RAMMB: 6000}); err == nil {
				t.Fatal("successor double granted the same capacity")
			}
		})
	}
}

func TestIssuerUnconfirmedReleaseStaysCharged(t *testing.T) {
	for phase, name := range []string{"prepare", "replace", "cleanup"} {
		for _, reopen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/restart=%t", name, reopen), func(t *testing.T) {
				b := issuerFixture(t)
				l := ownIssuer(t, b)
				observeIssuer(l)
				req := Entry{ID: "prior", Node: "alpha", RAMMB: 6000}
				if _, err := l.Reserve(req); err != nil {
					t.Fatal(err)
				}
				syncDir := syncIssuerDirectory
				defer func() { syncIssuerDirectory = syncDir }()
				calls := 0
				failure := errors.New("directory sync failure")
				syncIssuerDirectory = func(root *os.Root) error {
					if l.Summary().TotalReservedMB != 6000 {
						t.Fatal("charge disappeared before commit")
					}
					calls++
					if calls == phase+1 {
						return failure
					}
					return syncDir(root)
				}
				if err := l.Release("prior"); !errors.Is(err, failure) {
					t.Fatalf("release returned %v", err)
				}
				syncIssuerDirectory = syncDir
				if reopen {
					if err := l.CloseIssuer(t.Context()); err != nil {
						t.Fatal(err)
					}
					l = ownIssuer(t, b)
					observeIssuer(l)
				}
				if err := l.Load(); err != nil || l.Summary().TotalReservedMB != 6000 {
					t.Fatalf("lost unconfirmed charge: %+v, %v", l.Summary(), err)
				}
				req.ID = "next"
				if _, err := l.Reserve(req); err == nil {
					t.Fatal("granted the same capacity twice")
				}
				if err := l.Release("prior"); err != nil {
					t.Fatal(err)
				}
				if _, err := l.Reserve(req); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// The child exits after durable replacement, before returning the grant.
// Pass qualification from the parent instead of re-learning current pins.
func TestIssuerCrashAndTakeover(t *testing.T) {
	if raw := os.Getenv("AXIS_TEST_ISSUER_CHILD"); raw != "" {
		var b IssuerBinding
		if err := json.Unmarshal([]byte(raw), &b); err != nil {
			t.Fatal(err)
		}
		l, err := OpenIssuer(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		observeIssuer(l)
		syncDir := syncIssuerDirectory
		syncIssuerDirectory = func(root *os.Root) error {
			if err := syncDir(root); err != nil {
				return err
			}
			fmt.Println("committed")
			if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
				return err
			}
			os.Exit(23)
			return nil
		}
		_, err = l.Reserve(Entry{ID: "prior", Node: "alpha", RAMMB: 6000})
		t.Fatalf("child unexpectedly returned: %v", err)
	}
	b := issuerFixture(t)
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIssuerCrashAndTakeover$")
	cmd.Env = append(os.Environ(), "AXIS_TEST_ISSUER_CHILD="+string(raw))
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()
	if got, err := bufio.NewReader(output).ReadString('\n'); err != nil || got != "committed\n" {
		t.Fatalf("child commit: %q %v", got, err)
	}
	refuseContender(t, b)
	if _, err := input.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 23 {
		t.Fatalf("child: %v", err)
	}

	// The lifetime lock is free. Legacy and standalone shape readers
	// cannot adopt the isolated file even during the crash gap.
	t.Setenv(persist.AxisHomeEnv, b.Directory)
	old := NewLedger(DefaultLimits(), nil)
	old.SetNodeCapacity("alpha", 8192)
	if old.Load() == nil || old.Save() == nil || old.Release("prior") == nil || old.Heartbeat("prior") == nil {
		t.Fatal("ordinary writer accessed isolated ledger")
	}
	req := Entry{ID: "next", Node: "alpha", RAMMB: 6000}
	if _, err := old.Reserve(req); err == nil {
		t.Fatal("standalone issuer during crash gap")
	}
	if _, err := ReadDiskEntries(); err == nil {
		t.Fatal("ordinary reader decoded isolated schema")
	}
	l := ownIssuer(t, b)
	if l.Summary().TotalReservedMB != 6000 {
		t.Fatal("committed charge lost at takeover")
	}
	if _, err := l.Reserve(Entry{ID: "early", Node: "alpha", RAMMB: 1}); err == nil {
		t.Fatal("capacity inherited from old owner")
	}
	now := time.Now().Add(time.Hour)
	l.now = func() time.Time { return now }
	observeIssuer(l)
	if l.Prune() != 0 || l.Reconcile() != 0 || l.Load() != nil || l.Summary().TotalReservedMB != 6000 {
		t.Fatal("stale heartbeat discarded without termination evidence")
	}
	if _, err := l.Reserve(req); err == nil {
		t.Fatal("grant charged capacity twice")
	}
	if err := l.Release("prior"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Reserve(req); err != nil {
		t.Fatal(err)
	}
}

func TestIssuerBindingLoss(t *testing.T) {
	for _, name := range []string{issuerWriter, issuerOwner, "directory"} {
		t.Run(name, func(t *testing.T) {
			b := issuerFixture(t)
			l := ownIssuer(t, b)
			observeIssuer(l)
			if _, err := l.Reserve(Entry{ID: "prior", Node: "alpha", RAMMB: 2048}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(b.Directory, name)
			if name == "directory" {
				path = b.Directory
			}
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if name == "directory" {
				if _, err := ProvisionIssuerStore(path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Reserve(Entry{ID: "bad", Node: "alpha", RAMMB: 1}); err == nil {
				t.Fatal("unbound grant")
			}
			if l.Release("prior") == nil || l.Load() == nil || l.Summary().TotalReservedMB != 2048 {
				t.Fatal("owner retained authority after replacement")
			}
			if err := l.CloseIssuer(t.Context()); err != nil {
				t.Fatal(err)
			}
			if bad, err := OpenIssuer(t.Context(), b); err == nil {
				_ = bad.CloseIssuer(t.Context())
				t.Fatal("rebound changed locks")
			}
		})
	}
}

func TestIssuerTimeoutRetainsOwnership(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	observeIssuer(l)
	reached, resume := make(chan struct{}), make(chan struct{})
	syncDir := syncIssuerDirectory
	syncIssuerDirectory = func(root *os.Root) error { close(reached); <-resume; return syncDir(root) }
	defer func() { syncIssuerDirectory = syncDir }()
	done := make(chan error, 1)
	go func() { _, err := l.Reserve(Entry{ID: "pending", Node: "alpha", RAMMB: 512}); done <- err }()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("early return: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("write did not reach barrier")
	}
	func() {
		defer close(resume)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if err := l.CloseIssuer(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("drain: %v", err)
		}
		refuseContender(t, b)
	}()
	if err := <-done; err == nil {
		t.Fatal("grant acknowledged after authority was sealed")
	}
	if l.Summary().TotalReservedMB != 512 {
		t.Fatal("uncertain charge vanished during drain")
	}
	if err := l.CloseIssuer(t.Context()); err != nil {
		t.Fatal(err)
	}
	successor := ownIssuer(t, b)
	if successor.Summary().TotalReservedMB != 512 {
		t.Fatal("post-replacement charge vanished during transfer")
	}
}

func TestIssuerSyncFailureReconcilesUnderLock(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	observeIssuer(l)
	syncDir := syncIssuerDirectory
	syncIssuerDirectory = func(*os.Root) error { return errors.New("directory sync failure") }
	defer func() { syncIssuerDirectory = syncDir }()
	if _, err := l.Reserve(Entry{ID: "prior", Node: "alpha", RAMMB: 6000}); err == nil {
		t.Fatal("failed sync acknowledged")
	}
	if l.Summary().TotalReservedMB != 6000 {
		t.Fatal("charge after uncertain replacement forgotten")
	}
	syncIssuerDirectory = syncDir
	if _, err := l.Reserve(Entry{ID: "excess", Node: "alpha", RAMMB: 6000}); err == nil {
		t.Fatal("double granted after sync error")
	}
}

func TestIssuerRequiresBoundRAM(t *testing.T) {
	l := ownIssuer(t, issuerFixture(t))
	l.SetNodeLimits([]models.NodeFacts{{Name: "alpha", Status: models.StatusComplete, CollectedAt: l.now(), Resources: &models.Resources{RAMTotalMB: 8192}}})
	if _, err := l.Reserve(Entry{ID: "bad", Node: "alpha", RAMMB: 1}); err == nil {
		t.Fatal("unbound issuer grant")
	}
	observeIssuer(l)
	if _, err := l.Reserve(Entry{ID: "bad", Node: "alpha", RAMMB: 1, VRAMMB: 1}); err == nil {
		t.Fatal("issuer VRAM grant")
	}
	if l.Save() == nil || l.LockFile(t.Context()) == nil {
		t.Fatal("manual transaction bypass")
	}
}

func TestIssuerVerifiesPermanentFilesAndHeldOwner(t *testing.T) {
	for _, name := range []string{issuerOwner, issuerWriter, "descriptor"} {
		t.Run(name, func(t *testing.T) {
			b := issuerFixture(t)
			l := ownIssuer(t, b)
			observeIssuer(l)
			if name == "descriptor" {
				if err := l.issuer.owner.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(filepath.Join(b.Directory, name), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := l.Reserve(Entry{ID: "invalid", Node: "alpha", RAMMB: 1}); err == nil {
				t.Fatal("authority survived identity loss")
			}
			if err := l.CloseIssuer(t.Context()); err != nil && !errors.Is(err, os.ErrClosed) {
				t.Fatal(err)
			}
			if name != "descriptor" {
				if next, err := OpenIssuer(t.Context(), b); err == nil {
					_ = next.CloseIssuer(t.Context())
					t.Fatal("adopted an unqualified replacement after restart")
				}
			}
		})
	}
}
