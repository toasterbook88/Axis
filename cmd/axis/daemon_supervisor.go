package main

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
)

// supervisorType identifies which service manager supervises the daemon.
type supervisorType int

const (
	supervisorNone supervisorType = iota
	supervisorSystemd
	supervisorLaunchd
)

// supervisedService is what the AXIS-managed unit file or plist records about
// the daemon it launches.
type supervisedService struct {
	// execPath is the binary the service manager starts.
	execPath string
	// addr is the --addr the service passes to "daemon start" ("" if absent).
	addr string
	// Automatic restarts pin the complete managed file, including flags.
	unit     os.FileInfo
	contents [32]byte
}

// restartServiceDeps supplies the service-manager seams used by the restart
// paths. It is a var so tests can stub systemctl/launchctl.
var restartServiceDeps = defaultDaemonServiceDependencies

// detectSupervisor determines which supervisor (if any) is managing the
// daemon and what its unit file or plist records. The service-manager probe
// runs under ctx so a stalled systemctl/launchctl cannot outlive the caller.
// It is a var so tests can override it.
var detectSupervisor = func(ctx context.Context, deps daemonServiceDependencies) (supervisorType, supervisedService, error) {
	home, err := deps.homeDir()
	if err != nil {
		return supervisorNone, supervisedService{}, fmt.Errorf("resolve home directory: %w", err)
	}
	path, err := daemonServicePath(deps.goos, home)
	if err != nil {
		return supervisorNone, supervisedService{}, err
	}

	if deps.verifyLoaded {
		return inspectUpdateService(ctx, deps, path)
	}
	switch deps.goos {
	case "linux":
		// Check that the unit file exists and is AXIS-managed.
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return supervisorNone, supervisedService{}, nil
		}
		if !bytes.Contains(data, []byte(daemonServiceMarker)) {
			return supervisorNone, supervisedService{}, nil
		}
		// Check that the unit is active.
		if _, runErr := deps.run(ctx, "systemctl", "--user", "is-active", "--quiet", daemonSystemdUnit); runErr != nil {
			return supervisorNone, supervisedService{}, nil
		}
		return supervisorSystemd, serviceFromArgs(systemdExecStartArgs(string(data))), nil
	case "darwin":
		// Check that the plist exists and is AXIS-managed.
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return supervisorNone, supervisedService{}, nil
		}
		if !bytes.Contains(data, []byte(daemonServiceMarker)) {
			return supervisorNone, supervisedService{}, nil
		}
		// Check that the agent is loaded.
		domain := fmt.Sprintf("gui/%d", deps.uid())
		if _, runErr := deps.run(ctx, "launchctl", "print", domain+"/"+daemonLaunchdLabel); runErr != nil {
			return supervisorNone, supervisedService{}, nil
		}
		return supervisorLaunchd, serviceFromArgs(launchdProgramArguments(string(data))), nil
	default:
		return supervisorNone, supervisedService{}, nil
	}
}

// serviceFromArgs reads the binary and the --addr value from a service's
// argv as written by renderDaemonService.
func serviceFromArgs(args []string) supervisedService {
	if len(args) < 3 || args[1] != "daemon" || args[2] != "start" {
		return supervisedService{}
	}
	// Include persistent daemon flags in exactly the same way as the CLI.
	var cacheAddr string
	cmd, _, err := daemonStartGroup(&cacheAddr).Find(args[2:3])
	if err != nil {
		return supervisedService{}
	}
	if err := cmd.ParseFlags(args[3:]); err != nil || cmd.Flags().NArg() != 0 {
		return supervisedService{}
	}
	svc := supervisedService{execPath: args[0]}
	if cmd.Flags().Changed("addr") {
		addr, err := cmd.Flags().GetString("addr")
		if err != nil || strings.TrimSpace(addr) == "" {
			return supervisedService{}
		}
		if _, err := daemonListenAddr(addr); err != nil {
			return supervisedService{}
		}
		svc.addr = addr
	}
	return svc
}

