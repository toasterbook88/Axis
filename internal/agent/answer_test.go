package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/chat"
)

type answerBackend func(context.Context, []chat.Message, []chat.ToolDef) (chat.Message, error)

func (f answerBackend) ChatStream(ctx context.Context, m []chat.Message, d []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	return f(ctx, m, d)
}

func TestAnswerBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds int
		ends    []int
		final   bool
	}{
		{"first timeline", 300, []int{25, 41, 65, 93, 122, 156, 193}, true},
		{"second timeline", 300, []int{26, 39, 60, 156, 191}, true},
		{"equality", 300, []int{179, 180}, true},
		{"short", 30, []int{17, 18}, true},
		{"capped", 600, []int{479, 480}, true},
		{"no deadline", 0, []int{250}, false},
		{"early answer", 300, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			start := time.Now()
			now := start
			ctx := context.Background()
			if tc.seconds > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, start.Add(time.Duration(tc.seconds)*time.Second))
				defer cancel()
			}
			calls := 0
			b := answerBackend(func(request context.Context, msgs []chat.Message, defs []chat.ToolDef) (chat.Message, error) {
				calls++
				final := calls == len(tc.ends)+1 && tc.final
				if (len(defs) == 0) != final || thinkingDisabledFromContext(request) != final {
					t.Fatalf("round %d tools=%d want final=%t", calls, len(defs), final)
				}
				if calls <= len(tc.ends) {
					now = start.Add(time.Duration(tc.ends[calls-1]) * time.Second)
					r := toolRound()
					r.ToolCalls[0].ID = fmt.Sprint(calls)
					return r, nil
				}
				return chat.Message{Role: chat.RoleAssistant, Content: "answer", UsageTokensIn: 10, UsageTokensOut: 4}, nil
			})
			a := New(Config{Backend: b, MaxTokens: 100000, MaxTurns: 25, DryRun: true, Output: io.Discard})
			a.now = func() time.Time { return now }
			if err := a.RunConsoleTurn(ctx, "inspect", nil, nil); err != nil {
				t.Fatal(err)
			}
			if got := a.LastRunOutcome(); got.Stop != RunStopAnswered || calls != len(tc.ends)+1 || got.Turns != calls {
				t.Fatalf("outcome=%+v calls=%d", got, calls)
			}
			if in, out, _ := a.UsageStats(); in != 10 || out != 4 {
				t.Fatalf("usage %d/%d", in, out)
			}
			if err := a.RunWithSinks(ctx, "follow up", nil, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAnswerTerminalValidation(t *testing.T) {
	for _, kind := range []string{"native", "bare", "tagged", "json answer", "blank", "deadline", "canceled", "thought", "unfinished", "after thought", "deferred", "deferred tagged", "literal", "literal tagged", "prefixed literal"} {
		t.Run(kind, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			dir := t.TempDir()
			log, err := OpenDailySessionLog(dir)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			var raw string
			var deferred string
			b := answerBackend(func(_ context.Context, _ []chat.Message, defs []chat.ToolDef) (chat.Message, error) {
				calls++
				if calls == 1 {
					raw = fmt.Sprintf(`{"name":%q,"arguments":{}}`, defs[0].Function.Name)
					return toolRound(), nil
				}
				if len(defs) != 0 || calls != 2 {
					t.Fatal("extra tool round")
				}
				r := chat.Message{Role: chat.RoleAssistant, UsageTokensIn: 8, UsageTokensOut: 3}
				switch kind {
				case "literal", "literal tagged", "prefixed literal":
					r.Content = strings.Replace(raw, "{}", `{"query":"<think>"}`, 1)
					if kind == "prefixed literal" {
						r.Content = " <think>first</think>\n<think>second</think> " + r.Content
					}
					if kind == "literal tagged" {
						r.Content = "<tool_call>" + r.Content + "</tool_call>"
					}
				case "thought":
					r.Content = "<think>checking</think>"
				case "unfinished":
					r.Content = "<think>checking"
				case "after thought":
					r.Content = "<think>checking</think>" + raw
				case "deferred":
					r.Content = deferred
				case "deferred tagged":
					r.Content = "<tool_call>" + deferred + "</tool_call>"
				case "native":
					r.ToolCalls = toolRound().ToolCalls
				case "bare":
					r.Content = raw
				case "tagged":
					r.Content = "<tool_call>" + raw + "</tool_call>"
				case "json answer":
					r.Content = `{"result":"checked"}`
				case "blank":
					r.Content = "  "
				case "deadline":
					return chat.Message{}, context.DeadlineExceeded
				case "canceled":
					cancel()
					return chat.Message{}, context.Canceled
				}
				return r, nil
			})
			obs := &sessionLogObserver{}
			a := New(Config{Backend: b, MaxTokens: 100000, MaxTurns: 2, DryRun: true, Output: io.Discard, SessionLog: log})
			deferred = fmt.Sprintf(`{"name":%q,"arguments":{}}`, a.tools.DeferredCatalogEntries()[0].Def.Function.Name)
			err = a.RunConsoleTurn(ctx, "inspect", obs, nil)
			if calls != 2 || obs.called != 1 {
				t.Fatalf("calls %d tools %d", calls, obs.called)
			}
			got := a.LastRunOutcome()
			history := a.conv.Messages()
			last := history[len(history)-1]
			records := recordsOfKind(t, readOnlySessionLog(t, dir), "turn.finished")
			if len(records) != 1 {
				t.Fatalf("records %d", len(records))
			}
			if kind == "json answer" {
				if err != nil || got.Stop != RunStopAnswered || last.Content != `{"result":"checked"}` || records[0].Answer != last.Content {
					t.Fatalf("answer %v %+v", err, got)
				}
				return
			}
			if err == nil || got.Stop == RunStopAnswered || last.Role != chat.RoleTool || records[0].Answer != "" || records[0].Stop == "answer" {
				t.Fatalf("error=%v stop=%v history=%s log=%s", err, got.Stop, last.Role, records[0].Stop)
			}
			if kind == "deadline" && !errors.Is(err, context.DeadlineExceeded) || kind == "canceled" && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if kind != "deadline" && kind != "canceled" {
				if in, out, _ := a.UsageStats(); in != 8 || out != 3 || got.Turns != 2 {
					t.Fatalf("usage=%d/%d turns=%d", in, out, got.Turns)
				}
			}
		})
	}
}

