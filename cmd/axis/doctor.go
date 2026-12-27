package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/discovery"
	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/mcpclient"
	"github.com/toasterbook88/axis/internal/netutil"
	"github.com/toasterbook88/axis/internal/procutil"
	"github.com/toasterbook88/axis/internal/transport"
	"github.com/toasterbook88/axis/internal/ui"
)

var doctorConfigPath = config.DefaultConfigPath
var loadDoctorConfig = config.Load

// newDoctorSSHExecutor builds an SSH executor from the node's dial plan
// (primary + endpoint fallbacks). Shared by connect checks and shell probes.
func newDoctorSSHExecutor(node config.NodeConfig) *transport.SSHExecutor {
	spec := node.SSHDialSpec()
	return transport.NewSSHExecutorFromDial(spec.Host, spec.Port, spec.User, spec.DialTimeoutSec, spec.Fallbacks)
}

// doctorNodeIsLocal reports whether a seed entry refers to this machine.
// Overridable in tests; production uses endpoint-aware NodeConfig.IsLocal().
var doctorNodeIsLocal = func(n config.NodeConfig) bool {
	return n.IsLocal()
}

func doctorLocalShell() string {
	if sh := strings.TrimSpace(os.Getenv("SHELL")); sh != "" {
		return sh
	}
	return "unknown"
}

var doctorCheckNodeSSH = func(ctx context.Context, node config.NodeConfig) error {
	sshExec := newDoctorSSHExecutor(node)
	defer sshExec.Close()
	return sshExec.Connect(ctx)
}

func doctorSSHDialBudget(spec config.SSHDialSpec) time.Duration {
	perAttempt := spec.DialTimeoutSec
	if perAttempt <= 0 {
		perAttempt = 8
	}
	attempts := 1 + len(spec.Fallbacks)
	return time.Duration(perAttempt*attempts) * time.Second
}

// doctorBackendStatus is the result of a local AI backend probe.
type doctorBackendStatus struct {
	Installed     bool
	Running       bool
	Port          int
	ResidentCount int
	Err           error
}

var doctorProbeLlamaServer = func(ctx context.Context) doctorBackendStatus {
	return runBackendProbeScript(ctx, facts.LlamaServerDiscoveryScript)
}

var doctorProbeMLX = func(ctx context.Context) doctorBackendStatus {
	return runBackendProbeScript(ctx, facts.MLXDiscoveryScript)
}

var doctorProbeOllama = func(ctx context.Context) doctorBackendStatus {
	return runBackendProbeScript(ctx, facts.OllamaDiscoveryScript)
}

var doctorProbeHTTP = probeDoctorMCPEndpoint

// probeDoctorMCPEndpoint probes an http MCP server with the headers and TLS pin
// the MCP client would use: ${VAR} header expansion, bearer_token_env/file, and
// tls_cert_fingerprint. Probing with the raw config reported 401s and x509
// errors for servers the client reaches fine.
func probeDoctorMCPEndpoint(ctx context.Context, mcpCfg config.MCPServerConfig, allowedHosts []string) (int, error) {
	headers, err := mcpclient.ResolveHeaders(mcpCfg)
	if err != nil {
		return 0, fmt.Errorf("resolve headers: %w", err)
	}
	tlsCfg, err := mcpclient.PinnedTLSConfig(mcpCfg)
	if err != nil {
		return 0, err
	}
	return probeDoctorHTTPEndpoint(ctx, mcpCfg.URL, headers, allowedHosts, tlsCfg)
}

const (
	maxDoctorHTTPRedirects = 10
	doctorHTTPProbeTimeout = 5 * time.Second
)

