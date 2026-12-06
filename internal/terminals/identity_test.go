package terminals

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func writeOptInPolicy(t *testing.T, dir, sockPath, extraYAML string) string {
	t.Helper()
	p := filepath.Join(dir, "terminals.yaml")
	content := "allow_list: true\nallow_read: true\nsocket_path: " + sockPath + "\n" + extraYAML
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestPostReadTOCTOUPaneReplacedDuringRead verifies the buffer-and-recheck
// guard: when a fake Herdr socket replaces the pane's terminal_id AFTER the
// initial snapshot check and content read, Axis discards the buffered excerpt
// and returns pane_changed with zero content.
func TestPostReadTOCTOUPaneReplacedDuringRead(t *testing.T) {
	var snapCalls atomic.Int32
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			n := snapCalls.Add(1)
			tid := "term_original_111"
			if n >= 2 {
				tid = "term_replaced_222"
			}
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"version":  "0.9.5",
					"protocol": 22,
					"panes": []map[string]any{
						{
							"pane_id":      "w1:p4",
							"terminal_id":  tid,
							"workspace_id": "w1",
							"tab_id":       "w1:t1",
							"agent":        nil,
							"agent_status": "",
							"cwd":          "/tmp/work",
							"revision":     10,
						},
					},
				},
			}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{
					"pane_id":   "w1:p4",
					"source":    "visible",
					"format":    "text",
					"text":      "SENSITIVE_REPLACED_PANE_CONTENT",
					"revision":  0,
					"truncated": false,
				},
			}, nil
		default:
			return nil, &herdrRPCError{Code: "unknown", Message: method}
		}
	})

	dir := t.TempDir()
	polPath := writeOptInPolicy(t, dir, sock, "")
	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: polPath,
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	resp := svc.Read(context.Background(), ReadOptions{
		PaneID:           "w1:p4",
		ExpectTerminalID: "term_original_111",
		Source:           SourceVisible,
		Local:            true,
	})
	if resp.ErrorCode != ErrCodePaneChanged {
		t.Fatalf("expected ErrorCode=%q, got %q (err=%q)", ErrCodePaneChanged, resp.ErrorCode, resp.Error)
	}
	if resp.Source != SourceUnavailable {
		t.Fatalf("expected Source=%q, got %q", SourceUnavailable, resp.Source)
	}
	if resp.Excerpt != "" || len(resp.Turns) != 0 {
		t.Fatalf("pane_changed must release ZERO content; got excerpt=%q turns=%d", resp.Excerpt, len(resp.Turns))
	}
	if resp.TerminalID != "term_replaced_222" {
		t.Fatalf("expected updated TerminalID=term_replaced_222, got %q", resp.TerminalID)
	}
	if snapCalls.Load() != 2 {
		t.Fatalf("expected 2 snapshot calls (pre + post), got %d", snapCalls.Load())
	}
}

func TestPostReadTOCTOUPaneClosedOrMovedToDenyList(t *testing.T) {
	// Case 1: Pane closes between snapshot #1 and snapshot #2.
	var snapCalls atomic.Int32
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			if snapCalls.Add(1) == 1 {
				return map[string]any{
					"type": "session_snapshot",
					"snapshot": map[string]any{
						"panes": []map[string]any{
							{"pane_id": "w1:p4", "terminal_id": "term_1", "cwd": "/tmp/work"},
						},
					},
				}, nil
			}
			return map[string]any{
				"type":     "session_snapshot",
				"snapshot": map[string]any{"panes": []map[string]any{}},
			}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{"pane_id": "w1:p4", "source": "visible", "text": "must-not-leak"},
			}, nil
		}
		return nil, nil
	})
	dir := t.TempDir()
	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, dir, sock, ""),
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}
	resp := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p4", Source: SourceVisible, Local: true})
	if resp.ErrorCode != ErrCodePaneNotFound || resp.Excerpt != "" {
		t.Fatalf("expected pane_not_found with empty excerpt, got code=%q excerpt=%q", resp.ErrorCode, resp.Excerpt)
	}

	// Case 2: Pane moves into deny_list directory between snapshot #1 and snapshot #2.
	var snap2Calls atomic.Int32
	sock2 := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			fg := "/tmp/work"
			if snap2Calls.Add(1) >= 2 {
				fg = "/tmp/vault/secrets"
			}
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{"pane_id": "w1:p4", "terminal_id": "term_1", "cwd": "/tmp/work", "foreground_cwd": fg},
					},
				},
			}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{"pane_id": "w1:p4", "source": "visible", "text": "vault-contents"},
			}, nil
		}
		return nil, nil
	})
	svc2 := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, dir, sock2, "deny_list:\n  - cwd_prefix: /tmp/vault\n    reason: vault\n"),
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}
	resp2 := svc2.Read(context.Background(), ReadOptions{PaneID: "w1:p4", Source: SourceVisible, Local: true})
	if resp2.ErrorCode != ErrCodePaneNotFound || resp2.TerminalID != "" || resp2.Excerpt != "" {
		t.Fatalf("expected deny_list post-read to return pane_not_found + empty TerminalID + empty excerpt, got %+v", resp2)
	}
}

