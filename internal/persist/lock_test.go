package persist

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestLockFileContextHonorsDeadlineWhileLockIsHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	release, err := LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := LockFileContext(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held lock: %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("LockFileContext ignored its deadline for %s", waited)
	}
	release()
	again, err := LockFileContext(t.Context(), path)
	if err != nil {
		t.Fatalf("free lock: %v", err)
	}
	again()
}

func TestLockFileContextRefusesAnEndedContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := LockFileContext(ctx, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: %v", err)
	}
}
