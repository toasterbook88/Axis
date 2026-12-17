package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/a2a"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/mesh"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

func TestTaskCommandSurfaceWiresSubcommands(t *testing.T) {
	cmd := taskCmd()
	if got := cmd.Name(); got != "task" {
		t.Fatalf("taskCmd name = %q, want task", got)
	}

	var names []string
	for _, child := range cmd.Commands() {
		names = append(names, child.Name())
	}
	want := []string{"context", "place", "run"}
	for _, name := range want {
		if !containsString(names, name) {
			t.Fatalf("expected task subcommand %q, got %v", name, names)
		}
	}
}

func TestCommandSurfacesWireExpectedSubcommands(t *testing.T) {
	tests := []struct {
		cmd  *cobra.Command
		want []string
	}{
		{taskCmd(), []string{"place", "context", "run"}},
		{daemonCmd(), []string{"start", "status", "invalidate", "refresh", "restart", "service"}},
		{profileCmd(), []string{"match"}},
		{placementCmd(), []string{"explain"}},
		{mcpCmd(), []string{"serve"}},
		{scriptsCmd(), []string{"list"}},
		{contextCmd(), []string{"show", "clear"}},
		{aiCmd(), []string{"backends", "roles", "route"}},
		{clusterCmd(), []string{"status", "summary"}},
		{nodeCmd(), []string{"facts"}},
		{modelCmd(), []string{"inspect", "list", "start", "stop"}},
	}

	for _, tt := range tests {
		for _, name := range tt.want {
			if _, _, err := tt.cmd.Find([]string{name}); err != nil {
				t.Fatalf("%s missing subcommand %q: %v", tt.cmd.Use, name, err)
			}
		}
	}
}

func TestRootCommandShowsHelpInsteadOfRoutingToChat(t *testing.T) {
	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := newRootCmd()
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("root Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, "COMMANDS") || !strings.Contains(stdout, "facts") || !strings.Contains(stdout, "task") {
		t.Fatalf("expected root help output, got %q", stdout)
	}
	if strings.Contains(stdout, "\n  discover ") {
		t.Fatalf("expected discover to be removed from root help, got %q", stdout)
	}
}

