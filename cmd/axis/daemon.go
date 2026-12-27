package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/mesh"
	"github.com/toasterbook88/axis/internal/procutil"
	"github.com/toasterbook88/axis/internal/ui"
)

// Share the start command and its inherited flags with service inspection.
func daemonStartGroup(cacheAddr *string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the local AXIS daemon lifecycle and cache",
	}
	cmd.PersistentFlags().StringVar(cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS API daemon cache (Unix socket or TCP host:port)")
	cmd.AddCommand(daemonStartCmd())
	return cmd
}

func daemonCmd() *cobra.Command {
	var cacheAddr string
	cmd := daemonStartGroup(&cacheAddr)
	cmd.AddCommand(daemonServiceCmd())
	cmd.AddCommand(&cobra.Command{
		Use:   "status",
		Short: "Show local AXIS daemon health and staleness",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()

			meta, err := daemon.FetchMeta(ctx, cacheAddr)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "daemon not responding on %s: %v\n", cacheAddr, err)
				return err
			}

			status := "fresh"
			ok := true
			var warnings []machineWarning
			switch {
			case meta.Version == "":
				status = "incompatible"
				ok = false
				warnings = append(warnings, machineWarning{
					Kind:    "daemon_version",
					Message: "daemon metadata is missing version information; restart axis serve from current main",
				})
			case meta.LedgerUnavailable:
				status = "ledger-unavailable"
				ok = false
				warnings = append(warnings, machineWarning{
					Kind:    "reservation_ledger",
					Message: "daemon could not load the reservation ledger; restore ledger availability and refresh",
				})
			case !meta.Ready:
				status = "unavailable"
				ok = false
				warnings = append(warnings, machineWarning{
					Kind:    "daemon_cache",
					Message: "daemon cache is not ready; run axis daemon refresh",
				})
			case meta.Stale:
				status = "stale"
				ok = false
				warnings = append(warnings, machineWarning{
					Kind:    "daemon_cache",
					Message: "daemon cache is stale; restart axis serve or run axis daemon refresh",
				})
			case meta.LastError != "":
				status = "degraded"
				ok = false
				warnings = append(warnings, machineWarning{
					Kind:    "daemon_refresh",
					Message: meta.LastError,
				})
			}
			if meta.MeshRestartRequired {
				warnings = append(warnings, meshRestartWarning(meta))
			}
			// The envelope is the diagnostic. Emit it first; a write failure
			// outranks the health disposition because the caller has no
			// payload to act on (GUD-002).
			if writeErr := writeMachineOutput(cmd.OutOrStdout(), "daemon status", status, ok, meta, warnings); writeErr != nil {
				return writeErr
			}
			if !ok {
				return ExitCodeError{
					Code:    ExitErrCommandFail,
					Message: fmt.Sprintf("daemon cache is %s on %s", status, cacheAddr),
				}
			}
			return nil
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "mesh",
		Short: "Show gossip mesh peers from the local daemon",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()

			peers, err := fetchDaemonMesh(ctx, cacheAddr)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "mesh query failed: %v\n", err)
				return err
			}
			return printMeshPeers(cmd, peers)
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "invalidate",
		Short: "Invalidate the local AXIS daemon snapshot cache",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()

			if err := invalidateDaemonCache(ctx, cacheAddr); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "AXIS daemon cache invalidated")
			return err
		},
	})

	cmd.AddCommand(&cobra.Command{
		Use:   "refresh",
		Short: "Refresh the local AXIS daemon snapshot cache now",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), daemonRefreshTimeout)
			defer cancel()

			if err := refreshDaemonCache(ctx, cacheAddr); err != nil {
				return err
			}
			_, err := fmt.Fprintln(cmd.OutOrStdout(), "AXIS daemon cache refreshed")
			return err
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "restart",
		Short: "Restart the AXIS daemon on the target address from the current binary",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()
			return restartDaemon(ctx, cacheAddr, cmd.OutOrStdout())
		},
	})

	return cmd
}

