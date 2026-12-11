package terminals

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTranscriptFixedRevisionPicksUpNewTurns(t *testing.T) {
	home := t.TempDir()
	logDir := filepath.Join(home, ".claude", "projects", "proj-a")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "sess-fixed-1.jsonl")
	line1 := `{"type":"user","timestamp":"2026-12-05T18:00:00Z","message":{"content":"first prompt"}}` + "\n"
	if err := os.WriteFile(logPath, []byte(line1), 0o600); err != nil {
		t.Fatal(err)
	}

	// Pane revision stays fixed at 3 across both reads.
	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		if method == "session.snapshot" {
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{
							"pane_id":       "w1:p5",
							"terminal_id":   "term_c1",
							"agent":         "claude",
							"agent_status":  "idle",
							"cwd":           "/tmp/proj",
							"revision":      3,
							"agent_session": map[string]any{"agent": "claude", "kind": "id", "value": "sess-fixed-1"},
						},
					},
				},
			}, nil
		}
		return nil, &herdrRPCError{Code: "unexpected", Message: method}
	})

	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, home, sock, ""),
		SocketEnv:  SocketEnv{HomeDir: home, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	r1 := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p5", Source: SourceAuto, Local: true})
	if r1.Source != SourceTranscript || len(r1.Turns) != 1 || r1.Turns[0].Text != "first prompt" {
		t.Fatalf("read 1 unexpected: %+v", r1)
	}

	// Append a second turn while pane revision stays 3.
	line2 := `{"type":"assistant","timestamp":"2026-12-05T18:05:00Z","message":{"content":"second reply"}}` + "\n"
	if err := os.WriteFile(logPath, []byte(line1+line2), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p5", Source: SourceAuto, Local: true})
	if r2.Source != SourceTranscript || len(r2.Turns) != 2 || r2.Turns[1].Text != "second reply" {
		t.Fatalf("read 2 missed new turn on fixed-revision pane: %+v", r2)
	}
}

func TestTranscriptMidJSONLTailScanAndIncompleteEOF(t *testing.T) {
	home := t.TempDir()
	logDir := filepath.Join(home, ".claude", "projects", "big")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(logDir, "sess-big.jsonl")

	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	// Write > 2 MiB of valid old records so the tail scan lands mid-record.
	pad := strings.Repeat("x", 4000)
	for i := 0; i < 600; i++ {
		_, _ = fmt.Fprintf(f, `{"type":"user","timestamp":"2026-12-05T10:00:00Z","message":{"content":"old-%03d-%s"}}`+"\n", i, pad)
	}
	_, _ = f.WriteString(`{"type":"user","timestamp":"2026-12-05T19:00:00Z","message":{"content":"newest valid prompt"}}` + "\n")
	_, _ = f.WriteString(`{"type":"assistant","timestamp":"2026-12-05T19:01:00Z","message":{"content":"newest valid reply"}}` + "\n")
	// Add a truncated incomplete JSONL line at EOF.
	_, _ = f.WriteString(`{"type":"assistant","timestamp":"2026-12-05T19:02:00Z","message":{"content":"partial`)
	_ = f.Close()

	res := ResolveAndReadTranscript(home, "claude", &SessionRef{Agent: "claude", Kind: "id", Value: "sess-big"}, nil, 2)
	if res.Status != TranscriptResolved || !res.Truncated {
		t.Fatalf("expected resolved+truncated, got %+v", res)
	}
	if len(res.Turns) != 2 || res.Turns[0].Text != "newest valid prompt" || res.Turns[1].Text != "newest valid reply" {
		t.Fatalf("unexpected turns: %+v", res.Turns)
	}
}

func TestTranscriptSinceFilteringNewestChronologicalAndGrokCarryForward(t *testing.T) {
	home := t.TempDir()
	grokDir := filepath.Join(home, ".grok", "agent-host", "projects", "proj", "agent-transcripts", "g-1")
	if err := os.MkdirAll(grokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grokPath := filepath.Join(grokDir, "g-1.jsonl")
	lines := strings.Join([]string{
		// Leading untimestamped assistant turn -> must be excluded when --since is set.
		`{"role":"assistant","content":"orphan leading reply"}`,
		// Old Dec 3 user + untimestamped assistant -> excluded by --since.
		`{"role":"user","content":"<timestamp>Thursday, Dec 3, 2026, 11:30 PM (UTC-5)</timestamp>\n<user_query>old dec3 prompt</user_query>"}`,
		`{"role":"assistant","content":"old dec3 reply"}`,
		// Eligible Dec 5 turns (3 user + 3 untimestamped assistant = 6 eligible; limit=3 should return newest 3 chronologically).
		`{"role":"user","content":"<timestamp>Saturday, Dec 5, 2026, 6:00 PM (UTC-5)</timestamp>\n<user_query>turn-1</user_query>"}`,
		`{"role":"assistant","content":"reply-1"}`,
		`{"role":"user","content":"<timestamp>Saturday, Dec 5, 2026, 6:10 PM (UTC-5)</timestamp>\n<user_query>turn-2</user_query>"}`,
		`{"role":"assistant","content":"reply-2"}`,
		`{"role":"user","content":"<timestamp>Saturday, Dec 5, 2026, 6:20 PM (UTC-5)</timestamp>\n<user_query>turn-3</user_query>"}`,
		`{"role":"assistant","content":"reply-3"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(grokPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	since := time.Date(2026, 12, 5, 22, 0, 0, 0, time.UTC) // 5:00 PM EST
	res := ResolveAndReadTranscript(home, "grok", &SessionRef{Agent: "grok", Kind: "id", Value: "g-1"}, &since, 3)
	if res.Status != TranscriptResolved {
		t.Fatalf("status = %q note=%q", res.Status, res.Note)
	}
	if len(res.Turns) != 3 {
		t.Fatalf("got %d turns, want 3: %+v", len(res.Turns), res.Turns)
	}
	got := []string{res.Turns[0].Text, res.Turns[1].Text, res.Turns[2].Text}
	want := []string{"reply-2", "turn-3", "reply-3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("turn[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
	// Untimestamped assistant replies keep Timestamp == nil in output.
	if res.Turns[0].Timestamp != nil || res.Turns[2].Timestamp != nil {
		t.Fatalf("expected nil Timestamp on untimestamped Grok assistant turns, got %+v", res.Turns)
	}
}

func TestTranscriptConfinementRejectsTraversalAndSymlinks(t *testing.T) {
	home := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.jsonl")
	if err := os.WriteFile(outside, []byte(`{"type":"user","message":{"content":"outside secret"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create symlink inside claude projects pointing outside.
	claudeProj := filepath.Join(home, ".claude", "projects", "p1")
	if err := os.MkdirAll(claudeProj, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(claudeProj, "sym-1.jsonl")); err != nil {
		t.Fatal(err)
	}

	for _, badID := range []string{"../etc/passwd", "a/b", `a\b`, "..", "."} {
		res := ResolveAndReadTranscript(home, "claude", &SessionRef{Agent: "claude", Kind: "id", Value: badID}, nil, 5)
		if res.Status == TranscriptResolved {
			t.Fatalf("expected unsafe id %q to be rejected", badID)
		}
	}

	// Symlink escape via Kind=id and Kind=path must both be rejected.
	if res := ResolveAndReadTranscript(home, "claude", &SessionRef{Agent: "claude", Kind: "id", Value: "sym-1"}, nil, 5); res.Status == TranscriptResolved {
		t.Fatalf("expected symlink escape via id to be rejected: %+v", res)
	}
	if res := ResolveAndReadTranscript(home, "omp", &SessionRef{Agent: "omp", Kind: "path", Value: outside}, nil, 5); res.Status == TranscriptResolved {
		t.Fatalf("expected outside path to be rejected: %+v", res)
	}
}

func TestTwoAgyPanesSameCWDDisambiguationAndAmbiguityFallback(t *testing.T) {
	home := t.TempDir()
	for _, pair := range []struct{ id, msg string }{
		{"conv-aaa", "pane A secret conversation"},
		{"conv-bbb", "pane B other conversation"},
	} {
		dir := filepath.Join(home, ".gemini", "antigravity-cli", "brain", pair.id, ".system_generated", "logs")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		line := fmt.Sprintf(`{"role":"assistant","timestamp":"2026-12-05T19:00:00Z","text":%q}`+"\n", pair.msg)
		if err := os.WriteFile(filepath.Join(dir, "transcript.jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	sock := startFakeHerdrSocket(t, func(method string, params map[string]any) (any, *herdrRPCError) {
		switch method {
		case "session.snapshot":
			return map[string]any{
				"type": "session_snapshot",
				"snapshot": map[string]any{
					"panes": []map[string]any{
						{
							"pane_id":       "w1:p10",
							"terminal_id":   "term_agy_a",
							"agent":         "agy",
							"agent_status":  "idle",
							"cwd":           "/tmp/shared-repo",
							"agent_session": map[string]any{"agent": "agy", "kind": "id", "value": "conv-aaa"},
						},
						{
							"pane_id":       "w1:p11",
							"terminal_id":   "term_agy_b",
							"agent":         "agy",
							"agent_status":  "idle",
							"cwd":           "/tmp/shared-repo",
							"agent_session": nil, // no session ID -> ambiguous, must NOT leak conv-aaa or conv-bbb!
						},
					},
				},
			}, nil
		case "pane.read":
			return map[string]any{
				"type": "pane_read",
				"read": map[string]any{"pane_id": params["pane_id"], "source": "visible", "text": "visible screen of p11"},
			}, nil
		}
		return nil, nil
	})

	svc := &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: writeOptInPolicy(t, home, sock, ""),
		SocketEnv:  SocketEnv{HomeDir: home, GOOS: "linux", Getenv: func(string) string { return "" }, Stat: os.Stat},
		NodeName:   "node-1",
	}

	rA := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p10", Source: SourceAuto, Local: true})
	if rA.Source != SourceTranscript || len(rA.Turns) != 1 || rA.Turns[0].Text != "pane A secret conversation" {
		t.Fatalf("pane A failed to resolve its own transcript: %+v", rA)
	}

	rB := svc.Read(context.Background(), ReadOptions{PaneID: "w1:p11", Source: SourceAuto, Local: true})
	if rB.TranscriptStatus != TranscriptAmbiguous || rB.Source != SourceVisible || rB.Excerpt != "visible screen of p11" {
		t.Fatalf("pane B expected ambiguous + visible fallback, got %+v", rB)
	}
	if strings.Contains(rB.Excerpt, "pane A") || strings.Contains(rB.Excerpt, "pane B") {
		t.Fatalf("pane B leaked another pane's transcript: %+v", rB)
	}
}

func TestEnforceSerializedCapEscapeHeavyPayload(t *testing.T) {
	// Construct escape-heavy text whose raw byte length is < 16 KiB, but whose
	// JSON-escaped encoding expands ~6x (e.g., quotes, backslashes, newlines, control chars).
	chunk := "\"\\\n\x1b[31m"
	heavy := strings.Repeat(chunk, 1200) // ~9.6 KiB raw, > 24 KiB JSON-escaped

	// Screen excerpt case.
	screenResp := PaneReadResponse{
		Node:             "node-1",
		Session:          "default",
		PaneID:           "w1:p1",
		Source:           SourceVisible,
		TranscriptStatus: TranscriptNotRequested,
		Excerpt:          heavy,
		Untrusted:        true,
	}
	if err := EnforceSerializedCap(&screenResp, MaxSerializedBytes); err != nil {
		t.Fatalf("EnforceSerializedCap screen: %v", err)
	}
	data, _ := json.Marshal(&screenResp)
	if len(data) > MaxSerializedBytes || !screenResp.Truncated {
		t.Fatalf("screen serialized len=%d (cap=%d) truncated=%v", len(data), MaxSerializedBytes, screenResp.Truncated)
	}

	// Transcript turns case.
	trResp := PaneReadResponse{
		Node:             "node-1",
		Session:          "default",
		PaneID:           "w1:p2",
		Source:           SourceTranscript,
		TranscriptStatus: TranscriptResolved,
		Turns: []TranscriptTurn{
			{Role: "user", Text: heavy, SourceFormat: "claude"},
			{Role: "assistant", Text: heavy, SourceFormat: "claude"},
		},
		Untrusted: true,
	}
	if err := EnforceSerializedCap(&trResp, MaxSerializedBytes); err != nil {
		t.Fatalf("EnforceSerializedCap transcript: %v", err)
	}
	data2, _ := json.Marshal(&trResp)
	if len(data2) > MaxSerializedBytes || !trResp.Truncated {
		t.Fatalf("transcript serialized len=%d (cap=%d) truncated=%v", len(data2), MaxSerializedBytes, trResp.Truncated)
	}
}

func TestTranscriptAgyPlannerResponseSchema(t *testing.T) {
	home := t.TempDir()
	agyDir := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv-agy-1", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		`{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","created_at":"2026-12-06T03:00:00Z","content":"internal"}`,
		`{"step_index":1,"source":"USER_EXPLICIT","type":"USER_INPUT","created_at":"2026-12-06T03:01:00Z","content":"check release status"}`,
		`{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:01:05Z","tool_calls":[{"name":"run_command"}]}`,
		`{"step_index":3,"source":"MODEL","type":"GENERIC","created_at":"2026-12-06T03:01:06Z","content":"tool output"}`,
		`{"step_index":4,"source":"MODEL","type":"PLANNER_RESPONSE","created_at":"2026-12-06T03:01:10Z","content":"release verification passed"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(agyDir, "transcript.jsonl"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	since := time.Date(2026, 12, 6, 3, 0, 30, 0, time.UTC)
	res := ResolveAndReadTranscript(home, "agy", &SessionRef{Agent: "agy", Kind: "id", Value: "conv-agy-1"}, &since, 5)
	if res.Status != TranscriptResolved || len(res.Turns) != 2 {
		t.Fatalf("expected 2 agy turns, got %+v", res)
	}
	if res.Turns[0].Role != "user" || res.Turns[0].Text != "check release status" || res.Turns[0].Timestamp == nil {
		t.Fatalf("unexpected agy user turn: %+v", res.Turns[0])
	}
	if res.Turns[1].Role != "assistant" || res.Turns[1].Text != "release verification passed" || res.Turns[1].Timestamp == nil {
		t.Fatalf("unexpected agy assistant turn: %+v", res.Turns[1])
	}
}

func TestReadConfinedTailBoundedBlocksSymlinkEscapeViaOpenRoot(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "escape.jsonl")
	if err := os.WriteFile(outside, []byte("secret-outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(root, "swapped.jsonl")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := readConfinedTailBounded(root, "swapped.jsonl", MaxTranscriptScan); err == nil {
		t.Fatal("expected os.OpenRoot to block symlink pointing outside harness root")
	}
}
