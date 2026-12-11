package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/terminals"
)

type stubTerminalBackend struct {
	snap   *terminals.RawSnapshot
	procs  map[string][]string
	screen string
}

func (b *stubTerminalBackend) Snapshot(ctx context.Context, sockPath string) (*terminals.RawSnapshot, error) {
	return b.snap, nil
}

func (b *stubTerminalBackend) ProcessInfo(ctx context.Context, sockPath, paneID string) ([]string, error) {
	return b.procs[paneID], nil
}

func (b *stubTerminalBackend) ReadVisible(ctx context.Context, sockPath, paneID string, lines int) (*terminals.RawReadResult, error) {
	return &terminals.RawReadResult{PaneID: paneID, Source: terminals.SourceVisible, Text: b.screen}, nil
}

func stubTerminalsSvc(t *testing.T, svc *terminals.Service) func() {
	t.Helper()
	orig := newTerminalsService
	newTerminalsService = func(localOnly bool) (*terminals.Service, error) {
		return svc, nil
	}
	return func() { newTerminalsService = orig }
}

func TestTerminalCLILocalDefaultDenyAndOptIn(t *testing.T) {
	dir := t.TempDir()
	agent := ""
	cwd := "/tmp/project"
	title := "Release check"
	backend := &stubTerminalBackend{
		snap: &terminals.RawSnapshot{
			Protocol: 22,
			Panes: []terminals.RawPane{
				{
					PaneID:                "w1:p1",
					TerminalID:            "term_cli_1",
					Agent:                 &agent,
					AgentStatus:           "done",
					CWD:                   &cwd,
					TerminalTitleStripped: &title,
					Revision:              42,
				},
			},
			TabNames: map[string]string{},
		},
		procs:  map[string][]string{"w1:p1": {"codex"}},
		screen: "release checks green",
	}

	// 1. Missing policy -> default-deny (exits 0 with structured JSON under --local --format json).
	missingPolicy := filepath.Join(dir, "missing.yaml")
	svc := &terminals.Service{
		Local: &terminals.LocalService{
			Backend:    backend,
			PolicyPath: missingPolicy,
			SocketEnv:  terminals.SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
			NodeName:   "node-1",
		},
	}
	restore := stubTerminalsSvc(t, svc)
	defer restore()

	var out bytes.Buffer
	cmd := terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--local", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("list --local missing policy err: %v", err)
	}
	var inv terminals.HostInventory
	if err := json.Unmarshal(out.Bytes(), &inv); err != nil {
		t.Fatalf("decode list json: %v (raw=%q)", err, out.String())
	}
	if inv.HostStatus != terminals.HostStatusDisabled || len(inv.Panes) != 0 {
		t.Fatalf("expected disabled/0 panes on missing policy, got %+v", inv)
	}

	if strings.Contains(out.String(), `"summary"`) || strings.Contains(out.String(), `"hosts"`) {
		t.Fatalf("--local JSON must remain a single HostInventory: %s", out.String())
	}

	// 2. Opt-in policy -> list, status, read all succeed without --node under --local.
	optIn := filepath.Join(dir, "terminals.yaml")
	if err := os.WriteFile(optIn, []byte("allow_list: true\nallow_read: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.Local.PolicyPath = optIn

	svc.Config = &config.Config{Nodes: []config.NodeConfig{{Name: "node-1", Hostname: "localhost", SSHUser: "user"}}}
	svc.Cache = terminals.NewCache(filepath.Join(dir, "cache.json"))
	out.Reset()
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var fleet terminals.ListResponse
	if err := json.Unmarshal(out.Bytes(), &fleet); err != nil {
		t.Fatal(err)
	}
	if fleet.Summary.Totals.Panes != 1 || len(fleet.Hosts) != 1 || len(fleet.Hosts[0].Panes) != 1 || fleet.Hosts[0].Panes[0].TerminalID != "term_cli_1" {
		t.Fatalf("CLI JSON lost detailed inventory or summary: %s", out.String())
	}
	out.Reset()
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"list"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "TOTALS "+fleet.Summary.Report+"\nHOST node-1 ") || !strings.Contains(out.String(), "unlabeled/done") {
		t.Fatalf("CLI text lost totals or detail: %q", out.String())
	}

	out.Reset()
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"status", "--local", "--pane", "w1:p1", "--expect-terminal-id", "term_cli_1", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("status --local err: %v", err)
	}
	var st terminals.PaneStatusResponse
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("decode status json: %v", err)
	}
	if st.ErrorCode != "" || st.Pane == nil || st.TerminalID != "term_cli_1" {
		t.Fatalf("unexpected status response: %+v", st)
	}

	out.Reset()
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"read", "--local", "--pane", "w1:p1", "--expect-terminal-id", "term_cli_1", "--source", "visible", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("read --local err: %v", err)
	}
	var rd terminals.PaneReadResponse
	if err := json.Unmarshal(out.Bytes(), &rd); err != nil {
		t.Fatalf("decode read json: %v", err)
	}
	if rd.Source != terminals.SourceVisible || rd.Excerpt != "release checks green" || !rd.Untrusted {
		t.Fatalf("unexpected read response: %+v", rd)
	}

	// 3. Reject --source recent-unwrapped in text mode, and serialize invalid_request JSON with exit 0 under --local --format json.
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"read", "--local", "--pane", "w1:p1", "--source", "recent-unwrapped"})
	if err := cmd.Execute(); err == nil {
		t.Fatal("expected --source recent-unwrapped to fail in text mode")
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"list-bad-session", []string{"list", "--local", "--session", "../bad", "--format", "json"}},
		{"status-bad-pane", []string{"status", "--local", "--pane", "bad;id", "--format", "json"}},
		{"read-bad-source", []string{"read", "--local", "--pane", "w1:p1", "--source", "recent-unwrapped", "--format", "json"}},
		{"read-bad-since", []string{"read", "--local", "--pane", "w1:p1", "--since", "not-a-time", "--format", "json"}},
	} {
		out.Reset()
		cmd = terminalCmd()
		cmd.SetOut(&out)
		cmd.SetArgs(tc.args)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%s: expected exit 0 JSON invalid_request, got err=%v", tc.name, err)
		}
		var payload map[string]any
		if err := json.Unmarshal(out.Bytes(), &payload); err != nil {
			t.Fatalf("%s: invalid JSON %q: %v", tc.name, out.String(), err)
		}
		if payload["error_code"] != terminals.ErrCodeInvalidRequest {
			t.Fatalf("%s: expected error_code=invalid_request, got %+v", tc.name, payload)
		}
	}

	// 4. Missing --node without --local fails on status/read.
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"read", "--pane", "w1:p1"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "--node is required") {
		t.Fatalf("expected --node required error, got %v", err)
	}

	// 5. Non-local enrolled-node `read --format json` uses compact JSON so 16 KiB-capped responses stay <= 16384 bytes.
	bigPol := filepath.Join(dir, "big-terminals.yaml")
	if err := os.WriteFile(bigPol, []byte("allow_list: true\nallow_read: true\nsocket_path: /tmp/unused.sock\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	newTerminalsService = func(localOnly bool) (*terminals.Service, error) {
		cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "local-node", Hostname: "localhost", SSHUser: "op"}}}
		s := terminals.NewService(cfg)
		s.Local.Backend = &stubTerminalBackend{
			snap: &terminals.RawSnapshot{
				Panes: []terminals.RawPane{{PaneID: "w1:p1", TerminalID: "term_big_1"}},
			},
			screen: strings.Repeat("line-of-terminal-output\n", 1000),
		}
		s.Local.PolicyPath = bigPol
		s.Local.SocketEnv = terminals.SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat}
		return s, nil
	}
	out.Reset()
	cmd = terminalCmd()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"read", "--node", "local-node", "--pane", "w1:p1", "--source", "visible", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("enrolled-node read --format json err: %v", err)
	}
	trimmedOut := strings.TrimSpace(out.String())
	if len(trimmedOut) > terminals.MaxSerializedBytes {
		t.Fatalf("enrolled-node read --format json exceeded 16 KiB cap: %d > %d", len(trimmedOut), terminals.MaxSerializedBytes)
	}
}

func TestParseSinceArg(t *testing.T) {
	base := time.Date(2026, 12, 5, 20, 0, 0, 0, time.UTC)
	got, err := parseSinceArg("2h", base)
	if err != nil || !got.Equal(base.Add(-2*time.Hour)) {
		t.Fatalf("parseSinceArg(2h) = %v, %v", got, err)
	}
	got2, err := parseSinceArg("2026-12-05T18:30:00Z", base)
	if err != nil || got2.Hour() != 18 || got2.Minute() != 30 {
		t.Fatalf("parseSinceArg(RFC3339) = %v, %v", got2, err)
	}
	if _, err := parseSinceArg("-5m", base); err == nil {
		t.Fatal("expected negative duration error")
	}
}
