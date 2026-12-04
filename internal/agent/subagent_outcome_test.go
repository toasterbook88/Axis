package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
)

func subAgentParent(be ChatBackend) *Agent {
	return New(Config{
		Backend:     be,
		MaxTurns:    3,
		MaxTokens:   4096,
		Output:      io.Discard,
		DryRun:      true, // the child inherits it, so tool calls never run
		Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
}

func spawnArgs(t *testing.T, async bool) json.RawMessage {
	return json.RawMessage(mustJSON(t, briefArgs(map[string]any{
		"prompt": "report the result", "max_turns": 2, "async": async,
	})))
}

// Each way a child ends comes back as the answer or as a *SubAgentError
// with the state, reason and exact text the parent reads.
func TestSubAgentOutcomeTable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		step   func(cancel context.CancelFunc) func(context.Context, int) (chat.Message, error)
		answer string
		state  RunState
		reason string
		text   string
		cause  error
	}{
		{
			name: "answered with text",
			step: func(context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return func(context.Context, int) (chat.Message, error) {
					return chat.Message{Role: chat.RoleAssistant, Content: "42/42 ok"}, nil
				}
			},
			answer: "42/42 ok",
		},
		{
			name: "answered with no text",
			step: func(context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return func(context.Context, int) (chat.Message, error) {
					return chat.Message{Role: chat.RoleAssistant, Content: "  "}, nil
				}
			},
			state: RunStateFailed, reason: "empty_answer",
			text: "sub-agent returned no final answer; the parent must not invent one",
		},
		{
			name: "failed",
			step: func(context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return func(context.Context, int) (chat.Message, error) {
					return chat.Message{}, errors.New("backend down")
				}
			},
			state: RunStateFailed,
			text:  "sub-agent failed: chat stream (turn 0): backend down",
		},
		{
			name: "turn ceiling",
			step: func(context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return stopWhen(-1, func() {})
			},
			state: RunStateFailed, reason: "turn_ceiling",
			text: "failed: turn_ceiling: sub-agent stopped at its 2-turn ceiling without a final answer; the parent must not invent one",
		},
		{
			name: "cancelled",
			step: func(cancel context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return stopWhen(1, cancel)
			},
			state: RunStateCancelled,
			text:  "cancelled: sub-agent was cancelled after 1 turns",
			cause: context.Canceled,
		},
		{
			name: "cancelled during the last round's tools",
			step: func(cancel context.CancelFunc) func(context.Context, int) (chat.Message, error) {
				return stopWhen(2, cancel)
			},
			state: RunStateCancelled,
			text:  "cancelled: sub-agent was cancelled after 2 turns",
			cause: context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			parent := subAgentParent(&roundBackend{step: tc.step(cancel)})
			out, err := parent.dispatchSubagent(ctx, spawnArgs(t, false))
			// Every result starts with the receipt line (D8), then the answer or
			// the error text.
			if tc.text == "" {
				receipt, answer, _ := strings.Cut(out, "\n")
				if err != nil || answer != tc.answer || !strings.HasPrefix(receipt, "sub-agent sa-1 sync | ") ||
					!strings.HasSuffix(receipt, " | outcome: answered 1/2") {
					t.Fatalf("out=%q err=%v, want receipt then the answer", out, err)
				}
				return
			}
			if out != "" {
				t.Fatalf("parent got text %q beside an error", out)
			}
			var se *SubAgentError
			if !errors.As(err, &se) {
				t.Fatalf("error %T %v is not a *SubAgentError", err, err)
			}
			if se.State != tc.state || se.Reason != tc.reason {
				t.Fatalf("state=%q reason=%q, want %q %q", se.State, se.Reason, tc.state, tc.reason)
			}
			receipt, text, _ := strings.Cut(err.Error(), "\n")
			if text != tc.text {
				t.Fatalf("text = %q\nwant   %q", text, tc.text)
			}
			if want := fmt.Sprintf(" | outcome: %s %d/%d", se.Outcome.Stop, se.Outcome.Turns, se.Outcome.MaxTurns); !strings.HasPrefix(receipt, "sub-agent sa-1 sync | ") || !strings.HasSuffix(receipt, want) {
				t.Fatalf("receipt = %q, want sub-agent sa-1 sync ...%s", receipt, want)
			}
			if tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("errors.Is(err, %v) = false", tc.cause)
			}
		})
	}
}

// waitTask polls until the background task leaves running.
func waitTask(t *testing.T, a *Agent, id string) *backgroundTask {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if task, ok := a.backgroundTasks.get(id); ok && task.currentState() != bgTaskRunning {
			return task
		}
		if time.Now().After(deadline) {
			t.Fatal("background task did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The async path records the same outcome. check_task keeps its first line
// and adds one Outcome line for a child that ended without an answer.
func TestSubAgentAsyncOutcomeLine(t *testing.T) {
	t.Run("turn ceiling", func(t *testing.T) {
		parent := subAgentParent(&roundBackend{step: stopWhen(-1, func() {})})
		if _, err := parent.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
			t.Fatal(err)
		}
		task := waitTask(t, parent, "bg-1")
		status := formatTaskStatus(task)
		lines := strings.Split(status, "\n")
		if lines[0] != "Task bg-1: failed" || lines[1] != "Outcome: failed (turn_ceiling, 2/2 turns)" {
			t.Fatalf("status:\n%s", status)
		}
		if !strings.Contains(status, "[subagent error: failed: turn_ceiling: sub-agent stopped at its 2-turn ceiling") {
			t.Fatalf("output lost the error:\n%s", status)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		started := make(chan struct{})
		parent := subAgentParent(&roundBackend{step: func(ctx context.Context, round int) (chat.Message, error) {
			if round == 1 {
				close(started)
				<-ctx.Done()
			}
			return stopWhen(-1, func() {})(ctx, round)
		}})
		if _, err := parent.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
			t.Fatal(err)
		}
		<-started
		task, _ := parent.backgroundTasks.get("bg-1")
		task.cancel()
		task = waitTask(t, parent, "bg-1")
		lines := strings.Split(formatTaskStatus(task), "\n")
		// D6: a cancelled async child ends in its own terminal state.
		if lines[0] != "Task bg-1: cancelled" || !strings.HasPrefix(lines[1], "Outcome: cancelled (") {
			t.Fatalf("status lines: %q", lines[:2])
		}
	})
	t.Run("answered has no outcome line", func(t *testing.T) {
		parent := subAgentParent(&subAgentBackend{answer: "done"})
		if _, err := parent.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
			t.Fatal(err)
		}
		task := waitTask(t, parent, "bg-1")
		if status := formatTaskStatus(task); strings.Contains(status, "Outcome:") || !strings.HasPrefix(status, "Task bg-1: completed\n") {
			t.Fatalf("status:\n%s", status)
		}
	})
	t.Run("run_background has no outcome line", func(t *testing.T) {
		task := &backgroundTask{id: "bg-9", startedAt: time.Now()}
		task.finish(errors.New("exit status 1"), nil)
		if status := formatTaskStatus(task); strings.Contains(status, "Outcome:") {
			t.Fatalf("status:\n%s", status)
		}
	})
}
