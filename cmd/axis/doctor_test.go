package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/llmrouter"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/netutil"
	"github.com/toasterbook88/axis/internal/transport"
)

var ansiEscapePattern = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestDoctorUsesAuthenticatedSSHCheck(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	restorePath := stubDoctorConfigPath(t, func() string {
		return tmpFile
	})
	defer restorePath()

	defer stubDoctorOwnershipHealthy(t)()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "alpha", Hostname: "10.0.0.1", SSHUser: "axis"},
				{Name: "beta", Hostname: "10.0.0.2", SSHUser: "axis", SSHPort: 2222, TimeoutSec: 25},
			},
		}, nil
	})
	defer restoreLoad()

	var seen []config.NodeConfig
	restoreSSH := stubDoctorSSHChecker(t, func(_ context.Context, node config.NodeConfig) error {
		seen = append(seen, node)
		if node.Name == "beta" {
			return errors.New("ssh handshake 10.0.0.2:2222: ssh: handshake failed: knownhosts: key mismatch")
		}
		return nil
	})
	defer restoreSSH()

	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", errors.New("daemon unavailable")
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		// The root command silences these in production; a detached command
		// would otherwise print Cobra's error and usage block to stderr.
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	// This scenario contains a failed check, so the command must report
	// failure to the caller as well as in the rendered report.
	if got := ExitCode(err); got != ExitErrCommandFail {
		t.Fatalf("doctor Execute: exit %d, want %d", got, ExitErrCommandFail)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	stdout = stripANSI(stdout)

	if len(seen) != 2 {
		t.Fatalf("checked %d nodes, want 2", len(seen))
	}
	if seen[1].EffectiveSSHPort() != 2222 {
		t.Fatalf("beta port = %d, want 2222", seen[1].EffectiveSSHPort())
	}
	if seen[1].EffectiveTimeout() != 25 {
		t.Fatalf("beta timeout = %d, want 25", seen[1].EffectiveTimeout())
	}
	for _, want := range []string{
		"configured dial 10s / collect 45s, discovery dial 5s per attempt / collect 12s",
		"configured dial 25s / collect 45s, discovery dial 5s per attempt / collect 12s",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("missing effective timeouts %q", want)
		}
	}
	if !strings.Contains(stdout, "connected to 10.0.0.1:22") {
		t.Fatalf("expected alpha success in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "unreachable (10.0.0.2:2222)") {
		t.Fatalf("expected beta failure header in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "knownhosts") {
		t.Fatalf("expected knownhosts failure detail in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "key mismatch") {
		t.Fatalf("expected key mismatch detail in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "Some checks failed") {
		t.Fatalf("expected doctor warning summary, got %q", stdout)
	}
}

func TestDoctorReportsHealthySSHAndDaemon(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	restorePath := stubDoctorConfigPath(t, func() string {
		return tmpFile
	})
	defer restorePath()

	defer stubDoctorOwnershipHealthy(t)()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "alpha", Hostname: "10.0.0.1", SSHUser: "axis"},
			},
		}, nil
	})
	defer restoreLoad()

	restoreSSH := stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error {
		return nil
	})
	defer restoreSSH()

	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Nodes: []models.NodeFacts{{Name: "alpha", Resources: &models.Resources{DiskTotalGB: 100, DiskFreeGB: 50}}},
		}, "cached", nil
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		// The root command silences these in production; a detached command
		// would otherwise print Cobra's error and usage block to stderr.
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	stdout = stripANSI(stdout)
	if !strings.Contains(stdout, "connected to 10.0.0.1:22") {
		t.Fatalf("expected SSH success in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "Reachable, 1 node(s) cached") {
		t.Fatalf("expected daemon success in output, got %q", stdout)
	}
	if !strings.Contains(stdout, "All checks passed") {
		t.Fatalf("expected success summary in output, got %q", stdout)
	}
}