// probeDoctorHTTPEndpoint probes rawURL through the guarded doctor transport.
// A nil tlsCfg keeps the default system-root verification.
func probeDoctorHTTPEndpoint(ctx context.Context, rawURL string, headers map[string]string, allowedHosts []string, tlsCfg *tls.Config) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, doctorHTTPProbeTimeout)
	defer cancel()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return 0, fmt.Errorf("invalid URL: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return 0, fmt.Errorf("URL must use http or https scheme")
	}
	host := parsed.Hostname()
	if host == "" {
		return 0, fmt.Errorf("URL must include a host")
	}
	transport := &http.Transport{}
	if defaults, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = defaults.Clone()
	}
	// Probe directly: a proxy could resolve the destination independently and
	// bypass the dial-time address policy. Keep the URL intact for Host and TLS.
	transport.Proxy = nil
	if tlsCfg != nil {
		transport.TLSClientConfig = tlsCfg
	}
	//lint:ignore SA1019 Clear the legacy hook so TLS cannot bypass guarded DialContext.
	transport.DialTLS = nil
	transport.DialTLSContext = nil
	dialOutbound := netutil.NewOutboundDialer(allowedHosts)
	transport.DialContext = func(_ context.Context, network, address string) (net.Conn, error) {
		// Transport may detach its dial context for connection reuse. This
		// one-probe transport must honor the endpoint's deadline and cancellation.
		return dialOutbound(ctx, network, address)
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   doctorHTTPProbeTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxDoctorHTTPRedirects {
				return fmt.Errorf("stopped after %d redirects", maxDoctorHTTPRedirects)
			}
			origin := via[0].URL
			if req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	// A successful Streamable HTTP GET may stay open indefinitely. The
	// response headers already prove routing/authentication; do not drain SSE.
	if mediaType != "text/event-stream" {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	}

	// Streamable HTTP MCP endpoints commonly return 405/406/400 on a bare GET,
	// which still proves DNS, TLS, and listener routing succeeded.
	if (resp.StatusCode >= 200 && resp.StatusCode < 300) ||
		resp.StatusCode == http.StatusBadRequest ||
		resp.StatusCode == http.StatusMethodNotAllowed ||
		resp.StatusCode == http.StatusNotAcceptable {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("HTTP %d", resp.StatusCode)
}

// formatResidentModelCount returns a human-readable model count suffix.
func formatResidentModelCount(n int) string {
	switch n {
	case 0:
		return ", no models loaded"
	case 1:
		return ", 1 model loaded"
	default:
		return fmt.Sprintf(", %d models loaded", n)
	}
}

// runBackendProbeScript executes a discovery script and parses the minimal
// fields needed for the doctor health display. The full payload types live in
// internal/facts; this helper only extracts what doctor needs.
//
// script is always one of the exported package-level constants from
// internal/facts (LlamaServerDiscoveryScript, MLXDiscoveryScript).
// It is passed as a parameter rather than selected via an allowlist so that
// tests can inject a substitute without spawning a real shell.
func runBackendProbeScript(ctx context.Context, script string) doctorBackendStatus {
	out, err := procutil.CommandContext(ctx, "bash", "-c", script).Output() //nolint:gosec // script is always a package-level constant
	if err != nil {
		// Surface stderr so the advisory message is actionable (e.g. "bash:
		// command not found") rather than an opaque "exit status 1".
		if exitErr, ok := err.(*exec.ExitError); ok && len(exitErr.Stderr) > 0 {
			return doctorBackendStatus{Err: fmt.Errorf("%w: %s", err, exitErr.Stderr)}
		}
		return doctorBackendStatus{Err: err}
	}
	var payload struct {
		Installed      bool              `json:"installed"`
		Running        bool              `json:"running"`
		Port           int               `json:"port"`
		ResidentModels []json.RawMessage `json:"resident_models"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return doctorBackendStatus{Err: err}
	}
	return doctorBackendStatus{
		Installed:     payload.Installed,
		Running:       payload.Running,
		Port:          payload.Port,
		ResidentCount: len(payload.ResidentModels),
	}
}

func doctorCmd() *cobra.Command {
	var strict bool
	var peerStatus []string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Validate configuration, SSH connectivity, and daemon health",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(peerStatus) > 8 {
				return fmt.Errorf("--peer-status supports up to eight files")
			}
			return runDoctorWithOptions(cmd, strict, peerStatus)
		},
	}
	cmd.Flags().BoolVar(&strict, "strict", false, "treat daemon cache availability as a required check")
	cmd.Flags().StringArrayVar(&peerStatus, "peer-status", nil, "compare local nodes.yaml against trusted peer status JSON files for roster drift (repeat up to eight times)")
	return cmd
}

// doctorProbeRemoteShell measures remote login-shell cost and default shell.
// Returns a human message and whether it should be a warning.
// Overridable in tests to avoid real SSH.
var doctorProbeRemoteShell = doctorProbeRemoteShellImpl

var doctorProbeBootStart = func(ctx context.Context) *DoctorCheck {
	return daemonBootStartCheck(ctx, defaultDaemonServiceDependencies())
}

var doctorFetchDaemonMeta = daemon.FetchMeta

// meshRestartDoctorCheck warns while the daemon holds nodes.yaml mesh settings
// it can apply only after a restart. A metadata fetch error adds nothing: the
// Daemon Cache check already reports reachability.
func meshRestartDoctorCheck(meta daemon.Metadata, err error) *DoctorCheck {
	if err != nil || !meta.MeshRestartRequired {
		return nil
	}
	return &DoctorCheck{
		Name:    "Mesh config",
		Status:  "warn",
		Message: "nodes.yaml mesh settings wait for a daemon restart: " + meta.MeshRestartReason,
		Fix:     "axis daemon restart",
	}
}

func doctorProbeRemoteShellImpl(ctx context.Context, node config.NodeConfig) (string, bool) {
	exec := newDoctorSSHExecutor(node)
	defer exec.Close()
	if err := exec.Connect(ctx); err != nil {
		return "", false
	}
	start := time.Now()
	// Intentionally NOT bash-wrapped: measure real login-shell cost for bare true.
	out, err := exec.Run(ctx, "echo SHELL=$SHELL; true")
	elapsed := time.Since(start)
	if err != nil {
		return fmt.Sprintf("shell probe failed: %v", err), true
	}
	shell := strings.TrimSpace(out)
	warn := elapsed > 400*time.Millisecond
	msg := fmt.Sprintf("%s; bare session %.0fms", shell, elapsed.Seconds()*1000)
	if warn {
		msg += " (slow login shell — multi-probe collects may exceed short timeouts)"
	}
	return msg, warn
}

// canonicalInstallDir is the system-wide location install.sh writes to by
// default. One absolute path shared by every node is what keeps a cluster from
// running mixed versions: per-user paths differ per account
// (/home/alice/.local/bin vs /Users/bob/.local/bin) and drift independently.
const canonicalInstallDir = "/usr/local/bin"

// doctorInstallCheck reports duplicate axis binaries on this host.
//
// A second install earlier in PATH shadows the canonical one, so `axis update`
// refreshes the copy the operator invokes while a systemd unit with an absolute
// ExecStart keeps running the stale one. Each `axis version` looks correct in
// isolation; the divergence is only visible by enumerating installs.
// doctorProbeInstall inspects the real filesystem, so it is overridable the
// same way the AI backend and remote-shell probes are: unit tests must not
// depend on how many axis binaries happen to exist on the build host.
var doctorProbeInstall = doctorInstallCheck

func doctorInstallCheck() DoctorCheck {
	self := resolveSelfPath()
	return installCheckFor(self, listKnownInstallPaths(self))
}

// installCheckFor holds the decision logic so it can be exercised without
// depending on the test binary's own location or the ambient PATH.
func installCheckFor(self string, shadows []string) DoctorCheck {
	if self == "" {
		return DoctorCheck{
			Name:    "AXIS Install",
			Status:  "warn",
			Message: "could not resolve the running binary path",
		}
	}

	if len(shadows) > 0 {
		return DoctorCheck{
			Name:   "AXIS Install",
			Status: "warn",
			Message: fmt.Sprintf("%d axis binaries on this host; running %s, also present: %s",
				len(shadows)+1, self, strings.Join(shadows, ", ")),
			Fix: "run axis update --check to compare CLI, daemon and other builds before updating. Preserve unverified copies",
		}
	}

	if filepath.Dir(self) != canonicalInstallDir {
		return DoctorCheck{
			Name:    "AXIS Install",
			Status:  "pass",
			Message: fmt.Sprintf("single install at %s (user-local)", self),
			Fix:     fmt.Sprintf("a system-wide install keeps every node on one path: AXIS_INSTALL_DIR=%s ./install.sh", canonicalInstallDir),
		}
	}

	return DoctorCheck{
		Name:    "AXIS Install",
		Status:  "pass",
		Message: fmt.Sprintf("single system-wide install at %s", self),
	}
}

func runDoctorWithOptions(cmd *cobra.Command, strict bool, peerStatus []string) error {
	if err := cmd.Context().Err(); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	var checks []DoctorCheck

	// 0. Install hygiene: duplicate binaries silently diverge across releases.
	checks = append(checks, doctorProbeInstall())

	// 1. Config check
	cfgPath := doctorConfigPath()
	cfg, err := loadDoctorConfig(cfgPath)
	if err != nil {
		checks = append(checks, DoctorCheck{
			Name:    "Configuration File",
			Status:  "fail",
			Message: fmt.Sprintf("Failed to load: %v", err),
			Fix:     "cp nodes.example.yaml ~/.axis/nodes.yaml",
		})
	} else {
		checks = append(checks, DoctorCheck{
			Name:    "Configuration File",
			Status:  "pass",
			Message: fmt.Sprintf("Loaded %d node(s) from %s (membership %s)", len(cfg.Nodes), cfgPath, cfg.MembershipFingerprint()),
		})

		// 1.25 Seed hygiene: mDNS hostnames are fragile across OS resolvers.
		for _, n := range cfg.Nodes {
			for _, h := range n.DialHostnames() {
				if strings.HasSuffix(strings.ToLower(h), ".local") {
					checks = append(checks, DoctorCheck{
						Name:    fmt.Sprintf("Seed hostname: %s", n.Name),
						Status:  "warn",
						Message: fmt.Sprintf("%s uses mDNS (.local); prefer stable LAN/Tailscale IPs", h),
						Fix:     "set hostname to a fixed IP (LAN or Tailscale) in nodes.yaml",
					})
					break
				}
			}
		}

		// 1.5 MCP server config validation
		mcpNames := make([]string, 0, len(cfg.MCPServers))
		for name := range cfg.MCPServers {
			mcpNames = append(mcpNames, name)
		}
		sort.Strings(mcpNames)
		for _, name := range mcpNames {
			mcpCfg := cfg.MCPServers[name]
			if err := config.ValidateMCPServer(name, mcpCfg); err != nil {
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("MCP Server %q Config", name),
					Status:  "fail",
					Message: err.Error(),
					Fix:     "fix the mcp_servers entry in nodes.yaml; the MCP client will not connect to it",
				})
				continue
			}
			switch strings.ToLower(mcpCfg.Transport) {
			case "stdio":
				if len(mcpCfg.Command) == 0 {
					checks = append(checks, DoctorCheck{
						Name:    fmt.Sprintf("MCP Server %q Config", name),
						Status:  "warn",
						Message: "missing command",
					})
				} else {
					cmdPath := mcpCfg.Command[0]
					if _, err := os.Stat(cmdPath); os.IsNotExist(err) {
						if _, lookErr := exec.LookPath(cmdPath); lookErr != nil {
							checks = append(checks, DoctorCheck{
								Name:    fmt.Sprintf("MCP Server %q Command", name),
								Status:  "warn",
								Message: fmt.Sprintf("command not found: %s", cmdPath),
							})
						} else {
							checks = append(checks, DoctorCheck{
								Name:    fmt.Sprintf("MCP Server %q Command", name),
								Status:  "pass",
								Message: fmt.Sprintf("%s (found in PATH)", cmdPath),
							})
						}
					} else {
						checks = append(checks, DoctorCheck{
							Name:    fmt.Sprintf("MCP Server %q Command", name),
							Status:  "pass",
							Message: cmdPath,
						})
					}
				}
			case "http":
				if mcpCfg.URL == "" {
					checks = append(checks, DoctorCheck{
						Name:    fmt.Sprintf("MCP Server %q Config", name),
						Status:  "warn",
						Message: "missing url",
					})
				} else {
					httpCtx, httpCancel := context.WithTimeout(cmd.Context(), 5*time.Second)
					status, probeErr := doctorProbeHTTP(httpCtx, mcpCfg, cfg.AllowedInternalHosts)
					httpCancel()
					if probeErr != nil {
						checks = append(checks, DoctorCheck{
							Name:    fmt.Sprintf("MCP Server %q URL", name),
							Status:  "warn",
							Message: fmt.Sprintf("%s (%v)", mcpCfg.URL, probeErr),
							Fix:     "verify URL reachability, DNS/Tailscale routing, auth headers or bearer token, tls_cert_fingerprint, and nodes.yaml allowed_internal_hosts",
						})
					} else {
						checks = append(checks, DoctorCheck{
							Name:    fmt.Sprintf("MCP Server %q URL", name),
							Status:  "pass",
							Message: fmt.Sprintf("%s (HTTP %d)", mcpCfg.URL, status),
						})
					}
				}
			default:
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("MCP Server %q Transport", name),
					Status:  "warn",
					Message: fmt.Sprintf("unsupported transport: %s", mcpCfg.Transport),
				})
			}
		}

		// 2. SSH connectivity + lightweight mesh probes per node.
		// Skip SSH for the local node — self-dial over Tailscale/LAN often fails
		// pubkey auth while status correctly treats the node as local/complete.
		for _, n := range cfg.Nodes {
			spec := n.SSHDialSpec()
			host := spec.Host
			addr := net.JoinHostPort(host, fmt.Sprintf("%d", spec.Port))

			if doctorNodeIsLocal(n) {
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("SSH: %s", n.Name),
					Status:  "pass",
					Message: fmt.Sprintf("local node (skip remote SSH to %s)", addr),
				})
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("Remote shell: %s", n.Name),
					Status:  "pass",
					Message: fmt.Sprintf("local node (shell=%s)", doctorLocalShell()),
				})
				continue
			}

			budgets := fmt.Sprintf("configured dial %ds / collect %ds, discovery dial %ds per attempt / collect %s",
				spec.DialTimeoutSec, n.EffectiveCollectTimeout(), discovery.DialTimeoutSec(n), discovery.CollectTimeout(n))
			dialBudget := doctorSSHDialBudget(spec)
			sshCtx, cancel := context.WithTimeout(cmd.Context(), dialBudget)
			sshErr := doctorCheckNodeSSH(sshCtx, n)
			cancel()
			if sshErr != nil {
				fix := "verify pubkey auth, known_hosts, and dial address (LAN vs Tailscale)"
				if directiveErr, ok := errors.AsType[*transport.UnsupportedSSHDirectiveError](sshErr); ok {
					fix = fmt.Sprintf("Axis does not use %[1]s: point hostname or an endpoint at an address Axis can reach directly, "+
						"or add \"%[1]s none\" in a more specific Host block before the wildcard that sets it", directiveErr.Directive)
				}
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("SSH: %s", n.Name),
					Status:  "fail",
					Message: fmt.Sprintf("unreachable (%s): %v (%s)", addr, sshErr, budgets),
					Fix:     fix,
				})
				continue
			}
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("SSH: %s", n.Name),
				Status:  "pass",
				Message: fmt.Sprintf("connected to %s (%s)", addr, budgets),
			})

			// Remote shell cost: slow login shells (fish+conda) break multi-probe collects.
			meshCtx, meshCancel := context.WithTimeout(cmd.Context(), dialBudget+5*time.Second)
			shellMsg, shellWarn := doctorProbeRemoteShell(meshCtx, n)
			meshCancel()
			if shellWarn {
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("Remote shell: %s", n.Name),
					Status:  "warn",
					Message: shellMsg,
					Fix:     "AXIS forces bash for fact scripts; prefer one-shot collect (default) or raise collect_timeout_sec",
				})
			} else if shellMsg != "" {
				checks = append(checks, DoctorCheck{
					Name:    fmt.Sprintf("Remote shell: %s", n.Name),
					Status:  "pass",
					Message: shellMsg,
				})
			}
		}
	}

	// 3. Daemon health check
	daemonAddr := api.DefaultAddr()
	ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
	snap, _, daemonErr := fetchStatusSnapshot(ctx, daemonAddr)
	cancel()
	if daemonErr != nil || snap == nil {
		status := "warn"
		if strict {
			status = "fail"
		}
		checks = append(checks, DoctorCheck{
			Name:    "Daemon Cache",
			Status:  status,
			Message: fmt.Sprintf("Not reachable at %s", daemonAddr),
			Fix:     "start with: axis serve",
		})
	} else {
		if len(snap.Nodes) == 0 {
			checks = append(checks, DoctorCheck{
				Name:    "Daemon Cache",
				Status:  "warn",
				Message: "Reachable, 0 nodes cached",
				Fix:     "check ~/.axis/nodes.yaml and run axis status",
			})
		} else {
			checks = append(checks, DoctorCheck{
				Name:    "Daemon Cache",
				Status:  "pass",
				Message: fmt.Sprintf("Reachable, %d node(s) cached", len(snap.Nodes)),
			})
			checks = append(checks, diskSpaceDoctorCheck(snap.Nodes))
			checks = append(checks, staleLANEndpointDoctorChecks(cfg, snap)...)
		}
	}
	if len(peerStatus) > 0 {
		checks = append(checks, rosterDriftDoctorChecks(cfg, peerStatus)...)
	}
	// Metadata is independent of the snapshot: a daemon can be reachable with
	// a pending mesh restart while its snapshot is unavailable or refreshing.
	metaCtx, metaCancel := context.WithTimeout(cmd.Context(), 3*time.Second)
	meta, metaErr := doctorFetchDaemonMeta(metaCtx, daemonAddr)
	metaCancel()
	if check := meshRestartDoctorCheck(meta, metaErr); check != nil {
		checks = append(checks, *check)
	}

	// 3.5 Daemon ownership: who holds the address, and is that one process
	// running the binary on disk. Reachability alone hides a duplicate pair.
	ownProcs, ownErr := doctorProbeDaemonProcs()
	checks = append(checks, daemonOwnershipChecks(
		ownProcs,
		ownErr,
		doctorProbeSocket(daemonAddr),
		doctorProbeMeshPort(cfg),
	)...)
	checks = append(checks, systemDaemonUnitCheck(doctorProbeSystemUnits())...)
	if check := doctorProbeBootStart(cmd.Context()); check != nil {
		checks = append(checks, *check)
	}
	if check := doctorProbeServiceExec(cmd.Context()); check != nil {
		checks = append(checks, *check)
	}

	// 4. Local AI backend health
	for _, b := range []struct {
		name  string
		probe func(context.Context) doctorBackendStatus
	}{
		{"ollama", doctorProbeOllama},
		{"llama-server", doctorProbeLlamaServer},
		{"mlx", doctorProbeMLX},
	} {
		bCtx, bCancel := context.WithTimeout(cmd.Context(), 5*time.Second)
		s := b.probe(bCtx)
		bCancel()
		switch {
		case s.Err != nil:
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("AI Backend: %s", b.name),
				Status:  "warn",
				Message: fmt.Sprintf("probe error: %v", s.Err),
			})
		case !s.Installed:
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("AI Backend: %s", b.name),
				Status:  "pass",
				Message: "not installed",
			})
		case !s.Running:
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("AI Backend: %s", b.name),
				Status:  "pass",
				Message: "installed, not running",
			})
		default:
			portStr := ""
			if s.Port > 0 {
				portStr = fmt.Sprintf(" on :%d", s.Port)
			}
			modelStr := formatResidentModelCount(s.ResidentCount)
			checks = append(checks, DoctorCheck{
				Name:    fmt.Sprintf("AI Backend: %s", b.name),
				Status:  "pass",
				Message: fmt.Sprintf("running%s%s", portStr, modelStr),
			})
		}
	}

	// 4.5 Configured ai.yaml HTTP backends (only emitted when configured or unreadable).
	checks = append(checks, doctorAIConfigChecks(cmd.Context(), cfg)...)

	// 5. Services stuck in a restart loop are "activating", never "failed",
	// so only their restart counters show them.
	loops, loopErr := doctorProbeRestartLoops(cmd.Context())
	checks = append(checks, restartLoopCheck(loops, loopErr)...)

	// Print visual report using RenderDoctorReport. The report is the diagnostic
	// payload: if it cannot be emitted, that write error outranks the health
	// disposition below, because the caller has no report to act on.
	if _, writeErr := fmt.Fprint(out, RenderDoctorReport(checks)); writeErr != nil {
		return writeErr
	}

	// Print binary path info
	self, _ := os.Executable()
	if _, writeErr := ui.DimColor.Fprintf(out, "  Binary Path: %s\n", self); writeErr != nil {
		return writeErr
	}
	if _, writeErr := ui.DimColor.Fprintf(out, "  Version:     %s\n\n", Version); writeErr != nil {
		return writeErr
	}

	// Active Remediation for missing config. An accepted wizard owns the result
	// of the command: its success and its error are both passed through
	// unchanged, and neither is overwritten by the failed-config disposition
	// that prompted it.
	if err != nil && doctorStdinIsTerminal() && doctorStdoutIsTerminal() {
		fmt.Fprint(out, "No configuration found. Would you like to run the setup wizard (axis init) now? [y/N]: ")
		var answer string
		_, _ = fmt.Fscanln(cmd.InOrStdin(), &answer)
		answer = strings.ToLower(strings.TrimSpace(answer))
		if answer == "y" || answer == "yes" {
			// Trigger setup wizard (we will run the init command logic)
			fmt.Fprintln(out, "\nStarting setup wizard...")
			return doctorRunInitWizard(cmd)
		}
	}

	return doctorDisposition(checks)
}

// doctorDisposition converts the rendered report into a process exit
// disposition. Any check classified "fail" makes the command fail, in both bare
// and --strict modes; --strict differs only in what it classifies as a failure
// (it promotes daemon-cache unavailability from warn to fail), never in how a
// failure is reported. Warnings stay advisory and exit 0.
func doctorDisposition(checks []DoctorCheck) error {
	var failed []string
	for _, check := range checks {
		if check.Status == "fail" {
			failed = append(failed, check.Name)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	noun := "checks"
	if len(failed) == 1 {
		noun = "check"
	}
	return ExitCodeError{
		Code:    ExitErrCommandFail,
		Message: fmt.Sprintf("%d doctor %s failed: %s", len(failed), noun, strings.Join(failed, ", ")),
	}
}

// Seams for the interactive remediation branch, so its four outcomes
// (non-TTY, decline, wizard success, wizard error) are testable.
var (
	doctorStdinIsTerminal  = ui.StdinIsTerminal
	doctorStdoutIsTerminal = ui.StdoutIsTerminal
	doctorRunInitWizard    = runInitWizard
)
