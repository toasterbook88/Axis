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

	"github.com/spf13/cobra"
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
	pid      int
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
	if len(args) < 3 || args[0] == "" {
		return supervisedService{}
	}
	// Reuse the CLI's flags, including those inherited from both parents,
	// without constructing unrelated commands or running any hooks.
	var cacheAddr string
	root := &cobra.Command{Use: "axis"}
	bindRootFlags(root, new(bool))
	root.AddCommand(daemonStartGroup(&cacheAddr))
	cmd, rest, err := root.Find(args[1:])
	if err != nil || cmd.CommandPath() != "axis daemon start" {
		return supervisedService{}
	}
	if err := cmd.ParseFlags(rest); err != nil || cmd.Flags().NArg() != 0 || validateDaemonStart(cmd, nil) != nil {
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
	var rest string
	var inService, found bool
	for line := range strings.SplitSeq(unit, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if strings.HasSuffix(line, "\\") {
			return nil // continued directives are not emitted by AXIS
		}
		if line[0] == '[' {
			inService = line == "[Service]"
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		switch strings.TrimSpace(key) {
		case "Type":
			if inService && strings.TrimSpace(value) != "simple" {
				return nil
			}
		case "ExecStart":
			if !inService || !ok || found {
				return nil
			}
			rest, found = value, true
		}
	}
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
				return nil
			}
			arg, err = strconv.Unquote(quoted)
			rest = rest[len(quoted):]
			if err != nil || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
				return nil
			}
		} else {
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				end = len(rest)
			}
			arg, rest = rest[:end], rest[end:]
			if strings.ContainsAny(arg, "\"'\\") {
				return nil
			}
		}
		args = append(args, strings.ReplaceAll(arg, "%%", "%"))
	}
}

// launchdProgramArguments returns the unescaped <string> values of the
// plist's ProgramArguments array.
func launchdProgramArguments(plist string) []string {
	if strings.Count(plist, "<key>ProgramArguments</key>") != 1 || strings.Contains(plist, "<key>Program</key>") {
		return nil
	}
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
			return nil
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
	if update.files != nil {
		if sup == supervisorNone {
			return update.restartStandalone(ctx, deps, addr, wantVersion, out)
		}
		return update.restartThroughSupervisor(ctx, deps, sup, svc, wantVersion, out)
	}
	if sup == supervisorNone {
		return restartStandaloneDaemon(ctx, addr, wantVersion, out)
	}
	if svc.execPath == "" {
		return fmt.Errorf("cannot determine daemon command and address for managed service")
	}
	if err := restartViaSupervisor(ctx, deps, sup, out); err != nil {
		return err
	}
	return pollDaemonVersion(ctx, orDefault(svc.addr, addr), wantVersion, out)
}

// pollDaemonVersion polls daemon.FetchMeta until the daemon reports
// wantVersion, the deadline expires, or ctx is cancelled.
func pollDaemonVersion(ctx context.Context, addr, wantVersion string, out io.Writer) error {
	return pollForDaemonVersion(ctx, addr, wantVersion, out, func(ctx context.Context, addr string) (string, error) {
		meta, err := restartFetchMeta(ctx, addr)
		return meta.Version, err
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
	PublicationID string    `json:"publication_id"`
	CollectedAt   time.Time `json:"cache_collected_at"`
	RefreshCount  int64     `json:"refresh_count"`
	StartedAt     time.Time `json:"started_at"`
	Version       string    `json:"version"`
	Commit        string    `json:"commit"`
	BuildClean    bool      `json:"build_clean"`
	RestartReady  bool      `json:"restart_ready"`
	CacheReady    bool      `json:"cache_ready"`
	CacheStale    bool      `json:"cache_stale"`
	CacheError    string    `json:"cache_last_error"`
	Status        string    `json:"status"`
	Name          string    `json:"name"`
}

func (id daemonIdentity) consistent() bool {
	return (id.Name == "" || id.Name == "axis") && (id.Status == "" || id.Status == "ok") &&
		(!id.RestartReady || id.CacheReady && !id.CacheStale && id.CacheError == "")
}

// versionQueryDaemon queries the daemon's /health endpoint and returns its
// version and commit. It returns an error if the daemon is not responding.
func versionQueryDaemon(ctx context.Context, addr string) (daemonIdentity, error) {
	var id daemonIdentity
	err := queryDaemonIdentity(ctx, addr, "/health", "", &id)
	return id, err
}

// Keep both observations on the exact endpoint. Never follow redirects
// or silently accept conflicting identity fields.
func queryDaemonIdentity(ctx context.Context, addr, endpoint, token string, dst any) error {
	client, baseURLAddr := daemon.HttpClientForAddr(addr)
	// A TCP connection to the old daemon can outlive a listener handoff.
	// Unix sockets already have a dedicated non-pooling transport.
	if client.Transport == nil {
		client.Transport = &http.Transport{DisableKeepAlives: true}
	}
	// A redirect describes another endpoint, not the service we may restart.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	baseURL := daemon.NormalizeAddr(baseURLAddr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+endpoint, nil)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon identity request returned %s", resp.Status)
	}
	return readIdentityJSON(resp.Body, dst)
}
