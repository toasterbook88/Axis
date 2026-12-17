package agent

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/toasterbook88/axis/internal/chat"
)

const (
	maxFileReadBytes = 32000
	maxFileSkipBytes = 1 << 20
	// Even seven-digit line numbers keep the range label under 64
	// bytes. Require room for both that label and some source text.
	fileLabelReserve = 64
	minFileReadBytes = 2 * fileLabelReserve
)

type fileReadBudgetKey struct{}

// withFileReadBudget accounts for the assistant's tool calls before their
// results enter protected history. Save half the remaining room for follow-ups.
func (a *Agent) withFileReadBudget(ctx context.Context, calls []chat.ToolCall, prompt string, turnContext []string) context.Context {
	for _, call := range calls {
		if call.Function.Name != "read_file" && call.Function.Name != toolCallName {
			continue
		}
		_, _, bud, _ := a.backendState()
		_, usable := a.limitsOf(bud)
		k := factorOf(bud)
		used := estimateWith(a.buildRequest(prompt, turnContext), k)
		share := 2 * float64(max(0, usable-used)) / k / float64(len(calls))
		return context.WithValue(ctx, fileReadBudgetKey{}, int(min(share, maxFileReadBytes)))
	}
	return ctx
}

// Check between reads, including short reads from the underlying file.
type filePageSource struct {
	ctx  context.Context
	file io.Reader
}

func (s filePageSource) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.file.Read(p)
}

func readFilePage(ctx context.Context, f io.Reader, args readFileArgs, limit int) (string, error) {
	start := 1
	if args.StartLine != nil {
		start = *args.StartLine
	}
	// ReadSlice can skip even a very long line in fixed-sized chunks.
	source := &io.LimitedReader{R: filePageSource{ctx, f}, N: maxFileSkipBytes}
	in := bufio.NewReader(source)
	offset := 0
	for line := 1; line < start; {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if offset == maxFileSkipBytes {
			return "", fmt.Errorf("start_line exceeds the 1 MiB skip limit")
		}
		chunk, err := in.ReadSlice('\n')
		offset += len(chunk)
		switch err {
		case nil:
			line++
		case bufio.ErrBufferFull:
			continue
		case io.EOF:
			if offset == maxFileSkipBytes {
				return "", fmt.Errorf("start_line exceeds the 1 MiB skip limit")
			}
			return "", fmt.Errorf("start_line past end of file")
		default:
			return "", err
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// Account for any bytes buffered while finding the requested line.
	source.N = int64(max(0, limit+1-in.Buffered()))
	raw, err := io.ReadAll(io.LimitReader(in, int64(limit+1)))
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if len(raw) == 0 && start > 1 {
		return "", fmt.Errorf("start_line past end of file")
	}
	return fileExcerpt(raw, offset, start, args.MaxLines, limit), nil
}

// fileExcerpt receives at most limit+1 raw bytes. The extra byte distinguishes
// a file that fits exactly from one with an unread suffix.
func fileExcerpt(raw []byte, offset, start int, maxLines *int, limit int) string {
	// Replace each invalid byte as the conversation would on append.
	asText := func(data []byte) string { return strings.Map(func(r rune) rune { return r }, string(data)) }
	// The entire suffix may fit with the short EOF label even when
	// the first line and a longer continuation hint would overflow.
	if len(raw) <= limit {
		lines := bytes.Count(raw, []byte{'\n'})
		if len(raw) > 0 && raw[len(raw)-1] != '\n' {
			lines++
		}
		if maxLines == nil || lines <= *maxLines {
			label := ""
			if start > 1 {
				label = filePageLabel(start, start+lines-1, offset, false)
			}
			if text := asText(raw); len(label)+len(text) <= limit {
				return label + text
			}
		}
	}

	var body strings.Builder
	line := start
	for part := range bytes.SplitAfterSeq(raw, []byte{'\n'}) {
		if len(part) == 0 {
			break
		}
		text := asText(part)
		size := body.Len() + len(text)
		// Only format a candidate label close to the byte boundary.
		more := len(raw) > len(part)
		if size > limit-fileLabelReserve && size+len(filePageLabel(start, line, offset+len(part), more)) > limit {
			if line == start {
				label := fmt.Sprintf("[read_file: partial line %d, remainder omitted]\n", start)
				return label + truncateUTF8(text, min(len(text)-1, limit-len(label)))
			}
			break
		}
		body.WriteString(text)
		offset += len(part)
		raw = raw[len(part):]
		line++
		if maxLines != nil && line-start == *maxLines {
			break
		}
	}
	return filePageLabel(start, line-1, offset, len(raw) > 0) + body.String()
}

func filePageLabel(start, end, offset int, more bool) string {
	status := "EOF"
	if more {
		if offset > maxFileSkipBytes {
			status = "more beyond skip limit"
		} else {
			status = fmt.Sprintf("next start_line=%d", end+1)
		}
	}
	return fmt.Sprintf("[read_file: lines %d-%d, %s]\n", start, end, status)
}