func TestRestartAndAddressReuseExpectTerminalID(t *testing.T) {
	currentTID := "term_after_restart"
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{"pane_id": "w1:p1", "terminal_id": currentTID, "cwd": "/tmp/work"},
					},
				},
			}, nil
		case "pane.process_info":
			return map[string]any{"type": "pane_process_info", "process_info": map[string]any{"pane_id": "w1:p1"}}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{"pane_id": "w1:p1", "source": "visible", "text": "new shell after restart"},
			}, nil
		}
		return nil, nil
	})
	dir := t.TempDir()
	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, dir, sock, ""),
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	// Mismatched terminal_id on read -> pane_changed, zero content.
	r := svc.Read(context.Background(), ReadOptions{
		PaneID:           "w1:p1",
		ExpectTerminalID: "term_before_restart",
		Source:           SourceVisible,
		Local:            true,
	})
	if r.ErrorCode != ErrCodePaneChanged || r.Excerpt != "" || r.TerminalID != "term_after_restart" {
		t.Fatalf("read mismatch = %+v", r)
	}

	// Mismatched terminal_id on status -> pane_changed with live TerminalID.
	st := svc.Status(context.Background(), StatusOptions{
		PaneID:           "w1:p1",
		ExpectTerminalID: "term_before_restart",
		Local:            true,
	})
	if st.ErrorCode != ErrCodePaneChanged || st.Pane != nil || st.TerminalID != "term_after_restart" {
		t.Fatalf("status mismatch = %+v", st)
	}

	// Matching terminal_id (client reconnect) -> succeeds.
	rOK := svc.Read(context.Background(), ReadOptions{
		PaneID:           "w1:p1",
		ExpectTerminalID: "term_after_restart",
		Source:           SourceVisible,
		Local:            true,
	})
	if rOK.ErrorCode != "" || rOK.Source != SourceVisible || rOK.Excerpt != "new shell after restart" {
		t.Fatalf("matching read = %+v", rOK)
	}
}

func TestSourceTranscriptUnavailableAndRedactedNote(t *testing.T) {
	fakeSK := "sk-" + "proj-" + strings.Repeat("ab12", 8)
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{"pane_id": "w1:p1", "terminal_id": "term_live_shell", "cwd": "/tmp/work"},
						{
							"pane_id":     "w1:p2",
							"terminal_id": "term_unsafe_ref",
							"cwd":         "/tmp/work",
							"agent":       "claude",
							"agent_session": map[string]any{
								"agent": "claude",
								"kind":  "id",
								"value": "../" + fakeSK,
							},
						},
					},
				},
			}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{"pane_id": params["pane_id"], "source": "visible", "text": "ok"},
			}, nil
		}
		return nil, nil
	})
	dir := t.TempDir()
	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, dir, sock, ""),
		SocketEnv:  SocketEnv{HomeDir: dir, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	// Explicit --source transcript on a live shell pane returns transcript_unavailable (NOT pane_not_found).
	r := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p1", Source: SourceTranscript, Local: true})
	if r.ErrorCode != ErrCodeTranscriptUnavailable || r.TerminalID != "term_live_shell" || r.TranscriptStatus != TranscriptAmbiguous {
		t.Fatalf("expected transcript_unavailable with live TerminalID, got %+v", r)
	}

	// Unsafe session ID containing a secret never leaks unredacted into TranscriptNote or Error.
	r2 := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p2", Source: SourceTranscript, Local: true})
	if r2.ErrorCode != ErrCodeTranscriptUnavailable {
		t.Fatalf("expected transcript_unavailable on unsafe session id, got %+v", r2)
	}
	if strings.Contains(r2.TranscriptNote, fakeSK) || strings.Contains(r2.Error, fakeSK) {
		t.Fatalf("secret leaked in TranscriptNote/Error: note=%q err=%q", r2.TranscriptNote, r2.Error)
	}
}