func TestRootHelpTeachesAPathAndHidesExperimental(t *testing.T) {
	stdout, _, err := captureProcessOutput(t, func() error {
		cmd := newRootCmd()
		cmd.SetArgs([]string{"--help"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("help: %v", err)
	}
	for _, want := range []string{"axis cluster status", "axis node facts", "axis agent", "axis model start"} {

		if !strings.Contains(stdout, want) {
			t.Fatalf("root help missing path %q\n%s", want, stdout)
		}
	}
	for _, hide := range []string{"\n  chat ", "\n  llm ", "\n  cortex ", "\n  skills "} {
		if strings.Contains(stdout, hide) {
			t.Fatalf("experimental %q still in default help\n%s", strings.TrimSpace(hide), stdout)
		}
	}
}

func TestVersionCommandPrintsVersion(t *testing.T) {
	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := versionCmd()
		cmd.SetArgs(nil)
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("versionCmd Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, "axis "+Version) {
		t.Fatalf("expected version output, got %q", stdout)
	}
}

func TestScriptsListCommandPrintsRegistry(t *testing.T) {
	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := scriptsCmd()
		cmd.SetArgs([]string{"list"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("scripts list Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, "AVAILABLE SCRIPTS") {
		t.Fatalf("expected scripts banner, got %q", stdout)
	}
	if !strings.Contains(stdout, "Run a script with: axis task run --script") {
		t.Fatalf("expected usage hint, got %q", stdout)
	}
}

func TestMCPServeCmdRejectsUnsupportedTransport(t *testing.T) {
	cmd := mcpServeCmd()
	cmd.SetArgs([]string{"--transport", "sse"})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected unsupported transport error")
	}
	if !strings.Contains(err.Error(), `unsupported transport "sse"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestMCPServeCmdCallsServeStdio(t *testing.T) {
	restore := stubServeMCPStdio(t, func(cached bool, addr string) error {
		if !cached {
			t.Fatal("expected cached=true")
		}
		if addr != "127.0.0.1:5000" {
			t.Fatalf("cache addr = %q, want 127.0.0.1:5000", addr)
		}
		return nil
	})
	defer restore()

	cmd := mcpServeCmd()
	cmd.SetArgs([]string{"--cached", "--cache-addr", "127.0.0.1:5000"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp serve Execute: %v", err)
	}
}

func TestMCPServeCmdCallsServeHTTP(t *testing.T) {
	restore := stubServeMCPHTTP(t, func(ctx context.Context, addr string, cached bool, cacheAddr string, tokenEnv string, allowInsecure bool) error {
		if allowInsecure {
			t.Fatal("expected allowInsecure=false")
		}
		if ctx == nil {
			t.Fatal("expected non-nil context")
		}
		if addr != "127.0.0.1:42499" {
			t.Fatalf("addr = %q, want 127.0.0.1:42499", addr)
		}
		if !cached {
			t.Fatal("expected cached=true")
		}
		if cacheAddr != "127.0.0.1:5000" {
			t.Fatalf("cache addr = %q, want 127.0.0.1:5000", cacheAddr)
		}
		if tokenEnv != "AXIS_MCP_TOKEN" {
			t.Fatalf("tokenEnv = %q, want AXIS_MCP_TOKEN", tokenEnv)
		}
		return nil
	})
	defer restore()

	cmd := mcpServeCmd()
	cmd.SetArgs([]string{"--transport", "http", "--addr", "127.0.0.1:42499", "--cached", "--cache-addr", "127.0.0.1:5000", "--token-env", "AXIS_MCP_TOKEN"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp serve --transport http Execute: %v", err)
	}
}

func TestMCPServeCmdAllowInsecureHTTP(t *testing.T) {
	restore := stubServeMCPHTTP(t, func(ctx context.Context, addr string, cached bool, cacheAddr string, tokenEnv string, allowInsecure bool) error {
		if !allowInsecure {
			t.Fatal("expected allowInsecure=true")
		}
		if addr != "192.0.2.10:42499" {
			t.Fatalf("addr = %q, want 192.0.2.10:42499", addr)
		}
		if tokenEnv != "AXIS_MCP_TOKEN" {
			t.Fatalf("tokenEnv = %q, want AXIS_MCP_TOKEN", tokenEnv)
		}
		return nil
	})
	defer restore()

	cmd := mcpServeCmd()
	cmd.SetArgs([]string{"--transport", "http", "--addr", "192.0.2.10:42499", "--token-env", "AXIS_MCP_TOKEN", "--allow-insecure-http"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("mcp serve --allow-insecure-http Execute: %v", err)
	}
}

func TestServeCmdStartsDaemonAndCallsServeAPI(t *testing.T) {
	// A transient disabled file must not override the daemon's own
	// listener decision between construction and WatchMesh.
	t.Setenv("AXIS_HOME", t.TempDir())
	path := config.DefaultConfigPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("nodes:\n  - {name: local, hostname: localhost, ssh_user: test}\ndiscovery: {enabled: false}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(path); err != nil || cfg.IsMeshEnabled() {
		t.Fatalf("invalid disabled fixture: %v", err)
	}
	fake := &fakeServeDaemon{}
	restoreDaemon := stubServeDaemonFactory(t, func(time.Duration) serveDaemon {
		return fake
	})
	defer restoreDaemon()
	restoreServe := stubServeHTTPAPI(t, func(_ context.Context, addr string, d serveDaemon, _ auth.TokenSource, pprof bool, _ func() a2a.AgentCard) error {
		if addr != "127.0.0.1:5151" {
			t.Fatalf("addr = %q, want 127.0.0.1:5151", addr)
		}
		if d != serveDaemon(fake) {
			t.Fatalf("expected injected daemon instance")
		}
		if pprof {
			t.Fatal("expected pprof=false by default")
		}
		return nil
	})
	defer restoreServe()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := serveCmd()
		cmd.SetArgs([]string{"--addr", "127.0.0.1:5151", "--refresh", "2m"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("serve Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !fake.started {
		t.Fatal("expected daemon Start to be called")
	}
	if !fake.watchedMesh {
		t.Fatal("serve skipped the daemon's mesh startup decision")
	}
	if !fake.watchedConfig || !fake.watchedState || !fake.watchedSkills || !fake.watchedDiscovery {
		t.Fatalf("expected config/state/skills/discovery watchers to be started, got config=%v state=%v skills=%v discovery=%v", fake.watchedConfig, fake.watchedState, fake.watchedSkills, fake.watchedDiscovery)
	}
	if !strings.Contains(stdout, "AXIS HTTP API listening on http://127.0.0.1:5151") {
		t.Fatalf("expected serve banner, got %q", stdout)
	}
}

func TestDaemonStartCmdStartsDaemonAndCallsServeAPI(t *testing.T) {
	fake := &fakeServeDaemon{}
	restoreDaemon := stubServeDaemonFactory(t, func(time.Duration) serveDaemon {
		return fake
	})
	defer restoreDaemon()
	restoreServe := stubServeHTTPAPI(t, func(_ context.Context, addr string, d serveDaemon, _ auth.TokenSource, pprof bool, _ func() a2a.AgentCard) error {
		if addr != "127.0.0.1:6262" {
			t.Fatalf("addr = %q, want 127.0.0.1:6262", addr)
		}
		if d != serveDaemon(fake) {
			t.Fatalf("expected injected daemon instance")
		}
		if pprof {
			t.Fatal("expected pprof=false by default")
		}
		return nil
	})
	defer restoreServe()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := daemonCmd()
		cmd.SetArgs([]string{"start", "--addr", "127.0.0.1:6262", "--refresh", "90s"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("daemon start Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !fake.started {
		t.Fatal("expected daemon Start to be called")
	}
	if !fake.watchedConfig || !fake.watchedState || !fake.watchedSkills || !fake.watchedDiscovery {
		t.Fatalf("expected config/state/skills/discovery watchers to be started, got config=%v state=%v skills=%v discovery=%v", fake.watchedConfig, fake.watchedState, fake.watchedSkills, fake.watchedDiscovery)
	}
	if !strings.Contains(stdout, "AXIS HTTP API listening on http://127.0.0.1:6262") {
		t.Fatalf("expected daemon start banner, got %q", stdout)
	}
}

func TestServeCmdPassesPprofFlag(t *testing.T) {
	fake := &fakeServeDaemon{}
	restoreDaemon := stubServeDaemonFactory(t, func(time.Duration) serveDaemon {
		return fake
	})
	defer restoreDaemon()
	restoreServe := stubServeHTTPAPI(t, func(_ context.Context, addr string, d serveDaemon, _ auth.TokenSource, pprof bool, _ func() a2a.AgentCard) error {
		if !pprof {
			t.Fatal("expected pprof=true when flag is set")
		}
		return nil
	})
	defer restoreServe()

	_, _, err := captureProcessOutput(t, func() error {
		cmd := serveCmd()
		cmd.SetArgs([]string{"--addr", "127.0.0.1:7373", "--pprof"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("serve Execute: %v", err)
	}
}

type testFailingBannerWriter struct{}

func (testFailingBannerWriter) Write(p []byte) (int, error) {
	return 0, errors.New("banner write failed")
}

func TestServeBannerWriterFailureDrainsDaemon(t *testing.T) {
	fake := &fakeServeDaemon{}
	restoreDaemon := stubServeDaemonFactory(t, func(time.Duration) serveDaemon {
		return fake
	})
	defer restoreDaemon()

	err := runServeCommand(testFailingBannerWriter{}, "127.0.0.1:5151", time.Minute, false)
	if err == nil {
		t.Fatal("expected banner write error, got nil")
	}
	if !strings.Contains(err.Error(), "banner write failed") {
		t.Fatalf("expected banner write failed error, got %v", err)
	}
	if !fake.started {
		t.Fatal("expected daemon to have started")
	}
	if !fake.waitStopped {
		t.Fatal("expected daemon WaitStopped to have been called on banner write failure")
	}
	if !fake.ctxCancelledInDrain {
		t.Fatal("expected context to be cancelled before WaitStopped drains")
	}
}

func TestGuardedAgentShellRunnerUsesRunGuardedAndSignalsRefresh(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	prevRun := runGuardedAgentShell
	prevDaemonRun := runDaemonGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	prevSignal := signalAgentDaemonRefresh
	t.Cleanup(func() {
		loadAgentShellRuntime = prevLoad
		runGuardedAgentShell = prevRun
		runDaemonGuardedAgentShell = prevDaemonRun
		fetchAgentDaemonMeta = prevDaemonMeta
		signalAgentDaemonRefresh = prevSignal
	})

	rt := &runtimectx.Context{
		Snapshot: &models.ClusterSnapshot{
			Nodes: []models.NodeFacts{
				{Name: "studio", Hostname: "localhost"},
			},
		},
	}
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return rt, nil
	}
	fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
		return daemon.Metadata{}, errors.New("daemon unavailable")
	}

	triggerCh := make(chan string, 1)
	signalAgentDaemonRefresh = func(_ context.Context, trigger string) error {
		triggerCh <- trigger
		return nil
	}

	runGuardedAgentShell = func(ctx context.Context, gotRT *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		if gotRT != rt {
			t.Fatalf("expected injected runtime context")
		}
		if req.Description != "echo hello" {
			t.Fatalf("description = %q, want echo hello", req.Description)
		}
		if req.Mode != execution.ModeExec {
			t.Fatalf("mode = %q, want %q", req.Mode, execution.ModeExec)
		}
		if req.Confirm != execution.ConfirmWord {
			t.Fatalf("confirm = %q, want %q", req.Confirm, execution.ConfirmWord)
		}
		if req.OwnerSurface != execution.OwnerSurfaceAgentRunShell {
			t.Fatalf("OwnerSurface = %q, want %q", req.OwnerSurface, execution.OwnerSurfaceAgentRunShell)
		}
		if req.OwnerLabel != "qwen2.5" {
			t.Fatalf("OwnerLabel = %q, want qwen2.5", req.OwnerLabel)
		}
		if req.OnStateChange == nil {
			t.Fatal("expected OnStateChange callback")
		}
		req.OnStateChange(ctx, execution.StateChangeExecutionReserved, execution.GuardedExecutionResult{Node: "alpha"})
		return execution.GuardedExecutionResult{
			OK:      true,
			Node:    "alpha",
			Command: "echo hello",
			Output:  "hello",
		}, nil
	}

	out, err := guardedAgentShellRunner("qwen2.5")(context.Background(), "echo hello")
	if err != nil {
		t.Fatalf("guardedAgentShellRunner: %v", err)
	}
	if !strings.Contains(out, `"node":"alpha"`) || !strings.Contains(out, `"output":"hello"`) {
		t.Fatalf("expected guarded execution JSON output, got %q", out)
	}

	select {
	case got := <-triggerCh:
		if got != execution.StateChangeExecutionReserved {
			t.Fatalf("refresh trigger = %q, want %q", got, execution.StateChangeExecutionReserved)
		}
	case <-time.After(time.Second):
		t.Fatal("expected daemon refresh trigger from agent guarded shell runner")
	}
}

func TestGuardedAgentShellRunnerPrefersDaemonRunWhenAvailable(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	prevRun := runGuardedAgentShell
	prevDaemonRun := runDaemonGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	prevSignal := signalAgentDaemonRefresh
	t.Cleanup(func() {
		loadAgentShellRuntime = prevLoad
		runGuardedAgentShell = prevRun
		runDaemonGuardedAgentShell = prevDaemonRun
		fetchAgentDaemonMeta = prevDaemonMeta
		signalAgentDaemonRefresh = prevSignal
	})

	rt := &runtimectx.Context{
		Config: &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "studio", Hostname: "localhost", SSHUser: "me", StableID: "abc-123"},
			},
		},
		Snapshot: &models.ClusterSnapshot{
			Nodes: []models.NodeFacts{
				{
					Name:     "studio",
					Hostname: "localhost",
					Identity: &models.NodeIdentity{StableID: "abc-123"},
				},
			},
		},
	}
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return rt, nil
	}
	fetchAgentDaemonMeta = func(_ context.Context, addr string) (daemon.Metadata, error) {
		if addr != api.DefaultAddr() {
			t.Fatalf("addr = %q, want %q", addr, api.DefaultAddr())
		}
		return daemon.Metadata{Ready: true}, nil
	}
	runGuardedAgentShell = func(context.Context, *runtimectx.Context, execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		t.Fatal("expected daemon /run path, not local guarded execution")
		return execution.GuardedExecutionResult{}, nil
	}
	triggerCh := make(chan string, 1)
	signalAgentDaemonRefresh = func(context.Context, string) error {
		triggerCh <- execution.StateChangeExecutionReserved
		return nil
	}
	runDaemonGuardedAgentShell = func(_ context.Context, addr string, req execution.GuardedExecutionRequest, origin models.ExecutionOrigin) (execution.GuardedExecutionResult, error) {
		if addr != api.DefaultAddr() {
			t.Fatalf("addr = %q, want %q", addr, api.DefaultAddr())
		}
		if req.Description != "echo hello" {
			t.Fatalf("description = %q, want echo hello", req.Description)
		}
		if req.OwnerSurface != execution.OwnerSurfaceAgentRunShell {
			t.Fatalf("OwnerSurface = %q, want %q", req.OwnerSurface, execution.OwnerSurfaceAgentRunShell)
		}
		if req.OwnerLabel != "qwen2.5" {
			t.Fatalf("OwnerLabel = %q, want qwen2.5", req.OwnerLabel)
		}
		if req.OnStateChange == nil {
			t.Fatal("expected daemon stream path to preserve OnStateChange")
		}
		wantOrigin := models.NewExecutionOrigin("studio", "localhost", "abc-123")
		if origin != wantOrigin {
			t.Fatalf("origin = %+v, want %+v", origin, wantOrigin)
		}
		req.OnStateChange(context.Background(), execution.StateChangeExecutionReserved, execution.GuardedExecutionResult{Node: "alpha"})
		return execution.GuardedExecutionResult{
			OK:      true,
			Node:    "alpha",
			Command: "echo hello",
			Output:  "hello",
		}, nil
	}

	out, err := guardedAgentShellRunner("qwen2.5")(context.Background(), "echo hello")
	if err != nil {
		t.Fatalf("guardedAgentShellRunner: %v", err)
	}
	if !strings.Contains(out, `"node":"alpha"`) || !strings.Contains(out, `"output":"hello"`) {
		t.Fatalf("expected guarded execution JSON output, got %q", out)
	}
	select {
	case got := <-triggerCh:
		if got != execution.StateChangeExecutionReserved {
			t.Fatalf("refresh trigger = %q, want %q", got, execution.StateChangeExecutionReserved)
		}
	case <-time.After(time.Second):
		t.Fatal("expected daemon stream path to preserve refresh signaling")
	}
}

func TestFactsCmdUsesCollectorOutput(t *testing.T) {
	restoreHost := stubCurrentHostname(t, func() (string, error) {
		return "test-host", nil
	})
	defer restoreHost()
	restoreFacts := stubCollectLocalFacts(t, func(context.Context, string) (*models.NodeFacts, error) {
		return &models.NodeFacts{Name: "test-host", Status: models.StatusComplete}, nil
	})
	defer restoreFacts()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := factsCmd()
		cmd.SetArgs([]string{"--format", "yaml"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("facts Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, "name: test-host") {
		t.Fatalf("expected YAML facts output, got %q", stdout)
	}
}

func TestFactsCmdFallsBackToErrorNodeOnCollectorError(t *testing.T) {
	restoreHost := stubCurrentHostname(t, func() (string, error) {
		return "test-host", nil
	})
	defer restoreHost()
	restoreFacts := stubCollectLocalFacts(t, func(context.Context, string) (*models.NodeFacts, error) {
		return nil, errors.New("boom")
	})
	defer restoreFacts()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := factsCmd()
		cmd.SetArgs([]string{"--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("facts Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"status": "error"`) || !strings.Contains(stdout, `"name": "test-host"`) {
		t.Fatalf("expected error node output, got %q", stdout)
	}
}

func TestDiscoverLiveSnapshotUsesRuntime(t *testing.T) {
	restore := stubStatusRuntimeLoader(t, func(context.Context) (*runtimectx.Context, error) {
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Summary: models.ClusterSummary{TotalNodes: 2},
			},
		}, nil
	})
	defer restore()

	snap, source, err := discoverLiveSnapshot(context.Background())
	if err != nil {
		t.Fatalf("discoverLiveSnapshot: %v", err)
	}
	if source != "live" {
		t.Fatalf("source = %q, want live", source)
	}
	if snap.Summary.TotalNodes != 2 {
		t.Fatalf("expected total nodes 2, got %d", snap.Summary.TotalNodes)
	}
}

func TestStatusCmdUsesLiveLoaderForOutput(t *testing.T) {
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Summary: models.ClusterSummary{TotalNodes: 2},
		}, "live", nil
	})
	defer restoreLive()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--live", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"total_nodes": 2`) {
		t.Fatalf("expected live snapshot JSON, got %q", stdout)
	}
}

