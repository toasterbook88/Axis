package console

import (
	"strings"

	"github.com/toasterbook88/axis/internal/chat"
)

func joinNonEmptyThoughts(parts ...string) string {
	nonEmpty := parts[:0]
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

// extractThought splits text into reasoning thought (from <think>...</think>
// spans) and final response answer. If no <think> block exists, thought is empty
// and answer is the original text. Multiple spans across tool rounds are joined
// in order while preserving visible text outside tags.
func extractThought(s string) (thought, answer string) {
	thoughts, ans, inThought, found := chat.SplitThoughtSpans(s)
	if !found && !inThought {
		return "", s
	}
	return strings.Join(thoughts, "\n\n"), strings.TrimSpace(ans)
}

// parseStreamThought inspects in-flight stream text across one or more
// <think>...</think> spans. inThought is true if a final unclosed <think>
// block is currently being streamed.
func parseStreamThought(s string) (thought, answer string, inThought bool) {
	thoughts, ans, inThought, found := chat.SplitThoughtSpans(s)
	if !found && !inThought {
		return "", s, false
	}
	if inThought {
		return strings.Join(thoughts, "\n\n"), "", true
	}
	return strings.Join(thoughts, "\n\n"), strings.TrimSpace(ans), false
}
