//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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

// A broker that is still accepting must not be orphaned by a second one.
func TestRemoveStaleSocketRefusesALiveBroker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activation.sock")
	live, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	if err := removeStaleSocket(path, uint32(os.Geteuid())); !errors.Is(err, ErrChildActivation) {
		t.Fatalf("live socket: got %v, want ErrChildActivation", err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("live broker became unreachable: %v", err)
	}
	_ = conn.Close()
}

// An old broker that closes after a successor bound the path must leave the
// successor's socket in place.
func TestBrokerCloseLeavesASuccessorSocket(t *testing.T) {
	path := filepath.Join(t.TempDir(), "activation.sock")
	old, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	old.SetUnlinkOnClose(false)
	var oldBound unix.Stat_t
	if err := unix.Lstat(path, &oldBound); err != nil {
		t.Fatal(err)
	}
	if err := unix.Unlink(path); err != nil {
		t.Fatal(err)
	}
	successor, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer successor.Close()
	_ = old.Close()
	unlinkIfSameSocket(path, oldBound)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("successor became unreachable after the old broker closed: %v", err)
	}
	_ = conn.Close()
	var successorBound unix.Stat_t
	if err := unix.Lstat(path, &successorBound); err != nil {
		t.Fatal(err)
	}
	unlinkIfSameSocket(path, successorBound)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("own socket was not removed on close: %v", err)
	}
}

// queue keeps waiting for a slow fork while the dispatch deadline allows it,
// even past the default bound used when the caller gives no deadline.
func TestPendingJobWaitOutlastsTheDefaultBoundInsideTheDeadline(t *testing.T) {
	saved := defaultPendingJobWait
	defaultPendingJobWait = 50 * time.Millisecond
	defer func() { defaultPendingJobWait = saved }()
	key := LaunchKey{UID: 1601, Unit: "example.service"}
	invocation := strings.Repeat("a", 32)
	pending := systemdUnitState{load: "loaded", active: "activating", sub: "start", serviceType: "notify",
		notifyAccess: "main", transient: true, job: 25, invocation: invocation,
		cgroup: "/user.slice/user-1601.slice/user@1601.service/app.slice/example.service"}
	forkAt := time.Now().Add(250 * time.Millisecond)
	read := func(context.Context) (systemdUnitState, error) {
		state := pending
		if time.Now().After(forkAt) {
			state.mainPID, state.execStarted = 299, 100
		}
		return state, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	job, err := waitForPendingJob(ctx, key, 25, "manager", read)
	if err != nil {
		t.Fatalf("slow fork inside the dispatch deadline: %v", err)
	}
	if job.JobID != 25 || job.InvocationID != invocation || job.ManagerIdentity != "manager" {
		t.Fatalf("job = %+v", job)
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
