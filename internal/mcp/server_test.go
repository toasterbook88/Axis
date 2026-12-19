package axismcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/state"
)

func TestCurrentSnapshotUsesCacheWhenRequested(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "fixture")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/snapshot/meta":
			_ = json.NewEncoder(w).Encode(daemon.Metadata{
				Source:             "daemon-cache",
				Ready:              true,
				RefreshIntervalSec: 60,
				PublicationID:      "pub-1",
			})
		case "/snapshot":
			_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{
				Publication: &models.PublicationEnvelope{ID: "pub-1"},
				Status:      models.SnapshotHealthy,
				Summary: models.ClusterSummary{
					TotalNodes: 2,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	snap, err := currentSnapshot(context.Background(), true, server.URL)
	if err != nil {
		t.Fatalf("currentSnapshot: %v", err)
	}
	if snap.Summary.TotalNodes != 2 {
		t.Fatalf("expected cached snapshot total nodes 2, got %d", snap.Summary.TotalNodes)
	}
}

func TestCurrentSnapshotUsesLiveRuntimeWhenNotCached(t *testing.T) {
	restore := stubMCPRuntime(t, &runtimectx.Context{
		Snapshot: &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 3,
			},
		},
	}, nil)
	defer restore()

	snap, err := currentSnapshot(context.Background(), false, "")
	if err != nil {
		t.Fatalf("currentSnapshot: %v", err)
	}
	if snap.Summary.TotalNodes != 3 {
		t.Fatalf("expected live snapshot total nodes 3, got %d", snap.Summary.TotalNodes)
	}
}

func TestPlacementDecisionToolUsesLiveRuntimeStateAndWarnings(t *testing.T) {
	restore := stubMCPRuntime(t, &runtimectx.Context{
		Snapshot: &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				mcpNode("alpha", "alpha.internal", 8192, 8192, "low", "git"),
				mcpNode("beta", "beta.internal", 6144, 6144, "low", "git"),
			},
			Warnings: []models.Warning{
				{Kind: "state", Message: "recovered local AXIS state"},
			},
		},
		State: &state.ClusterState{
			Nodes: map[string]state.NodeState{
				"alpha": {ReservedMB: 4096},
			},
		},
	}, nil)
	defer restore()

	result, err := placementDecisionTool(context.Background(), toolRequest(map[string]any{
		"description": "analyze a git repo",
	}), NewSessionCache(30*time.Second, false, ""))
	if err != nil {
		t.Fatalf("placementDecisionTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
	}

	decision, ok := result.StructuredContent.(models.PlacementDecision)
	if !ok {
		t.Fatalf("expected placement decision structured content, got %#v", result.StructuredContent)
	}
	if decision.Node != "beta" {
		t.Fatalf("expected beta to win after state overlay, got %q", decision.Node)
	}
	if len(decision.Reasoning) == 0 || decision.Reasoning[0] != "warning: recovered local AXIS state" {
		t.Fatalf("expected warning reasoning prefix, got %#v", decision.Reasoning)
	}
}

func TestPlacementDecisionKeepsPublishedReservations(t *testing.T) {
	restore := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		busy := mcpNode("alpha", "alpha.example", 8192, 8192, "low", "git")
		busy.RAMReservedMB = 6144
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Publication: &models.PublicationEnvelope{
				ID: "committed", Ledger: models.PublicationLedgerEvidence{Available: true},
			},
			Nodes: []models.NodeFacts{busy, mcpNode("beta", "beta.example", 6144, 6144, "low", "git")},
		}, "daemon-cache", nil
	})
	defer restore()
	defer stubMCPStateLoader(t, func() (*state.ClusterState, error) { return &state.ClusterState{}, nil })()
	cache := NewSessionCache(time.Minute, true, "stub")
	result, err := placementDecisionTool(t.Context(), toolRequest(map[string]any{
		"description": "analyze a git repo",
	}), cache)
	if err != nil {
		t.Fatal(err)
	}
	decision, ok := result.StructuredContent.(models.PlacementDecision)
	if !ok || decision.Node != "beta" {
		t.Fatalf("empty local state erased published reservation, selected %q", decision.Node)
	}
}

