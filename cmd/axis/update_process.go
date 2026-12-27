package main

import (
	"context"
	"errors"
	"fmt"
	"net"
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
	var args []string
	network := "tcp"
	if filepath.IsAbs(addr) {
		network = "unix"
		if info, err := os.Lstat(addr); os.IsNotExist(err) {
			return 0, nil
		} else if err != nil || info.Mode()&os.ModeSocket == 0 {
			return 0, fmt.Errorf("unverified socket")
		}
		if out, err := procutil.CommandContext(ctx, "fuser", addr).Output(); err == nil {
			if pid := uniqueListenerPID(string(out)); pid > 0 {
				return pid, nil
			}
			return 0, fmt.Errorf("ambiguous socket owner")
		}
		args = []string{"-nP", "-Fp", "--", addr}
	} else {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return 0, err
		}
		args = []string{"-nP", "-iTCP:" + port, "-sTCP:LISTEN", "-Fp"}
	}
	out, err := procutil.CommandContext(ctx, "lsof", args...).CombinedOutput()
	if err == nil {
		if pid := uniqueListenerPID(string(out)); pid > 0 {
			return pid, nil
		}
		return 0, fmt.Errorf("ambiguous daemon listener")
	}
	conn, dialErr := (&net.Dialer{}).DialContext(ctx, network, addr)
	if conn != nil {
		conn.Close()
	}
	if errors.Is(dialErr, syscall.ECONNREFUSED) {
		return 0, nil
	}
	return 0, fmt.Errorf("cannot establish daemon listener")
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
