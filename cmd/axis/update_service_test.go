package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestUpdateServiceMustStayLoaded(t *testing.T) {
	for _, change := range []string{"flags", "file", "environment"} {
		t.Run(change, func(t *testing.T) {
			home := t.TempDir()
			exe := writeOldBinary(t, home, "axis")
			original := exe + " daemon start --addr /custom.sock --refresh 1m"
			writeManagedUnit(t, home, original)
			path, _ := daemonServicePath("linux", home)
			h := &sudoRestartHarness{goos: "linux", inv: sudoInvoker{name: "op", uid: 1000, home: home}}
			h.install(t)
			u := fixtureUpdate(t, exe)
			before := probeUpdateHealth
			called := false
			probeUpdateHealth = func(ctx context.Context, addr string) (daemonIdentity, error) {
				if !called {
					called = true
					switch change {
					case "flags":
						writeManagedUnit(t, home, exe+" daemon start --addr /custom.sock --refresh 2m --pprof")
					case "file":
						if err := os.Rename(path, path+".prior"); err != nil {
							t.Fatal(err)
						}
						writeManagedUnit(t, home, original)
					case "environment":
						writeManagedUnit(t, home, original+"\nEnvironment=EXAMPLE=updated")
					}
				}
				return before(ctx, addr)
			}
			var out bytes.Buffer
			err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), &out)
			if err != nil || !called || strings.Contains(strings.Join(h.calls, "\n"), " restart ") || !strings.Contains(out.String(), "skipping") {
				t.Fatalf("changed unit: %v %v %s", err, h.calls, out.String())
			}
		})
	}
}

func TestUpdateServiceNeedsLiteralAddress(t *testing.T) {
	for _, flags := range []string{"", "\nEnvironment=AXIS_HOME=/example", " --addr=unix:///example.sock", " --addr=http://127.0.0.1:8080", " --addr=./example.sock"} {
		home := t.TempDir()
		exe := writeOldBinary(t, home, "axis")
		writeManagedUnit(t, home, exe+" daemon start"+flags)
		h := &sudoRestartHarness{goos: "linux", inv: sudoInvoker{name: "op", uid: 1000, home: home}}
		h.install(t)
		u := fixtureUpdate(t, exe)
		probeUpdateHealth = func(context.Context, string) (daemonIdentity, error) {
			t.Errorf("probed uncertain service address: %q", flags)
			return daemonIdentity{}, errors.New("unexpected probe")
		}
		reportUpdateDaemon(t.Context(), io.Discard, u.tags, fixtureBuild(current()))
		if err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), io.Discard); err != nil {
			t.Error(err)
		}
	}
}

func TestUpdateServiceAbsenceRequiresConsistentEvidence(t *testing.T) {
	home := t.TempDir()
	path, _ := daemonServicePath("linux", home)
	const absent = "LoadState=not-found\nActiveState=inactive\nNeedDaemonReload=no\nDropInPaths=\nExecStart=\nFragmentPath=\nMainPID=0\n"
	for _, tc := range []struct {
		reply string
		err   error
		valid bool
	}{
		{absent, nil, true},
		{absent, context.DeadlineExceeded, false},
		{absent, errors.New("manager error"), false},
		{"LoadState=not-found\nActiveState=inactive\n", nil, false},
		{strings.Replace(absent, "Reload=no", "Reload=yes", 1), nil, false},
		{strings.Replace(absent, "DropInPaths=", "DropInPaths=/other", 1), nil, false},
		{strings.Replace(absent, "ExecStart=", "ExecStart=/other", 1), nil, false},
		{strings.Replace(absent, "FragmentPath=", "FragmentPath=/other", 1), nil, false},
	} {
		deps := daemonServiceDependencies{goos: "linux", run: func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.reply), tc.err }}
		sup, _, err := inspectUpdateService(t.Context(), deps, path)
		if sup != supervisorNone || (err == nil) != tc.valid {
			t.Errorf("uncertain manager reply accepted: %q %v => %v", tc.reply, tc.err, err)
		}
	}
}

func TestUpdateServiceSpecialFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "example.service")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, _, err := inspectUpdateService(ctx, daemonServiceDependencies{goos: "linux"}, path)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("FIFO counted as missing service")
		}
	case <-ctx.Done():
		if f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0600); err == nil {
			f.Close()
		}
		t.Error("opening service file blocked on FIFO")
	}
}

