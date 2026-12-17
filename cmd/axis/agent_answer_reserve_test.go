package main

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/console"
)

type reserveBackend struct{ toolCounts []int }

func (b *reserveBackend) ChatStream(_ context.Context, _ []chat.Message, defs []chat.ToolDef, out io.Writer) (chat.Message, error) {
	b.toolCounts = append(b.toolCounts, len(defs))
	if len(defs) > 0 {
		call := chat.ToolCall{ID: "sample", Function: chat.ToolCallFunction{Name: defs[0].Function.Name, Arguments: []byte("{}")}}
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{call}}, nil
	}
	_, _ = io.WriteString(out, "limited answer")
	return chat.Message{Role: chat.RoleAssistant, Content: "limited answer"}, nil
}

func TestConsoleAnswerReserve(t *testing.T) {
	backend := &reserveBackend{}
	a := agent.New(agent.Config{Backend: backend, MaxTokens: 100000, MaxTurns: 2, DryRun: true})
	l := newStartupConsoleLauncher(time.Minute, consoleClock)
	rec := &capture{}
	l.prog = rec
	l.bind(a, nil, ModelChoice{Model: "example-model"})
	done := l.submit(context.Background())(1, "inspect")().(console.TurnDoneMsg)
	if done.Err != nil || len(backend.toolCounts) != 2 || backend.toolCounts[0] == 0 || backend.toolCounts[1] != 0 || a.LastRunOutcome().Stop != agent.RunStopAnswered {
		t.Fatalf("completion=%v tools=%v outcome=%+v", done, backend.toolCounts, a.LastRunOutcome())
	}
	var text string
	for _, m := range rec.all() {
		if c, ok := m.(console.StreamChunkMsg); ok && c.Turn == 1 {
			text += c.Text
		}
	}
	if text != "limited answer" {
		t.Fatalf("stream=%q", text)
	}
}
