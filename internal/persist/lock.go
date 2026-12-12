package persist

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// lockPollInterval is how often LockFileContext retries a held lock.
var lockPollInterval = 10 * time.Millisecond

// LockFile acquires an exclusive advisory lock for the store at path, using a
// sibling "<path>.lock" file. The returned release function is idempotent.
//
// LOCK ORDERING. A caller taking more than one store lock MUST acquire them
// in this order, and release in reverse:
//
//  1. state.Path()
//  2. skills.Path()
//
// DEADLOCK. flock is associated with the open file description, so a second
// Open+Flock of the same lock file blocks even within one process. Never call
// state.Update or skills.Update while holding a lock — including indirectly
// via state.Load, which persists pending migrations through Update.
func LockFile(path string) (release func(), err error) {
	return lockFile(path, func(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) })
}

// LockFileContext is LockFile that gives up when ctx is done. It polls a
// non-blocking lock instead of blocking in flock, so a caller's deadline or
// cancellation is honored while another holder keeps the lock.
func LockFileContext(ctx context.Context, path string) (release func(), err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return lockFile(path, func(f *os.File) error { return acquire(ctx, f) })
}

func lockFile(path string, lock func(*os.File) error) (release func(), err error) {
	if err := EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := OpenPrivateFile(path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("opening lock for %s: %w", filepath.Base(path), err)
	}
	if err := lock(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("locking %s: %w", filepath.Base(path), err)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

func acquire(ctx context.Context, f *os.File) error {
	ticker := time.NewTicker(lockPollInterval)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
