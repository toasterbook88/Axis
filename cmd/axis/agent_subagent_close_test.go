package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/console"
)

// A sync sub-agent's badges carry its depth; a spawn receipt under
// --verbose goes to stderr as a note.
func TestPipedObserverDepthTagAndNote(t *testing.T) {
	var buf bytes.Buffer
	o := &pipedToolObserver{w: &buf}
	o.ToolCalled("sa-1/c1", "read_file", `{"path":"go.mod"}`)
	o.ToolSucceeded("sa-1/sa-2/c2", "list_directory", "", 10, time.Millisecond)
	o.ToolCalled("c3", "spawn_subagent", "")
	o.Note("sub-agent sa-1 sync | node: none (not set by parent) | scope: observe | depth: 1 | max_turns: 6")
	got := buf.String()
	for _, want := range []string{
		"[depth 1] → read_file {\"path\":\"go.mod\"}\n",
		"[depth 2] ✓ list_directory (1ms, 10 bytes)\n",
		"\n→ spawn_subagent\n",
		"⤷ sub-agent sa-1 sync | node: none (not set by parent) | scope: observe | depth: 1 | max_turns: 6\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
}

// spawnThenAnswer has the root spawn one async sub-agent and answer; the
// sub-agent waits until its context ends.
type spawnThenAnswer struct {
	mu    sync.Mutex
	round int
	args  string
}

func (b *spawnThenAnswer) ChatStream(ctx context.Context, msgs []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	if len(msgs) > 0 && strings.Contains(msgs[0].Content, "You are an AXIS sub-agent") {
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
	b.mu.Lock()
	b.round++
	n := b.round
	b.mu.Unlock()
	if n == 1 {
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{{
			ID:       "c1",
			Function: chat.ToolCallFunction{Name: "spawn_subagent", Arguments: json.RawMessage(b.args)},
		}}}, nil
	}
	return chat.Message{Role: chat.RoleAssistant, Content: "started it"}, nil
}

// The session's end cancels a running async sub-agent and says so on stderr
// once; a session without one prints nothing.
func TestCloseAgentSessionReportsSubAgents(t *testing.T) {
	args, _ := json.Marshal(map[string]any{
		"prompt": "wait", "async": true, "objective": "wait for the operator",
		"output_format": "one line", "sources": "none", "boundary": "change nothing",
	})
	a := agent.New(agent.Config{
		Backend: &spawnThenAnswer{args: string(args)}, MaxTurns: 3, MaxTokens: 100000, Output: io.Discard,
		Confirm: func(string, string, int) agent.ConfirmResult { return agent.ConfirmYes },
	})
	if err := a.Run(context.Background(), "start a background sub-agent"); err != nil {
		t.Fatal(err)
	}
	var errW bytes.Buffer
	closeAgentSession(a, &errW)
	if got := errW.String(); got != "cancelled 1 open sub-agent task(s): bg-1\n" {
		t.Fatalf("stderr = %q", got)
	}
	errW.Reset()
	closeAgentSession(a, &errW)
	if errW.Len() != 0 {
		t.Fatalf("second close printed %q", errW.String())
	}

	idle := agent.New(agent.Config{Backend: &stubBackend{name: "b"}, MaxTokens: 4096, Output: io.Discard})
	closeAgentSession(idle, &errW)
	closeAgentSession(nil, &errW)
	if errW.Len() != 0 {
		t.Fatalf("idle close printed %q", errW.String())
	}
}

// Console exit leaves the session open for its caller: an async sub-agent
// spawned in a console turn is still running when startup returns, and the
// caller's close cancels it with one stderr line.
func TestConsoleSubAgentClosedByCaller(t *testing.T) {
	args, _ := json.Marshal(map[string]any{
		"prompt": "wait", "async": true, "objective": "wait for the operator",
		"output_format": "one line", "sources": "none", "boundary": "change nothing",
	})
	h := newConsoleStartupHarness(t, nil)
	consoleSetupBackendFn = verdictResult(modelReady, &spawnThenAnswer{args: string(args)})
	done := h.launch(t, defaultStartupInputs())
	h.prog.waitMsg(t, "model ready", modelStateIs(console.ModelReady))

	cmd := h.prog.opts.Submit(console.TurnID(1), "start a background sub-agent")
	if cmd == nil {
		t.Fatal("submit returned no command")
	}
	turnDone := make(chan tea.Msg, 1)
	go func() { turnDone <- cmd() }()
	select {
	case m := <-turnDone:
		if _, ok := m.(console.TurnDoneMsg); !ok {
			t.Fatalf("turn ended with %T %+v", m, m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn did not finish")
	}
	if strings.Contains(h.errW.String(), "sub-agent") {
		t.Fatalf("sub-agent ended before the console exited: %q", h.errW.String())
	}
	h.prog.exit()
	out := awaitOutcome(t, done, 10*time.Second)
	if out.err != nil {
		t.Fatal(out.err)
	}
	if out.agent == nil {
		t.Fatal("startup returned no agent")
	}
	if strings.Contains(h.errW.String(), "sub-agent") {
		t.Fatalf("console exit closed the session before its caller: %q", h.errW.String())
	}
	// The caller (axis agent's deferred summary, axis tui) closes the
	// returned agent, which cancels the sub-agent still running.
	var errW bytes.Buffer
	closeAgentSession(out.agent, &errW)
	if got := errW.String(); got != "cancelled 1 open sub-agent task(s): bg-1\n" {
		t.Fatalf("errW = %q", got)
	}
}

// syncChildRun has the root spawn one sync sub-agent that lists a directory
// and answers; the root then answers.
type syncChildRun struct {
	mu          sync.Mutex
	root, child int
	args        string
}

func (b *syncChildRun) ChatStream(_ context.Context, msgs []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(msgs) > 0 && strings.Contains(msgs[0].Content, "You are an AXIS sub-agent") {
		b.child++
		if b.child == 1 {
			return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{{
				ID: "c1", Function: chat.ToolCallFunction{Name: "list_directory", Arguments: json.RawMessage(`{"path":"."}`)},
			}}}, nil
		}
		return chat.Message{Role: chat.RoleAssistant, Content: "child-only text"}, nil
	}
	b.root++
	if b.root == 1 {
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{{
			ID: "c1", Function: chat.ToolCallFunction{Name: "spawn_subagent", Arguments: json.RawMessage(b.args)},
		}}}, nil
	}
	return chat.Message{Role: chat.RoleAssistant, Content: "root answer"}, nil
}

// Under -p --verbose a sync child writes nothing to stdout: its badges and
// the spawn receipt go to the stderr observer, tagged with depth.
func TestPipedSyncChildStaysOffStdout(t *testing.T) {
	args, _ := json.Marshal(map[string]any{
		"prompt": "look around", "objective": "list the directory",
		"output_format": "one line", "sources": "list_directory", "boundary": "change nothing",
	})
	var stdout, stderr bytes.Buffer
	a := agent.New(agent.Config{
		Backend: &syncChildRun{args: string(args)}, MaxTurns: 3, MaxTokens: 100000,
		Output:   &stdout,
		Observer: observerForPipedMode(true, &stderr, true),
		Verbose:  true,
		Confirm:  func(string, string, int) agent.ConfirmResult { return agent.ConfirmYes },
	})
	defer closeAgentSession(a, &stderr)
	if err := runOneShotPiped(context.Background(), a, "delegate", pipedRunOptions{Out: &stdout, ErrW: &stderr, Timeout: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if out := stdout.String(); strings.Contains(out, "child-only text") || strings.Contains(out, "sub-agent sa-1 sync") || strings.Contains(out, "list_directory") {
		t.Fatalf("child output reached stdout:\n%s", out)
	}
	errOut := stderr.String()
	for _, want := range []string{"⤷ sub-agent sa-1 sync | node: none (", "[depth 1] → list_directory", "[depth 1] ✓ list_directory"} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("stderr missing %q:\n%s", want, errOut)
		}
	}
}

// ignoringChild has the root spawn one async sub-agent whose request ignores
// its context until release is closed.
type ignoringChild struct {
	spawnThenAnswer
	release chan struct{}
	started chan struct{}
	once    sync.Once
}

func (b *ignoringChild) ChatStream(ctx context.Context, msgs []chat.Message, tools []chat.ToolDef, w io.Writer) (chat.Message, error) {
	if len(msgs) > 0 && strings.Contains(msgs[0].Content, "You are an AXIS sub-agent") {
		b.once.Do(func() { close(b.started) })
		<-b.release
		return chat.Message{Role: chat.RoleAssistant, Content: "late"}, nil
	}
	return b.spawnThenAnswer.ChatStream(ctx, msgs, tools, w)
}

// A sub-agent that does not stop within the wait is reported as still
// stopping, not as cancelled.
func TestCloseAgentSessionReportsStopping(t *testing.T) {
	if testing.Short() {
		t.Skip("waits the full 3 s close bound")
	}
	args, _ := json.Marshal(map[string]any{
		"prompt": "wait", "async": true, "objective": "wait for the operator",
		"output_format": "one line", "sources": "none", "boundary": "change nothing",
	})
	be := &ignoringChild{spawnThenAnswer: spawnThenAnswer{args: string(args)}, release: make(chan struct{}), started: make(chan struct{})}
	defer close(be.release)
	a := agent.New(agent.Config{
		Backend: be, MaxTurns: 3, MaxTokens: 100000, Output: io.Discard,
		Confirm: func(string, string, int) agent.ConfirmResult { return agent.ConfirmYes },
	})
	if err := a.Run(context.Background(), "start a background sub-agent"); err != nil {
		t.Fatal(err)
	}
	<-be.started
	var errW bytes.Buffer
	closeAgentSession(a, &errW)
	if got := errW.String(); got != "1 sub-agent task(s) still stopping after 3s, may still be running, results dropped: bg-1\n" {
		t.Fatalf("stderr = %q", got)
	}
}