func TestDoctorTreatsDaemonFailureAsAdvisoryByDefault(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	restorePath := stubDoctorConfigPath(t, func() string {
		return tmpFile
	})
	defer restorePath()

	defer stubDoctorOwnershipHealthy(t)()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "alpha", Hostname: "10.0.0.1", SSHUser: "axis"},
			},
		}, nil
	})
	defer restoreLoad()

	restoreSSH := stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error {
		return nil
	})
	defer restoreSSH()

	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", errors.New("daemon unavailable")
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		// The root command silences these in production; a detached command
		// would otherwise print Cobra's error and usage block to stderr.
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	stdout = stripANSI(stdout)
	if !strings.Contains(stdout, "Core checks passed with advisory warnings") {
		t.Fatalf("expected advisory summary, got %q", stdout)
	}
	if strings.Contains(stdout, "All checks passed") {
		t.Fatalf("did not expect full success summary, got %q", stdout)
	}
}

func TestDoctorStrictTreatsDaemonFailureAsFailure(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	restorePath := stubDoctorConfigPath(t, func() string {
		return tmpFile
	})
	defer restorePath()

	defer stubDoctorOwnershipHealthy(t)()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "alpha", Hostname: "10.0.0.1", SSHUser: "axis"},
			},
		}, nil
	})
	defer restoreLoad()

	restoreSSH := stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error {
		return nil
	})
	defer restoreSSH()

	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", errors.New("daemon unavailable")
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs([]string{"--strict"})
		return cmd.Execute()
	})
	// This scenario contains a failed check, so the command must report
	// failure to the caller as well as in the rendered report.
	if got := ExitCode(err); got != ExitErrCommandFail {
		t.Fatalf("doctor Execute: exit %d, want %d", got, ExitErrCommandFail)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	stdout = stripANSI(stdout)
	if !strings.Contains(stdout, "Some checks failed") {
		t.Fatalf("expected strict failure summary, got %q", stdout)
	}
}

func TestDoctorWarnsWhenDaemonCacheHasZeroNodes(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	restorePath := stubDoctorConfigPath(t, func() string {
		return tmpFile
	})
	defer restorePath()

	defer stubDoctorOwnershipHealthy(t)()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "alpha", Hostname: "10.0.0.1", SSHUser: "axis"},
			},
		}, nil
	})
	defer restoreLoad()

	restoreSSH := stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error {
		return nil
	})
	defer restoreSSH()

	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Nodes: []models.NodeFacts{}}, "cached", nil
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		// The root command silences these in production; a detached command
		// would otherwise print Cobra's error and usage block to stderr.
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "0 nodes cached") {
		t.Fatalf("expected zero-node warning, got %q", out)
	}
	if !strings.Contains(out, "check ~/.axis/nodes.yaml") {
		t.Fatalf("expected config hint, got %q", out)
	}
	if !strings.Contains(out, "Core checks passed with advisory warnings") {
		t.Fatalf("expected advisory summary, got %q", out)
	}
}

// --- AI backend doctor check tests ---

func stubDoctorLlamaServer(t *testing.T, fn func(context.Context) doctorBackendStatus) func() {
	t.Helper()
	prev := doctorProbeLlamaServer
	doctorProbeLlamaServer = fn
	return func() { doctorProbeLlamaServer = prev }
}

func stubDoctorMLX(t *testing.T, fn func(context.Context) doctorBackendStatus) func() {
	t.Helper()
	prev := doctorProbeMLX
	doctorProbeMLX = fn
	return func() { doctorProbeMLX = prev }
}

func stubDoctorOllama(t *testing.T, fn func(context.Context) doctorBackendStatus) func() {
	t.Helper()
	prev := doctorProbeOllama
	doctorProbeOllama = fn
	return func() { doctorProbeOllama = prev }
}

