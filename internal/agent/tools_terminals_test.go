package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"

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
	var lr terminals.ListToolResult
	if err := json.Unmarshal([]byte(out), &lr); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if lr.Summary.Totals.Hosts != 1 || lr.Summary.Totals.Disabled != 1 || len(lr.Summary.Hosts) != 1 || lr.Summary.Hosts[0].Status != terminals.HostStatusDisabled {
		t.Fatalf("missing policy list = %+v", lr)
	}
	if strings.Contains(out, `"pane_id"`) || strings.Contains(out, `"cwd"`) {
		t.Fatalf("fleet list leaked pane bodies: %s", out)
	}
	if sum := formatToolResultSummary("axis_terminal_list", out); sum != "axis_terminal_list: "+lr.Summary.Report {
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

	outNode, err := r.Execute(context.Background(), "axis_terminal_list", json.RawMessage(`{"node":"node-1"}`))
	if err != nil {
		t.Fatalf("node list err: %v", err)
	}
	assertTerminalListKeys(t, outNode, true)
	var node terminals.ListToolResult
	if err := json.Unmarshal([]byte(outNode), &node); err != nil {
		t.Fatal(err)
	}
	if node.Summary.Totals.Panes != 1 || len(node.Panes) != 1 || node.Panes[0].PaneID != "w1:p1" || node.Panes[0].TerminalID != "term_ag_1" || strings.Contains(outNode, "/tmp/work") || strings.Contains(outNode, `"cwd"`) {
		t.Fatalf("node list = %s", outNode)
	}
	outFleet, err := r.Execute(context.Background(), "axis_terminal_list", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	assertTerminalListKeys(t, outFleet, false)
	if strings.Contains(outFleet, "term_ag_1") || strings.Contains(outFleet, "/tmp/work") || formatToolResultSummary("axis_terminal_list", outFleet) != "axis_terminal_list: "+node.Summary.Report {
		t.Fatalf("fleet result or completion lost its summary contract: %s", outFleet)
	}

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

func TestAgentTerminalListRunRecordsReport(t *testing.T) {
	for _, name := range []string{"axis_terminal_list", toolCallName} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log, err := OpenDailySessionLog(dir)
			if err != nil {
				t.Fatal(err)
			}
			when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			log.now = func() time.Time { return when }
			call := toolCall("terminal-call", name, `{"cached_only":true}`)
			if name == toolCallName {
				call = toolCall("terminal-call", name, `{"name":" AXIS_TERMINAL_LIST ","arguments":{"cached_only":true}}`)
			}
			obs := &recordingObserver{}
			be := &scriptedBackend{responses: []chat.Message{
				{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{call}},
				{Role: chat.RoleAssistant, Content: "done"},
			}}
			a := newSessionLogAgent(t, log, obs, be)
			a.tools.SetDisableDeferral(name != toolCallName)
			host := config.NodeConfig{Name: "node-a", Hostname: "node.example.invalid"}
			cache := terminals.NewCache(filepath.Join(dir, "cache.json"))
			cache.ReconcileLive(host, "", terminals.HostInventory{HostStatus: terminals.HostStatusLive, ObservedAt: when, Panes: []terminals.PaneSummary{{PaneID: "w1:p1", TerminalID: "term_x"}}})
			svc := &terminals.Service{Config: &config.Config{Nodes: []config.NodeConfig{host}}, Cache: cache}
			previous := newAgentTerminalsService
			newAgentTerminalsService = func() (*terminals.Service, error) { return svc, nil }
			t.Cleanup(func() { newAgentTerminalsService = previous })
			res, err := svc.List(context.Background(), terminals.ListOptions{CachedOnly: true})
			if err != nil || res.Summary.Totals.LastSeenPanes != 1 {
				t.Fatalf("cached fixture: %+v, %v", res, err)
			}
			report := res.Summary.Report
			if err := a.Run(context.Background(), "list terminals"); err != nil {
				t.Fatal(err)
			}
			want := "axis_terminal_list: " + report
			if !strings.Contains(strings.Join(obs.all(), "\n"), fmt.Sprintf("ok terminal-call/%s %q", name, want)) {
				t.Fatalf("unexpected observer events: %v", obs.all())
			}
			raw, err := os.ReadFile(filepath.Join(dir, "agent-2026-01-02.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range allSessionRecords(t, raw) {
				if rec.Tool != nil && rec.Tool.Name == name && rec.Tool.Event == "succeeded" && rec.Tool.Summary == want {
					return
				}
			}
			t.Fatal("session log missing terminal report")
		})
	}
}

func TestAgentTerminalFleetReportSurvivesConversationCap(t *testing.T) {
	dir := t.TempDir()
	nodes := make([]config.NodeConfig, 20)
	for i := range nodes {
		nodes[i] = config.NodeConfig{Name: fmt.Sprintf("node-%02d", i), Hostname: "node.example.invalid", SSHUser: "user"}
	}
	svc := &terminals.Service{Config: &config.Config{Nodes: nodes}, Cache: terminals.NewCache(filepath.Join(dir, "empty.json"))}
	previous := newAgentTerminalsService
	newAgentTerminalsService = func() (*terminals.Service, error) { return svc, nil }
	t.Cleanup(func() { newAgentTerminalsService = previous })
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
	r.SetScope(ScopeCluster)
	payload, err := r.Execute(context.Background(), "axis_terminal_list", json.RawMessage(`{"cached_only":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var result terminals.ListToolResult
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		t.Fatal(err)
	}
	c := chat.NewConversation(1000)
	c.Append(chat.Message{Role: chat.RoleTool, Content: payload})
	kept := c.Messages()[0].Content
	totals, err := json.Marshal(result.Summary.Totals)
	if err != nil {
		t.Fatal(err)
	}
	if result.Summary.Totals.Hosts != 20 || len(kept) >= len(payload) || !strings.Contains(kept, result.Summary.Report) || !strings.Contains(kept, string(totals)) {
		t.Fatalf("clipped %d to %d bytes without preserving 20-host totals and report: %s", len(payload), len(kept), kept)
	}
}

func assertTerminalListKeys(t *testing.T, body string, node bool) {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	check := func(v any, keys string) {
		t.Helper()
		obj, ok := v.(map[string]any)
		if !ok || strings.Join(slices.Sorted(maps.Keys(obj)), " ") != keys {
			t.Fatalf("unexpected fields for %s: %v", keys, v)
		}
	}
	if node {
		check(v, "observed_at panes summary")
		check(v["panes"].([]any)[0], "agent agent_status has_transcript_ref pane_id read_allowed terminal_id")
	} else {
		check(v, "observed_at summary")
	}
	s := v["summary"].(map[string]any)
	check(s, "hosts report totals")
	check(s["hosts"].([]any)[0], "agent_statuses agents evidence node observed_at panes read_allowed stale status transcript_refs")
	check(s["totals"], "cached current_panes disabled error herdr_unavailable hosts last_seen_panes live not_observed_hosts other panes read_allowed transcript_refs unreachable")
}

func TestTerminalListSummariesIgnoreUnrelatedBridgedResults(t *testing.T) {
	a := New(Config{})
	call := toolCall("call", toolCallName, `{"name":"read_file","arguments":{"path":"example"}}`)
	if got := a.completedToolSummary(call, `{"summary":{"report":"unrelated document"}}`); strings.Contains(got, "unrelated document") {
		t.Fatalf("bridged summary = %q", got)
	}
	if got := summarizeTerminalListTool("bad JSON"); got != "axis_terminal_list: completed" {
		t.Fatalf("malformed result = %q", got)
	}
}
