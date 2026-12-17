package chat

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestLimitToolResults(t *testing.T) {
	for _, n := range []int{0, 64, 128, 500, 1024} {
		msgs := []Message{
			{Role: RoleUser, Content: "user"},
			{Role: RoleTool, Content: strings.Repeat("界", 400)},
			{Role: RoleTool, Content: "ok"},
			{Role: RoleTool, Content: "\xff"},
		}
		ok := LimitToolResults(msgs, n+5)
		if ok != (n >= 128) {
			t.Fatalf("budget %d ok=%t", n, ok)
		}
		if ok && (len(msgs[1].Content) > n || !utf8.ValidString(msgs[1].Content) || !strings.Contains(msgs[1].Content, "[truncated:") || msgs[0].Content != "user" || msgs[2].Content != "ok" || msgs[3].Content != "�") {
			t.Fatalf("budget %d allocation failed", n)
		}
	}
}
