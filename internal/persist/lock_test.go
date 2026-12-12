package persist

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLockFileContextStopsWaitingWhenContextEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	release, err := LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := LockFileContext(ctx, path); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held lock: want deadline exceeded, got %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("lock wait ignored the deadline: %s", waited)
	}

	cancelled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if _, err := LockFileContext(cancelled, path); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled context: want canceled, got %v", err)
	}
}

func TestLockFileContextAcquiresAfterRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.json")
	release, err := LockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(30*time.Millisecond, release)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	unlock, err := LockFileContext(ctx, path)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	unlock()
	unlock() // release is idempotent

	again, err := LockFile(path)
	if err != nil {
		t.Fatalf("lock was not released: %v", err)
	}
	again()
}

func TestLockOpenedFileContextRefusesAnEndedContext(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "store.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cancelled, cancelNow := context.WithCancel(t.Context())
	cancelNow()
	if err := LockOpenedFileContext(cancelled, f); !errors.Is(err, context.Canceled) {
		t.Fatalf("free lock with a cancelled context: want canceled, got %v", err)
	}
	if err := LockOpenedFileContext(t.Context(), f); err != nil {
		t.Fatalf("free lock: %v", err)
	}
}
