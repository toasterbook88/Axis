package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
)

type streamingAnswerBackend func(io.Writer) chat.Message

func (f streamingAnswerBackend) ChatStream(_ context.Context, _ []chat.Message, _ []chat.ToolDef, w io.Writer) (chat.Message, error) {
	return f(w), nil
}

// The final round sends no tool definitions, so a server leaves a Qwen-style
// call as text. It is rejected, and its markup is not shown as the answer.
// Anything else the model streamed is shown, whatever the chunk boundaries.
func TestAnswerHidesRejectedCallMarkup(t *testing.T) {
	const call = "<tool_call>\n<function=read_file>\n<parameter=path>\na.txt\n</parameter>\n</function>\n</tool_call>"
	for _, tc := range []struct {
		name, content, want string
		accept              bool
	}{
		{"call only", call, "", false},
		{"call after prose", "Reading it.\n" + call + call, "Reading it.\n", false},
		{"plain answer", "a < b, <b>done</b> <tool", "a < b, <b>done</b> <tool", true},
		{"markup that is not a call", "It writes <tool_call> tags.", "It writes <tool_call> tags.", true},
	} {
		for _, size := range []int{1, 7, len(tc.content)} {
			t.Run(fmt.Sprintf("%s/%d", tc.name, size), func(t *testing.T) {
				round := 0
				b := streamingAnswerBackend(func(w io.Writer) chat.Message {
					if round++; round == 1 {
						return toolRound()
					}
					for s := tc.content; s != ""; {
						n := min(size, len(s))
						_, _ = io.WriteString(w, s[:n])
						s = s[n:]
					}
					return chat.Message{Role: chat.RoleAssistant, Content: tc.content}
				})
				dir := t.TempDir()
				log, err := OpenDailySessionLog(dir)
				if err != nil {
					t.Fatal(err)
				}
				a := New(Config{Backend: b, MaxTokens: 100000, MaxTurns: 2, DryRun: true, Output: io.Discard, SessionLog: log})
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				var out bytes.Buffer
				err = a.RunConsoleTurn(ctx, "inspect", &sessionLogObserver{}, &out)
				if round != 2 || (err == nil) != tc.accept {
					t.Fatalf("rounds=%d err=%v", round, err)
				}
				if err != nil && !strings.Contains(err.Error(), "requested another tool") {
					t.Fatal(err)
				}
				if out.String() != tc.want {
					t.Errorf("shown %q, want %q", out.String(), tc.want)
				}
				records := recordsOfKind(t, readOnlySessionLog(t, dir), "turn.finished")
				if len(records) != 1 || (records[0].Stop == "answer") != tc.accept {
					t.Errorf("records %+v", records)
				}
			})
		}
	}
}
