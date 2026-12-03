package agent

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
)

// subAgentBackend returns a canned final assistant message (no tool calls) so
// the sub-agent loop completes in one turn without needing real tools/SSH.
type subAgentBackend struct {
	mu     sync.Mutex
	answer string
	calls  int
}

func briefArgs(extra map[string]any) map[string]any {
	args := map[string]any{
		"objective":     "report the delegated result",
		"output_format": "one paragraph",
		"sources":       "the child tools only",
		"boundary":      "do not change files",
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func (b *subAgentBackend) ChatStream(ctx context.Context, msgs []chat.Message, tools []chat.ToolDef, w io.Writer) (chat.Message, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls++
	return chat.Message{Role: chat.RoleAssistant, Content: b.answer}, nil
}

func TestSpawnSubagentReturnsChildAnswer(t *testing.T) {
	backend := &subAgentBackend{answer: "tests passed on lab-5: 42/42 ok"}
	parent := New(Config{
		Backend:     backend,
		MaxTurns:    3,
		MaxTokens:   4096,
		Output:      io.Discard,
		Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	out, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, briefArgs(map[string]any{
		"prompt":      "run go test on lab-5 and report",
		"target_node": "lab-5",
		"max_turns":   2,
	}))))
	if err != nil {
		t.Fatalf("dispatchSubagent: %v", err)
	}
	if !strings.Contains(out, "tests passed") || !strings.Contains(out, "42/42") {
		t.Fatalf("expected child answer, got: %q", out)
	}
	if backend.calls == 0 {
		t.Fatalf("expected the sub-agent backend to be called")
	}
}

func TestSpawnSubagentAsync(t *testing.T) {
	backend := &subAgentBackend{answer: "async task completed on foundry"}
	parent := New(Config{
		Backend:     backend,
		MaxTurns:    3,
		MaxTokens:   4096,
		Output:      io.Discard,
		Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	out, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, briefArgs(map[string]any{
		"prompt":      "build project on foundry",
		"target_node": "foundry",
		"async":       true,
	}))))
	if err != nil {
		t.Fatalf("dispatchSubagent async: %v", err)
	}
	if !strings.Contains(out, "started in background") || !strings.Contains(out, "bg-1") {
		t.Fatalf("expected async task response, got: %q", out)
	}
}

func TestSpawnSubagentSilenceIsNotCompletion(t *testing.T) {
	for _, answer := range []string{"", "   ", "\n\t"} {
		parent := New(Config{
			Backend:     &subAgentBackend{answer: answer},
			MaxTurns:    2,
			MaxTokens:   4096,
			Output:      io.Discard,
			Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
			ToolContext: NewToolContext(&RuntimeView{}, nil),
		})
		out, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, briefArgs(map[string]any{
			"prompt":      "report the result",
			"target_node": "lab-5",
		}))))
		if err == nil || !strings.Contains(err.Error(), "no final answer") {
			t.Fatalf("answer %q: got %v", answer, err)
		}
		if out != "" {
			t.Fatalf("answer %q: parent invented %q", answer, out)
		}
	}
}

func TestSpawnSubagentAsyncSilenceFailsTheTask(t *testing.T) {
	parent := New(Config{
		Backend:     &subAgentBackend{answer: "  "},
		MaxTurns:    2,
		MaxTokens:   4096,
		Output:      io.Discard,
		Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	out, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, briefArgs(map[string]any{
		"prompt": "report the result",
		"async":  true,
	}))))
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !strings.Contains(out, "started in background") {
		t.Fatalf("expected start notice, got %q", out)
	}
	deadline := time.Now().Add(2 * time.Second)
	var state bgTaskState
	for {
		task, ok := parent.backgroundTasks.get("bg-1")
		if ok {
			state = task.currentState()
			if state != bgTaskRunning {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("background task did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if state != bgTaskFailed {
		t.Fatalf("state = %v, want failed", state)
	}
	task, _ := parent.backgroundTasks.get("bg-1")
	_, output, _ := task.statusSnapshot()
	if !strings.Contains(output, "no final answer") {
		t.Fatalf("output = %q", output)
	}
}

func TestSpawnSubagentEmptyPromptErrors(t *testing.T) {
	parent := New(Config{Backend: &subAgentBackend{}, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	_, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, map[string]any{"prompt": "   "})))
	if err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("expected empty-prompt error, got %v", err)
	}
}

func TestSpawnSubagentRecursionLimit(t *testing.T) {
	parent := New(Config{Backend: &subAgentBackend{}, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	parent.subAgentDepth = maxSubAgentDepth
	_, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "x"}))))
	if err == nil || !strings.Contains(err.Error(), "recursion limit") {
		t.Fatalf("expected recursion-limit error, got %v", err)
	}
}