func minimalDoctorStubs(t *testing.T) (restoreAll func()) {
	t.Helper()
	restorePath := stubDoctorConfigPath(t, func() string { return filepath.Join(t.TempDir(), "nodes.yaml") })
	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{Nodes: []config.NodeConfig{{Name: "n", Hostname: "127.0.0.1", SSHUser: "axis"}}}, nil
	})
	restoreSSH := stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error { return nil })
	prevShell := doctorProbeRemoteShell
	doctorProbeRemoteShell = func(context.Context, config.NodeConfig) (string, bool) {
		return "SHELL=/bin/bash; bare session 5ms", false
	}
	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{Nodes: []models.NodeFacts{{Name: "n", Resources: &models.Resources{DiskTotalGB: 100, DiskFreeGB: 50}}}}, "cached", nil
	})
	restoreOllama := stubDoctorOllama(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: false}
	})
	restoreLlama := stubDoctorLlamaServer(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: false}
	})
	restoreMLX := stubDoctorMLX(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: false}
	})
	restoreOwnership := stubDoctorOwnershipHealthy(t)
	return func() {
		restoreOwnership()
		restorePath()
		restoreLoad()
		restoreSSH()
		doctorProbeRemoteShell = prevShell
		restoreCache()
		restoreOllama()
		restoreLlama()
		restoreMLX()
	}
}

func TestDoctorShowsLlamaServerNotInstalled(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	// Override llama-server to not installed (default from minimalDoctorStubs).
	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "llama-server") || !strings.Contains(out, "not installed") {
		t.Errorf("expected llama-server to be not installed, got:\n%s", out)
	}
	if !strings.Contains(out, "All checks passed") {
		t.Errorf("expected 'All checks passed' (not-installed is not a failure), got:\n%s", out)
	}
}

func TestDoctorShowsLlamaServerRunning(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	restoreLlama := stubDoctorLlamaServer(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: true, Running: true, Port: 8080, ResidentCount: 2}
	})
	defer restoreLlama()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "llama-server") || !strings.Contains(out, "running on :8080") {
		t.Errorf("expected running+port in output, got:\n%s", out)
	}
	if !strings.Contains(out, "2 models loaded") {
		t.Errorf("expected '2 models loaded', got:\n%s", out)
	}
	if !strings.Contains(out, "All checks passed") {
		t.Errorf("expected 'All checks passed', got:\n%s", out)
	}
}

func TestDoctorShowsMLXRunningNoModels(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	restoreMLX := stubDoctorMLX(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: true, Running: true, Port: 8080, ResidentCount: 0}
	})
	defer restoreMLX()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "mlx") || !strings.Contains(out, "running on :8080") {
		t.Errorf("expected mlx running in output, got:\n%s", out)
	}
	if !strings.Contains(out, "no models loaded") {
		t.Errorf("expected 'no models loaded', got:\n%s", out)
	}
}

func TestDoctorShowsOllamaRunning(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	restoreOllama := stubDoctorOllama(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: true, Running: true, Port: 11434, ResidentCount: 3}
	})
	defer restoreOllama()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "ollama") || !strings.Contains(out, "running on :11434") {
		t.Errorf("expected running+port in output, got:\n%s", out)
	}
	if !strings.Contains(out, "3 models loaded") {
		t.Errorf("expected '3 models loaded', got:\n%s", out)
	}
	if !strings.Contains(out, "All checks passed") {
		t.Errorf("expected 'All checks passed', got:\n%s", out)
	}
}

func TestDoctorShowsLlamaServerInstalledNotRunning(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	restoreLlama := stubDoctorLlamaServer(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Installed: true, Running: false}
	})
	defer restoreLlama()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "llama-server") || !strings.Contains(out, "installed, not running") {
		t.Errorf("expected 'installed, not running', got:\n%s", out)
	}
	if !strings.Contains(out, "All checks passed") {
		t.Errorf("expected installed-not-running to be advisory only, got:\n%s", out)
	}
}

func TestDoctorBackendProbeErrorIsAdvisory(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	restoreLlama := stubDoctorLlamaServer(t, func(context.Context) doctorBackendStatus {
		return doctorBackendStatus{Err: errors.New("bash: command not found")}
	})
	defer restoreLlama()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "probe error") {
		t.Errorf("expected 'probe error' in output, got:\n%s", out)
	}
	// Probe errors are advisory, not core failures.
	if !strings.Contains(out, "Core checks passed with advisory warnings") {
		t.Errorf("expected advisory summary (not core failure), got:\n%s", out)
	}
}

