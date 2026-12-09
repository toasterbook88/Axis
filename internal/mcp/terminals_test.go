package axismcp

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/terminals"
)

type stubMCPTermBackend struct {
	snap   *terminals.RawSnapshot
	screen string
}

func (b *stubMCPTermBackend) Snapshot(ctx context.Context, sockPath string) (*terminals.RawSnapshot, error) {
	return b.snap, nil
}
func (b *stubMCPTermBackend) ProcessInfo(ctx context.Context, sockPath, paneID string) ([]string, error) {
	return []string{"grok"}, nil
}
func (b *stubMCPTermBackend) ReadVisible(ctx context.Context, sockPath, paneID string, lines int) (*terminals.RawReadResult, error) {
	return &terminals.RawReadResult{PaneID: paneID, Source: terminals.SourceVisible, Text: b.screen}, nil
}

func TestMCPTerminalToolsAnnotationsAndDefaultDenyOptIn(t *testing.T) {
	s := NewServer(false, "", nil)
	tools := s.ListTools()
	for _, name := range []string{"terminal_list", "terminal_status", "terminal_read"} {
		st, ok := tools[name]
		if !ok {
			t.Fatalf("missing MCP tool %q", name)
		}
		if st.Tool.Annotations.ReadOnlyHint == nil || !*st.Tool.Annotations.ReadOnlyHint {
			t.Errorf("MCP tool %q must set ReadOnlyHint=true", name)
		}
	}

	dir := t.TempDir()
	agentName := "grok"
	cwd := "/tmp/work"
	cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "node-1", Hostname: "localhost", SSHUser: "user"}}}
	svc := &terminals.Service{
		Config: cfg,
		Local: &terminals.LocalService{
			Backend: &stubMCPTermBackend{
				snap: &terminals.RawSnapshot{
					Protocol: 22,
					Panes: []terminals.RawPane{
						{PaneID: "w1:p2", TerminalID: "term_mcp_1", Agent: &agentName, AgentStatus: "idle", CWD: &cwd},
					},
					TabNames: map[string]string{},
				},
				screen: "mcp visible output",
			},
			PolicyPath: filepath.Join(dir, "missing.yaml"),
			SocketEnv:  terminals.SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
			NodeName:   "node-1",
		},
		Cache: terminals.NewCache(filepath.Join(dir, "cache.json")),
	}
	orig := newMCPTerminalsService
	newMCPTerminalsService = func() (*terminals.Service, error) { return svc, nil }
	defer func() { newMCPTerminalsService = orig }()

	// Missing policy -> default-deny through MCP.
	res, err := terminalListMCPTool(context.Background(), mcpproto.CallToolRequest{})
	if err != nil || res.IsError {
		t.Fatalf("terminal_list missing policy: res=%+v err=%v", res, err)
	}
	var lr terminals.ListToolResult
	if err := json.Unmarshal([]byte(res.Content[0].(mcpproto.TextContent).Text), &lr); err != nil {
		t.Fatalf("decode mcp list: %v", err)
	}
	if lr.Summary.Totals.Disabled != 1 || len(lr.Summary.Hosts) != 1 || lr.Summary.Hosts[0].Status != terminals.HostStatusDisabled {
		t.Fatalf("expected disabled host on missing policy, got %+v", lr)
	}

	// Allow list only (allow_read omitted -> defaults false).
	listOnly := filepath.Join(dir, "list-only.yaml")
	_ = os.WriteFile(listOnly, []byte("allow_list: true\n"), 0o600)
	svc.Local.PolicyPath = listOnly

	for _, node := range []string{"", "node-1"} {
		req := mcpproto.CallToolRequest{}
		req.Params.Arguments = map[string]any{"node": node}
		list, err := terminalListMCPTool(context.Background(), req)
		if err != nil || list.IsError {
			t.Fatalf("list node=%q: %+v %v", node, list, err)
		}
		body := list.Content[0].(mcpproto.TextContent).Text
		assertTerminalListKeys(t, body, node != "")
		var result terminals.ListToolResult
		if err := json.Unmarshal([]byte(body), &result); err != nil {
			t.Fatal(err)
		}
		if result.Summary.Totals.Panes != 1 || strings.Contains(body, "/tmp/work") {
			t.Fatalf("unexpected list %s", body)
		}
		if node == "" {
			if result.Panes != nil || strings.Contains(body, "term_mcp_1") {
				t.Fatalf("unexpected fleet index: %s", body)
			}
		} else if len(result.Panes) != 1 || result.Panes[0].TerminalID != "term_mcp_1" || result.Panes[0].PaneID != "w1:p2" || result.Panes[0].ReadAllowed {
			t.Fatalf("unexpected pane index: %s", body)
		}
	}

	readReq := mcpproto.CallToolRequest{}
	readReq.Params.Arguments = map[string]any{"node": "node-1", "pane": "w1:p2", "source": "visible"}
	resRead, err := terminalReadMCPTool(context.Background(), readReq)
	if err != nil || resRead.IsError {
		t.Fatalf("terminal_read list-only: res=%+v err=%v", resRead, err)
	}
	var rd terminals.PaneReadResponse
	_ = json.Unmarshal([]byte(resRead.Content[0].(mcpproto.TextContent).Text), &rd)
	if rd.ErrorCode != terminals.ErrCodeReadDenied || rd.Excerpt != "" || !rd.Untrusted {
		t.Fatalf("expected read_denied on omitted allow_read, got %+v", rd)
	}

	// Explicit opt-in -> status & read succeed.
	optIn := filepath.Join(dir, "optin.yaml")
	_ = os.WriteFile(optIn, []byte("allow_list: true\nallow_read: true\n"), 0o600)
	svc.Local.PolicyPath = optIn

	stReq := mcpproto.CallToolRequest{}
	stReq.Params.Arguments = map[string]any{"node": "node-1", "pane": "w1:p2", "expect_terminal_id": "term_mcp_1"}
	resSt, err := terminalStatusMCPTool(context.Background(), stReq)
	if err != nil || resSt.IsError {
		t.Fatalf("terminal_status opt-in: %+v %v", resSt, err)
	}
	var st terminals.PaneStatusResponse
	_ = json.Unmarshal([]byte(resSt.Content[0].(mcpproto.TextContent).Text), &st)
	if st.Pane == nil || st.TerminalID != "term_mcp_1" {
		t.Fatalf("unexpected status: %+v", st)
	}

	readReq.Params.Arguments = map[string]any{"node": "node-1", "pane": "w1:p2", "expect_terminal_id": "term_mcp_1", "source": "visible"}
	resRead, err = terminalReadMCPTool(context.Background(), readReq)
	if err != nil || resRead.IsError {
		t.Fatalf("terminal_read opt-in: %+v %v", resRead, err)
	}
	rd = terminals.PaneReadResponse{}
	_ = json.Unmarshal([]byte(resRead.Content[0].(mcpproto.TextContent).Text), &rd)
	if rd.Source != terminals.SourceVisible || rd.Excerpt != "mcp visible output" || !rd.Untrusted {
		t.Fatalf("unexpected read: %+v", rd)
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