func TestStatusCmdJSONIncludesDiscoveryFreshness(t *testing.T) {
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Summary: models.ClusterSummary{TotalNodes: 2},
			Freshness: &models.DiscoveryFreshness{
				Source:           "udp-window",
				ExpectedWindowMS: 2250,
				ObservedWindowMS: 2250,
				CompletedWindow:  true,
			},
		}, "live", nil
	})
	defer restoreLive()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--live", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"freshness":`) || !strings.Contains(stdout, `"source": "udp-window"`) {
		t.Fatalf("expected discovery freshness in CLI JSON output, got %q", stdout)
	}
}

func TestStatusCmdUsesCacheWrapperWhenRequested(t *testing.T) {
	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Summary: models.ClusterSummary{TotalNodes: 3},
		}, "daemon-cache", nil
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--cached", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"source": "daemon-cache"`) || !strings.Contains(stdout, `"total_nodes": 3`) {
		t.Fatalf("expected cached wrapper output, got %q", stdout)
	}
}

func TestStatusCmdMarksLiveFallbackWhenCacheFails(t *testing.T) {
	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", context.DeadlineExceeded
	})
	defer restoreCache()
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Summary: models.ClusterSummary{TotalNodes: 2},
		}, "live", nil
	})
	defer restoreLive()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--cached", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"source": "live-fallback"`) {
		t.Fatalf("expected live-fallback source, got %q", stdout)
	}
	if !strings.Contains(stdout, `"kind": "cache"`) || !strings.Contains(stdout, `using live snapshot (daemon cache unavailable)`) {
		t.Fatalf("expected cache warning in JSON output, got %q", stdout)
	}
}