func TestPlacementDecisionToolCachedPathAppendsRecoveredStateWarning(t *testing.T) {
	restoreFetch := stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				mcpNode("node-a", "node-a.internal", 8192, 4096, "low", "git"),
			},
		}, "daemon-cache", nil
	})
	defer restoreFetch()

	restoreState := stubMCPStateLoader(t, func() (*state.ClusterState, error) {
		return &state.ClusterState{Nodes: map[string]state.NodeState{}}, errors.New("recovered local AXIS state")
	})
	defer restoreState()

	result, err := placementDecisionTool(context.Background(), toolRequest(map[string]any{
		"description": "analyze a git repo",
	}), NewSessionCache(30*time.Second, true, "ignored"))
	if err != nil {
		t.Fatalf("placementDecisionTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
	}

	decision, ok := result.StructuredContent.(models.PlacementDecision)
	if !ok {
		t.Fatalf("expected placement decision structured content, got %#v", result.StructuredContent)
	}
	if len(decision.Reasoning) == 0 || decision.Reasoning[0] != "warning: recovered local AXIS state" {
		t.Fatalf("expected warning reasoning prefix, got %#v", decision.Reasoning)
	}
}

func TestRunCommandReportsMissingExecutable(t *testing.T) {
	restoreLookPath := stubLookPath(t, func(string) (string, error) {
		return "", errors.New("missing executable")
	})
	defer restoreLookPath()

	result := runCommand(context.Background(), "tailscale", "status")
	if result.Available {
		t.Fatal("expected unavailable command")
	}
	if !strings.Contains(result.Error, "missing executable") {
		t.Fatalf("expected missing executable error, got %q", result.Error)
	}
}

func TestRunCommandReportsCommandFailure(t *testing.T) {
	restoreLookPath := stubLookPath(t, func(name string) (string, error) {
		return "/usr/bin/" + name, nil
	})
	defer restoreLookPath()
	restoreExec := stubExecCommand(t, func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "bash", "-lc", "printf boom && exit 5")
	})
	defer restoreExec()

	result := runCommand(context.Background(), "tailscale", "status")
	if !result.Available {
		t.Fatal("expected command to be available")
	}
	if result.Output != "boom" {
		t.Fatalf("expected output boom, got %q", result.Output)
	}
	if !strings.Contains(result.Error, "exit status 5") {
		t.Fatalf("expected exit status error, got %q", result.Error)
	}
}

func TestRunFirstAvailableCommandFallsBackToSecondCandidate(t *testing.T) {
	restoreLookPath := stubLookPath(t, func(name string) (string, error) {
		if name == "ip" {
			return "", errors.New("ip missing")
		}
		return "/sbin/" + name, nil
	})
	defer restoreLookPath()
	restoreExec := stubExecCommand(t, func(ctx context.Context, _ string, _ ...string) *exec.Cmd {
		return exec.CommandContext(ctx, "bash", "-lc", "printf ifconfig-ok")
	})
	defer restoreExec()

	result := runFirstAvailableCommand(context.Background(), []string{"ip", "addr"}, []string{"ifconfig"})
	if !result.Available {
		t.Fatal("expected fallback command to run")
	}
	if result.Command != "ifconfig" {
		t.Fatalf("expected fallback command ifconfig, got %q", result.Command)
	}
	if result.Output != "ifconfig-ok" {
		t.Fatalf("expected fallback output, got %q", result.Output)
	}
}

func TestSSHConnectivityTestToolReportsConfigError(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	result, err := sshConnectivityTestTool(context.Background(), toolRequest(map[string]any{
		"node": "node-a",
	}))
	if err != nil {
		t.Fatalf("sshConnectivityTestTool: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected tool error result")
	}
	if !strings.Contains(toolResultText(t, result), "reading config") {
		t.Fatalf("expected config load error, got %q", toolResultText(t, result))
	}
}

func TestSSHConnectivityTestToolReportsMissingNode(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeMCPConfig(t, home, "nodes:\n  - name: other\n    hostname: other.internal\n    ssh_user: me\n")

	result, err := sshConnectivityTestTool(context.Background(), toolRequest(map[string]any{
		"node": "node-a",
	}))
	if err != nil {
		t.Fatalf("sshConnectivityTestTool: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected tool error result")
	}
	if !strings.Contains(toolResultText(t, result), `node "node-a" not found`) {
		t.Fatalf("expected missing node error, got %q", toolResultText(t, result))
	}
}