func TestFormatResidentModelCount(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, ", no models loaded"},
		{1, ", 1 model loaded"},
		{3, ", 3 models loaded"},
	}
	for _, tc := range cases {
		if got := formatResidentModelCount(tc.n); got != tc.want {
			t.Errorf("formatResidentModelCount(%d) = %q, want %q", tc.n, got, tc.want)
		}
	}
}

// stubDoctorOwnershipHealthy pins the daemon-ownership probes to a single
// well-owned daemon. The real probes read /proc and bind a UDP port, so every
// doctor test that does not exercise ownership must stub them: otherwise the
// result depends on what happens to be running on the build host.
func stubDoctorOwnershipHealthy(t *testing.T) func() {
	t.Helper()
	addr := api.DefaultAddr()
	restoreProcs := stubDoctorDaemonProcs(t, func() ([]doctorDaemonProc, error) {
		return []doctorDaemonProc{{PID: 4242, Exe: "/usr/local/bin/axis", Addr: addr}}, nil
	})
	prevSocket := doctorProbeSocket
	doctorProbeSocket = func(a string) doctorSocketState {
		return doctorSocketState{
			Path: a, Unix: true, Exists: true, IsSocket: true, Live: true,
			LockPath: a + ".lock", LockExists: true, LockHeld: true,
		}
	}
	prevMesh := doctorProbeMeshPort
	doctorProbeMeshPort = func(*config.Config) doctorMeshPortState {
		return doctorMeshPortState{Port: 42426, Enabled: true, Bound: true}
	}
	prevUnits := doctorProbeSystemUnits
	doctorProbeSystemUnits = func() ([]string, bool) { return nil, false }
	prevBoot := doctorProbeBootStart
	doctorProbeBootStart = func(context.Context) *DoctorCheck { return nil }
	prevMeta := doctorFetchDaemonMeta
	doctorFetchDaemonMeta = func(context.Context, string) (daemon.Metadata, error) { return daemon.Metadata{}, nil }
	return func() {
		restoreProcs()
		doctorProbeSocket = prevSocket
		doctorProbeMeshPort = prevMesh
		doctorProbeSystemUnits = prevUnits
		doctorProbeBootStart = prevBoot
		doctorFetchDaemonMeta = prevMeta
	}
}

func stubDoctorDaemonProcs(t *testing.T, fn func() ([]doctorDaemonProc, error)) func() {
	t.Helper()
	prev := doctorProbeDaemonProcs
	doctorProbeDaemonProcs = fn
	return func() {
		doctorProbeDaemonProcs = prev
	}
}

func stubDoctorConfigPath(t *testing.T, fn func() string) func() {
	t.Helper()
	prev := doctorConfigPath
	doctorConfigPath = fn
	return func() {
		doctorConfigPath = prev
	}
}

func stubDoctorConfigLoader(t *testing.T, fn func(string) (*config.Config, error)) func() {
	t.Helper()
	prev := loadDoctorConfig
	loadDoctorConfig = fn
	return func() {
		loadDoctorConfig = prev
	}
}

func stubDoctorSSHChecker(t *testing.T, fn func(context.Context, config.NodeConfig) error) func() {
	t.Helper()
	prev := doctorCheckNodeSSH
	doctorCheckNodeSSH = fn
	return func() {
		doctorCheckNodeSSH = prev
	}
}

func stripANSI(s string) string {
	return ansiEscapePattern.ReplaceAllString(s, "")
}

