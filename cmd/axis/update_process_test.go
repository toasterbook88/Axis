package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUpdateListenerRequiresSingleOwner(t *testing.T) {
	for output, want := range map[string]int{"p123\n": 123, "   321  ": 321, "p456\np456\n": 456, "p1\np2\n": 0, "1 2": 0, "p-1": 0, "p0": 0, "pp3": 0, "unknown": 0, "p12\nwarning": 0, "": 0} {
		if got := uniqueListenerPID(output); got != want {
			t.Errorf("listener %q: got %d want %d", output, got, want)
		}
	}
}

func TestUpdateRequiresSessionOwnership(t *testing.T) {
	for path, want := range map[string]bool{
		"/user.slice/user-1000.slice/session-5.scope":                          true,
		"/system.slice/legacy-axis.service":                                    false,
		"/system.slice/legacy-axis.service/subgroup":                           false,
		"/system.slice/legacy-axis.service/session-1.scope":                    false,
		"/user.slice/user-1000.slice/user@1000.service/app.slice/axis.service": false,
		"/": false, "": false, "session-3.scope": false,
	} {
		if got := standaloneSession(path); got != want {
			t.Errorf("%s: got %v", path, got)
		}
	}
}

func TestUpdateNoSecondSignal(t *testing.T) {
	var signals []os.Signal
	owner := "original"
	send := func(sig os.Signal) error {
		if sig == syscall.Signal(0) {
			return nil
		}
		if owner != "original" {
			t.Errorf("signaled new owner %v", sig)
		}
		signals = append(signals, sig)
		owner = "replacement"
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := waitAfterUpdateSignal(ctx, send); err == nil || len(signals) != 1 || signals[0] != syscall.SIGTERM {
		t.Fatalf("got signals=%v err=%v", signals, err)
	}
	if err := waitAfterUpdateSignal(ctx, send); !errors.Is(err, context.DeadlineExceeded) || len(signals) != 1 {
		t.Errorf("canceled restart signaled a process: %v %v", err, signals)
	}
}

func TestUpdateServicePIDRequired(t *testing.T) {
	for _, platform := range []string{"linux", "darwin"} {
		t.Run(platform, func(t *testing.T) {
			home := t.TempDir()
			path, _ := daemonServicePath(platform, home)
			exe := writeOldBinary(t, home, "axis")
			if err := writeFixtureUpdateUnit(platform, home, path, exe); err != nil {
				t.Fatal(err)
			}
			reply := string(fixtureLoadedService(t, platform, home))
			key := "MainPID="
			if platform == "darwin" {
				key = "pid = "
			}
			for _, pid := range []string{"111", "0", "-1", "111.0", "111\n" + key + "111", ""} {
				changed := strings.Replace(reply, key+"111", key+pid, 1)
				deps := daemonServiceDependencies{goos: platform, uid: func() int { return 501 }, run: func(context.Context, string, ...string) ([]byte, error) { return []byte(changed), nil }}
				sup, svc, err := inspectUpdateService(t.Context(), deps, path)
				if (err == nil && sup != supervisorNone && svc.pid == 111) != (pid == "111") {
					t.Errorf("accepted missing or ambiguous PID %q: %v", pid, err)
				}
			}
		})
	}
}

func writeFixtureUpdateUnit(platform, home, path, exe string) error {
	data, err := renderDaemonService(platform, exe, "/service.sock", "1m", home)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func TestUpdateExactStreamEndpoint(t *testing.T) {
	want := netip.MustParseAddrPort("127.0.0.1:12345")
	for reply, expected := range map[string]int{
		"p111\nn127.0.0.1:12345\n":                         111,
		"p111\nn127.0.0.1:12346\n":                         0,
		"p111\nn192.0.2.1:12345\n":                         0,
		"p111\nn[::1]:12345\n":                             0,
		"p111\nn*:12345\n":                                 0,
		"p111\nn127.0.0.1:12345\np222\nn127.0.0.1:12345\n": 0,
		"p111\n": 0,
	} {
		if got := tcpOwner(reply, want); got != expected {
			t.Errorf("listener %q: %d, want %d", reply, got, expected)
		}
	}
	socket := filepath.Join(t.TempDir(), "test.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: socket, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if pid, err := updateListenerPID(t.Context(), socket); err == nil || pid != 0 {
		t.Errorf("datagram presented as daemon stream: %d, %v", pid, err)
	}
}