func TestStatusCmdCachedOnlyUsesCacheWrapper(t *testing.T) {
	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Summary: models.ClusterSummary{TotalNodes: 4},
		}, "daemon-cache", nil
	})
	defer restoreCache()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--cached-only", "--format", "json"})
		return cmd.Execute()
	})
	if err != nil {
		t.Fatalf("status Execute: %v", err)
	}
	if stderr != "" {
		t.Fatalf("expected no stderr, got %q", stderr)
	}
	if !strings.Contains(stdout, `"source": "daemon-cache"`) || !strings.Contains(stdout, `"total_nodes": 4`) {
		t.Fatalf("expected cached-only wrapper output, got %q", stdout)
	}
}

func TestStatusCmdCachedOnlyFailsWhenCacheUnavailable(t *testing.T) {
	restoreCache := stubStatusCachedLoader(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", context.DeadlineExceeded
	})
	defer restoreCache()
	restoreLive := stubStatusLiveLoader(t, func(context.Context) (*models.ClusterSnapshot, string, error) {
		t.Fatal("expected no live fallback in cached-only mode")
		return nil, "", nil
	})
	defer restoreLive()

	stdout, stderr, err := captureProcessOutput(t, func() error {
		cmd := statusCmd()
		cmd.SetArgs([]string{"--cached-only", "--format", "json"})
		return cmd.Execute()
	})
	if err == nil {
		t.Fatal("expected cached-only cache failure")
	}
	if stdout != "" {
		t.Fatalf("expected no stdout on cached-only failure, got %q", stdout)
	}
	if !strings.Contains(stderr, "daemon cache unavailable: context deadline exceeded") {
		t.Fatalf("expected cached-only error in stderr, got %q", stderr)
	}
}

