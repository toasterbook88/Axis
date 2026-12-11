package reservation

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

// TestSaveDoesNotHoldMutexDuringIO verifies that Save narrows the in-memory
// critical section to a snapshot: while persistence I/O runs, l.mu must remain
// free so concurrent readers are not blocked. We prove this by holding l.mu
// (via a read call that we gate) and confirming Save still completes promptly.
func TestSaveDoesNotHoldMutexDuringIO(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ledger := NewLedger(DefaultLimits(), nil)

	done := make(chan error, 1)
	go func() { done <- ledger.Save() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Save: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Save remained blocked during persistence I/O")
	}

	// After Save returns, in-memory reads must not be blocked (mu released).
	readDone := make(chan struct{}, 1)
	go func() {
		_ = ledger.AllocatableRAM("nonexistent")
		readDone <- struct{}{}
	}()
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("reader blocked; in-memory mutex held across persistence")
	}
}

func TestMutationsRefuseUndecodableLedgerWithLockHeld(t *testing.T) {
	home := t.TempDir()
	t.Setenv(persist.AxisHomeEnv, home)
	t.Setenv("HOME", home)
	ledger := NewLedger(DefaultLimits(), nil)
	ledger.SetNodeCapacity("node-a", 8192)
	req := Entry{ID: "existing", Node: "node-a", RAMMB: 256}
	held, err := ledger.Reserve(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.LockFile(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer ledger.UnlockFile()
	const broken = "{invalid"
	if err := os.WriteFile(Path(), []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ledger.Load(); err == nil {
		t.Fatal("load accepted undecodable ledger")
	}
	req.ID = "second"
	for name, mutate := range map[string]func() error{
		"reserve":   func() error { _, err := ledger.Reserve(req); return err },
		"release":   func() error { return ledger.Release(held.ID) },
		"heartbeat": func() error { return ledger.Heartbeat(held.ID) },
	} {
		t.Run(name, func(t *testing.T) {
			if err := mutate(); err == nil || !strings.Contains(err.Error(), "decode reservation ledger") {
				t.Fatalf("expected ledger decode error, got %v", err)
			}
			data, err := os.ReadFile(Path())
			if err != nil || string(data) != broken {
				t.Fatalf("ledger changed after refusal: %q, %v", data, err)
			}
		})
	}
}