func daemonStartCmd() *cobra.Command {
	var addr string
	var refreshInterval time.Duration
	var pprof bool

	cmd := &cobra.Command{
		Use:     "start",
		Short:   "Start the local AXIS daemon HTTP API with background snapshot refresh",
		PreRunE: validatePositiveDuration("refresh", &refreshInterval),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runServeCommand(cmd.OutOrStdout(), addr, refreshInterval, pprof)
		},
	}

	cmd.Flags().StringVar(&addr, "addr", api.DefaultAddr(), "Listen address for the local AXIS API (Unix socket or TCP host:port)")
	cmd.Flags().DurationVar(&refreshInterval, "refresh", time.Minute, "Background snapshot refresh interval")
	cmd.Flags().BoolVar(&pprof, "pprof", false, "Expose /debug/pprof profiling endpoints")
	return cmd
}

// Allow the daemon a full sweep plus time to return its response.
const daemonRefreshTimeout = daemon.RefreshTimeout + 5*time.Second

func newDaemonRequest(ctx context.Context, addr, method, path string, query url.Values) (*http.Request, *http.Client, error) {
	// newDaemonRequest attaches the cluster bearer to the target; refuse
	// off-box addresses unless the break-glass env is set (shared gate).
	if err := auth.RefuseOffBoxBearer(addr); err != nil {
		return nil, nil, err
	}
	client, baseURLAddr := daemon.HttpClientForAddr(addr)
	// Refresh waits for a full sweep. This request owns the client and the
	// caller context can still cancel earlier than the CLI's hard limit.
	if method == http.MethodPost && path == "/refresh" {
		client.Timeout = daemonRefreshTimeout
	}
	baseURL := daemon.NormalizeAddr(baseURLAddr)
	u := baseURL + path
	if query != nil {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, nil, err
	}

	token, err := auth.LoadOrGenerateToken()
	if err != nil {
		return nil, nil, fmt.Errorf("loading api token: %w", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req, client, nil
}

func fetchDaemonMesh(ctx context.Context, addr string) ([]mesh.Peer, error) {
	// /v2/mesh, not /mesh: the production mux serves the v2 path and has done
	// since before v0.15.0, so this works against already-running daemons
	// without a restart. /mesh is now registered as an alias too.
	req, client, err := newDaemonRequest(ctx, addr, http.MethodGet, "/v2/mesh", nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			return nil, fmt.Errorf("mesh query failed: %s", resp.Status)
		}
		return nil, fmt.Errorf("mesh query failed: %s: %s", resp.Status, msg)
	}

	var payload struct {
		Peers []mesh.Peer `json:"peers"`
		Count int         `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decoding mesh response: %w", err)
	}
	return payload.Peers, nil
}

const maxMeshPeersDisplayed = 50

func printMeshPeers(cmd *cobra.Command, peers []mesh.Peer) error {
	var rendered strings.Builder
	out := &rendered
	if len(peers) == 0 {
		fmt.Fprintln(out, "No active mesh peers.")
		_, err := fmt.Fprint(cmd.OutOrStdout(), rendered.String())
		return err
	}

	tbl := ui.NewTable("NAME", "HOSTNAME", "STATE", "SOURCE", "LAST SEEN")
	displayed := peers
	remaining := 0
	if len(peers) > maxMeshPeersDisplayed {
		displayed = peers[:maxMeshPeersDisplayed]
		remaining = len(peers) - maxMeshPeersDisplayed
	}
	for _, p := range displayed {
		tbl.AddRow(p.Name, p.Hostname, p.State.String(), p.Source, humanizeTime(p.LastSeen))
	}
	fmt.Fprintf(out, "%s (%d peers)\n\n", ui.Bold("MESH PEERS"), len(peers))
	tbl.Render(out)
	if remaining > 0 {
		fmt.Fprintf(out, "\n... and %d more peers not shown\n", remaining)
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), rendered.String())
	return err
}

func humanizeTime(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	d := time.Since(t)
	if d < 0 {
		return "just now"
	}
	if d < time.Minute {
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func invalidateDaemonCache(ctx context.Context, addr string) error {
	req, client, err := newDaemonRequest(ctx, addr, http.MethodPost, "/invalidate", nil)
	if err != nil {
		return err
	}
	return doDaemonActionWithClient(client, req, "daemon invalidate failed")
}

func refreshDaemonCache(ctx context.Context, addr string) error {
	return refreshDaemonCacheWithTrigger(ctx, addr, "")
}

func refreshDaemonCacheWithTrigger(ctx context.Context, addr, trigger string) error {
	var query url.Values
	if trigger != "" {
		normalized, err := daemon.NormalizeRefreshTrigger(trigger)
		if err != nil {
			return err
		}
		query = url.Values{}
		query.Set("trigger", normalized)
	}
	req, client, err := newDaemonRequest(ctx, addr, http.MethodPost, "/refresh", query)
	if err != nil {
		return err
	}
	return doDaemonActionWithClient(client, req, "daemon refresh failed")
}

func doDaemonActionWithClient(client *http.Client, req *http.Request, prefix string) error {
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNoContent {
		return nil
	}

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return fmt.Errorf("%s: %s", prefix, resp.Status)
	}
	return fmt.Errorf("%s: %s: %s", prefix, resp.Status, msg)
}

// restartDaemon restarts the daemon and expects it to report this binary's
// own version (axis daemon restart).
func restartDaemon(ctx context.Context, addr string, out io.Writer) error {
	return restartDaemonExpecting(ctx, addr, daemon.Version, out)
}

// restartDaemonExpecting restarts the daemon unless it already serves
// wantVersion, then waits for it to report wantVersion. After an update,
// wantVersion is the installed release, not this (old) binary's version.
func restartDaemonExpecting(ctx context.Context, addr, wantVersion string, out io.Writer) error {
	// Check if a supervisor is active; if so, restart through it.
	deps := restartServiceDeps()
	sup, _, err := detectSupervisor(ctx, deps)
	if err != nil {
		return err
	}
	if sup != supervisorNone {
		return restartSupervisedDaemon(ctx, deps, addr, installedUpdate{}, wantVersion, out)
	}

	return restartStandaloneDaemon(ctx, addr, wantVersion, out, installedUpdate{}, deps)
}

// The caller has resolved the supervisor. Do not restart through a
// different service here without the update's path and identity guards.
func restartStandaloneDaemon(ctx context.Context, addr, wantVersion string, out io.Writer, update installedUpdate, deps daemonServiceDependencies) error {
	listenAddr, err := daemonListenAddr(addr)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	metaCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	meta, metaErr := restartFetchMeta(metaCtx, listenAddr)
	cancel()
	if metaErr == nil {
		if daemonIsServing(meta, wantVersion) {
			fmt.Fprintf(out, "AXIS daemon already fresh on %s\n", listenAddr)
			return nil
		}
		// A current-version, not-stale, error-free daemon that is simply not
		// ready yet is still starting. Give it one bounded grace window before
		// any terminate/start cycle, so repeated restarts cannot churn a
		// daemon that was about to come up on its own. Wrong-version or stale
		// daemons get no grace (GUD-004): they must be replaced, not waited on.
		if daemonIsStartingUp(meta, wantVersion) {
			ready, waitErr := awaitDaemonServing(ctx, listenAddr, restartGraceWindow, wantVersion)
			if waitErr != nil {
				return waitErr
			}
			if ready {
				fmt.Fprintf(out, "AXIS daemon became ready on %s\n", listenAddr)
				return nil
			}
		}
	}

	pid, err := restartFindPID(listenAddr)
	if err != nil {
		return err
	}

	if update.files != nil {
		// A grace window or health call may outlive the original check.
		again, _, svcErr := detectSupervisor(ctx, deps)
		exe, exeErr := restartSpawnExecutable()
		if svcErr != nil || again != supervisorNone || exeErr != nil || !update.replaced(exe) {
			fmt.Fprintln(out, "Service or executable changed, skipping standalone daemon restart.")
			return nil
		}
	}
	switch {
	case metaErr == nil && pid > 0:
		fmt.Fprintf(out, "Sending SIGTERM to AXIS daemon PID %d on %s\n", pid, listenAddr)
		if err := restartTerminate(pid, out); err != nil {
			return err
		}
	case metaErr == nil && pid == 0:
		return fmt.Errorf("daemon metadata found on %s but no listener PID could be identified", listenAddr)
	case metaErr != nil && pid > 0:
		return fmt.Errorf("address %s is already in use but daemon metadata could not be read; refusing automatic restart", listenAddr)
	default:
		fmt.Fprintf(out, "No daemon responding on %s; starting fresh\n", listenAddr)
	}

	spawnedPID, err := restartSpawnDaemon(listenAddr)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Fresh daemon started (PID %d) on %s\n", spawnedPID, listenAddr)

	deadline := time.Now().Add(restartReadyDeadline)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(restartPollInterval):
			pollCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			meta, err := restartFetchMeta(pollCtx, listenAddr)
			cancel()
			if err == nil && daemonIsServing(meta, wantVersion) {
				fmt.Fprintln(out, "AXIS daemon is fresh and serving current snapshot")
				return nil
			}
		}
	}

	return fmt.Errorf("daemon did not become ready in time on %s", listenAddr)
}

func daemonListenAddr(addr string) (string, error) {
	if strings.HasPrefix(addr, "/") || strings.HasPrefix(addr, "unix://") {
		return strings.TrimPrefix(addr, "unix://"), nil
	}
	normalized := daemon.NormalizeAddr(addr)
	u, err := url.Parse(normalized)
	if err != nil {
		return "", fmt.Errorf("invalid daemon address %q: %w", addr, err)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid daemon address %q", addr)
	}
	if _, _, err := net.SplitHostPort(u.Host); err != nil {
		return "", fmt.Errorf("invalid daemon address %q: %w", addr, err)
	}
	return u.Host, nil
}

func findDaemonPID(addr string) (int, error) {
	if strings.HasPrefix(addr, "/") {
		// Use fuser to find the process holding the unix socket. fuser writes
		// PIDs to stdout and extra info to stderr.
		out, err := procutil.Command("fuser", addr).Output()
		if err != nil {
			// fuser is absent on macOS and minimal images; fall back to lsof,
			// which is portable and understands socket paths (-Fp prints "p<pid>").
			out, err = procutil.Command("lsof", "-Fp", "--", addr).Output()
			if err != nil {
				// Not an error if neither tool is available or no process is found.
				return 0, nil
			}
		}
		fields := strings.FieldsSeq(string(out))
		for f := range fields {
			clean := strings.TrimPrefix(strings.TrimSpace(f), "p")
			if pid, err := strconv.Atoi(clean); err == nil && pid > 0 {
				return pid, nil
			}
		}
		return 0, nil
	}

	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0, fmt.Errorf("split host/port: %w", err)
	}

	out, err := procutil.Command("lsof", "-nP", "-iTCP:"+port, "-sTCP:LISTEN", "-Fp").Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			return 0, nil
		}
		return 0, fmt.Errorf("lsof lookup failed: %w", err)
	}

	for line := range strings.SplitSeq(string(out), "\n") {
		if !strings.HasPrefix(line, "p") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimPrefix(line, "p"))
		if err == nil {
			return pid, nil
		}
	}
	return 0, nil
}

func terminatePID(pid int, out io.Writer) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("sigterm pid %d: %w", pid, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	if !pidAlive(pid) {
		return nil
	}

	fmt.Fprintf(out, "Daemon PID %d did not exit after SIGTERM; sending SIGKILL\n", pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("sigkill pid %d: %w", pid, err)
	}

	deadline = time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}

	if pidAlive(pid) {
		return fmt.Errorf("pid %d is still alive after SIGKILL", pid)
	}
	return nil
}

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Seams for daemon restart, so readiness and restart-cycle behavior can be
// tested without spawning real daemons or signalling real processes.
var (
	restartFetchMeta   = daemon.FetchMeta
	restartFetchHealth = versionQueryDaemon
	restartFindPID     = findDaemonPID
	restartTerminate   = terminatePID
	restartSpawnDaemon = spawnFreshDaemon
	// restartSpawnExecutable is the binary spawnFreshDaemon starts.
	restartSpawnExecutable = os.Executable
	restartGraceWindow     = 3 * time.Second
	restartPollInterval    = 300 * time.Millisecond
	restartReadyDeadline   = 10 * time.Second
)

// spawnFreshDaemon starts a detached `axis serve` on addr and returns its PID.
func spawnFreshDaemon(listenAddr string) (int, error) {
	exe, err := restartSpawnExecutable()
	if err != nil {
		return 0, fmt.Errorf("cannot resolve current binary: %w", err)
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return 0, fmt.Errorf("open %s: %w", os.DevNull, err)
	}
	defer devNull.Close()

	serveCmd := exec.Command(exe, "serve", "--addr", listenAddr)
	serveCmd.Stdin = devNull
	serveCmd.Stdout = devNull
	serveCmd.Stderr = devNull
	serveCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := serveCmd.Start(); err != nil {
		return 0, fmt.Errorf("failed to start fresh daemon: %w", err)
	}
	return serveCmd.Process.Pid, nil
}

// daemonIsServing reports whether metadata describes a daemon that is
// safe to leave running: exactly wantVersion, ready, not stale,
// and with no last refresh error. This is the single readiness predicate used
// by both the restart short-circuit and the post-restart readiness poll, so
// the two can never disagree about what "fresh" means.
//
// Version equality is exact by design (GUD-004). On installations where the CLI
// and the supervised daemon execute different filesystem paths, a merely
// "ready" daemon may be running an older binary; accepting it would let the two
// silently desynchronize.
//
// A daemon waiting for a restart to apply nodes.yaml mesh settings is never
// "current": axis daemon restart is the fix those warnings print.
func daemonIsServing(meta daemon.Metadata, wantVersion string) bool {
	return meta.Version == wantVersion && meta.Ready && !meta.LedgerUnavailable && !meta.Stale && meta.LastError == "" && !meta.MeshRestartRequired
}

// daemonIsStartingUp reports whether metadata describes wantVersion in a
// transient not-yet-ready state, as opposed to a daemon that is wrong-version,
// stale, or reporting an error. Only this state earns a grace period.
func daemonIsStartingUp(meta daemon.Metadata, wantVersion string) bool {
	return meta.Version == wantVersion && !meta.Ready && !meta.LedgerUnavailable && !meta.Stale && meta.LastError == "" && !meta.MeshRestartRequired
}

// awaitDaemonServing polls until the daemon reports it is serving current, the
// window expires, or ctx is cancelled. It reports whether the daemon became
// ready; a cancelled context is returned as an error so the caller aborts
// instead of restarting.
func awaitDaemonServing(ctx context.Context, listenAddr string, window time.Duration, wantVersion string) (bool, error) {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(restartPollInterval):
			pollCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			meta, err := restartFetchMeta(pollCtx, listenAddr)
			cancel()
			if err == nil && daemonIsServing(meta, wantVersion) {
				return true, nil
			}
		}
	}
	return false, nil
}

// meshRestartWarning reports nodes.yaml mesh settings that wait for a daemon
// restart. It is advisory: the running mesh keeps its last valid settings.
func meshRestartWarning(meta daemon.Metadata) machineWarning {
	return machineWarning{
		Kind:    "mesh_restart_required",
		Message: "nodes.yaml mesh settings are not applied until the daemon restarts (" + meta.MeshRestartReason + "); run axis daemon restart",
	}
}