func TestDoctorSkipsSSHForLocalNode(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	prevLocal := doctorNodeIsLocal
	doctorNodeIsLocal = func(n config.NodeConfig) bool { return n.Name == "n" }
	t.Cleanup(func() { doctorNodeIsLocal = prevLocal })

	// If SSH were attempted for local node, this would fail the test intent.
	prevSSH := doctorCheckNodeSSH
	doctorCheckNodeSSH = func(context.Context, config.NodeConfig) error {
		t.Fatal("SSH should not be attempted for local node")
		return nil
	}
	t.Cleanup(func() { doctorCheckNodeSSH = prevSSH })

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("doctor Execute: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "local node (skip remote SSH") {
		t.Fatalf("expected local skip message, got:\n%s", out)
	}
	if !strings.Contains(out, "All checks passed") && !strings.Contains(out, "Core checks passed") {
		// daemon may warn
		if strings.Contains(out, "fail") && strings.Contains(out, "SSH: n") && strings.Contains(out, "unreachable") {
			t.Fatalf("local node should not fail SSH, got:\n%s", out)
		}
	}
}

func TestDoctorRefusedProxyDirectiveGetsItsOwnFix(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "nodes.yaml")
	defer stubDoctorConfigPath(t, func() string { return tmpFile })()
	defer stubDoctorOwnershipHealthy(t)()
	defer stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{Nodes: []config.NodeConfig{{Name: "gamma", Hostname: "10.0.0.3", SSHUser: "axis"}}}, nil
	})()
	defer stubDoctorSSHChecker(t, func(context.Context, config.NodeConfig) error {
		return fmt.Errorf("connect: %w", &transport.UnsupportedSSHDirectiveError{Host: "10.0.0.3", Directive: "ProxyJump"})
	})()
	defer stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", errors.New("daemon unavailable")
	})()

	stdout, _, _ := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	stdout = stripANSI(stdout)
	if !strings.Contains(stdout, "ProxyJump none") || strings.Contains(stdout, "verify pubkey auth, known_hosts") {
		t.Fatalf("refused node should get the directive fix, not the known_hosts hint:\n%s", stdout)
	}
}

func TestDoctorProbesHTTPMCPServer(t *testing.T) {
	netutil.ResetInternalAllowlist()
	t.Cleanup(netutil.ResetInternalAllowlist)

	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Test-Header"); got != "yes" {
			http.Error(w, "missing header", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed) // streamable HTTP MCP GET behavior
	}))
	defer okSrv.Close()

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badSrv.Close()

	restore := minimalDoctorStubs(t)
	defer restore()

	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes:                []config.NodeConfig{{Name: "n", Hostname: "127.0.0.1", SSHUser: "axis"}},
			AllowedInternalHosts: []string{"127.0.0.1"},
			MCPServers: map[string]config.MCPServerConfig{
				"good-mcp": {
					Transport: "http",
					URL:       okSrv.URL + "/mcp",
					Headers:   map[string]string{"X-Test-Header": "yes"},
				},
				"bad-mcp": {
					Transport: "http",
					URL:       badSrv.URL + "/mcp",
				},
			},
		}, nil
	})
	defer restoreLoad()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("warning-only MCP HTTP failure must still exit 0, got: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, `MCP Server "good-mcp" URL`) || !strings.Contains(out, "HTTP 405") {
		t.Fatalf("expected good-mcp HTTP 405 pass, got:\n%s", out)
	}
	if !strings.Contains(out, `MCP Server "bad-mcp" URL`) || !strings.Contains(out, "HTTP 502") || !strings.Contains(out, "advisory warnings") {
		t.Fatalf("expected bad-mcp HTTP 502 warning, got:\n%s", out)
	}
}

func TestDoctorInvalidMCPEntryFailsWithoutProbing(t *testing.T) {
	defer minimalDoctorStubs(t)()
	defer stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{{Name: "n", Hostname: "127.0.0.1", SSHUser: "operator"}},
			MCPServers: map[string]config.MCPServerConfig{
				"bad": {Transport: "http", URL: "https://mcp.example.com/mcp", TLSCertFingerprint: "not-hex"},
			},
		}, nil
	})()
	previous := doctorProbeHTTP
	doctorProbeHTTP = func(context.Context, config.MCPServerConfig, []string) (int, error) {
		t.Fatal("invalid MCP config must not reach the HTTP probe")
		return 0, nil
	}
	t.Cleanup(func() { doctorProbeHTTP = previous })
	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := doctorCmd()
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		return cmd.Execute()
	})
	if ExitCode(err) != ExitErrCommandFail || !strings.Contains(stripANSI(stdout), `MCP Server "bad" Config`) ||
		!strings.Contains(stripANSI(stdout), "tls_cert_fingerprint") {
		t.Fatalf("invalid MCP entry did not produce a failed config check: error=%v", err)
	}
}