func TestUpdateAgentRequiresRunningJobAndPlist(t *testing.T) {
	home := t.TempDir()
	exe := writeOldBinary(t, home, "axis")
	plist, err := renderDaemonService("darwin", exe, "/custom.sock", "1m", home)
	if err != nil {
		t.Fatal(err)
	}
	path, _ := daemonServicePath("darwin", home)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, plist, 0600); err != nil {
		t.Fatal(err)
	}
	args := launchdProgramArguments(string(plist))
	argv := "program = " + exe + "\narguments = {\n" + strings.Join(args, "\n") + "\n}\n"
	valid := "path = " + path + "\nstate = running\npid = 111\n" + argv
	for _, reply := range []string{valid, argv, strings.Replace(valid, "running", "waiting", 1), strings.Replace(valid, path, path+".other", 1), valid + "state = waiting\n"} {
		deps := daemonServiceDependencies{goos: "darwin", uid: func() int { return 501 }, run: func(context.Context, string, ...string) ([]byte, error) { return []byte(reply), nil }}
		sup, _, err := inspectUpdateService(t.Context(), deps, path)
		if (err == nil && sup == supervisorLaunchd) != (reply == valid) {
			t.Errorf("inconclusive launch agent accepted or valid agent lost: %v %q", err, reply)
		}
	}
}

func TestUpdateJobFieldsStayAtJobScope(t *testing.T) {
	label := "gui/501/" + daemonLaunchdLabel
	args := []string{"/opt/axis", "daemon", "start", "--addr", "/service.sock"}
	const path = "/example.plist"
	job := label + " = {\n\tstate = running\n\tpid = 111\n\tpath = " + path + "\n\tprogram = " + args[0] +
		"\n\targuments = {\n\t\t" + strings.Join(args, "\n\t\t") + "\n\t}\n\tother = {\n\t\tstate = active\n\t\tpid = 222\n\t}\n}\n"
	if got := loadedAgentPID(job, label, path, args); got != 111 {
		t.Fatalf("job PID = %d", got)
	}
	for _, invalid := range []string{
		strings.Replace(job, "\tpid = 111\n", "", 1),
		strings.Replace(job, "program = /opt/axis", "program = /opt/axis ", 1),
		strings.Replace(job, "/service.sock\n", "/service.sock \n", 1),
		strings.Replace(job, label, "gui/501/another", 1),
		strings.TrimSuffix(job, "}\n"),
	} {
		if got := loadedAgentPID(invalid, label, path, args); got != 0 {
			t.Errorf("accepted job %q with PID %d", invalid, got)
		}
	}
}

func TestUpdateRequiresOneCompleteStart(t *testing.T) {
	const start = "[Service]\nExecStart=/opt/axis daemon start --addr /service.sock"
	for _, suffix := range []string{" \"truncated", "\nExecStart=", "\nExecStart = /opt/other", " \\\n  --addr /other.sock"} {
		if got := systemdExecStartArgs(start + suffix); len(got) != 0 {
			t.Errorf("accepted %q for suffix %q", got, suffix)
		}
	}
	for _, line := range []string{
		"/opt/axis --no-color daemon start --addr /custom.sock",
		"/opt/axis daemon --cache-addr /cache.sock start --addr /custom.sock",
	} {
		if svc := serviceFromArgs(strings.Fields(line)); svc.addr != "/custom.sock" {
			t.Errorf("lost address from %q", line)
		}
	}
}

func TestUpdateRequiresUsableStartCommand(t *testing.T) {
	base := []string{"/opt/axis", "daemon", "start", "--addr", "/service.sock"}
	for _, duration := range []string{"0s", "-1m", "invalid", "1m"} {
		args := append(base, "--refresh", duration)
		svc := serviceFromArgs(args)
		if (svc.execPath != "") != (duration == "1m") {
			t.Errorf("validation of %q produced %+v", duration, svc)
		}
	}
	prefix := "{ path=" + base[0] + " ; argv[]=" + strings.Join(base, " ") + " ;"
	for suffix, want := range map[string]bool{
		" ignore_errors=no ; }": true,
		" ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=111 ; code=(null) ; status=0/0 }":                         true,
		" ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=222 ; code=(null) ; status=0/0 }":                         false,
		" ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=111 ; code=exited ; status=1/FAILURE }":                   false,
		" ignore_errors=no ; start_time=[n/a] ; stop_time=[Sun 2024-01-01 00:00:00 UTC] ; pid=111 ; code=(null) ; status=0/0 }": false,
		"": false, " }": false, " ignore_errors=no": false, " ignore_errors=no ; } trailing": false,
		" ignore_errors=yes ; }": false, " ignore_errors=no ; pid=1 ; pid=2 ; }": false,
	} {
		if got := matchesLoadedCommand(prefix+suffix, base, 111); got != want {
			t.Errorf("result for %q: %v", suffix, got)
		}
	}
}

func TestUpdateDoesNotRestartFromNonExecutableFile(t *testing.T) {
	file := writeOldBinary(t, t.TempDir(), "axis")
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	h := &updateRestartHarness{supervisor: supervisorSystemd, service: supervisedService{execPath: file, addr: "/service.sock"}}
	h.install(t)
	u := fixtureUpdate(t, file)
	if err := restartAfterUpdate(t.Context(), "/default.sock", u, current(), io.Discard); err != nil || len(h.calls()) != 0 {
		t.Fatalf("restart from non-executable: %v calls=%v", err, h.calls())
	}
}
