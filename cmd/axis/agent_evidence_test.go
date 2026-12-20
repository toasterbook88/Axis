package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

func TestEvidenceReplay(t *testing.T) {
	b, err := os.ReadFile("testdata/evidence.json")
	if err != nil {
		t.Fatal(err)
	}
	var sets []struct {
		Chunks []string
		Cases  []struct {
			Question       string
			Want, Semantic []int
		}
	}
	if err := json.Unmarshal(b, &sets); err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, set := range sets {
		for _, c := range set.Cases {
			d, _ := json.Marshal(map[string]any{"chunks": set.Chunks, "semantic": c.Semantic, "question": c.Question})
			s, err := agent.EvidencePrompt(strings.NewReader(string(d)))
			if err != nil || len(s) >= len(d) || strings.Count(s, `"index":`) != 3 {
				t.Fatal(err, s)
			}
			for _, i := range c.Want {
				if !strings.Contains(s, set.Chunks[i]) {
					t.Fatal(c.Question, i, s)
				}
			}
			total++
		}
	}
	if total != 24 {
		t.Fatal(total)
	}
}
func TestBoundedInputStartup(t *testing.T) {
	prev := loadAgentShellRuntime
	defer func() { loadAgentShellRuntime = prev }()
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) { t.Fatal("reached loader"); return nil, nil }
	for _, flags := range []string{"--evidence-stdin --select", "--evidence-stdin x", "--evidence-stdin --resume", "--evidence-stdin --desk-lease missing"} {
		for _, format := range []string{"text", "json"} {
			args := append([]string{"agent", "-p", "--format", format}, strings.Fields(flags)...)
			out, err := runRoot(t, args...)
			if err == nil {
				t.Fatal(args)
			}
			if format == "json" {
				decodeOneDocument(t, out)
			}
		}
	}
	if _, err := runRoot(t, "agent", "--evidence-stdin"); err == nil {
		t.Fatal("requires -p")
	}
}

func TestInterruptedEvidenceInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in, out := io.Pipe()
	defer out.Close()
	root := newRootCmd()
	root.SetContext(ctx)
	root.SetIn(in)
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(io.Discard)
	done := make(chan error, 1)
	go func() { done <- executeRoot(root, []string{"agent", "-p", "--evidence-stdin", "--format", "json"}) }()
	go func() { _, _ = io.WriteString(out, "{"); cancel() }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		decodeOneDocument(t, buf.String())
	case <-time.After(2 * time.Second):
		t.Fatal("input did not cancel")
	}
}

func TestEvidenceDoesNotReopenPicker(t *testing.T) {
	old := isTerminalFile
	t.Cleanup(func() { isTerminalFile = old })
	isTerminalFile = func(*os.File) bool { return true }
	for _, consumed := range []bool{false, true} {
		p := agentStartupBackendParams{In: startupSelectionInput(consumed), Out: os.Stdout}
		if startupPickerWanted(p, false) == consumed {
			t.Fatalf("picker when consumed=%v", consumed)
		}
	}
}

type evidenceRecordingBackend struct{ request string }

func (b *evidenceRecordingBackend) ChatStream(_ context.Context, messages []chat.Message, _ []chat.ToolDef, w io.Writer) (chat.Message, error) {
	for _, msg := range messages {
		if msg.Role == chat.RoleUser {
			b.request += msg.Content
		}
	}
	return answer("OK"), nil
}
func TestEvidenceStdinRoundTrip(t *testing.T) {
	prevSetup, prevLoad := agentStartupBackendFn, loadAgentShellRuntime
	t.Cleanup(func() { agentStartupBackendFn, loadAgentShellRuntime = prevSetup, prevLoad })
	t.Setenv("AXIS_HOME", t.TempDir())
	path := chat.PersistPath("agent")
	if e := os.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(path, []byte("persist-canary"), 0600); e != nil {
		t.Fatal(e)
	}
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) { return readyRuntime(), nil }
	var emptyRequest string
	for _, tc := range []struct {
		input      string
		keep       string
		positional bool
	}{
		{"{\"chunks\":[\"omit-canary\",\"retain-canary\"],\"question\":\"query\",\"keep\":1,\"semantic\":[1]}", "retain-canary", false},
		{"{\"chunks\":[],\"question\":\"query\"}", "query", false},
		{"", "query", true},
	} {
		backend := &evidenceRecordingBackend{}
		agentStartupBackendFn = func(p agentStartupBackendParams) (agentStartupBackendResult, error) {
			if (p.In != nil) != tc.positional {
				t.Error("startup picker input")
			}
			return agentStartupBackendResult{ActiveTarget: ModelChoice{Model: "fixture", SecurityClass: agent.BackendRemote, Protocol: agent.ProtocolCloud}, Backend: backend}, nil
		}
		cmd := newRootCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetErr(io.Discard)
		cmd.SetIn(strings.NewReader(tc.input))
		last := "--evidence-stdin"
		if tc.positional {
			last = "query"
		}
		if e := executeRoot(cmd, []string{"agent", "-p", "--format", "json", last}); e != nil {
			t.Fatal(e)
		}
		if !decodeAgentDoc(t, buf.String()).OK {
			t.Fatal(buf.String())
		}
		if !strings.Contains(backend.request, tc.keep) || strings.Contains(backend.request, "omit-canary") || strings.Contains(backend.request, "persist-canary") {
			t.Fatal(backend.request)
		}
		if tc.positional && backend.request != emptyRequest {
			t.Fatal("empty evidence changed the user request")
		}
		if !tc.positional && tc.keep == "query" {
			emptyRequest = backend.request
		}
		b, e := os.ReadFile(path)
		if e != nil || string(b) != "persist-canary" {
			t.Fatal(string(b), e)
		}
	}
}