func TestSSHConnectivityTestToolSuccess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeMCPConfig(t, home, "nodes:\n  - name: node-a\n    hostname: node-a.internal\n    ssh_user: me\n")

	fakeExec := &fakeMCPRemoteExec{output: "axis-ok"}
	restoreRemote := stubMCPRemoteFactory(t, func(config.NodeConfig) mcpRemoteExecutor {
		return fakeExec
	})
	defer restoreRemote()

	result, err := sshConnectivityTestTool(context.Background(), toolRequest(map[string]any{
		"node": "node-a",
	}))
	if err != nil {
		t.Fatalf("sshConnectivityTestTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
	}

	payload, ok := result.StructuredContent.(sshConnectivityResult)
	if !ok {
		t.Fatalf("expected ssh connectivity result, got %#v", result.StructuredContent)
	}
	if !payload.OK {
		t.Fatalf("expected connectivity success, got %#v", payload)
	}
	if payload.Node != "node-a" || payload.Host != "node-a.internal" {
		t.Fatalf("unexpected payload: %#v", payload)
	}
	if !fakeExec.closed {
		t.Fatal("expected executor close")
	}
}

type fakeMCPRemoteExec struct {
	output string
	err    error
	closed bool
}

func (f *fakeMCPRemoteExec) Run(context.Context, string) (string, error) {
	return f.output, f.err
}

func (f *fakeMCPRemoteExec) Close() error {
	f.closed = true
	return nil
}

func stubMCPRuntime(t *testing.T, rt *runtimectx.Context, err error) func() {
	t.Helper()
	prev := loadMCPRuntime
	loadMCPRuntime = func(context.Context) (*runtimectx.Context, error) {
		return rt, err
	}
	return func() {
		loadMCPRuntime = prev
	}
}

func stubMCPStateLoader(t *testing.T, fn func() (*state.ClusterState, error)) func() {
	t.Helper()
	prev := loadMCPState
	loadMCPState = fn
	return func() {
		loadMCPState = prev
	}
}

func stubCachedSnapshotFetcher(t *testing.T, fn func(context.Context, string) (*models.ClusterSnapshot, string, error)) func() {
	t.Helper()
	prev := fetchCachedSnapshot
	fetchCachedSnapshot = fn
	return func() {
		fetchCachedSnapshot = prev
	}
}

func stubLookPath(t *testing.T, fn func(string) (string, error)) func() {
	t.Helper()
	prev := lookPath
	lookPath = fn
	return func() {
		lookPath = prev
	}
}

func stubExecCommand(t *testing.T, fn func(context.Context, string, ...string) *exec.Cmd) func() {
	t.Helper()
	prev := execCommand
	execCommand = fn
	return func() {
		execCommand = prev
	}
}

func stubMCPRemoteFactory(t *testing.T, fn func(config.NodeConfig) mcpRemoteExecutor) func() {
	t.Helper()
	prev := newMCPRemoteExecutor
	newMCPRemoteExecutor = fn
	return func() {
		newMCPRemoteExecutor = prev
	}
}

func toolRequest(args map[string]any) mcpproto.CallToolRequest {
	return mcpproto.CallToolRequest{
		Params: mcpproto.CallToolParams{
			Arguments: args,
		},
	}
}

func toolResultText(t *testing.T, result *mcpproto.CallToolResult) string {
	t.Helper()
	if len(result.Content) == 0 {
		return ""
	}
	text, ok := mcpproto.AsTextContent(result.Content[0])
	if !ok {
		t.Fatalf("expected text content, got %#v", result.Content[0])
	}
	return text.Text
}

func mcpNode(name, hostname string, totalRAM, freeRAM int64, pressure string, tools ...string) models.NodeFacts {
	node := models.NodeFacts{
		Name:        name,
		Hostname:    hostname,
		Status:      models.StatusComplete,
		CollectedAt: time.Now().UTC(), RuntimeEvidence: models.RuntimeEvidence{ObservedAt: time.Now().UTC(), Coverage: models.RuntimeObserved},
		Resources: &models.Resources{
			RAMTotalMB: totalRAM,
			RAMFreeMB:  freeRAM,
			Pressure:   pressure,
			CPUCores:   8,
		},
	}
	for _, tool := range tools {
		node.Tools = append(node.Tools, models.ToolInfo{Name: tool, Version: "test"})
	}
	return node
}