func TestAppendWarningIfMissingDeduplicates(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Warnings: []models.Warning{{Kind: "state", Message: "recovered"}},
	}
	appendWarningIfMissing(snap, models.Warning{Kind: "state", Message: "recovered"})
	appendWarningIfMissing(snap, models.Warning{Kind: "skills", Message: "recovered skills"})

	if len(snap.Warnings) != 2 {
		t.Fatalf("expected deduped warnings, got %#v", snap.Warnings)
	}
}

func TestPrintWarningWritesStderr(t *testing.T) {
	var stderr strings.Builder
	if err := printWarning(&stderr, errors.New("careful")); err != nil {
		t.Fatalf("printWarning: %v", err)
	}
	if !strings.Contains(stderr.String(), "warning: careful") {
		t.Fatalf("expected warning on stderr, got %q", stderr.String())
	}
}

type fakeServeDaemon struct {
	started             bool
	ctx                 context.Context
	watchedConfig       bool
	watchedState        bool
	watchedSkills       bool
	watchedDiscovery    bool
	watchedMesh         bool
	waitStopped         bool
	ctxCancelledInDrain bool
}

func (f *fakeServeDaemon) Start(ctx context.Context) {
	f.started = true
	f.ctx = ctx
}

func (f *fakeServeDaemon) WatchConfig(context.Context, string) { f.watchedConfig = true }