func TestSpawnSubagentRejectsIncompleteBrief(t *testing.T) {
	parent := New(Config{Backend: &subAgentBackend{answer: "should not run"}, Output: io.Discard, ToolContext: NewToolContext(&RuntimeView{}, nil)})
	cases := []map[string]any{
		{"prompt": "do the task"},
		briefArgs(map[string]any{"prompt": "do the task", "objective": "  "}),
		briefArgs(map[string]any{"prompt": "do the task", "output_format": ""}),
		briefArgs(map[string]any{"prompt": "do the task", "sources": " "}),
		briefArgs(map[string]any{"prompt": "do the task", "boundary": ""}),
	}
	for _, args := range cases {
		_, err := parent.dispatchSubagent(context.Background(), json.RawMessage(mustJSON(t, args)))
		if err == nil || !strings.Contains(err.Error(), "brief is incomplete") || !strings.Contains(err.Error(), "must not do the delegated work") {
			t.Fatalf("args %v: got %v", args, err)
		}
	}
}

func TestSpawnSubagentChildHasBackgroundTaskStore(t *testing.T) {
	// Regression: children must own a backgroundTasks store — the registry
	// exposes run_background/check_task/list_* and used to nil-deref without it.
	parent := New(Config{
		Backend:     &subAgentBackend{answer: "done"},
		MaxTurns:    2,
		Output:      io.Discard,
		Confirm:     alwaysConfirm(),
		ToolContext: NewToolContext(&RuntimeView{}, nil),
		RunShell: func(context.Context, string) (string, error) {
			return "ok", nil
		},
	})
	child := parent.buildChildAgent(childSpec{MaxTurns: 2, Target: "lab-5", SysExtra: "extra"})
	if child.backgroundTasks == nil {
		t.Fatal("buildChildAgent left backgroundTasks nil")
	}
	out, err := child.dispatchRunBackground(context.Background(), json.RawMessage(`{"command":"echo child-bg"}`))
	if err != nil {
		t.Fatalf("child run_background: %v", err)
	}
	if !strings.Contains(out, "bg-1") {
		t.Fatalf("expected task id, got %s", out)
	}
	// list_background_tasks must not panic
	_ = child.listBackgroundTasks()
	// check_task must not panic
	if _, err := child.dispatchCheckTask(context.Background(), json.RawMessage(`{"id":"bg-1"}`)); err != nil {
		t.Fatalf("check_task: %v", err)
	}
}

func TestBuildChildAgentHidesConsultModel(t *testing.T) {
	parent := New(Config{
		Backend:     &subAgentBackend{answer: "done"},
		Output:      io.Discard,
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	parent.SetConsultResolver(func(context.Context, string) (ChatBackend, string, func(), error) {
		return &blindSeat{}, "seat-a", nil, nil
	})
	child := parent.buildChildAgent(childSpec{MaxTurns: 1})
	if child.tools == nil {
		t.Fatal("child has no tool registry")
	}
	if containsName(defNames(child.tools), consultModelTool) {
		t.Fatal("child advertised consult_model without a resolver")
	}
}

func TestBuildChildAgentInheritsDryRunAndEvidenceFlags(t *testing.T) {
	parent := New(Config{
		Backend:                 &subAgentBackend{answer: "done"},
		Output:                  io.Discard,
		Confirm:                 alwaysConfirm(),
		ToolContext:             NewToolContext(&RuntimeView{}, nil),
		DryRun:                  true,
		AllowRawCommandEvidence: true,
	})
	child := parent.buildChildAgent(childSpec{MaxTurns: 2, Target: "lab-5", SysExtra: "extra"})
	if !child.dryRun {
		t.Fatal("child dryRun should inherit parent --dry-run")
	}
	if !child.allowRawCommandEvidence {
		t.Fatal("child allowRawCommandEvidence should inherit parent setting")
	}
	// Parent defaults: child should get false when parent is false.
	parent2 := New(Config{
		Backend:     &subAgentBackend{},
		Output:      io.Discard,
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	child2 := parent2.buildChildAgent(childSpec{MaxTurns: 1})
	if child2.dryRun || child2.allowRawCommandEvidence {
		t.Fatalf("child2 unexpectedly true: dryRun=%v evidence=%v", child2.dryRun, child2.allowRawCommandEvidence)
	}
}

func TestFinalAssistantText(t *testing.T) {
	conv := chat.NewConversation(4096)
	conv.Append(chat.Message{Role: chat.RoleSystem, Content: "sys"})
	conv.Append(chat.Message{Role: chat.RoleUser, Content: "hi"})
	conv.Append(chat.Message{Role: chat.RoleAssistant, Content: "hello"})
	if got := finalAssistantText(conv); got != "hello" {
		t.Fatalf("got %q", got)
	}
	// Tool-call assistant messages are skipped; final text wins.
	conv2 := chat.NewConversation(4096)
	conv2.Append(chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("x", "t", "{}")}})
	conv2.Append(chat.Message{Role: chat.RoleTool, Content: "result"})
	conv2.Append(chat.Message{Role: chat.RoleAssistant, Content: "final answer"})
	if got := finalAssistantText(conv2); got != "final answer" {
		t.Fatalf("got %q", got)
	}
}

func TestBuildSubAgentSystemPromptMentionsTarget(t *testing.T) {
	s := buildSubAgentSystemPrompt("foundry", "extra context here", false)
	for _, want := range []string{"extra context here", "sub-agent", `target node is "foundry"`} {
		if !strings.Contains(s, want) {
			t.Fatalf("prompt missing %q: %q", want, s)
		}
	}
}