func writeMCPConfig(t *testing.T, home string, content string) {
	t.Helper()
	cfgPath := filepath.Join(home, ".axis", "nodes.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte(content), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}
}

func TestNewServerWiresDaemonCacheInvalidation(t *testing.T) {
	fetchCount := 0
	restore := stubMCPRuntime(t, nil, nil)
	defer restore()

	loadMCPRuntime = func(ctx context.Context) (*runtimectx.Context, error) {
		fetchCount++
		return &runtimectx.Context{
			Snapshot: &models.ClusterSnapshot{
				Status: models.SnapshotHealthy,
			},
		}, nil
	}

	d := daemon.New(10*time.Second, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
		}, nil
	})

	s := NewServer(false, "", d)
	if s == nil {
		t.Fatal("expected non-nil server")
	}

	tool, ok := s.ListTools()["cluster_snapshot"]
	if !ok {
		t.Fatal("expected cluster_snapshot tool to be registered")
	}

	ctx := context.Background()
	_, err := tool.Handler(ctx, toolRequest(nil))
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if fetchCount != 1 {
		t.Fatalf("expected 1 fetch, got %d", fetchCount)
	}

	_, err = tool.Handler(ctx, toolRequest(nil))
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if fetchCount != 1 {
		t.Fatalf("expected cache hit, got %d", fetchCount)
	}

	err = d.RefreshWithTrigger(ctx, "manual")
	if err != nil {
		t.Fatalf("daemon refresh: %v", err)
	}

	_, err = tool.Handler(ctx, toolRequest(nil))
	if err != nil {
		t.Fatalf("tool call: %v", err)
	}
	if fetchCount != 2 {
		t.Fatalf("expected cache invalidation to trigger fresh fetch, got %d", fetchCount)
	}
}

func TestVerifyExecutionSafetyToolVetoesDestructive(t *testing.T) {
	result, err := verifyExecutionSafetyTool(context.Background(), toolRequest(map[string]any{
		"command": "rm -rf /tmp/important-dir",
	}))
	if err != nil {
		t.Fatalf("verifyExecutionSafetyTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
	}
	out, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %#v", result.StructuredContent)
	}
	if out["verdict"] != "VETO" {
		t.Fatalf("expected VETO for rm -rf, got %v", out["verdict"])
	}
	if out["program"] != "rm" {
		t.Fatalf("expected program rm, got %v", out["program"])
	}
}

func TestVerifyExecutionSafetyToolAllowsReadOnly(t *testing.T) {
	result, err := verifyExecutionSafetyTool(context.Background(), toolRequest(map[string]any{
		"command": "ls -la /tmp",
	}))
	if err != nil {
		t.Fatalf("verifyExecutionSafetyTool: %v", err)
	}
	out, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %#v", result.StructuredContent)
	}
	if out["verdict"] != "SAFE" {
		t.Fatalf("expected SAFE for ls, got %v", out["verdict"])
	}
}

func TestVerifyExecutionSafetyToolDefaultsSurfaceToShell(t *testing.T) {
	result, err := verifyExecutionSafetyTool(context.Background(), toolRequest(map[string]any{
		"command": "git push --force origin main",
	}))
	if err != nil {
		t.Fatalf("verifyExecutionSafetyTool: %v", err)
	}
	out, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %#v", result.StructuredContent)
	}
	if out["verdict"] != "PROMPT" {
		t.Fatalf("expected PROMPT for git push --force, got %v", out["verdict"])
	}
	if out["surface"] != "shell" {
		t.Fatalf("expected default surface shell, got %v", out["surface"])
	}
}

