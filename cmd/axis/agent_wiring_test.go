package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

// TestBuildAgentSessionConfigWiresGuardedShellAndSystem is the live-contract
// guard: if agentCmd ever drops RunShell/RunOnNode/SystemExtra again, this fails.
func TestBuildAgentSessionConfigWiresGuardedShellAndSystem(t *testing.T) {
	cfg := buildAgentSessionConfig(agentSessionParams{
		Endpoint:    "http://localhost:11434",
		Model:       "qwen2.5",
		SystemExtra: "custom system text",
		MaxTurns:    7,
		MaxTokens:   2048,
	})
	if cfg.SystemExtra != "custom system text" {
		t.Fatalf("SystemExtra = %q, want custom system text", cfg.SystemExtra)
	}
	if cfg.RunShell == nil {
		t.Fatal("RunShell is nil — live agent would fall back to direct sh -c")
	}
	if cfg.RunOnNode == nil {
		t.Fatal("RunOnNode is nil — live agent would reject or bypass node commands")
	}
	if cfg.RunTask == nil {
		t.Fatal("RunTask is nil")
	}
	if cfg.Model != "qwen2.5" || cfg.Endpoint != "http://localhost:11434" {
		t.Fatalf("model/endpoint not passed through: model=%q endpoint=%q", cfg.Model, cfg.Endpoint)
	}
	if cfg.MaxTurns != 7 || cfg.MaxTokens != 2048 {
		t.Fatalf("turns/tokens not passed: turns=%d tokens=%d", cfg.MaxTurns, cfg.MaxTokens)
	}
}

func TestGuardedAgentCommandRunnerPinsRequestedNode(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	prevRun := runGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	prevSignal := signalAgentDaemonRefresh
	t.Cleanup(func() {
		loadAgentShellRuntime = prevLoad
		runGuardedAgentShell = prevRun
		fetchAgentDaemonMeta = prevDaemonMeta
		signalAgentDaemonRefresh = prevSignal
	})

	rt := &runtimectx.Context{
		Config: &config.Config{
			Nodes: []config.NodeConfig{
				{Name: "studio", Hostname: "localhost", SSHUser: "me"},
				{Name: "lab-5", Hostname: "192.168.1.10", SSHUser: "axis"},
			},
		},
		Snapshot: &models.ClusterSnapshot{
			Nodes: []models.NodeFacts{
				{Name: "studio", Hostname: "localhost"},
				{Name: "lab-5", Hostname: "192.168.1.10"},
			},
		},
	}
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return rt, nil
	}
	fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
		return daemon.Metadata{}, errors.New("daemon unavailable")
	}
	signalAgentDaemonRefresh = func(context.Context, string) error { return nil }

	var gotReq execution.GuardedExecutionRequest
	runGuardedAgentShell = func(_ context.Context, gotRT *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		if gotRT != rt {
			t.Fatalf("unexpected runtime")
		}
		gotReq = req
		return execution.GuardedExecutionResult{
			OK:      true,
			Node:    "lab-5",
			Command: req.Description,
			Output:  "ok",
		}, nil
	}

	out, err := guardedAgentCommandRunner("qwen2.5", "lab-5")(context.Background(), "echo remote")
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	if !strings.Contains(out, `"node":"lab-5"`) {
		t.Fatalf("output = %q", out)
	}
	if gotReq.RequestedNode != "lab-5" {
		t.Fatalf("RequestedNode = %q, want lab-5", gotReq.RequestedNode)
	}
	if gotReq.OwnerSurface != execution.OwnerSurfaceAgentRunOnNode {
		t.Fatalf("OwnerSurface = %q, want %q", gotReq.OwnerSurface, execution.OwnerSurfaceAgentRunOnNode)
	}
	if gotReq.Description != "echo remote" {
		t.Fatalf("Description = %q", gotReq.Description)
	}
	if gotReq.OwnerLabel != "qwen2.5" {
		t.Fatalf("OwnerLabel = %q", gotReq.OwnerLabel)
	}
	if gotReq.Confirm != execution.ConfirmWord {
		t.Fatalf("Confirm = %q", gotReq.Confirm)
	}
}

