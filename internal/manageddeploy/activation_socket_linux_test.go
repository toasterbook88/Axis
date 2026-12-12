//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A broker killed without a clean Close leaves its socket file behind. The
// next broker must be able to bind the same path.
func TestRemoveStaleSocketLetsABrokerRebindAfterACrash(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activation.sock")
	crashed, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	crashed.SetUnlinkOnClose(false)
	_ = crashed.Close()
	if _, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"}); err == nil {
		t.Fatal("expected the stale socket to block a plain rebind")
	}
	if err := removeStaleSocket(path, uint32(os.Geteuid())); err != nil {
		t.Fatalf("removeStaleSocket: %v", err)
	}
	restarted, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("rebind after removing the stale socket: %v", err)
	}
	_ = restarted.Close()
}

func TestRemoveStaleSocketRefusesForeignFiles(t *testing.T) {
	dir := t.TempDir()
	regular := filepath.Join(dir, "activation.sock")
	if err := os.WriteFile(regular, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeStaleSocket(regular, uint32(os.Geteuid())); !errors.Is(err, ErrChildActivation) {
		t.Fatalf("regular file: got %v, want ErrChildActivation", err)
	}
	if _, err := os.Stat(regular); err != nil {
		t.Fatalf("regular file was removed: %v", err)
	}
	sock := filepath.Join(dir, "other.sock")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	l.SetUnlinkOnClose(false)
	_ = l.Close()
	if err := removeStaleSocket(sock, uint32(os.Geteuid())+1); !errors.Is(err, ErrChildActivation) {
		t.Fatalf("socket owned by another user: got %v, want ErrChildActivation", err)
	}
	if err := removeStaleSocket(filepath.Join(dir, "missing.sock"), 0); err != nil {
		t.Fatalf("missing path: %v", err)
	}
}

// The wait for a scheduled unit to fork follows the dispatch deadline, so a
// slow fork inside that deadline does not close the deployment's generation.
func TestPendingJobWaitFollowsTheDispatchDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Minute)
	parent, stop := context.WithDeadline(t.Context(), deadline)
	defer stop()
	ctx, cancel := pendingJobContext(parent)
	defer cancel()
	if got, ok := ctx.Deadline(); !ok || !got.Equal(deadline) {
		t.Fatalf("deadline = %v, %v; want the dispatch deadline %v", got, ok, deadline)
	}
	unbounded, cancelUnbounded := pendingJobContext(t.Context())
	defer cancelUnbounded()
	got, ok := unbounded.Deadline()
	if !ok || time.Until(got) > defaultPendingJobWait {
		t.Fatalf("without a caller deadline the wait must be bounded by %v, got %v, %v", defaultPendingJobWait, got, ok)
	}
}