func TestSimulateWorkloadPlanReturnsRankedCandidates(t *testing.T) {
	restore := stubMCPRuntime(t, &runtimectx.Context{
		Snapshot: &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				mcpNode("alpha", "alpha.internal", 8192, 8192, "low", "git"),
				mcpNode("beta", "beta.internal", 16384, 16384, "low", "git"),
			},
		},
		State: &state.ClusterState{},
	}, nil)
	defer restore()

	result, err := simulateWorkloadPlanTool(context.Background(), toolRequest(map[string]any{
		"task_description": "analyze a git repo",
	}), NewSessionCache(30*time.Second, false, ""))
	if err != nil {
		t.Fatalf("simulateWorkloadPlanTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
	}
	out, ok := result.StructuredContent.(map[string]any)
	if !ok {
		t.Fatalf("expected map, got %#v", result.StructuredContent)
	}
	if out["best_node"] == nil || out["best_node"] == "" {
		t.Fatalf("expected non-empty best_node, got %v", out["best_node"])
	}
	ranked, ok := out["ranked_candidates"].([]map[string]any)
	if !ok {
		t.Fatalf("expected ranked_candidates slice, got %T", out["ranked_candidates"])
	}
	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked candidates, got %d", len(ranked))
	}
	// Every ranked candidate must carry a fit_score.
	for _, c := range ranked {
		if _, hasFit := c["fit_score"]; !hasFit {
			t.Fatalf("ranked candidate missing fit_score: %#v", c)
		}
	}
}

func TestPlacementToolsAdvertiseFastest(t *testing.T) {
	tools := NewServer(false, "", nil).ListTools()
	for _, name := range []string{"placement_decision", "simulate_workload_plan"} {
		prop, ok := tools[name].Tool.InputSchema.Properties["objective"].(map[string]any)
		if !ok {
			t.Fatalf("%s has no objective property", name)
		}
		if got := fmt.Sprint(prop["description"]); !strings.Contains(got, "capacity (default), spread, headroom, or fastest") {
			t.Fatalf("%s objective description = %q", name, got)
		}
	}
}

func TestSimulateWorkloadPlanFastestCandidateMetrics(t *testing.T) {
	const task = "analyze a git repo"
	reqs := placement.InferRequirements(task)
	for _, tc := range []struct {
		name       string
		times      map[string]int64
		best       string
		metric     string
		degradedTo models.PlacementObjective
	}{
		{"all timed", map[string]int64{"alpha": 100, "beta": 200}, "alpha", placement.RankingMetricPredictedCompletionTime, ""},
		{"one missing", map[string]int64{"alpha": 100}, "beta", placement.RankingMetricAllocRAM, models.PlacementObjectiveCapacity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &state.ClusterState{}
			for node, ms := range tc.times {
				st.RecordObservation(models.ExecutionObservation{
					Scope:          placement.ObservationScopeForRequirements(node, reqs),
					LastSuccess:    true,
					WallTimeMS:     ms,
					LastWallTimeMS: ms,
				})
			}
			restore := stubMCPRuntime(t, &runtimectx.Context{
				Snapshot: &models.ClusterSnapshot{
					Status: models.SnapshotHealthy,
					Nodes: []models.NodeFacts{
						mcpNode("alpha", "alpha.internal", 8192, 8192, "low", "git"),
						mcpNode("beta", "beta.internal", 16384, 16384, "low", "git"),
					},
				},
				State: st,
			}, nil)
			defer restore()

			result, err := simulateWorkloadPlanTool(context.Background(), toolRequest(map[string]any{
				"task_description": task,
				"objective":        "fastest",
			}), NewSessionCache(30*time.Second, false, ""))
			if err != nil {
				t.Fatalf("simulateWorkloadPlanTool: %v", err)
			}
			if result.IsError {
				t.Fatalf("expected success result, got error: %s", toolResultText(t, result))
			}
			out := result.StructuredContent.(map[string]any)
			ranking := out["ranking"].(*models.PlacementRanking)
			if out["best_node"] != tc.best || ranking.Metric.Name != tc.metric || ranking.DegradedTo != tc.degradedTo {
				t.Fatalf("best=%v ranking=%#v", out["best_node"], ranking)
			}
			ranked := out["ranked_candidates"].([]map[string]any)
			if len(ranked) != 2 || ranked[0]["node"] != tc.best || ranked[0]["ranking_metric"] != ranking.Metric {
				t.Fatalf("ranked candidates = %#v", ranked)
			}
			for _, candidate := range ranked {
				if metric := candidate["ranking_metric"].(models.RankingMetric); metric.Name != tc.metric {
					t.Fatalf("%v metric = %#v, want %s", candidate["node"], metric, tc.metric)
				}
			}
		})
	}
}
