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
	return lockFile(context.Background(), path)
}

// LockFileContext waits for the same advisory lock and stops when ctx ends.
func LockFileContext(ctx context.Context, path string) (release func(), err error) {
	return lockFile(ctx, path)
}

func lockFile(ctx context.Context, path string) (release func(), err error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if err := EnsurePrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	f, err := OpenPrivateFile(path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("opening lock for %s: %w", filepath.Base(path), err)
	}
	if err := waitForLock(ctx, int(f.Fd())); err != nil {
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

func waitForLock(ctx context.Context, fd int) error {
	if ctx == nil || ctx.Done() == nil {
		return syscall.Flock(fd, syscall.LOCK_EX)
	}
	timer := time.NewTicker(10 * time.Millisecond)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// LockOpenedFileContext locks a permanent lock file already opened and
// verified by the caller. Closing that descriptor releases the lock.
func LockOpenedFileContext(ctx context.Context, file *os.File) error {
	return waitForLock(ctx, int(file.Fd()))
}