func TestAnswerInvalidAtCancellation(t *testing.T) {
	for _, stop := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(stop.Error(), func(t *testing.T) {
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			dctx := &deadlineCtx{Context: parent}
			ctx := parent
			if stop == context.DeadlineExceeded {
				ctx = dctx
			}
			b := &roundBackend{step: func(_ context.Context, n int) (chat.Message, error) {
				if n == 2 {
					if stop == context.Canceled {
						cancel()
					} else {
						dctx.expire()
					}
				}
				return toolRound(), nil
			}}
			a := New(Config{Backend: b, MaxTokens: 100000, MaxTurns: 2, DryRun: true, Output: io.Discard})
			err := a.runWithSinks(ctx, "inspect", nil, nil, time.Now())
			if !errors.Is(err, stop) || !strings.Contains(err.Error(), "turn incomplete") {
				t.Fatalf("lost reason: %v", err)
			}
		})
	}
}

func TestAnswerDeadlineBeforeBudget(t *testing.T) {
	a := New(Config{Backend: &roundBackend{}, MaxTokens: 100000, Output: io.Discard})
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, _, err := a.sendAnswer(ctx, nil, budgetState{learnedWindow: 64}, "question", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline lost behind budget error: %v", err)
	}
}

func TestAnswerCopyPreservesEvidence(t *testing.T) {
	a := New(Config{Backend: &roundBackend{}, MaxTokens: 100000, Output: io.Discard})
	a.conv.RestoreAll([]chat.Message{
		{Role: chat.RoleSystem, Content: "Protect facts. Retry failed tools."},
		{Role: chat.RoleUser, Content: compactedSummaryPrefix + "prior summary"},
		{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("1", "read_file", "{}"), toolCall("2", "read_file", "{}"), toolCall("3", "read_file", "{}")}},
		{Role: chat.RoleTool, ToolCallID: "1", Content: strings.Repeat("界", 12000)},
		{Role: chat.RoleTool, ToolCallID: "2", Content: "Error executing tool: unavailable"},
		{Role: chat.RoleTool, ToolCallID: "3", Content: strings.Repeat("z", 30000)},
	})
	before := a.conv.Messages()
	req, visible, err := a.answerRequest(budgetState{}, "original question", []string{"fresh context"})
	if err != nil {
		t.Fatal(err)
	}
	m := req.msgs
	if len(visible) == 0 || len(req.defs) != 0 || len(m) != len(before) || !strings.HasSuffix(m[0].Content, answerInstruction) || !strings.HasPrefix(m[0].Content, before[0].Content) || !strings.Contains(m[1].Content, "original question") || !strings.Contains(m[1].Content, "fresh context") {
		t.Fatal("lost question, constraints or context")
	}
	total := 0
	for i := 3; i < len(m); i++ {
		if m[i].ToolCallID != before[i].ToolCallID || !utf8.ValidString(m[i].Content) {
			t.Fatalf("bad result %d", i)
		}
		total += len(m[i].Content)
	}
	if total > answerToolBytes || total < answerToolBytes-64 || m[4].Content != before[4].Content || !strings.Contains(m[3].Content, "[truncated:") || !strings.Contains(m[5].Content, "[truncated:") {
		t.Fatalf("incorrect allocation %d", total)
	}
	if _, _, err := a.answerRequest(budgetState{learnedWindow: 64}, "original question", nil); err == nil {
		t.Fatal("sent oversized input")
	}
	if !reflect.DeepEqual(before, a.conv.Messages()) {
		t.Fatal("changed stored evidence")
	}
}

