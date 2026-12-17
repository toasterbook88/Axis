package chat

import "strings"

// SplitThoughtSpans separates inline reasoning from the visible console answer.
func SplitThoughtSpans(s string) (thoughts []string, answer string, inThought, found bool) {
	var answerBuf strings.Builder
	rest := s
	for {
		startIdx := strings.Index(rest, "<think>")
		if startIdx == -1 {
			answerBuf.WriteString(rest)
			break
		}
		found = true
		answerBuf.WriteString(rest[:startIdx])
		afterStart := rest[startIdx+len("<think>"):]
		before, after, ok := strings.Cut(afterStart, "</think>")
		if !ok {
			if t := strings.TrimSpace(afterStart); t != "" {
				thoughts = append(thoughts, t)
			}
			inThought = true
			break
		}
		if t := strings.TrimSpace(before); t != "" {
			thoughts = append(thoughts, t)
		}
		rest = after
	}
	return thoughts, answerBuf.String(), inThought, found
}