// systemdExecStartArgs splits the ExecStart line written by renderDaemonService
// into argv, undoing systemdArgument's quoting and %-escaping.
func systemdExecStartArgs(unit string) []string {
	for line := range strings.SplitSeq(unit, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ExecStart=") {
			continue
		}
		rest := strings.TrimPrefix(line, "ExecStart=")
		var args []string
		for {
			rest = strings.TrimLeft(rest, " \t")
			if rest == "" {
				return args
			}
			var arg string
			if rest[0] == '"' {
				quoted, err := strconv.QuotedPrefix(rest)
				if err != nil {
					return args
				}
				arg, _ = strconv.Unquote(quoted)
				rest = rest[len(quoted):]
			} else if i := strings.IndexAny(rest, " \t"); i >= 0 {
				arg, rest = rest[:i], rest[i:]
			} else {
				arg, rest = rest, ""
			}
			args = append(args, strings.ReplaceAll(arg, "%%", "%"))
		}
	}
	return nil
}

// launchdProgramArguments returns the unescaped <string> values of the
// plist's ProgramArguments array.
func launchdProgramArguments(plist string) []string {
	idx := strings.Index(plist, "<key>ProgramArguments</key>")
	if idx < 0 {
		return nil
	}
	rest := plist[idx:]
	start := strings.Index(rest, "<array>")
	end := strings.Index(rest, "</array>")
	if start < 0 || end < start {
		return nil
	}
	arr := rest[start:end]
	var args []string
	for {
		i := strings.Index(arr, "<string>")
		if i < 0 {
			return args
		}
		arr = arr[i+len("<string>"):]
		j := strings.Index(arr, "</string>")
		if j < 0 {
			return args
		}
		args = append(args, html.UnescapeString(arr[:j]))
		arr = arr[j+len("</string>"):]
	}
}

// restartViaSupervisor restarts the daemon through the given supervisor.
func restartViaSupervisor(ctx context.Context, deps daemonServiceDependencies, sup supervisorType, out io.Writer) error {
	var name string
	var args []string
	switch sup {
	case supervisorSystemd:
		name = "systemctl"
		args = []string{"--user", "restart", daemonSystemdUnit}
	case supervisorLaunchd:
		domain := fmt.Sprintf("gui/%d", deps.uid())
		name = "launchctl"
		args = []string{"kickstart", "-k", domain + "/" + daemonLaunchdLabel}
	default:
		return fmt.Errorf("no supervisor available")
	}

	managerOut, err := deps.run(ctx, name, args...)
	if err != nil {
		msg := strings.TrimSpace(string(managerOut))
		if msg != "" {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	if len(managerOut) > 0 {
		fmt.Fprint(out, string(managerOut))
	}
	return nil
}

// restartSupervisedDaemon is the shared supervisor-aware restart entry point.
// It detects the active supervisor and restarts through it. If no supervisor
// is active, it falls back to the standalone restart path.
//
// update.files records the successful replacements. On update the
// service ExecStart must be among them or the restart is skipped with a
// warning. This prevents restarting a daemon that would bring back an old
// binary.
//
// wantVersion is the version the restarted daemon must report: the installed
// release after an update, or this binary's own version for a plain restart.
func restartSupervisedDaemon(ctx context.Context, deps daemonServiceDependencies, addr string, update installedUpdate, wantVersion string, out io.Writer) error {
	deps.verifyLoaded = update.files != nil
	sup, svc, err := detectSupervisor(ctx, deps)
	if err != nil {
		if deps.verifyLoaded {
			fmt.Fprintln(out, "Cannot verify the active service, skipping automatic restart.")
			return nil
		}
		return err
	}
	if sup == supervisorNone {
		if update.files != nil {
			exe, exeErr := restartSpawnExecutable()
			if exeErr != nil || !update.replaced(exe) {
				fmt.Fprintf(out, "Warning: this binary (%s) was not updated; skipping standalone daemon restart. Restart the daemon from an updated install.\n", orDefault(exe, "unknown path"))
				return nil
			}
			if !update.allowRestart(ctx, addr, out) {
				return nil
			}
			if again, _, err := detectSupervisor(ctx, deps); err != nil || again != supervisorNone || !update.replaced(exe) {
				fmt.Fprintln(out, "Service or executable changed, skipping standalone daemon restart.")
				return nil
			}
		}
		return restartStandaloneDaemon(ctx, addr, wantVersion, out, update, deps)
	}
	return restartThroughSupervisor(ctx, deps, sup, svc, addr, update, wantVersion, pollDaemonVersion, out)
}

// restartThroughSupervisor restarts a detected supervised daemon and waits
// for it to report wantVersion through poll.
func restartThroughSupervisor(ctx context.Context, deps daemonServiceDependencies, sup supervisorType, svc supervisedService, addr string, update installedUpdate, wantVersion string, poll func(context.Context, string, string, io.Writer) error, out io.Writer) error {
	// Probe and poll the actual service address, including under sudo.
	addr = orDefault(svc.addr, addr)
	if update.files != nil {
		if !update.replaced(svc.execPath) {
			fmt.Fprintf(out, "Warning: service exec path %s was not updated; skipping daemon restart\n", orDefault(svc.execPath, "unknown"))
			return nil
		}
		if !svc.literalAddress() || svc.unit == nil {
			fmt.Fprintln(out, "Cannot verify the service address or unit, skipping automatic restart.")
			return nil
		}
		if !update.allowRestart(ctx, addr, out) {
			return nil
		}
		again, current, err := detectSupervisor(ctx, deps)
		if err != nil || again != sup || !svc.sameUnit(current) || !update.replaced(current.execPath) || ctx.Err() != nil {
			fmt.Fprintln(out, "Service changed, skipping automatic restart.")
			return nil
		}
	}
	if err := restartViaSupervisor(ctx, deps, sup, out); err != nil {
		return err
	}
	return poll(ctx, addr, wantVersion, out)
}

// pollDaemonVersion polls daemon.FetchMeta until the daemon reports
// wantVersion, the deadline expires, or ctx is cancelled.
func pollDaemonVersion(ctx context.Context, addr, wantVersion string, out io.Writer) error {
	return pollForDaemonVersion(ctx, addr, wantVersion, out, func(ctx context.Context, addr string) (string, error) {
		meta, err := restartFetchMeta(ctx, addr)
		return meta.Version, err
	})
}

// pollDaemonHealthVersion is pollDaemonVersion over the unauthenticated
// /health endpoint, for callers that do not hold the daemon owner's API token.
func pollDaemonHealthVersion(ctx context.Context, addr, wantVersion string, out io.Writer) error {
	return pollForDaemonVersion(ctx, addr, wantVersion, out, func(ctx context.Context, addr string) (string, error) {
		id, err := restartFetchHealth(ctx, addr)
		return id.Version, err
	})
}

func pollForDaemonVersion(ctx context.Context, addr, wantVersion string, out io.Writer, fetchVersion func(context.Context, string) (string, error)) error {
	deadline := time.Now().Add(restartReadyDeadline)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(restartPollInterval):
			pollCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			version, err := fetchVersion(pollCtx, addr)
			cancel()
			if err == nil && version == wantVersion {
				fmt.Fprintf(out, "AXIS daemon restarted and serving current version (v%s)\n", wantVersion)
				return nil
			}
		}
	}
	return fmt.Errorf("daemon did not report expected version v%s after restart on %s", wantVersion, addr)
}