// Exercise paged reads and the answer reserve together. The model can still
// return a call even when no tool definitions are sent in its last request.
func TestAnswerAfterPagedRead(t *testing.T) {
	for _, retry := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry=%t", retry), func(t *testing.T) {
			page := toolCall("page", "read_file", `{"path":"sample.txt","start_line":2,"max_lines":1}`)
			round := 0
			b := answerBackend(func(_ context.Context, msgs []chat.Message, defs []chat.ToolDef) (chat.Message, error) {
				round++
				if round == 1 {
					return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{page}}, nil
				}
				last := msgs[len(msgs)-1]
				if round != 2 || len(defs) != 0 || last.Role != chat.RoleTool || last.ToolCallID != page.ID ||
					last.Content != "[read_file: lines 2-2, next start_line=3]\nsecond\n" {
					t.Fatalf("round %d, tools %d, last message %+v", round, len(defs), last)
				}
				if retry {
					return chat.Message{Role: chat.RoleAssistant, Content: `{"name":"read_file","arguments":{"path":"sample.txt","start_line":3}}`}, nil
				}
				return chat.Message{Role: chat.RoleAssistant, Content: "second"}, nil
			})
			a := newRoundAgent(t, 32768, AutonomyDefault, b, io.Discard)
			a.maxTurns = 2
			if err := os.WriteFile("sample.txt", []byte("first\nsecond\nthird\n"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			obs := &sessionLogObserver{}
			err := a.RunConsoleTurn(ctx, "Read only line two of sample.txt", obs, nil)
			if round != 2 || obs.called != 1 {
				t.Fatalf("rounds %d, tools called %d, error %v", round, obs.called, err)
			}
			if retry {
				if err == nil || !strings.Contains(err.Error(), "requested another tool") {
					t.Fatalf("expected a rejected retry, got %v", err)
				}
			} else if err != nil || a.LastRunOutcome().Stop != RunStopAnswered {
				t.Fatalf("outcome %+v, error %v", a.LastRunOutcome(), err)
			}
		})
	}
}

