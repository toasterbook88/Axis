package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
)

// An inactive or unavailable manager is not evidence that a previously
// supervised process can be terminated as a standalone daemon. Check the
// loaded command against the managed file before trusting its address.
// Manager output may include the service environment. Never log it.
func inspectUpdateService(ctx context.Context, deps daemonServiceDependencies, path string) (supervisorType, supervisedService, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	unknown := fmt.Errorf("cannot establish the loaded daemon command")
	data, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return supervisorNone, supervisedService{}, unknown
	}
	if readErr == nil && !bytes.Contains(data, []byte(daemonServiceMarker)) {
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
		if os.IsNotExist(readErr) && props["LoadState"] == "not-found" && props["ActiveState"] == "inactive" {
			return supervisorNone, supervisedService{}, nil
		}
		if err != nil || readErr != nil || props["ActiveState"] != "active" || props["LoadState"] != "loaded" ||
			props["FragmentPath"] != path || props["NeedDaemonReload"] != "no" {
			return supervisorNone, supervisedService{}, unknown
		}
		if drops, ok := props["DropInPaths"]; !ok || drops != "" {
			return supervisorNone, supervisedService{}, unknown
		}
		args := systemdExecStartArgs(string(data))
		svc := serviceFromArgs(args)
		if svc.execPath == "" || !matchesLoadedCommand(props["ExecStart"], args) {
			return supervisorNone, supervisedService{}, unknown
		}
		return supervisorSystemd, svc, nil
	case "darwin":
		label := fmt.Sprintf("gui/%d/%s", deps.uid(), daemonLaunchdLabel)
		out, err := deps.run(ctx, "launchctl", "print", label)
		if os.IsNotExist(readErr) && err != nil && strings.Contains(string(out), "Could not find service \""+daemonLaunchdLabel+"\"") {
			return supervisorNone, supervisedService{}, nil
		}
		if err != nil || readErr != nil {
			return supervisorNone, supervisedService{}, unknown
		}
		args := launchdProgramArguments(string(data))
		svc := serviceFromArgs(args)
		if svc.execPath == "" || !matchesLoadedAgent(string(out), args) {
			return supervisorNone, supervisedService{}, unknown
		}
		return supervisorLaunchd, svc, nil
	}
	return supervisorNone, supervisedService{}, unknown
}

const updateServiceProperties = "--property=ActiveState,LoadState,FragmentPath,NeedDaemonReload,DropInPaths,ExecStart"

// Restrict automatic restarts to one unambiguous ExecStart command.
// systemctl show flattens argv. Decline ambiguous quoting and expansions.
func matchesLoadedCommand(line string, args []string) bool {
	if len(args) == 0 {
		return false
	}
	for _, arg := range args {
		if arg == "" || strings.ContainsAny(arg, " \t\n\r;$%\\\"'") {
			return false
		}
	}
	want := "{ path=" + args[0] + " ; argv[]=" + strings.Join(args, " ") + " ;"
	return strings.HasPrefix(line, want) && strings.Count(line, "argv[]=") == 1
}

// launchctl print is diagnostic text. Require one exact program and
// argument vector. Unknown output formats disable automatic restart.
func matchesLoadedAgent(text string, args []string) bool {
	var program string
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
	return !inArgs && len(args) > 0 && program == args[0] && slices.Equal(loaded, args)
}
