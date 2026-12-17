package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/chat"
)

func TestReadFileWindow(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		deferred   bool
	}{
		{"path only", `{"path":"sample.txt"}`, false},
		{"five lines", `{"path":"sample.txt","max_lines":5}`, false},
		{"deferred", `{"path":"sample.txt"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := toolCall("r1", "read_file", tc.args)
			if tc.deferred {
				call = toolCall("r1", "tool_call", `{"name":"read_file","arguments":`+tc.args+`}`)
			}
			b := &kvCacheProbeBackend{responses: []chat.Message{
				{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{call}},
				{Role: chat.RoleAssistant, Content: "Read five lines."},
				{Role: chat.RoleAssistant, Content: "001"},
			}}
			a := newRoundAgent(t, 32768, AutonomyDefault, b, io.Discard)
			a.SetBackend(b, BackendLocal, 8192, "example")
			a.maxTurns = 2
			if tc.deferred {
				a.tools.SetEagerTools([]string{"axis_status"})
				a.refreshVisibleTools()
			}
			var file strings.Builder
			for i := 1; i <= 205; i++ {
				fmt.Fprintf(&file, "%03d %s\n", i, strings.Repeat("x", 63))
			}
			if err := os.WriteFile("sample.txt", []byte(file.String()), 0600); err != nil {
				t.Fatal(err)
			}
			const question = "read the first five lines of sample.txt"
			for _, prompt := range []string{question, "what was the first line?"} {
				if err := a.Run(t.Context(), prompt); err != nil {
					t.Fatal(err)
				}
			}
			if len(b.rounds) != 3 {
				t.Fatalf("got %d requests", len(b.rounds))
			}
			for i, r := range b.rounds {
				n := len(r.defsJSON)
				var result string
				var asked bool
				for _, m := range r.msgs {
					n += messageBytes(m)
					if m.Role == chat.RoleUser && strings.Contains(m.Content, question) {
						asked = true
					}
					if m.Role == chat.RoleTool && m.ToolCallID == call.ID {
						result = m.Content
					}
				}
				t.Logf("request %d: %d tokens, %d result bytes", i+1, n/4, len(result))
				if !asked || n/4 > a.MaxTokens() {
					t.Errorf("question present=%t, estimate=%d, usable=%d", asked, n/4, a.MaxTokens())
				}
				if i == 0 {
					continue
				}
				label, body, _ := strings.Cut(result, "\n")
				if !strings.HasPrefix(body, file.String()[:5*68]) || !strings.HasPrefix(file.String(), body) || !strings.Contains(label, fmt.Sprintf("next start_line=%d", strings.Count(body, "\n")+1)) {
					t.Fatalf("unexpected page: %.120q", result)
				}
				if tc.name == "five lines" && len(body) != 5*68 {
					t.Fatalf("read %d bytes", len(body))
				}
				summary := a.completedToolSummary(call, result)
				if summary != fmt.Sprintf("read_file: returned %d bytes", len(result)) {
					t.Fatalf("unsafe or misleading summary: %q", summary)
				}
			}
		})
	}
}

func TestReadFileRanges(t *testing.T) {
	t.Chdir(t.TempDir())
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
	read := func(extra string) (string, error) {
		return r.Execute(t.Context(), "read_file", json.RawMessage(`{"path":"sample"`+extra+`}`))
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile("sample", []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("one\r\n\nthree")
	for _, tc := range []struct{ args, want string }{
		{"", "one\r\n\nthree"},
		{`,"max_lines":null,"start_line":null`, "one\r\n\nthree"},
		{`,"max_lines":1`, "[read_file: lines 1-1, next start_line=2]\none\r\n"},
		{`,"start_line":2,"max_lines":1`, "[read_file: lines 2-2, next start_line=3]\n\n"},
		{`,"start_line":3`, "[read_file: lines 3-3, EOF]\nthree"},
	} {
		if got, err := read(tc.args); err != nil || got != tc.want {
			t.Errorf("%s got %q, %v, want %q", tc.args, got, err, tc.want)
		}
	}
	for _, arg := range []string{`,"max_lines":0`, `,"start_line":-1`, `,"max_lines":1.5`, `,"start_line":4`, `,"start_line":0`, `,"max_lines":"5"`} {
		if _, err := read(arg); err == nil {
			t.Errorf("accepted %s", arg)
		}
	}
	write("")
	if got, err := read(""); err != nil || got != "" {
		t.Fatalf("empty file: %q, %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Execute(ctx, "read_file", json.RawMessage(`{"path":"sample"}`)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read: %v", err)
	}
	r.SetResultCapBytes(256)
	for _, data := range []string{strings.Repeat("世界", 500), strings.Repeat("\xff", 500)} {
		write(data)
		got, err := read("")
		if err != nil || len(got) > 256 || !utf8.ValidString(got) || !strings.HasPrefix(got, "[read_file: partial line 1") || strings.Contains(got, "next") {
			t.Fatalf("long line: %.70q (%d), %v", got, len(got), err)
		}
	}
	write(strings.Repeat("a", (1<<20)-1) + "\ny\nz\n")
	if got, err := read(`,"start_line":2,"max_lines":1`); err != nil || !strings.Contains(got, "beyond skip limit") || !strings.HasSuffix(got, "\ny\n") || strings.Contains(got, "next") {
		t.Fatalf("last page: %.80q, %v", got, err)
	}
	if _, err := read(`,"start_line":3`); err == nil || !strings.Contains(err.Error(), "skip limit") {
		t.Fatalf("over skip limit: %v", err)
	}
}

func TestReadFileRejectsPathOutsideWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sample"), []byte("outside\nsecond line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
	for _, args := range []string{
		`{"path":"../sample"}`,
		`{"path":"../sample","start_line":2,"max_lines":1}`,
	} {
		got, err := r.Execute(t.Context(), "read_file", json.RawMessage(args))
		if err == nil || !strings.Contains(err.Error(), "escapes working directory") || got != "" {
			t.Errorf("%s: want traversal rejection and no content, got %q, %v", args, got, err)
		}
	}
}

func TestFilePageBoundaries(t *testing.T) {
	const limit = 256
	for _, s := range []string{
		strings.Repeat("a", limit), strings.Repeat("a", limit-2) + "\nb", strings.Repeat("\n", limit),
	} {
		got, err := readFilePage(t.Context(), strings.NewReader(s), readFileArgs{}, limit)
		if err != nil || got != s {
			t.Errorf("complete %d-byte file changed: %.62q, %v", len(s), got, err)
		}
	}
	for _, skipped := range []int{maxFileSkipBytes - 2, maxFileSkipBytes - 1} {
		data := strings.Repeat("a", skipped-1) + "\n\xff\ny\n"
		start, count := 2, 1
		got, err := readFilePage(t.Context(), strings.NewReader(data), readFileArgs{StartLine: &start, MaxLines: &count}, limit)
		if err != nil || strings.Contains(got, "next start_line=3") != (skipped+2 == maxFileSkipBytes) || !strings.HasSuffix(got, "\n�\n") {
			t.Errorf("offset %d: %q, %v", skipped, got, err)
		}
	}
}

type cancelFileReader struct {
	cancel context.CancelFunc
	reads  int
}

func (r *cancelFileReader) Read(buf []byte) (int, error) {
	r.reads++
	r.cancel()
	return copy(buf, "a\n"), nil
}

func TestFileReadCancellation(t *testing.T) {
	for _, start := range []int{1, 5} {
		ctx, cancel := context.WithCancel(t.Context())
		src := &cancelFileReader{cancel: cancel}
		_, err := readFilePage(ctx, src, readFileArgs{StartLine: &start}, 256)
		cancel()
		if !errors.Is(err, context.Canceled) || src.reads != 1 {
			t.Errorf("start=%d reads=%d, err=%v", start, src.reads, err)
		}
	}
}

func TestFileReadShares(t *testing.T) {
	a := newRoundAgent(t, 32768, AutonomyDefault, &budgetBackend{}, io.Discard)
	if !a.learnWindow(a.backendGeneration(), 16384) || !a.learnFactor(a.backendGeneration(), 1.5) {
		t.Fatal("could not set learned budget")
	}
	calls := []chat.ToolCall{toolCall("a", "read_file", `{"path":"sample"}`), toolCall("b", "read_file", `{"path":"sample"}`)}
	a.conv.Append(chat.Message{Role: chat.RoleUser, Content: "read"})
	a.conv.Append(chat.Message{Role: chat.RoleAssistant, ToolCalls: calls})
	tc := []string{strings.Repeat("t", 400)}
	ctx := a.withFileReadBudget(t.Context(), calls, "read", tc)
	used := estimateWith(a.buildRequest("read", tc), 1.5)
	want := int(float64(14336-used) / 1.5)
	if got := ctx.Value(fileReadBudgetKey{}); got != want || want < 128 {
		t.Fatalf("learned share = %v, want %d", got, want)
	}
	if err := os.WriteFile("sample", []byte(strings.Repeat("a\n", 16000)), 0600); err != nil {
		t.Fatal(err)
	}
	for _, call := range calls {
		got, err := a.dispatchToolCall(ctx, call)
		if err != nil || len(got) > want || len(got) < want-65 {
			t.Fatalf("page bytes=%d, share=%d, err=%v", len(got), want, err)
		}
	}
	ctx = a.withFileReadBudget(t.Context(), calls, "read", []string{strings.Repeat("t", 50000)})
	if _, err := a.dispatchToolCall(ctx, calls[0]); err == nil || !strings.Contains(err.Error(), "fresh session") {
		t.Fatalf("no-room error = %v", err)
	}
}

// A chain of pages must reconstruct the original bytes, even across the old
// 32,000-byte boundary and with multibyte characters next to CRLFs.
func TestFilePageContinuation(t *testing.T) {
	const text = "one 世界\r\n\ntwo\n"
	data := strings.Repeat(text, 2700) + "last"
	for _, limit := range []int{minFileReadBytes, maxFileReadBytes} {
		start := 1
		var joined strings.Builder
		for joined.Len() < len(data) {
			page, err := readFilePage(t.Context(), strings.NewReader(data), readFileArgs{StartLine: &start}, limit)
			if err != nil || len(page) > limit {
				t.Fatalf("start=%d bytes=%d err=%v", start, len(page), err)
			}
			label, body, _ := strings.Cut(page, "\n")
			if body == "" || !strings.HasPrefix(data[joined.Len():], body) {
				t.Fatalf("invalid page at %d: %.80q", start, page)
			}
			joined.WriteString(body)
			start += strings.Count(body, "\n")
			if joined.Len() == len(data) {
				if !strings.HasSuffix(label, ", EOF]") {
					t.Fatalf("missing EOF: %s", label)
				}
			} else if !strings.HasSuffix(label, fmt.Sprintf("next start_line=%d]", start)) {
				t.Fatalf("wrong continuation: %s", label)
			}
		}
	}
}

func TestFileRangeFitsThroughEOF(t *testing.T) {
	// The next-line hint is longer than the EOF label. Count the final
	// label before deciding whether an otherwise complete page fits.
	for _, limit := range []int{128, 2048, 32000} {
		tail := strings.Repeat("x", limit-35) + "\ny\n"
		start := 2
		got, err := readFilePage(t.Context(), strings.NewReader("a\n"+tail), readFileArgs{StartLine: &start}, limit)
		if err != nil || got != "[read_file: lines 2-3, EOF]\n"+tail {
			t.Errorf("limit %d: got %.56q, %v", limit, got, err)
		}
	}
}

func TestReadFileLabelInSource(t *testing.T) {
	a := newRoundAgent(t, 32768, AutonomyDefault, &budgetBackend{}, io.Discard)
	const text = "[read_file: lines 1-5, next start_line=6]\nfull file\n"
	if err := os.WriteFile("sample", []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	for _, call := range []chat.ToolCall{
		toolCall("a", "read_file", `{"path":"sample"}`),
		toolCall("b", "tool_call", `{"name":"read_file","arguments":{"path":"sample"}}`),
	} {
		if call.Function.Name == "tool_call" {
			a.tools.SetEagerTools([]string{"axis_status"})
		}
		got, err := a.dispatchToolCall(t.Context(), call)
		if err != nil || got != text {
			t.Fatalf("file content changed: %q, %v", got, err)
		}
		if summary := a.completedToolSummary(call, got); summary != fmt.Sprintf("read_file: returned %d bytes", len(text)) {
			t.Errorf("misreported complete file: %s", summary)
		}
	}
}