func TestAnswerIgnoresToolExampleInLeadingThought(t *testing.T) {
	var tool chat.ToolDef
	tool.Function.Name = "read_file"
	const call = `<tool_call>{"name":"read_file","arguments":{"path":"sample.txt"}}</tool_call>`
	prefix := "<think>Already used " + call + ".</think>"
	for _, tc := range []struct {
		answer string
		accept bool
	}{{"The second line is hello.", true}, {call, false}, {"", false}} {
		msg := chat.Message{Role: chat.RoleAssistant, Content: prefix + tc.answer}
		if err := validateAnswer(msg, []chat.ToolDef{tool}); (err == nil) != tc.accept {
			t.Errorf("answer %q, accept=%t, got %v", tc.answer, tc.accept, err)
		}
	}
}

func TestAnswerClippedReadPage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lines    int
		status   string
		deferred bool
	}{
		{"more", 500, "next start_line=302", false},
		{"EOF via bridge", 301, "EOF", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := `{"path":"sample.txt","start_line":2,"max_lines":300}`
			page := toolCall("page", "read_file", args)
			if tc.deferred {
				page = toolCall("page", "tool_call", `{"name":"read_file","arguments":`+args+`}`)
			}
			b := &kvCacheProbeBackend{responses: []chat.Message{
				{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{page}},
				{Role: chat.RoleAssistant, Content: "Partial page."},
			}}
			a := newRoundAgent(t, 32768, AutonomyDefault, b, io.Discard)
			a.maxTurns = 2
			if tc.deferred {
				a.tools.SetEagerTools([]string{"axis_status"})
				a.refreshVisibleTools()
			}
			line := strings.Repeat("a", 99) + "\n"
			if err := os.WriteFile("sample.txt", []byte(strings.Repeat(line, tc.lines)), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			if err := a.RunConsoleTurn(ctx, "Read a page of sample.txt", nil, nil); err != nil {
				t.Fatal(err)
			}
			if len(b.rounds) != 2 {
				t.Fatalf("got %d requests", len(b.rounds))
			}
			history := a.conv.Messages()
			want := "[read_file: lines 2-301, " + tc.status + "]\n" + strings.Repeat(line, 300)
			if got := history[len(history)-2].Content; got != want {
				t.Fatalf("unexpected stored page %.100q", got)
			}
			msgs := b.rounds[1].msgs
			got := msgs[len(msgs)-1].Content
			if len(got) > answerToolBytes || !strings.Contains(got, "[truncated:") ||
				!strings.HasPrefix(got, "[read_file: from line 2]\n"+line) {
				t.Fatalf("incorrect answer copy (%d bytes) %.100q", len(got), got)
			}
		})
	}
}

func TestAnswerClippedPagesWithRepeatedCallIDs(t *testing.T) {
	a := New(Config{Backend: &roundBackend{}, MaxTokens: 100000, Output: io.Discard})
	for _, id := range []string{"", "repeated"} {
		page := "[read_file: lines 2-301, EOF]\n" + strings.Repeat("data\n", 300)
		read := toolCall(id, "read_file", `{"path":"sample.txt"}`)
		other := toolCall(id, "list_directory", `{"path":"."}`)
		msgs := []chat.Message{
			{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{other, read, other}},
			{Role: chat.RoleTool, ToolCallID: id, Content: page},
			{Role: chat.RoleTool, ToolCallID: id, Content: page},
			{Role: chat.RoleTool, ToolCallID: id, Content: "done"},
		}
		if !a.limitAnswerResults(msgs, 1024) ||
			!strings.HasPrefix(msgs[1].Content, "[read_file: lines 2-301, EOF]") ||
			!strings.HasPrefix(msgs[2].Content, "[read_file: from line 2]") {
			t.Errorf("misidentified page in batch with ID %q", id)
		}
	}
}
