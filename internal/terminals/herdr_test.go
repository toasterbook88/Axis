package terminals

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeHerdrHandler func(method string, params map[string]any) (any, *herdrRPCError)

func startFakeHerdrSocket(t *testing.T, handler fakeHerdrHandler) string {
	t.Helper()
	// Keep Unix socket path short for macOS/Linux sun_path limits.
	dir, err := os.MkdirTemp("/tmp", "axh-")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "h.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				r := bufio.NewReader(c)
				line, err := r.ReadBytes('\n')
				if err != nil && len(line) == 0 {
					return
				}
				var req struct {
					ID     string         `json:"id"`
					Method string         `json:"method"`
					Params map[string]any `json:"params"`
				}
				if err := json.Unmarshal(line, &req); err != nil {
					_, _ = c.Write([]byte("not-json\n"))
					return
				}
				res, rpcErr := handler(req.Method, req.Params)
				var resp map[string]any
				if rpcErr != nil {
					resp = map[string]any{"id": req.ID, "error": rpcErr}
				} else {
					resp = map[string]any{"id": req.ID, "result": res}
				}
				out, _ := json.Marshal(resp)
				_, _ = c.Write(append(out, '\n'))
			}(conn)
		}
	}()
	return sockPath
}

func TestHerdrSocketClientSnapshotProcessRead(t *testing.T) {
	var sawReadSource string
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"version":  "0.9.5",
					"protocol": 22,
					"tabs": []map[string]any{
						{"tab_id": "w1:t1", "workspace_id": "w1", "label": "work"},
					},
					"panes": []map[string]any{
						{
							"pane_id":                 "w1:p1",
							"terminal_id":             "term_aaa111",
							"workspace_id":            "w1",
							"tab_id":                  "w1:t1",
							"agent":                   "codex",
							"agent_status":            "done",
							"cwd":                     "/tmp/project",
							"foreground_cwd":          "/tmp/project",
							"terminal_title_stripped": "Release check",
							"revision":                808,
						},
						{
							"pane_id":      "w1:p2",
							"terminal_id":  "term_bbb222",
							"workspace_id": "w1",
							"tab_id":       "w1:t1",
							"agent":        nil,
							"agent_status": "",
							"cwd":          "/tmp/shell",
							"revision":     12,
						},
					},
				},
			}, nil
		case "pane.process_info":
			if params["pane_id"] == "w1:p2" {
				return nil, &herdrRPCError{Code: "pane_not_found", Message: "closed mid-list"}
			}
			return map[string]any{
				"type": "pane_process_info",
				"process_info": map[string]any{
					"pane_id": "w1:p1",
					"foreground_processes": []map[string]any{
						{"pid": 100, "name": "codex"},
					},
				},
			}, nil
		case "pane.read":
			sawReadSource, _ = params["source"].(string)
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{
					"pane_id":   "w1:p1",
					"source":    "visible",
					"format":    "text",
					"text":      "build green\nready",
					"revision":  0, // Herdr protocol 22 returns 0 here
					"truncated": false,
				},
			}, nil
		default:
			return nil, &herdrRPCError{Code: "unknown_method", Message: method}
		}
	})

	client := NewHerdrSocketClient()
	ctx := context.Background()

	snap, err := client.Snapshot(ctx, sock)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Protocol != 22 || len(snap.Panes) != 2 {
		t.Fatalf("unexpected snapshot: proto=%d panes=%d", snap.Protocol, len(snap.Panes))
	}
	if snap.Panes[0].TerminalID != "term_aaa111" || snap.Panes[0].Revision != 808 {
		t.Fatalf("unexpected pane[0]: %+v", snap.Panes[0])
	}
	if snap.TabNames["w1:t1"] != "work" {
		t.Fatalf("TabNames = %v", snap.TabNames)
	}
	if snap.ServerSocketID == "" {
		t.Fatalf("expected non-empty ServerSocketID")
	}

	procs, err := client.ProcessInfo(ctx, sock, "w1:p1")
	if err != nil || len(procs) != 1 || procs[0] != "codex" {
		t.Fatalf("ProcessInfo(w1:p1) = %v, %v", procs, err)
	}
	if _, err := client.ProcessInfo(ctx, sock, "w1:p2"); err == nil {
		t.Fatal("expected error for closed pane process_info")
	}

	rd, err := client.ReadVisible(ctx, sock, "w1:p1", 40)
	if err != nil {
		t.Fatalf("ReadVisible: %v", err)
	}
	if sawReadSource != "visible" || !strings.Contains(rd.Text, "build green") {
		t.Fatalf("ReadVisible got source=%q text=%q", sawReadSource, rd.Text)
	}
}

func TestHerdrSocketUnavailableAndMalformedJSON(t *testing.T) {
	client := NewHerdrSocketClient()
	ctx := context.Background()

	_, err := client.Snapshot(ctx, filepath.Join(t.TempDir(), "missing.sock"))
	if !errors.Is(err, ErrHerdrUnavailable) {
		t.Fatalf("expected ErrHerdrUnavailable, got %v", err)
	}

	// Malformed response socket.
	dir, _ := os.MkdirTemp("/tmp", "axm-")
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "bad.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		_, _ = conn.Write([]byte("{corrupt json\n"))
	}()
	if _, err := client.Snapshot(ctx, sock); err == nil || errors.Is(err, ErrHerdrUnavailable) {
		t.Fatalf("expected decode error (not unavailable), got %v", err)
	}
}