func (f *fakeServeDaemon) WatchState(context.Context, string) { f.watchedState = true }

func (f *fakeServeDaemon) WatchSkills(context.Context, string) { f.watchedSkills = true }

func (f *fakeServeDaemon) WatchDiscovery(context.Context, string) { f.watchedDiscovery = true }

func (f *fakeServeDaemon) WatchMesh(context.Context) { f.watchedMesh = true }

func (f *fakeServeDaemon) WaitStopped(context.Context) {
	f.waitStopped = true
	if f.ctx != nil && f.ctx.Err() != nil {
		f.ctxCancelledInDrain = true
	}
}

func (f *fakeServeDaemon) Snapshot() (*models.ClusterSnapshot, bool) {
	return nil, false
}

func (f *fakeServeDaemon) Meta() daemon.Metadata {
	return daemon.Metadata{}
}

func (f *fakeServeDaemon) Ledger() *reservation.Ledger { return nil }

func (f *fakeServeDaemon) Mesh() *mesh.Mesh { return nil }

func (f *fakeServeDaemon) Invalidate() {}

func (f *fakeServeDaemon) RefreshNow(context.Context) error { return nil }

func stubServeMCPStdio(t *testing.T, fn func(bool, string) error) func() {
	t.Helper()
	prev := serveMCPStdio
	serveMCPStdio = fn
	return func() {
		serveMCPStdio = prev
	}
}