func TestBuildAgentSessionConfigRunOnNodeUsesGuardedSurface(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	prevRun := runGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	t.Cleanup(func() {
		loadAgentShellRuntime = prevLoad
		runGuardedAgentShell = prevRun
		fetchAgentDaemonMeta = prevDaemonMeta
	})
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "lab-5", Hostname: "n"}},
			},
		}, nil
	}
	fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
		return daemon.Metadata{}, errors.New("no daemon")
	}
	runGuardedAgentShell = func(_ context.Context, _ *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		if req.RequestedNode != "lab-5" {
			t.Fatalf("RequestedNode = %q", req.RequestedNode)
		}
		if req.OwnerSurface != execution.OwnerSurfaceAgentRunOnNode {
			t.Fatalf("surface = %q", req.OwnerSurface)
		}
		return execution.GuardedExecutionResult{OK: true, Node: "lab-5", Output: "done"}, nil
	}

	cfg := buildAgentSessionConfig(agentSessionParams{Model: "m"})
	out, err := cfg.RunOnNode(context.Background(), "lab-5", "uname -a")
	if err != nil {
		t.Fatalf("RunOnNode: %v", err)
	}
	if !strings.Contains(out, "lab-5") {
		t.Fatalf("out = %q", out)
	}
}

func TestGuardedAgentCommandRunnerNilRuntimeErrors(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	t.Cleanup(func() { loadAgentShellRuntime = prevLoad })
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return nil, nil
	}
	_, err := guardedAgentCommandRunner("m", "lab-5")(context.Background(), "echo x")
	if err == nil || !strings.Contains(err.Error(), "nil loader result") {
		t.Fatalf("expected nil-runtime error, got %v", err)
	}
}

func TestGuardedAgentShellRunnerOwnerLabelFollowsModel(t *testing.T) {
	prevLoad := loadAgentShellRuntime
	prevRun := runGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	t.Cleanup(func() {
		loadAgentShellRuntime = prevLoad
		runGuardedAgentShell = prevRun
		fetchAgentDaemonMeta = prevDaemonMeta
	})
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) {
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "studio", Hostname: "localhost"}},
			},
		}, nil
	}
	fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
		return daemon.Metadata{}, errors.New("no daemon")
	}
	var labels []string
	runGuardedAgentShell = func(_ context.Context, _ *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		labels = append(labels, req.OwnerLabel)
		return execution.GuardedExecutionResult{OK: true, Node: req.RequestedNode, Output: "ok"}, nil
	}

	// Startup runner with model A, then a refreshed runner as after /model B.
	if _, err := guardedAgentShellRunner("model-a")(context.Background(), "echo 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := guardedAgentShellRunner("model-b")(context.Background(), "echo 2"); err != nil {
		t.Fatal(err)
	}
	if len(labels) != 2 || labels[0] != "model-a" || labels[1] != "model-b" {
		t.Fatalf("OwnerLabel sequence = %v, want [model-a model-b]", labels)
	}
}

