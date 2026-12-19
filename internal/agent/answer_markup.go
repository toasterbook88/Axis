package agent

import "strings"

const toolCallOpenTag = "<tool_call>"

// markupHold streams answer text live but holds everything from the first
// <tool_call> tag, so a rejected call is not shown as if it were the answer.
// Thoughts pass through the embedded writer unchanged.
type markupHold struct {
	*ColorWriter
	held string
}

func (h *markupHold) Write(p []byte) (int, error) {
	h.held += string(p)
	n := strings.Index(h.held, toolCallOpenTag)
	if n < 0 {
		n = len(h.held) - partialTagLen(h.held)
	}
	return len(p), h.release(n)
}

// Flush shows the held text.
func (h *markupHold) Flush() error {
	return h.release(len(h.held))
}

func (h *markupHold) release(n int) error {
	if n == 0 {
		return nil
	}
	out := h.held[:n]
	h.held = h.held[n:]
	_, err := h.ColorWriter.Write([]byte(out))
	return err
}

// partialTagLen is the length of the longest suffix of s that could be the
// start of the opening tag.
func partialTagLen(s string) int {
	for n := min(len(s), len(toolCallOpenTag)-1); n > 0; n-- {
		if strings.HasSuffix(s, toolCallOpenTag[:n]) {
			return n
		}
	}
	return 0
}