// restartAfterUpdate restarts the daemon after a successful update.
// It checks that the service exec path was among the replaced paths,
// then delegates to restartSupervisedDaemon. Under sudo it restarts the
// invoking user's service instead of root's. wantVersion is the release just
// installed; the updating binary's own version is the old one.
func restartAfterUpdate(ctx context.Context, addr string, update installedUpdate, wantVersion string, out io.Writer) error {
	deps := restartServiceDeps()
	inv, underSudo, err := lookupSudoInvoker()
	if err != nil {
		fmt.Fprintf(out, "Warning: %v; not starting a daemon as root. Restart it as the daemon's user: axis daemon restart\n", err)
		return nil
	}
	if !underSudo {
		return restartSupervisedDaemon(ctx, deps, addr, update, wantVersion, out)
	}
	return restartSudoInvokerDaemon(ctx, deps, inv, update, wantVersion, out)
}

// daemonIdentity is the build identity a running daemon reports on /health.
type daemonIdentity struct {
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	BuildClean   bool   `json:"build_clean"`
	RestartReady bool   `json:"restart_ready"`
}

// versionQueryDaemon queries the daemon's /health endpoint and returns its
// version and commit. It returns an error if the daemon is not responding.
func versionQueryDaemon(ctx context.Context, addr string) (daemonIdentity, error) {
	client, baseURLAddr := daemon.HttpClientForAddr(addr)
	// A redirect describes another endpoint, not the service we may restart.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	baseURL := daemon.NormalizeAddr(baseURLAddr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
	if err != nil {
		return daemonIdentity{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return daemonIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return daemonIdentity{}, fmt.Errorf("health check returned %s", resp.Status)
	}
	var id daemonIdentity
	if err := readIdentityJSON(resp.Body, &id); err != nil {
		return daemonIdentity{}, err
	}
	return id, nil
}
