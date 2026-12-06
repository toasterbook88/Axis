package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/terminals"
)

type stubAgentTermBackend struct {
	snap   *terminals.RawSnapshot
	screen string
}

func (b *stubAgentTermBackend) Snapshot(ctx context.Context, sockPath string) (*terminals.RawSnapshot, error) {
	return b.snap, nil
}
func (b *stubAgentTermBackend) ProcessInfo(ctx context.Context, sockPath, paneID string) ([]string, error) {
	return []string{"codex"}, nil
}
func (b *stubAgentTermBackend) ReadVisible(ctx context.Context, sockPath, paneID string, lines int) (*terminals.RawReadResult, error) {
	return &terminals.RawReadResult{PaneID: paneID, Source: terminals.SourceVisible, Text: b.screen}, nil
}

func TestAgentTerminalToolsDefaultDenyOptInAndScope(t *testing.T) {
	dir := t.TempDir()
	agentName := "codex"
	cwd := "/tmp/work"
	backend := &stubAgentTermBackend{
		snap: &terminals.RawSnapshot{
			Protocol: 22,
			Panes: []terminals.RawPane{
				{PaneID: "w1:p1", TerminalID: "term_ag_1", Agent: &agentName, AgentStatus: "done", CWD: &cwd},
			},
			TabNames: map[string]string{},
		},
		screen: "handoff ready",
	}

	cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "node-1", Hostname: "localhost", SSHUser: "user"}}}
	svc := &terminals.Service{
		Config: cfg,
		Local: &terminals.LocalService{
			Backend:    backend,
			PolicyPath: filepath.Join(dir, "missing.yaml"),
			SocketEnv:  terminals.SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
			NodeName:   "node-1",
		},
		Cache: terminals.NewCache(filepath.Join(dir, "cache.json")),
	}
	orig := newAgentTerminalsService
	newAgentTerminalsService = func() (*terminals.Service, error) { return svc, nil }
	defer func() { newAgentTerminalsService = orig }()

	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))

	// Scope gating: axis_terminal_read hidden in ScopeCluster, visible in ScopeObserve.
	r.SetScope(ScopeCluster)
	if !r.Visible("axis_terminal_list") || !r.Visible("axis_terminal_status") || r.Visible("axis_terminal_read") {
		t.Fatalf("ScopeCluster visibility wrong: list=%v status=%v read=%v",
			r.Visible("axis_terminal_list"), r.Visible("axis_terminal_status"), r.Visible("axis_terminal_read"))
	}
	r.SetScope(ScopeObserve)
	if !r.Visible("axis_terminal_read") {
		t.Fatal("ScopeObserve must show axis_terminal_read")
	}
	for _, name := range []string{"axis_terminal_list", "axis_terminal_status", "axis_terminal_read"} {
		if !isReadOnlyTool(name) {
			t.Errorf("%s should be read-only", name)
		}
	}

	// Missing policy -> default-deny through agent tools.
	out, err := r.Execute(context.Background(), "axis_terminal_list", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("axis_terminal_list err: %v", err)
	}
	var lr terminals.ListResponse
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(lr.Hosts) != 1 || lr.Hosts[0].HostStatus != terminals.HostStatusDisabled {
		t.Fatalf("missing policy list = %+v", lr)
	}
	if sum := formatToolResultSummary("axis_terminal_list", out); !strings.Contains(sum, "0 panes across 1 hosts") {
		t.Fatalf("summary = %q", sum)
	}

	outRead, err := r.Execute(context.Background(), "axis_terminal_read", json.RawMessage(`{"node":"node-1","pane":"w1:p1","source":"visible"}`))
	if err != nil {
		t.Fatalf("axis_terminal_read err: %v", err)
	}
	var rd terminals.PaneReadResponse
	if err := json.Unmarshal([]byte(outRead), &rd); err != nil {
		t.Fatalf("decode read: %v", err)
	}
	if rd.ErrorCode != terminals.ErrCodeReadDenied || !rd.Untrusted {
		t.Fatalf("missing policy read = %+v", rd)
	}

	// Explicit opt-in -> read succeeds with untrusted=true; stale expect_terminal_id -> pane_changed.
	optIn := filepath.Join(dir, "terminals.yaml")
	if err := os.WriteFile(optIn, []byte("allow_list: true\nallow_read: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.Local.PolicyPath = optIn

	outRead, err = r.Execute(context.Background(), "axis_terminal_read", json.RawMessage(`{"node":"node-1","pane":"w1:p1","expect_terminal_id":"term_ag_1","source":"visible"}`))
	if err != nil {
		t.Fatalf("opt-in read err: %v", err)
	}
	rd = terminals.PaneReadResponse{}
	if err := json.Unmarshal([]byte(outRead), &rd); err != nil {
		t.Fatalf("decode opt-in read: %v", err)
	}
	if rd.Source != terminals.SourceVisible || rd.Excerpt != "handoff ready" || !rd.Untrusted {
		t.Fatalf("opt-in read = %+v", rd)
	}

	outChanged, err := r.Execute(context.Background(), "axis_terminal_read", json.RawMessage(`{"node":"node-1","pane":"w1:p1","expect_terminal_id":"term_old","source":"visible"}`))
	if err != nil {
		t.Fatalf("pane_changed err: %v", err)
	}
	rd = terminals.PaneReadResponse{}
	_ = json.Unmarshal([]byte(outChanged), &rd)
	if rd.ErrorCode != terminals.ErrCodePaneChanged || rd.Excerpt != "" {
		t.Fatalf("expected pane_changed with empty excerpt, got %+v", rd)
	}
}