func stubServeMCPHTTP(t *testing.T, fn func(context.Context, string, bool, string, string, bool) error) func() {
	t.Helper()
	prev := serveMCPHTTP
	serveMCPHTTP = fn
	return func() {
		serveMCPHTTP = prev
	}
}

func stubServeDaemonFactory(t *testing.T, fn func(time.Duration) serveDaemon) func() {
	t.Helper()
	prev := newServeDaemon
	newServeDaemon = fn
	return func() {
		newServeDaemon = prev
	}
}

func stubServeHTTPAPI(t *testing.T, fn func(context.Context, string, serveDaemon, auth.TokenSource, bool, func() a2a.AgentCard) error) func() {
	t.Helper()
	prev := serveHTTPAPI
	serveHTTPAPI = fn
	return func() {
		serveHTTPAPI = prev
	}
}

func stubCurrentHostname(t *testing.T, fn func() (string, error)) func() {
	t.Helper()
	prev := currentHostname
	currentHostname = fn
	return func() {
		currentHostname = prev
	}
}

func stubCollectLocalFacts(t *testing.T, fn func(context.Context, string) (*models.NodeFacts, error)) func() {
	t.Helper()
	prev := collectLocalFacts
	collectLocalFacts = fn
	return func() {
		collectLocalFacts = prev
	}
}

func stubStatusRuntimeLoader(t *testing.T, fn func(context.Context) (*runtimectx.Context, error)) func() {
	t.Helper()
	prev := loadStatusRuntime
	loadStatusRuntime = fn
	return func() {
		loadStatusRuntime = prev
	}
}

func stubStatusCachedLoader(t *testing.T, fn func(context.Context, string) (*models.ClusterSnapshot, string, error)) func() {
	t.Helper()
	prev := fetchStatusSnapshot
	fetchStatusSnapshot = fn
	return func() {
		fetchStatusSnapshot = prev
	}
}

func stubStatusLiveLoader(t *testing.T, fn func(context.Context) (*models.ClusterSnapshot, string, error)) func() {
	t.Helper()
	prev := loadStatusLiveSnapshot
	loadStatusLiveSnapshot = fn
	return func() {
		loadStatusLiveSnapshot = prev
	}
}

func containsString(values []string, want string) bool {
	return slices.Contains(values, want)
}
