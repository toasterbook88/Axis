package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A FIFO must not block the updater, even if the file changes between
// discovery and open. Read at most one small, regular managed file.
func readUpdateUnit(path string) ([]byte, os.FileInfo, error) {
	const limit = 1 << 20
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, nil, fmt.Errorf("invalid service file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	after, statErr := os.Lstat(path)
	if err != nil || statErr != nil || int64(len(data)) != info.Size() || !sameInstallation(info, after) ||
		!bytes.Contains(data, []byte(daemonServiceMarker)) {
		return nil, nil, fmt.Errorf("unverified service file")
	}
	return data, info, nil
}

// Only use addresses the daemon binds literally. An inherited AXIS_HOME
// can change an implicit socket, and the client strips unix://.
func (svc supervisedService) literalAddress() bool {
	if filepath.IsAbs(svc.addr) {
		return true
	}
	addr, err := netip.ParseAddrPort(svc.addr)
	return err == nil && addr.Addr().IsLoopback() && addr.Port() != 0
}

func (svc supervisedService) sameUnit(other supervisedService) bool {
	return svc.execPath == other.execPath && svc.addr == other.addr && svc.contents == other.contents &&
		sameInstallation(svc.unit, other.unit)
}

func managerExit(err error, code int) bool {
	e, ok := err.(*exec.ExitError)
	return ok && e.ExitCode() == code
}

// An inactive or unavailable manager is not evidence that a previously
// supervised process can be terminated as a standalone daemon. Check the
// loaded command against the managed file before trusting its address.
// Manager output may include the service environment. Never log it.
func inspectUpdateService(ctx context.Context, deps daemonServiceDependencies, path string) (supervisorType, supervisedService, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	unknown := fmt.Errorf("cannot establish the loaded daemon command")
	data, unit, readErr := readUpdateUnit(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return supervisorNone, supervisedService{}, unknown
	}
	if ctx.Err() != nil {
		return supervisorNone, supervisedService{}, unknown
	}
	switch deps.goos {
	case "linux":
		out, err := deps.run(ctx, "systemctl", "--user", "show", "--all", updateServiceProperties, daemonSystemdUnit)
		props := make(map[string]string)
		for line := range strings.Lines(string(out)) {
			key, value, ok := strings.Cut(strings.TrimSuffix(line, "\n"), "=")
			if _, dup := props[key]; !ok || dup {
				return supervisorNone, supervisedService{}, unknown
			}
			props[key] = value
		}
		for _, key := range strings.Split(strings.TrimPrefix(updateServiceProperties, "--property="), ",") {
			if _, ok := props[key]; !ok {
				return supervisorNone, supervisedService{}, unknown
			}
		}
		if ctx.Err() != nil || props["NeedDaemonReload"] != "no" || props["DropInPaths"] != "" {
			return supervisorNone, supervisedService{}, unknown
		}
		if os.IsNotExist(readErr) && (err == nil || managerExit(err, 4)) && props["LoadState"] == "not-found" &&
			props["ActiveState"] == "inactive" && props["ExecStart"] == "" && props["FragmentPath"] == "" && props["MainPID"] == "0" {
			return supervisorNone, supervisedService{}, nil
		}
		if err != nil || readErr != nil || props["ActiveState"] != "active" || props["LoadState"] != "loaded" ||
			props["FragmentPath"] != path {
			return supervisorNone, supervisedService{}, unknown
		}
		args := systemdExecStartArgs(string(data))
		svc := serviceFromArgs(args)
		svc.pid = servicePID(props["MainPID"])
		if svc.pid == 0 || svc.execPath == "" || !svc.literalAddress() || !matchesLoadedCommand(props["ExecStart"], args, svc.pid) {
			return supervisorNone, supervisedService{}, unknown
		}
		svc.unit, svc.contents = unit, sha256.Sum256(data)
		return supervisorSystemd, svc, nil
	case "darwin":
		label := fmt.Sprintf("gui/%d/%s", deps.uid(), daemonLaunchdLabel)
		out, err := deps.run(ctx, "launchctl", "print", label)
		if ctx.Err() != nil {
			return supervisorNone, supervisedService{}, unknown
		}
		if os.IsNotExist(readErr) && managerExit(err, 113) && strings.Contains(string(out), "Could not find service \""+daemonLaunchdLabel+"\"") {
			return supervisorNone, supervisedService{}, nil
		}
		if err != nil || readErr != nil {
			return supervisorNone, supervisedService{}, unknown
		}
		args := launchdProgramArguments(string(data))
		svc := serviceFromArgs(args)
		for line := range strings.Lines(string(out)) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "pid = "); ok {
				if svc.pid != 0 || servicePID(value) == 0 {
					return supervisorNone, supervisedService{}, unknown
				}
				svc.pid = servicePID(value)
			}
		}
		if svc.pid == 0 || svc.execPath == "" || !svc.literalAddress() || !matchesLoadedAgent(string(out), path, args) {
			return supervisorNone, supervisedService{}, unknown
		}
		svc.unit, svc.contents = unit, sha256.Sum256(data)
		return supervisorLaunchd, svc, nil
	}
	return supervisorNone, supervisedService{}, unknown
}

