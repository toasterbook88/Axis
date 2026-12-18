//go:build linux

package manageddeploy

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// Acceptance 4: a socket left by a dead instance is removed; anything else at
// the path is refused and left in place.
func TestRemoveStaleSocketRemovesOnlyDeadOwnedSockets(t *testing.T) {
	owner := uint32(os.Getuid())
	dir := protectedTemp(t)

	missing := filepath.Join(dir, "missing.sock")
	if err := removeStaleSocket(missing, owner); err != nil {
		t.Fatalf("missing path refused: %v", err)
	}

	stale := filepath.Join(dir, "stale.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: stale, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	_ = listener.Close()
	if err := removeStaleSocket(stale, owner); err != nil {
		t.Fatalf("stale socket refused: %v", err)
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale socket still present: %v", err)
	}

	live := filepath.Join(dir, "live.sock")
	active, err := net.ListenUnix("unix", &net.UnixAddr{Name: live, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer active.Close()
	if err := removeStaleSocket(live, owner); err == nil {
		t.Fatal("a socket with a live listener was removed")
	}

	regular := filepath.Join(dir, "regular.sock")
	if err := os.WriteFile(regular, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.sock")
	if err := os.Symlink(live, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{regular, link, live} {
		if err := removeStaleSocket(path, owner); err == nil {
			t.Fatalf("%s accepted", filepath.Base(path))
		}
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s was removed: %v", filepath.Base(path), err)
		}
	}

	foreign := filepath.Join(dir, "foreign.sock")
	again, err := net.ListenUnix("unix", &net.UnixAddr{Name: foreign, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	again.SetUnlinkOnClose(false)
	_ = again.Close()
	if err := removeStaleSocket(foreign, owner+1); err == nil {
		t.Fatal("a socket owned by another account was removed")
	}
	if _, err := os.Lstat(foreign); err != nil {
		t.Fatalf("foreign socket removed: %v", err)
	}
}

// Acceptance 4 through the shared bind both listeners use: a restart binds
// over a dead socket and refuses a live one.
func TestBindActivationSocketReplacesOnlyADeadSocket(t *testing.T) {
	owner := uint32(os.Geteuid())
	path := filepath.Join(protectedTemp(t), "s.sock")
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	_ = dead.Close()
	listener, bound, err := bindActivationSocket(path, owner)
	if err != nil {
		t.Fatalf("bind over a dead socket refused: %v", err)
	}
	defer func() { _ = closeActivationSocket(listener, path, bound) }()
	if second, _, err := bindActivationSocket(path, owner); err == nil {
		_ = second.Close()
		t.Fatal("bind replaced a live socket")
	}
}