func TestDoctorWarnsDisallowedInternalHTTPMCPServer(t *testing.T) {
	netutil.ResetInternalAllowlist()
	t.Cleanup(netutil.ResetInternalAllowlist)

	restore := minimalDoctorStubs(t)
	defer restore()
	restoreLoad := stubDoctorConfigLoader(t, func(string) (*config.Config, error) {
		return &config.Config{
			Nodes: []config.NodeConfig{{Name: "n", Hostname: "127.0.0.1", SSHUser: "axis"}},
			MCPServers: map[string]config.MCPServerConfig{
				"blocked-mcp": {
					Transport: "http",
					URL:       "http://127.0.0.1:9999/mcp",
				},
			},
		}, nil
	})
	defer restoreLoad()

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("expected exit 0 advisory warning, got: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "disallowed internal address") {
		t.Fatalf("expected SSRF allowlist warning, got:\n%s", out)
	}
}

func TestDoctorChecksConfiguredAIBackends(t *testing.T) {
	restore := minimalDoctorStubs(t)
	defer restore()

	prevAI := doctorProbeAIBackends
	doctorProbeAIBackends = func(context.Context, *config.Config) ([]llmrouter.BackendProbe, error) {
		return []llmrouter.BackendProbe{
			{
				Backend:   "hub-main",
				Enabled:   true,
				OK:        true,
				ProbedURL: "https://models.example.com/v1/models",
				Message:   "2 model(s)",
			},
			{
				Backend:   "hub-down",
				Enabled:   true,
				OK:        false,
				ProbedURL: "https://down.example.com/v1/models",
				Message:   "HTTP 502",
			},
			{
				Backend: "hub-skipped",
				Enabled: true,
				Skipped: true,
				Message: "probe skipped: context deadline exceeded",
			},
		}, nil
	}
	t.Cleanup(func() { doctorProbeAIBackends = prevAI })

	stdout, _, err := captureProcessOutput(t, func() error {
		return doctorCmd().Execute()
	})
	if err != nil {
		t.Fatalf("expected exit 0 advisory warning, got: %v", err)
	}
	out := stripANSI(stdout)
	if !strings.Contains(out, "AI Config: hub-main") || !strings.Contains(out, "2 model(s)") {
		t.Fatalf("expected hub-main pass check, got:\n%s", out)
	}
	if !strings.Contains(out, "AI Config: hub-down") || !strings.Contains(out, "HTTP 502") {
		t.Fatalf("expected hub-down warn check, got:\n%s", out)
	}
	if !strings.Contains(out, "AI Config: hub-skipped") || !strings.Contains(out, "probe skipped") {
		t.Fatalf("expected hub-skipped warn without probe, got:\n%s", out)
	}
	// Skipped rows must not recommend repairing an unobserved backend.
	if strings.Contains(out, "hub-skipped") && strings.Contains(out, "verify backend service") {
		// Only fail if the Fix appears on the skipped row's section. The down
		// backend legitimately carries that Fix; require skipped message without
		// the Fix appearing immediately after the skipped label.
		idx := strings.Index(out, "AI Config: hub-skipped")
		slice := out[idx:]
		if next := strings.Index(slice[1:], "AI Config:"); next > 0 {
			slice = slice[:next+1]
		}
		if strings.Contains(slice, "verify backend service") {
			t.Fatalf("skipped backend must not carry repair Fix, got:\n%s", slice)
		}
	}
}