func TestGuardedAgentRunnerHonorsInjectedRuntimeLoader(t *testing.T) {
	prevRun := runGuardedAgentShell
	prevDaemonMeta := fetchAgentDaemonMeta
	t.Cleanup(func() {
		runGuardedAgentShell = prevRun
		fetchAgentDaemonMeta = prevDaemonMeta
	})
	fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
		return daemon.Metadata{}, errors.New("no daemon")
	}

	var loadedFrom string
	mockCachedLoader := func(context.Context) (*runtimectx.Context, error) {
		loadedFrom = "cached"
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "local", Hostname: "localhost"}},
			},
		}, nil
	}
	mockLiveLoader := func(context.Context) (*runtimectx.Context, error) {
		loadedFrom = "live"
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "local", Hostname: "localhost"}},
			},
		}, nil
	}

	runGuardedAgentShell = func(_ context.Context, _ *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		return execution.GuardedExecutionResult{OK: true, Node: "local", Output: "ok"}, nil
	}

	// Default fallback (no optionalLoader)
	prevLoad := loadAgentShellRuntime
	loadAgentShellRuntime = mockCachedLoader
	t.Cleanup(func() { loadAgentShellRuntime = prevLoad })

	runnerDefault := guardedAgentShellRunner("test-model")
	if _, err := runnerDefault(context.Background(), "echo hi"); err != nil {
		t.Fatalf("runnerDefault: %v", err)
	}
	if loadedFrom != "cached" {
		t.Fatalf("default runner loadedFrom = %q, want cached", loadedFrom)
	}

	// Injected live loader (as when --live is passed)
	runnerLive := guardedAgentShellRunner("test-model", mockLiveLoader)
	if _, err := runnerLive(context.Background(), "echo hi"); err != nil {
		t.Fatalf("runnerLive: %v", err)
	}
	if loadedFrom != "live" {
		t.Fatalf("injected live runner loadedFrom = %q, want live", loadedFrom)
	}

	// Verify buildAgentSessionConfig wires RuntimeLoader to RunShell and RunOnNode
	var sessionLoadedFrom string
	mockSessionLoader := func(context.Context) (*runtimectx.Context, error) {
		sessionLoadedFrom = "session-live"
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "local-node", Hostname: "localhost"}},
			},
		}, nil
	}

	cfg := buildAgentSessionConfig(agentSessionParams{
		Model:         "session-model",
		RuntimeLoader: mockSessionLoader,
	})
	if _, err := cfg.RunShell(context.Background(), "echo s"); err != nil {
		t.Fatalf("cfg.RunShell: %v", err)
	}
	if sessionLoadedFrom != "session-live" {
		t.Fatalf("cfg.RunShell sessionLoadedFrom = %q, want session-live", sessionLoadedFrom)
	}

	sessionLoadedFrom = ""
	if _, err := cfg.RunOnNode(context.Background(), "local-node", "echo n"); err != nil {
		t.Fatalf("cfg.RunOnNode: %v", err)
	}
	if sessionLoadedFrom != "session-live" {
		t.Fatalf("cfg.RunOnNode sessionLoadedFrom = %q, want session-live", sessionLoadedFrom)
	}
}

func TestConsoleSlashRunnerHonorsInjectedRuntimeLoader(t *testing.T) {
	var loadedFrom string
	mockLiveLoader := func(context.Context) (*runtimectx.Context, error) {
		loadedFrom = "console-live"
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "local-node", Hostname: "localhost"}},
			},
		}, nil
	}

	slash := consoleSlashRunner(nil, nil, ModelChoice{}, mockLiveLoader, nil)
	out, err := slash("/facts")
	if err != nil {
		t.Fatalf("slash /facts: %v", err)
	}
	if loadedFrom != "console-live" {
		t.Fatalf("loadedFrom = %q, want console-live", loadedFrom)
	}
	if !strings.Contains(out, "local-node") {
		t.Fatalf("expected out to contain local-node, got: %q", out)
	}
}

// The same config builder serves print, positional, plain and console runs.
// A nil logger keeps embedded/non-CLI callers quiet.
func TestBuildAgentSessionConfigPreservesDailyLogger(t *testing.T) {
	log, err := agent.OpenDailySessionLog(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := buildAgentSessionConfig(agentSessionParams{SessionLog: log})
	if cfg.SessionLog != log {
		t.Fatal("CLI dropped daily logger")
	}
	if cfg = buildAgentSessionConfig(agentSessionParams{}); cfg.SessionLog != nil {
		t.Fatal("implicit logger for non-CLI caller")
	}
}