func TestValidateReadSourceRejectsRecentUnwrappedInV1(t *testing.T) {
	for _, bad := range []string{"recent", "recent-unwrapped", "recent_unwrapped", "detection", "bogus"} {
		if err := ValidateReadSource(bad); err == nil {
			t.Errorf("ValidateReadSource(%q) should fail in v1", bad)
		}
	}
	for _, good := range []string{"", "auto", "transcript", "visible"} {
		if err := ValidateReadSource(good); err != nil {
			t.Errorf("ValidateReadSource(%q) unexpected err: %v", good, err)
		}
	}
}

func TestResolveSocketPathPrecedenceAndMacOSFallback(t *testing.T) {
	home := t.TempDir()
	envMap := map[string]string{}
	env := SocketEnv{
		HomeDir: home,
		GOOS:    "linux",
		Getenv:  func(k string) string { return envMap[k] },
		Stat:    os.Stat,
	}

	// Step 5: default socket under ~/.config/herdr/herdr.sock.
	sess, sock, err := ResolveSocketPath("", HostPolicy{}, env)
	if err != nil || sess != "default" || sock != filepath.Join(home, ".config", "herdr", "herdr.sock") {
		t.Fatalf("step 5 default = (%q, %q, %v)", sess, sock, err)
	}

	// Step 4: HERDR_SESSION (valid + invalid).
	envMap["HERDR_SESSION"] = "dev-work"
	sess, sock, err = ResolveSocketPath("", HostPolicy{}, env)
	if err != nil || sess != "dev-work" || sock != filepath.Join(home, ".config", "herdr", "sessions", "dev-work", "herdr.sock") {
		t.Fatalf("step 4 HERDR_SESSION = (%q, %q, %v)", sess, sock, err)
	}
	envMap["HERDR_SESSION"] = "../escape"
	if _, _, err := ResolveSocketPath("", HostPolicy{}, env); err == nil {
		t.Fatal("expected error for invalid HERDR_SESSION")
	}
	envMap["HERDR_SESSION"] = "dev-work"

	// Step 3: HERDR_SOCKET_PATH beats HERDR_SESSION.
	envMap["HERDR_SOCKET_PATH"] = "/tmp/custom-env.sock"
	sess, sock, err = ResolveSocketPath("", HostPolicy{}, env)
	if err != nil || sock != "/tmp/custom-env.sock" {
		t.Fatalf("step 3 HERDR_SOCKET_PATH = (%q, %q, %v)", sess, sock, err)
	}

	// Step 2: HostPolicy default_session uses sessions.<default_session>.socket_path first.
	pol := HostPolicy{
		DefaultSession: "work",
		Sessions: map[string]SessionOverride{
			"work": {SocketPath: "/var/run/herdr-work.sock"},
		},
	}
	sess, sock, err = ResolveSocketPath("", pol, env)
	if err != nil || sess != "work" || sock != "/var/run/herdr-work.sock" {
		t.Fatalf("step 2 default_session + override = (%q, %q, %v)", sess, sock, err)
	}

	// Step 2: HostPolicy socket_path overrides env.
	pol.SocketPath = "/var/run/herdr-main.sock"
	sess, sock, err = ResolveSocketPath("", pol, env)
	if err != nil || sock != "/var/run/herdr-main.sock" {
		t.Fatalf("step 2 socket_path = (%q, %q, %v)", sess, sock, err)
	}

	// Step 1: Explicit --session beats policy socket_path and env.
	sess, sock, err = ResolveSocketPath("work", pol, env)
	if err != nil || sess != "work" || sock != "/var/run/herdr-work.sock" {
		t.Fatalf("step 1 --session work = (%q, %q, %v)", sess, sock, err)
	}
	sess, sock, err = ResolveSocketPath("other", pol, env)
	if err != nil || sess != "other" || sock != filepath.Join(home, ".config", "herdr", "sessions", "other", "herdr.sock") {
		t.Fatalf("step 1 --session other = (%q, %q, %v)", sess, sock, err)
	}

	// macOS fallback applies to <config-dir> for BOTH default and named sessions.
	macHome := t.TempDir()
	macDir := filepath.Join(macHome, "Library", "Application Support", "herdr")
	if err := os.MkdirAll(macDir, 0o700); err != nil {
		t.Fatal(err)
	}
	macEnv := SocketEnv{
		HomeDir: macHome,
		GOOS:    "darwin",
		Getenv:  func(string) string { return "" },
		Stat:    os.Stat,
	}
	_, defSock, err := ResolveSocketPath("", HostPolicy{}, macEnv)
	if err != nil || defSock != filepath.Join(macDir, "herdr.sock") {
		t.Fatalf("darwin default = (%q, %v)", defSock, err)
	}
	_, namedSock, err := ResolveSocketPath("pilot", HostPolicy{}, macEnv)
	if err != nil || namedSock != filepath.Join(macDir, "sessions", "pilot", "herdr.sock") {
		t.Fatalf("darwin named = (%q, %v)", namedSock, err)
	}
}

func TestHerdrSocketRejectsOversizedResponse(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "axo-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "huge.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = bufio.NewReader(conn).ReadBytes('\n')
		// Stream > maxHerdrResponseBytes without a newline to verify bounded reads.
		chunk := make([]byte, 64*1024)
		for i := range chunk {
			chunk[i] = 'a'
		}
		for written := 0; written <= maxHerdrResponseBytes+len(chunk); written += len(chunk) {
			if _, werr := conn.Write(chunk); werr != nil {
				return
			}
		}
	}()

	client := NewHerdrSocketClient()
	_, err = client.Snapshot(context.Background(), sock)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected oversized response limit error, got %v", err)
	}
}