const updateServiceProperties = "--property=ActiveState,LoadState,FragmentPath,NeedDaemonReload,DropInPaths,ExecStart,MainPID"

func servicePID(s string) int {
	id, err := strconv.ParseUint(s, 10, 31)
	if err != nil || id <= 1 {
		return 0
	}
	return int(id)
}

// Restrict automatic restarts to one unambiguous ExecStart command.
// systemctl show flattens argv. Decline ambiguous quoting and expansions.
func matchesLoadedCommand(line string, args []string, pid int) bool {
	if len(args) == 0 {
		return false
	}
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\r;$%\\\"'") {
			return false
		}
	}
	want := "{ path=" + args[0] + " ; argv[]=" + strings.Join(args, " ") + " ;"
	rest, ok := strings.CutPrefix(line, want+" ")
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, " }")
	if !ok || strings.ContainsAny(rest, "{}\n\r") {
		return false
	}
	// The short form ends after ignore_errors. Other releases also
	// include the last process's timestamps and exit status.
	fields := strings.Split(strings.TrimSuffix(rest, " ;"), " ; ")
	if fields[0] != "ignore_errors=no" {
		return false
	}
	seen := make(map[string]bool)
	for _, field := range fields[1:] {
		name, value, ok := strings.Cut(field, "=")
		if !ok || value == "" || seen[name] || strings.ContainsAny(value, ";=") {
			return false
		}
		seen[name] = true
		switch name {
		case "start_time", "stop_time":
			if !strings.HasPrefix(value, "[") || !strings.HasSuffix(value, "]") {
				return false
			}
		case "pid":
			if pid <= 1 || servicePID(value) != pid {
				return false
			}
		case "code", "status":
			if strings.ContainsAny(value, " \t") {
				return false
			}
		default:
			return false
		}
	}
	return len(seen) == 0 || len(seen) == 5
}

// launchctl print is diagnostic text. Require one exact program and
// argument vector. Unknown output formats disable automatic restart.
func matchesLoadedAgent(text, path string, args []string) bool {
	var program string
	var active, matchedPath bool
	var loaded []string
	inArgs, seen := false, false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		switch {
		case inArgs:
			if line == "}" {
				inArgs = false
			} else {
				loaded = append(loaded, line)
			}
		case strings.HasPrefix(line, "state = "):
			if active || line != "state = running" {
				return false
			}
			active = true
		case strings.HasPrefix(line, "path = "):
			if matchedPath || line != "path = "+path {
				return false
			}
			matchedPath = true
		case strings.HasPrefix(line, "program = "):
			if program != "" {
				return false
			}
			program = strings.TrimPrefix(line, "program = ")
		case line == "arguments = {":
			if seen {
				return false
			}
			inArgs, seen = true, true
		}
	}
	return active && matchedPath && !inArgs && len(args) > 0 && program == args[0] && slices.Equal(loaded, args)
}
