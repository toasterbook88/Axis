package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/procutil"
)

// Automatic updates have stricter process checks than a manual restart.
// Keep the operating system calls together so tests need no real service.
type updateProcesses struct {
	listener    func(context.Context, string) (int, error)
	standalone  func(int) bool
	metadata    func(context.Context, string) (daemon.Metadata, error)
	prepareStop func(int) (stop func(context.Context) error, release func(), err error)
	spawn       func(string, string) (int, error)
}

func (p updateProcesses) owns(ctx context.Context, addr string, pid int) bool {
	if p.listener == nil || pid <= 0 || ctx.Err() != nil {
		return false
	}
	found, err := p.listener(ctx, addr)
	return err == nil && found == pid && ctx.Err() == nil
}

// Accept one numeric PID from fuser or lsof -Fp. Warnings, partial
// evidence and multiple owners are never permission to signal a process.
func uniqueListenerPID(output string) int {
	var pid int
	for field := range strings.FieldsSeq(output) {
		id, err := strconv.ParseUint(strings.TrimPrefix(field, "p"), 10, 31)
		if err != nil || id == 0 || (pid != 0 && pid != int(id)) {
			return 0
		}
		pid = int(id)
	}
	return pid
}

// A missing lookup tool does not establish that the socket is free.
// For absence after termination require a missing Unix path or a local
// connection refusal. Never send data to the listener.
func updateListenerPID(ctx context.Context, addr string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if !(supervisedService{addr: addr}).literalAddress() {
		return 0, fmt.Errorf("unverified daemon address")
	}
	if filepath.IsAbs(addr) {
		return unixUpdateListener(ctx, addr)
	}
	endpoint, err := netip.ParseAddrPort(addr)
	if err != nil || endpoint.Addr().Zone() != "" || endpoint.Addr().Is4In6() {
		return 0, fmt.Errorf("unverified loopback endpoint")
	}
	family := "4"
	if endpoint.Addr().Is6() {
		family = "6"
	}
	// Select the exact host as well as the port. Require lsof to
	// corroborate the endpoint, excluding wildcard listeners.
	out, err := procutil.CommandContext(ctx, "lsof", "-nP", "-a", "-i"+family+"TCP@"+endpoint.String(), "-sTCP:LISTEN", "-Fpn").CombinedOutput()
	if err == nil {
		if pid := tcpOwner(string(out), endpoint); pid > 0 {
			return pid, nil
		}
		return 0, fmt.Errorf("ambiguous TCP listener")
	}
	conn, dialErr := (&net.Dialer{}).DialContext(ctx, "tcp"+family, endpoint.String())
	if conn != nil {
		conn.Close()
	}
	if errors.Is(dialErr, syscall.ECONNREFUSED) {
		return 0, nil
	}
	return 0, fmt.Errorf("cannot establish daemon listener")
}

func tcpOwner(output string, endpoint netip.AddrPort) int {
	fields := strings.Split(strings.TrimSuffix(output, "\n"), "\n")
	if len(fields) != 2 || !strings.HasPrefix(fields[0], "p") || !strings.HasPrefix(fields[1], "n") {
		return 0
	}
	reported, err := netip.ParseAddrPort(fields[1][1:])
	if err != nil || reported != endpoint {
		return 0
	}
	return servicePID(fields[0][1:])
}

func unixUpdateListener(ctx context.Context, addr string) (int, error) {
	info, err := os.Lstat(addr)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return 0, fmt.Errorf("unverified socket")
	}
	// A socket holder alone could own a datagram socket or a stale
	// path. Require a stream connection with the same kernel peer PID.
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", addr)
	if err != nil {
		return 0, fmt.Errorf("cannot verify daemon stream listener")
	}
	raw, err := conn.(*net.UnixConn).SyscallConn()
	var peer int
	if err == nil {
		err = raw.Control(func(fd uintptr) { peer = updatePeerPID(int(fd)) })
	}
	conn.Close()
	if err != nil || peer <= 1 {
		return 0, fmt.Errorf("unverified stream owner")
	}
	out, err := procutil.CommandContext(ctx, "fuser", addr).Output()
	if err != nil {
		out, err = procutil.CommandContext(ctx, "lsof", "-nP", "-Fp", "--", addr).CombinedOutput()
	}
	after, statErr := os.Lstat(addr)
	if err != nil || statErr != nil || ctx.Err() != nil || !os.SameFile(info, after) || uniqueListenerPID(string(out)) != peer {
		return 0, fmt.Errorf("ambiguous socket owner")
	}
	return peer, nil
}

// The absence of the managed user unit does not rule out another
// supervisor. Only a Linux login session supplies positive evidence here.
func standaloneSession(group string) bool {
	leaf := path.Base(group)
	return cgroupObservable(group) && strings.HasPrefix(group, "/user.slice/") && path.Clean(group) == group &&
		strings.HasPrefix(leaf, "session-") && strings.HasSuffix(leaf, ".scope") && !strings.Contains(group, ".service/")
}

func standaloneOwner(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	return err == nil && standaloneSession(parseSystemdCgroup(string(data)))
}

func updateMetadata(ctx context.Context, addr string) (daemon.Metadata, error) {
	var meta daemon.Metadata
	if err := auth.RefuseOffBoxBearer(addr); err != nil {
		return meta, err
	}
	bearer, err := auth.ReadExistingToken()
	if err != nil || bearer == "" {
		return meta, fmt.Errorf("daemon authentication unavailable")
	}
	err = queryDaemonIdentity(ctx, addr, "/snapshot/meta", bearer, &meta)
	return meta, err
}

// Hold the OS process handle across the final identity check, so on
// platforms with pidfds the signal stays tied to the original process.
func prepareUpdateStop(pid int) (func(context.Context) error, func(), error) {
	if pid <= 1 {
		return nil, nil, fmt.Errorf("invalid daemon PID")
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return nil, nil, err
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return waitAfterUpdateSignal(ctx, process.Signal)
	}, func() { _ = process.Release() }, nil
}

// Never send a delayed kill to a PID which may already have been reused.
func waitAfterUpdateSignal(ctx context.Context, send func(os.Signal) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := send(syscall.SIGTERM); err != nil {
		return err
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := send(syscall.Signal(0)); err != nil {
				if errors.Is(err, os.ErrProcessDone) || errors.Is(err, syscall.ESRCH) {
					return nil
				}
				return err
			}
		}
	}
}
