package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/mcpclient"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/netutil"
	"github.com/toasterbook88/axis/internal/state"
)

// Mock types mirroring the chat package's internal streaming types.
type mockChunkMessage struct {
	Role      string          `json:"role"`
	Content   string          `json:"content"`
	ToolCalls []chat.ToolCall `json:"tool_calls,omitempty"`
}

type mockStreamChunk struct {
	Message mockChunkMessage `json:"message"`
	Done    bool             `json:"done"`
	// Final-chunk token counts, matching chat.chatStreamChunk.
	PromptEvalCount int `json:"prompt_eval_count,omitempty"`
	EvalCount       int `json:"eval_count,omitempty"`
}

// --- Helpers ---

// mockOllamaChat creates a test server that returns canned responses.
// Each call to the returned function pops the next response from the queue.
func mockOllamaChat(t *testing.T, responses [][]mockStreamChunk) *httptest.Server {
	t.Helper()
	idx := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/" && r.Method == http.MethodGet:
			// Health check.
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/show" && r.Method == http.MethodPost:
			// Model availability check.
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"modelfile":"test"}`)
		case r.URL.Path == "/api/chat" && r.Method == http.MethodPost:
			if idx >= len(responses) {
				t.Fatalf("mock server: no more canned responses (call #%d)", idx)
			}
			chunks := responses[idx]
			idx++
			w.Header().Set("Content-Type", "application/x-ndjson")
			for _, chunk := range chunks {
				data, _ := json.Marshal(chunk)
				fmt.Fprintf(w, "%s\n", data)
			}
		default:
			t.Logf("mock server: unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// textResponse creates streaming chunks that return a plain text answer.
func textResponse(text string) []mockStreamChunk {
	return []mockStreamChunk{
		{Message: mockChunkMessage{Role: "assistant", Content: text}, Done: false},
		{Message: mockChunkMessage{Role: "assistant"}, Done: true},
	}
}

// toolCallResponse creates streaming chunks with a tool call.
func toolCallResponse(name string, args string) []mockStreamChunk {
	return []mockStreamChunk{
		{
			Message: mockChunkMessage{
				Role: "assistant",
				ToolCalls: []chat.ToolCall{{
					Function: chat.ToolCallFunction{
						Name:      name,
						Arguments: json.RawMessage(args),
					},
				}},
			},
			Done: false,
		},
		{Message: mockChunkMessage{Role: "assistant"}, Done: true},
	}
}

// alwaysConfirm auto-approves everything (for testing).
func alwaysConfirm() ConfirmFunc {
	return func(toolName, description string, safetyScore int) ConfirmResult {
		return ConfirmYes
	}
}

// neverConfirm declines everything (for testing).
func neverConfirm() ConfirmFunc {
	return func(toolName, description string, safetyScore int) ConfirmResult {
		return ConfirmNo
	}
}

// capturingConfirm stores the description it was asked to confirm.
func capturingConfirm(result *string) ConfirmFunc {
	return func(toolName, description string, safetyScore int) ConfirmResult {
		if result != nil {
			*result = description
		}
		return ConfirmYes
	}
}

// --- Tool Registry Tests ---

func TestToolRegistryHasAllDefaultTools(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	expected := []string{
		"axis_status", "axis_facts", "axis_models", "axis_place", "axis_summary",
		"axis_reservations", "read_file", "write_file", "edit_file",
		"multi_edit", "list_directory", "grep_search", "symbol_search",
		"run_shell", "git_status", "git_diff", "git_log", "axis_run_task",
		"spawn_subagent", "run_on_node", "remote_read_file", "remote_grep", "remote_list",
		"fleet_exec", "remote_write_file", "remote_tail_logs",
		"todo", "undo_last", "review_changes", "web_fetch", "web_search",
		"consult_model",
		"run_background", "check_task", "list_background_tasks",
		"branch_session", "rollback_session",
	}
	for _, name := range expected {
		if !r.HasTool(name) {
			t.Errorf("expected tool %q to be registered", name)
		}
	}
	if len(r.Defs()) == len(expected) {
		t.Errorf("observe mode advertised every registered tool")
	}
}

func TestToolRegistryUnknownTool(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "nonexistent_tool", nil)
	if err == nil {
		t.Fatal("expected error for unknown tool")
	}
	if !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("error should mention 'unknown tool', got: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "axis_status") {
		t.Errorf("error should list available tools, got: %s", err.Error())
	}
}

func TestToolStatusNilSnapshot(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "axis_status", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "No cluster snapshot available") {
		t.Errorf("expected 'No cluster snapshot available', got: %s", result)
	}
}

func TestToolStatusWithSnapshot(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Status: "healthy",
		Nodes:  []models.NodeFacts{{Name: "test-node"}},
	}
	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "axis_status", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "test-node") {
		t.Errorf("expected snapshot JSON with 'test-node', got: %s", result)
	}
}

func TestToolPlaceMissingArgs(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "axis_place", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("expected error for missing description")
	}
	if !strings.Contains(err.Error(), "non-empty") {
		t.Errorf("expected 'non-empty' error, got: %s", err.Error())
	}
}

func TestToolPlaceMalformedJSON(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "axis_place", json.RawMessage(`not json`))
	if err == nil {
		t.Fatal("expected error for malformed JSON")
	}
	if !strings.Contains(err.Error(), "invalid arguments") {
		t.Errorf("expected 'invalid arguments' error, got: %s", err.Error())
	}
}

func TestToolShellBlockedByDesign(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "run_shell", json.RawMessage(`{"command":"echo hello"}`))
	if err == nil {
		t.Fatal("expected error — direct shell execution must refuse")
	}
	if !strings.Contains(err.Error(), "safety gate") {
		t.Errorf("expected 'safety gate' error, got: %s", err.Error())
	}
}

func TestToolSummary(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Status: "healthy",
		Nodes:  []models.NodeFacts{{Name: "test-node"}},
		Summary: models.ClusterSummary{
			TotalNodes:     1,
			ReachableNodes: 1,
		},
	}
	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "axis_summary", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "1 nodes (1 reachable), status: healthy") {
		t.Errorf("expected summary result, got: %s", result)
	}
}

func TestToolFactsWithNode(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:     "node-a",
				Hostname: "node-a.local",
				OS:       "linux",
				Arch:     "amd64",
				Resources: &models.Resources{
					CPUCores:   8,
					RAMTotalMB: 16384,
					RAMFreeMB:  8192,
				},
				Status: models.StatusComplete,
			},
			{
				Name:     "node-b",
				Hostname: "node-b.local",
				OS:       "darwin",
				Arch:     "arm64",
				Resources: &models.Resources{
					CPUCores:   10,
					RAMTotalMB: 32768,
					RAMFreeMB:  24576,
				},
				Status: models.StatusComplete,
			},
		},
	}
	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	r := NewToolRegistry(tc)

	// Target node-b specifically
	res, err := r.Execute(context.Background(), "axis_facts", json.RawMessage(`{"node":"node-b"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res, "node-b") || !strings.Contains(res, "darwin/arm64") {
		t.Fatalf("expected node-b facts, got: %s", res)
	}

	// Unknown node lists known nodes
	res, err = r.Execute(context.Background(), "axis_facts", json.RawMessage(`{"node":"node-unknown"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res, "not found") || !strings.Contains(res, "node-a, node-b") {
		t.Fatalf("expected not found message, got: %s", res)
	}
}

func TestToolModels(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name: "node-a",
				ResidentModels: []models.ResidentModel{
					{
						Name:       "qwen3-coder",
						Runtime:    "llama.cpp",
						Port:       8082,
						SizeVRAMMB: 8192,
					},
				},
				Ollama: &models.OllamaInfo{
					Installed: true,
					Version:   "0.5.12",
					Models:    []string{"llama3.2:latest"},
				},
			},
		},
	}
	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	r := NewToolRegistry(tc)

	res, err := r.Execute(context.Background(), "axis_models", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res, "qwen3-coder on node-a") {
		t.Fatalf("expected resident model in output, got: %s", res)
	}
	if !strings.Contains(res, "llama3.2:latest") {
		t.Fatalf("expected ollama model in output, got: %s", res)
	}
}

func TestToolPlaceWithExplicitConstraints(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name: "small-node",
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
					CPUCores:   4,
				},
				Status: models.StatusComplete,
			},
			{
				Name: "large-node",
				Resources: &models.Resources{
					RAMTotalMB: 65536,
					RAMFreeMB:  32768,
					CPUCores:   16,
				},
				Status: models.StatusComplete,
			},
		},
	}
	state := &state.ClusterState{
		Nodes: map[string]state.NodeState{},
	}
	tc := NewToolContext(&RuntimeView{Snapshot: snap, State: state}, nil)
	r := NewToolRegistry(tc)

	// Require 16GB RAM explicitly: small-node must be excluded
	res, err := r.Execute(context.Background(), "axis_place", json.RawMessage(`{"description":"data processing","min_ram_mb":16384}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(res, "large-node") {
		t.Fatalf("expected large-node to win, got: %s", res)
	}
	if !strings.Contains(res, "small-node") || !strings.Contains(res, "need 16384MB free RAM") {
		t.Fatalf("expected small-node to be excluded for RAM, got: %s", res)
	}
}

func TestToolReadFile(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test.txt")
	content := []byte("Hello, AXIS!")
	if err := os.WriteFile(tmpFile, content, 0644); err != nil {
		t.Fatalf("failed to write temp file: %v", err)
	}

	// Change to temp dir so relative paths work.
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "read_file", json.RawMessage(fmt.Sprintf(`{"path":%q}`, "test.txt")))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Hello, AXIS!") {
		t.Errorf("expected file content, got: %s", result)
	}
}

func TestToolReadFilePathValidation(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "read_file", json.RawMessage(`{"path":"../secret.txt"}`))
	if err == nil {
		t.Fatal("expected error for path traversal")
	}
	// EvalSymlinks may report lstat failure for non-existent paths outside cwd.
	if !strings.Contains(err.Error(), "escapes") && !strings.Contains(err.Error(), "cannot resolve") {
		t.Errorf("expected 'escapes' or 'cannot resolve' error, got: %s", err.Error())
	}
}

func TestToolReadFileHomeExpansionAndMarkdownFallback(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer os.Chdir(origDir)

	// Write doc.md in tmpDir
	mdPath := filepath.Join(tmpDir, "README.md")
	if err := os.WriteFile(mdPath, []byte("# Documentation"), 0644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	// 1. Markdown fallback: reading "README" without extension should find "README.md"
	res, err := r.Execute(context.Background(), "read_file", json.RawMessage(`{"path":"README"}`))
	if err != nil {
		t.Fatalf("expected markdown fallback to resolve README.md, got err: %v", err)
	}
	if !strings.Contains(res, "# Documentation") {
		t.Fatalf("expected content from README.md, got: %s", res)
	}

	// 2. Tilde expansion unit test
	home, err := os.UserHomeDir()
	if err == nil {
		if got := expandHome("~"); got != home {
			t.Errorf("expandHome(~) = %q, want %q", got, home)
		}
		if got := expandHome("~/sub/dir"); got != filepath.Join(home, "sub/dir") {
			t.Errorf("expandHome(~/sub/dir) = %q, want %q", got, filepath.Join(home, "sub/dir"))
		}
	}
}

func TestToolPlaceReturnsRunnerUps(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:     "node-a",
				Hostname: "node-a",
				Status:   models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 32000,
					RAMFreeMB:  24000,
					CPUCores:   8,
				},
			},
			{
				Name:     "node-b",
				Hostname: "node-b",
				Status:   models.StatusComplete,
				Resources: &models.Resources{
					RAMTotalMB: 64000,
					RAMFreeMB:  48000,
					CPUCores:   16,
				},
			},
		},
		Summary: models.ClusterSummary{
			TotalNodes:     2,
			ReachableNodes: 2,
		},
		Status: models.SnapshotHealthy,
	}

	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	r := NewToolRegistry(tc)

	res, err := r.Execute(context.Background(), "axis_place", json.RawMessage(`{"description":"run heavy inference"}`))
	if err != nil {
		t.Fatalf("unexpected axis_place error: %v", err)
	}
	if !strings.Contains(res, "Placement:") {
		t.Fatalf("expected Placement in result, got: %s", res)
	}
	if !strings.Contains(res, "Runner-up candidates:") {
		t.Fatalf("expected Runner-up candidates in result, got: %s", res)
	}
}

func TestToolListDirectory(t *testing.T) {
	tmpDir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		path := filepath.Join(tmpDir, name)
		if err := os.WriteFile(path, []byte("test"), 0644); err != nil {
			t.Fatalf("failed to write temp file: %v", err)
		}
	}

	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":"."}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "a.txt") || !strings.Contains(result, "b.txt") {
		t.Errorf("expected directory listing with files, got: %s", result)
	}
}

func TestToolListDirectoryPathValidation(t *testing.T) {
	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	_, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":"/etc/shadow"}`))
	if err == nil {
		t.Fatal("expected error for absolute path")
	}
	if !strings.Contains(err.Error(), "escapes") {
		t.Errorf("expected 'escapes' error, got: %s", err.Error())
	}
}

func TestToolWriteFile(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	result, err := r.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"subdir/new.txt","content":"file content"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Successfully wrote") {
		t.Errorf("expected success message, got: %s", result)
	}

	data, err := os.ReadFile(filepath.Join(tmpDir, "subdir/new.txt"))
	if err != nil {
		t.Fatalf("failed to read back file: %v", err)
	}
	if string(data) != "file content" {
		t.Errorf("expected 'file content', got: %q", string(data))
	}
}

func TestToolEditFile(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	path := filepath.Join(tmpDir, "edit.txt")
	if err := os.WriteFile(path, []byte("hello world\nhello again"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	result, err := r.Execute(context.Background(), "edit_file", json.RawMessage(`{
		"path": "edit.txt",
		"target_content": "world",
		"replacement_content": "axis"
	}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "Successfully replaced") {
		t.Errorf("expected success message, got: %s", result)
	}

	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "hello axis") {
		t.Errorf("expected 'hello axis', got: %q", string(data))
	}

	_, err = r.Execute(context.Background(), "edit_file", json.RawMessage(`{
		"path": "edit.txt",
		"target_content": "hello",
		"replacement_content": "hi"
	}`))
	if err == nil {
		t.Fatal("expected error for non-unique replacement")
	}
}

func TestToolGrepSearch(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	if err := os.WriteFile(filepath.Join(tmpDir, "file1.txt"), []byte("the quick brown fox"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "file2.txt"), []byte("jumps over the lazy dog"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	result, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"fox"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "file1.txt:1: the quick brown fox") {
		t.Errorf("expected matching line in grep result, got: %s", result)
	}

	result, err = r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"lazy"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result, "file2.txt:1: jumps over the lazy dog") {
		t.Errorf("expected matching line in grep result, got: %s", result)
	}
}

func TestToolGrepSearchLimitsMatches(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	// Create enough files to exceed the 50 match limit with a single line each.
	for i := 0; i < 55; i++ {
		name := filepath.Join(tmpDir, fmt.Sprintf("file%03d.txt", i))
		if err := os.WriteFile(name, []byte("match token\n"), 0644); err != nil {
			t.Fatalf("failed to write test file: %v", err)
		}
	}

	result, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"token"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(result), "\n")
	if len(lines) != 50 {
		t.Errorf("expected 50 matches, got %d", len(lines))
	}
}

func TestToolGrepSearchRegexAndFiltering(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	if err := os.WriteFile(filepath.Join(tmpDir, "app.go"), []byte("func StartServer() error {\n\treturn nil\n}"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "app.py"), []byte("def start_server():\n    return None"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	// 1. Regex search
	res, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"func\\s+[A-Z]\\w+","regex":true}`))
	if err != nil {
		t.Fatalf("regex search failed: %v", err)
	}
	if !strings.Contains(res, "app.go:1: func StartServer() error {") {
		t.Errorf("expected regex match in app.go, got: %s", res)
	}
	if strings.Contains(res, "app.py") {
		t.Errorf("regex should not have matched in app.py, got: %s", res)
	}

	// 2. Include glob filtering
	res, err = r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"server","include":"*.py"}`))
	if err != nil {
		t.Fatalf("include filter search failed: %v", err)
	}
	if !strings.Contains(res, "app.py:1: def start_server():") {
		t.Errorf("expected match in app.py, got: %s", res)
	}
	if strings.Contains(res, "app.go") {
		t.Errorf("include filter should have excluded app.go, got: %s", res)
	}

	// 3. Invalid regex error
	_, err = r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"[invalid(regex","regex":true}`))
	if err == nil || !strings.Contains(err.Error(), "invalid regular expression") {
		t.Errorf("expected invalid regular expression error, got: %v", err)
	}

	// 4. Custom max_matches
	res, err = r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"server","max_matches":1}`))
	if err != nil {
		t.Fatalf("max_matches search failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(res), "\n")
	if len(lines) != 1 {
		t.Errorf("expected exactly 1 match with max_matches: 1, got %d", len(lines))
	}
}

func TestToolListDirectoryDepthAndDirsOnly(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	subDir := filepath.Join(tmpDir, "pkg", "sub")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatalf("failed to create subdirs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "root.txt"), []byte("hello"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "nested.go"), []byte("package sub"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	// 1. DirsOnly
	res, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","dirs_only":true}`))
	if err != nil {
		t.Fatalf("dirs_only failed: %v", err)
	}
	if !strings.Contains(res, "pkg/") {
		t.Errorf("expected pkg/ in dirs_only output: %s", res)
	}
	if strings.Contains(res, "root.txt") {
		t.Errorf("dirs_only should not contain root.txt: %s", res)
	}

	// 2. Tree with Depth: 3
	res, err = r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","depth":3}`))
	if err != nil {
		t.Fatalf("depth: 3 failed: %v", err)
	}
	if !strings.Contains(res, "nested.go") || !strings.Contains(res, "pkg/") {
		t.Errorf("expected nested tree in depth output, got: %s", res)
	}
}

func TestToolListDirectoryTreeEdgeCases(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	if err := os.MkdirAll(filepath.Join(tmpDir, ".git", "objects"), 0755); err != nil {
		t.Fatalf("failed to create dot dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "file.txt"), []byte("x"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	// A file path is an error in tree mode, as in flat mode.
	if _, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":"file.txt","depth":2}`)); err == nil {
		t.Errorf("expected error listing a file in tree mode")
	}

	// Dot-entries are listed like the flat listing, but not descended into.
	res, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","depth":3}`))
	if err != nil {
		t.Fatalf("tree listing failed: %v", err)
	}
	if !strings.Contains(res, ".git/") {
		t.Errorf("expected .git/ in tree output: %s", res)
	}
	if strings.Contains(res, "objects/") {
		t.Errorf("tree should not descend into dot directories: %s", res)
	}

	// path is optional and defaults to ".".
	res, err = r.Execute(context.Background(), "list_directory", json.RawMessage(`{"depth":2}`))
	if err != nil || !strings.Contains(res, "file.txt") {
		t.Errorf("expected default path listing, got %q, err %v", res, err)
	}
}

func TestToolListDirectoryTreeTruncationMarker(t *testing.T) {
	for _, tc := range []struct {
		files     int
		truncated bool
	}{
		{files: 150, truncated: false},
		{files: 151, truncated: true},
	} {
		t.Run(fmt.Sprintf("%d_entries", tc.files), func(t *testing.T) {
			tmpDir := t.TempDir()
			origDir, _ := os.Getwd()
			os.Chdir(tmpDir)
			defer os.Chdir(origDir)

			for i := 0; i < tc.files; i++ {
				if err := os.WriteFile(filepath.Join(tmpDir, fmt.Sprintf("f%03d.txt", i)), nil, 0644); err != nil {
					t.Fatalf("failed to write test file: %v", err)
				}
			}

			r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
			res, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","depth":2}`))
			if err != nil {
				t.Fatalf("tree listing failed: %v", err)
			}
			if got := strings.Contains(res, "truncated at"); got != tc.truncated {
				t.Errorf("truncation marker = %v, want %v:\n%s", got, tc.truncated, res)
			}
		})
	}
}

func TestToolListDirectoryTreeMarksUnreadableSubdir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode-000 directories")
	}
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	locked := filepath.Join(tmpDir, "locked")
	if err := os.Mkdir(locked, 0755); err != nil {
		t.Fatalf("failed to create dir: %v", err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatalf("chmod failed: %v", err)
	}
	defer os.Chmod(locked, 0755)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)
	res, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","depth":2}`))
	if err != nil {
		t.Fatalf("tree listing failed: %v", err)
	}
	if !strings.Contains(res, "locked/\n    [unreadable]") {
		t.Errorf("expected unreadable marker under locked/: %s", res)
	}
}

func TestToolGrepSearchIncludeRelativePath(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)

	if err := os.MkdirAll(filepath.Join(tmpDir, "cmd"), 0755); err != nil {
		t.Fatalf("failed to create dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "cmd", "main.go"), []byte("needle"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "lib.go"), []byte("needle"), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	res, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"needle","include":"cmd/*.go"}`))
	if err != nil {
		t.Fatalf("include path search failed: %v", err)
	}
	if !strings.Contains(res, "main.go") || strings.Contains(res, "lib.go") {
		t.Errorf("expected only cmd/main.go, got: %s", res)
	}

	_, err = r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"needle","include":"[bad"}`))
	if err == nil || !strings.Contains(err.Error(), "invalid include pattern") {
		t.Errorf("expected invalid include pattern error, got: %v", err)
	}
}

func TestToolRecursiveReadToolsConfineSymlinksAndHiddenEntries(t *testing.T) {
	workspace := t.TempDir()
	external := t.TempDir()
	if err := os.WriteFile(filepath.Join(external, "secret.txt"), []byte("confined-token"), 0644); err != nil {
		t.Fatalf("write external secret: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "visible.txt"), []byte("confined-token"), 0644); err != nil {
		t.Fatalf("write visible file: %v", err)
	}
	if err := os.Mkdir(filepath.Join(workspace, ".hidden"), 0755); err != nil {
		t.Fatalf("create hidden dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".hidden", "hidden.txt"), []byte("confined-token"), 0644); err != nil {
		t.Fatalf("write hidden file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workspace, ".hidden-file"), []byte("confined-token"), 0644); err != nil {
		t.Fatalf("write hidden root file: %v", err)
	}
	if err := os.Symlink(external, filepath.Join(workspace, "external-dir")); err != nil {
		t.Fatalf("symlink external dir: %v", err)
	}
	if err := os.Symlink(filepath.Join(external, "secret.txt"), filepath.Join(workspace, "external.txt")); err != nil {
		t.Fatalf("symlink external file: %v", err)
	}

	origDir, _ := os.Getwd()
	if err := os.Chdir(workspace); err != nil {
		t.Fatalf("chdir workspace: %v", err)
	}
	defer os.Chdir(origDir)
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))

	listing, err := r.Execute(context.Background(), "list_directory", json.RawMessage(`{"path":".","depth":3}`))
	if err != nil {
		t.Fatalf("tree listing: %v", err)
	}
	for _, want := range []string{".hidden/", "external-dir", "external.txt", "visible.txt"} {
		if !strings.Contains(listing, want) {
			t.Errorf("tree listing missing %q: %s", want, listing)
		}
	}
	if strings.Contains(listing, "hidden.txt") || strings.Contains(listing, "secret.txt") {
		t.Errorf("tree listing descended into hidden directory or symlink: %s", listing)
	}

	result, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"confined-token"}`))
	if err != nil {
		t.Fatalf("grep search: %v", err)
	}
	if !strings.Contains(result, "visible.txt") {
		t.Fatalf("grep omitted visible match: %s", result)
	}
	for _, forbidden := range []string{"external.txt", "hidden.txt", ".hidden-file", "secret.txt"} {
		if strings.Contains(result, forbidden) {
			t.Errorf("grep escaped confinement through %q: %s", forbidden, result)
		}
	}

	if _, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"confined-token","path":"external-dir"}`)); err == nil || !strings.Contains(err.Error(), "escapes working directory") {
		t.Fatalf("root symlink escape was not rejected: %v", err)
	}
}

func TestToolGrepSearchCapsRequestedMatches(t *testing.T) {
	tmpDir := t.TempDir()
	for i := 0; i < 205; i++ {
		name := filepath.Join(tmpDir, fmt.Sprintf("match-%03d.txt", i))
		if err := os.WriteFile(name, []byte("cap-token\n"), 0644); err != nil {
			t.Fatalf("write match file: %v", err)
		}
	}

	origDir, _ := os.Getwd()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer os.Chdir(origDir)
	r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
	result, err := r.Execute(context.Background(), "grep_search", json.RawMessage(`{"query":"cap-token","max_matches":1000}`))
	if err != nil {
		t.Fatalf("grep search: %v", err)
	}
	if got := len(strings.Split(strings.TrimSpace(result), "\n")); got != 200 {
		t.Fatalf("match count = %d, want hard cap 200", got)
	}
}

func TestToolWriteFileConfirmationUsesNewFilePreview(t *testing.T) {
	tmpDir := t.TempDir()
	origDir, _ := os.Getwd()
	os.Chdir(tmpDir)
	defer os.Chdir(origDir)

	var description string
	confirm := capturingConfirm(&description)
	agent := New(Config{
		Endpoint:    "http://unused.example.com",
		Model:       "unused",
		Confirm:     confirm,
		ToolContext: &ToolContext{},
	})
	agent.tools.SetScope(ScopeEdit)

	_, err := agent.dispatchToolCall(context.Background(), chat.ToolCall{
		Function: chat.ToolCallFunction{
			Name:      "write_file",
			Arguments: json.RawMessage(`{"path":"new-dir/new.txt","content":"line1\nline2\nline3"}`),
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(description, "Create new file") && !strings.Contains(description, "new-dir/new.txt") {
		t.Errorf("expected new-file preview description, got: %s", description)
	}
}

// --- Confirmation Tests ---

func TestDefaultConfirmYes(t *testing.T) {
	r := strings.NewReader("y\n")
	var w bytes.Buffer
	confirm := DefaultConfirm(r, &w)

	result := confirm("run_shell", "echo hello", 0)
	if result != ConfirmYes {
		t.Errorf("expected ConfirmYes, got %d", result)
	}
}

func TestDefaultConfirmNo(t *testing.T) {
	r := strings.NewReader("n\n")
	var w bytes.Buffer
	confirm := DefaultConfirm(r, &w)

	result := confirm("run_shell", "echo hello", 0)
	if result != ConfirmNo {
		t.Errorf("expected ConfirmNo, got %d", result)
	}
}

func TestDefaultConfirmAlways(t *testing.T) {
	r := strings.NewReader("a\n")
	var w bytes.Buffer
	confirm := DefaultConfirm(r, &w)

	result := confirm("run_shell", "echo hello", 0)
	if result != ConfirmAlways {
		t.Errorf("expected ConfirmAlways, got %d", result)
	}
}

func TestDefaultConfirmNever(t *testing.T) {
	r := strings.NewReader("v\n")
	var w bytes.Buffer
	confirm := DefaultConfirm(r, &w)

	result := confirm("run_shell", "echo hello", 0)
	if result != ConfirmNever {
		t.Errorf("expected ConfirmNever, got %d", result)
	}
}

func TestDefaultConfirmHighRiskPrefix(t *testing.T) {
	r := strings.NewReader("n\n")
	var w bytes.Buffer
	confirm := DefaultConfirm(r, &w)

	confirm("run_shell", "rm -rf /tmp/stuff", 75)
	if !strings.Contains(w.String(), "[HIGH RISK]") {
		t.Errorf("expected [HIGH RISK] prefix for score >= 70, got: %s", w.String())
	}
}

func TestAutoApproveReadOnlyTools(t *testing.T) {
	called := false
	fallback := func(toolName, description string, safetyScore int) ConfirmResult {
		called = true
		return ConfirmNo
	}

	confirm := AutoApproveConfirm(70, fallback)

	for _, tool := range []string{"axis_status", "axis_facts", "axis_place"} {
		result := confirm(tool, "test", 0)
		if result != ConfirmYes {
			t.Errorf("read-only tool %q should auto-approve", tool)
		}
	}
	if called {
		t.Error("fallback should not be called for read-only tools")
	}
}

func TestAutoApproveLowRiskShell(t *testing.T) {
	confirm := AutoApproveConfirm(70, neverConfirm())

	result := confirm("run_shell", "echo hello", 10)
	if result != ConfirmYes {
		t.Error("low-risk shell (score 10 < threshold 70) should auto-approve")
	}
}

func TestAutoApproveHighRiskShellDelegatesToFallback(t *testing.T) {
	confirm := AutoApproveConfirm(70, neverConfirm())

	result := confirm("run_shell", "rm important_file", 75)
	if result != ConfirmNo {
		t.Error("high-risk shell (score 75 >= threshold 70) should delegate to fallback")
	}
}

// --- Agent Loop Tests ---

func TestAgentSimpleTextResponse(t *testing.T) {
	server := mockOllamaChat(t, [][]mockStreamChunk{
		textResponse("Hello, operator!"),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint: server.URL,
		Model:    "test-model",
		Output:   &out,
		Confirm:  alwaysConfirm(),
	})

	err := agent.Run(context.Background(), "hello")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "Hello, operator!") {
		t.Errorf("expected 'Hello, operator!' in output, got: %s", out.String())
	}
}

func TestAgentToolCallThenTextResponse(t *testing.T) {
	server := mockOllamaChat(t, [][]mockStreamChunk{
		// Turn 1: model requests axis_status.
		toolCallResponse("axis_status", `{}`),
		// Turn 2: model produces text after seeing tool result.
		textResponse("The cluster has 1 node."),
	})
	defer server.Close()

	snap := &models.ClusterSnapshot{
		Status: "healthy",
		Nodes:  []models.NodeFacts{{Name: "test-node"}},
	}

	tc := NewToolContext(&RuntimeView{Snapshot: snap}, nil)
	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: tc,
	})

	err := agent.Run(context.Background(), "how many nodes?")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "axis_status") {
		t.Errorf("expected tool trace for axis_status, got: %s", output)
	}
	if !strings.Contains(output, "The cluster has 1 node") {
		t.Errorf("expected final text response, got: %s", output)
	}
}

func TestAgentMaxTurnsStop(t *testing.T) {
	// Model keeps requesting tools forever — agent should stop at maxTurns.
	responses := make([][]mockStreamChunk, 5)
	for i := range responses {
		responses[i] = toolCallResponse("axis_status", `{}`)
	}

	server := mockOllamaChat(t, responses)
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		MaxTurns:    3,
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "keep going")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "maximum turns") {
		t.Errorf("expected max turns warning, got: %s", out.String())
	}
}

// --- Adversarial Tests ---

func TestAgentHallucinatedToolName(t *testing.T) {
	server := mockOllamaChat(t, [][]mockStreamChunk{
		// Turn 1: model hallucinates a nonexistent tool.
		toolCallResponse("imaginary_tool", `{"param":"value"}`),
		// Turn 2: after error feedback, model gives text.
		textResponse("Sorry, let me just tell you directly."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "do something weird")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "unknown tool") {
		t.Errorf("expected 'unknown tool' error feedback, got: %s", output)
	}
	if !strings.Contains(output, "imaginary_tool") {
		t.Errorf("expected hallucinated tool name in error, got: %s", output)
	}
	// Agent should recover and produce final text.
	if !strings.Contains(output, "Sorry") {
		t.Errorf("expected recovery text response, got: %s", output)
	}
}

func TestAgentMalformedJSONArgs(t *testing.T) {
	// Model sends valid JSON that can't unmarshal into the tool's struct.
	server := mockOllamaChat(t, [][]mockStreamChunk{
		toolCallResponse("axis_place", `"just a string not an object"`),
		textResponse("Let me try a different approach."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "place something")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "invalid arguments") {
		t.Errorf("expected 'invalid arguments' error, got: %s", output)
	}
	// Should recover.
	if !strings.Contains(output, "different approach") {
		t.Errorf("expected recovery text, got: %s", output)
	}
}

func TestAgentWrongArgTypes(t *testing.T) {
	// axis_place expects {"description": "string"}, model sends {"description": 42}.
	server := mockOllamaChat(t, [][]mockStreamChunk{
		toolCallResponse("axis_place", `{"description": 42}`),
		textResponse("I see, let me fix that."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "place a task")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	// json.Unmarshal into string from int produces an error.
	if !strings.Contains(output, "invalid arguments") || !strings.Contains(output, "⚠") {
		t.Errorf("expected error feedback for wrong arg type, got: %s", output)
	}
}

func TestAgentEmptyToolCalls(t *testing.T) {
	// Model sends a tool_call with empty function name.
	server := mockOllamaChat(t, [][]mockStreamChunk{
		toolCallResponse("", `{}`),
		textResponse("Never mind."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "test empty")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "unknown tool") {
		t.Errorf("expected 'unknown tool' error for empty name, got: %s", output)
	}
}

func TestAgentShellDeclinedByOperator(t *testing.T) {
	// run_shell is PR2-hidden: the model-facing dispatch rejects it before
	// confirm; decline behavior is exercised directly on dispatchShell.
	agent := New(Config{
		Confirm:     neverConfirm(),
		ToolContext: &ToolContext{},
	})

	_, err := agent.dispatchShell(context.Background(), json.RawMessage(`{"command":"echo hello"}`))
	if err == nil {
		t.Fatal("expected decline error")
	}
	if !strings.Contains(err.Error(), "operator declined") {
		t.Errorf("expected 'operator declined' message, got: %s", err.Error())
	}
}

func TestAgentMutatingToolDeclinedByOperator(t *testing.T) {
	server := mockOllamaChat(t, [][]mockStreamChunk{
		toolCallResponse("write_file", `{"path":"foo.txt","content":"hello"}`),
		textResponse("OK, I won't write that file."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     neverConfirm(),
		ToolContext: &ToolContext{},
	})
	agent.tools.SetScope(ScopeEdit)

	err := agent.Run(context.Background(), "write hello to foo.txt")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "declined") && !strings.Contains(output, "operator declined to execute tool") {
		t.Errorf("expected 'declined' message, got: %s", output)
	}
}

func TestAgentMCPToolRegistration(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			ID     any    `json:"id"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")

		idBytes, _ := json.Marshal(req.ID)
		switch req.Method {
		case "initialize":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2024-11-05","capabilities":{},"serverInfo":{"name":"test-server","version":"1.0"}}}`, idBytes)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"tools":[{"name":"echo","description":"echoes input","inputSchema":{"type":"object"}}]}}`, idBytes)
		case "resources/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resources":[]}}`, idBytes)
		case "prompts/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"prompts":[]}}`, idBytes)
		}
	}))
	defer s.Close()

	cfg := &config.Config{
		Nodes: []config.NodeConfig{{Name: "dummy", Hostname: "localhost", SSHUser: "root"}},
		MCPServers: map[string]config.MCPServerConfig{
			"mock": {
				Transport: "http",
				URL:       s.URL,
			},
		},
	}

	netutil.AllowInternalHost("127.0.0.1")
	defer netutil.ResetInternalAllowlist()

	mcpReg := mcpclient.NewRegistry()
	mcpReg.ConnectAll(context.Background(), cfg)
	defer mcpReg.Close()

	tc := NewToolContext(&RuntimeView{}, nil)
	r := NewToolRegistry(tc)
	r.RegisterMCPTools(mcpReg)

	if !r.HasTool("mcp_mock_echo") {
		t.Fatal("expected MCP tool 'mcp_mock_echo' to be registered")
	}
}

func TestAgentShellBlockedBySafety(t *testing.T) {
	server := mockOllamaChat(t, [][]mockStreamChunk{
		toolCallResponse("run_shell", `{"command":"rm -rf /"}`),
		textResponse("That command was blocked for safety."),
	})
	defer server.Close()

	var out bytes.Buffer
	agent := New(Config{
		Endpoint:    server.URL,
		Model:       "test-model",
		Output:      &out,
		Confirm:     neverConfirm(),
		ToolContext: &ToolContext{},
	})

	err := agent.Run(context.Background(), "delete everything")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	output := out.String()
	if !strings.Contains(output, "blocked") && !strings.Contains(output, "declined") {
		t.Errorf("expected safety block or decline message for rm -rf /, got: %s", output)
	}
}

func TestAgentShellBlockedBySafetyOverride(t *testing.T) {
	called := false
	agent := New(Config{
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
		RunShell: func(ctx context.Context, command string) (string, error) {
			called = true
			if command != "rm -rf /" {
				t.Fatalf("expected command 'rm -rf /', got %q", command)
			}
			return "mock override success", nil
		},
	})

	_, err := agent.dispatchShell(context.Background(), json.RawMessage(`{"command":"rm -rf /"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Error("expected safety override shell command to execute")
	}
}

func TestAgentShellExecutesWhenApproved(t *testing.T) {
	called := false
	agent := New(Config{
		Confirm:     alwaysConfirm(),
		ToolContext: &ToolContext{},
		RunShell: func(ctx context.Context, command string) (string, error) {
			called = true
			if command != "echo agent-test-output" {
				t.Fatalf("RunShell command = %q, want echo agent-test-output", command)
			}
			return `{"ok":true,"node":"alpha","output":"agent-test-output"}`, nil
		},
	})

	out, err := agent.dispatchShell(context.Background(), json.RawMessage(`{"command":"echo agent-test-output"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("expected injected RunShell to be called")
	}
	if !strings.Contains(out, "agent-test-output") {
		t.Errorf("expected shell output in result, got: %s", out)
	}
}

func TestDispatchShellQuotesWorkingDirectory(t *testing.T) {
	home := t.TempDir()
	t.Chdir(home)
	dir := filepath.Join(home, "work;printf injected")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	var got string
	a := New(Config{
		Confirm: alwaysConfirm(),
		RunShell: func(_ context.Context, command string) (string, error) {
			got = command
			return "ok", nil
		},
	})
	args, err := json.Marshal(shellArgs{Command: "echo safe", Cwd: dir})
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	if _, err := a.dispatchShell(context.Background(), args); err != nil {
		t.Fatalf("dispatchShell: %v", err)
	}

	want := fmt.Sprintf("cd %s && echo safe", shellQuote(dir))
	if got != want {
		t.Fatalf("RunShell command = %q, want %q", got, want)
	}
}

func TestDispatchRunOnNodeRequiresRunner(t *testing.T) {
	a := New(Config{
		Confirm: alwaysConfirm(),
		Output:  &bytes.Buffer{},
	})
	args := json.RawMessage(mustJSON(t, map[string]any{"node": "lab-5", "command": "uname"}))
	_, err := a.dispatchRunOnNode(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected not-configured error, got %v", err)
	}
}

func TestDispatchRunOnNodeUsesGuardedRunner(t *testing.T) {
	var sawNode, sawCmd string
	a := New(Config{
		Confirm: alwaysConfirm(),
		Output:  &bytes.Buffer{},
		RunOnNode: func(_ context.Context, node, command string) (string, error) {
			sawNode, sawCmd = node, command
			return `{"ok":true,"node":"lab-5","output":"Linux"}`, nil
		},
	})
	args := json.RawMessage(mustJSON(t, map[string]any{"node": "lab-5", "command": "uname -a"}))
	out, err := a.dispatchRunOnNode(context.Background(), args)
	if err != nil {
		t.Fatalf("dispatchRunOnNode: %v", err)
	}
	if sawNode != "lab-5" || sawCmd != "uname -a" {
		t.Fatalf("runner saw node=%q cmd=%q", sawNode, sawCmd)
	}
	if !strings.Contains(out, "Linux") {
		t.Fatalf("out = %q", out)
	}

	// Registry direct execute hard-denies the never set.
	_, err = a.tools.Execute(context.Background(), "run_on_node", args)
	if err == nil || !strings.Contains(err.Error(), "not available in this mode") {
		t.Fatalf("expected registry hard-deny, got %v", err)
	}
}

func TestDispatchRunOnNodeViaToolCallPath(t *testing.T) {
	var called bool
	a := New(Config{
		Confirm: alwaysConfirm(),
		Output:  &bytes.Buffer{},
		RunOnNode: func(_ context.Context, node, command string) (string, error) {
			called = true
			if node != "foundry" || command != "echo hi" {
				t.Fatalf("unexpected %s %s", node, command)
			}
			return `{"ok":true}`, nil
		},
	})
	args := json.RawMessage(mustJSON(t, map[string]any{"node": "foundry", "command": "echo hi"}))
	_, err := a.dispatchToolCall(context.Background(), chat.ToolCall{
		Function: chat.ToolCallFunction{Name: "run_on_node", Arguments: args},
	})
	if err == nil || called {
		t.Fatalf("hidden run_on_node ran or was accepted: err=%v called=%v", err, called)
	}
}

func TestAgentNeverBlocksAllFutureShell(t *testing.T) {
	// Operator selects "never" → session-wide block for all future shell.
	// Exercised directly on dispatchShell; the loop rejects run_shell in v1.
	agent := New(Config{
		Confirm: func(toolName, description string, safetyScore int) ConfirmResult {
			return ConfirmNever
		},
		ToolContext: &ToolContext{},
	})

	_, err := agent.dispatchShell(context.Background(), json.RawMessage(`{"command":"echo first"}`))
	if err == nil || !strings.Contains(err.Error(), "blocked all shell commands") {
		t.Fatalf("expected session block on ConfirmNever, got: %v", err)
	}

	_, err = agent.dispatchShell(context.Background(), json.RawMessage(`{"command":"echo second"}`))
	if err == nil || !strings.Contains(err.Error(), "blocked all shell commands") {
		t.Fatalf("expected persistent session block, got: %v", err)
	}
}

func TestExecuteShellCaptures(t *testing.T) {
	out, err := ExecuteShell(context.Background(), "echo hello-world")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "hello-world") {
		t.Errorf("expected 'hello-world' in output, got: %s", out)
	}
}

func TestExecuteShellCapturesStderr(t *testing.T) {
	out, err := ExecuteShell(context.Background(), "echo err-msg >&2")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "[stderr]") || !strings.Contains(out, "err-msg") {
		t.Errorf("expected stderr capture, got: %s", out)
	}
}

func TestExecuteShellExitError(t *testing.T) {
	out, err := ExecuteShell(context.Background(), "exit 1")
	if err != nil {
		t.Fatalf("non-timeout errors should not return Go error, got: %v", err)
	}
	if !strings.Contains(out, "[exit error]") {
		t.Errorf("expected exit error annotation, got: %s", out)
	}
}

func TestCapShellOutput(t *testing.T) {
	// Exactly at the cap: returned unchanged, no marker.
	atCap := strings.Repeat("x", MaxShellOutputRunes)
	if got := CapShellOutput(atCap); got != atCap {
		t.Errorf("output exactly at cap should pass through unchanged")
	}

	// Over the cap: head preserved, standard marker appended, bounded length.
	over := strings.Repeat("x", 3*MaxShellOutputRunes)
	got := CapShellOutput(over)
	if !strings.HasPrefix(got, strings.Repeat("x", 1000)) {
		t.Errorf("capped output should preserve the head of the input")
	}
	if !strings.Contains(got, "\n... [truncated to 16000 chars]") {
		t.Errorf("capped output should carry the standard truncation marker, got suffix: %q", got[len(got)-60:])
	}
	if n := utf8.RuneCountInString(got); n > MaxShellOutputRunes+64 {
		t.Errorf("capped output %d runes exceeds cap %d plus marker", n, MaxShellOutputRunes)
	}

	// Multibyte input truncates on rune boundaries, never mid-rune.
	multi := strings.Repeat("é", 2*MaxShellOutputRunes)
	if g := CapShellOutput(multi); !utf8.ValidString(g) {
		t.Errorf("capped multibyte output must remain valid UTF-8")
	}
}

// --- isReadOnlyTool Tests ---

func TestIsReadOnlyTool(t *testing.T) {
	readOnly := []string{
		"axis_status", "axis_facts", "axis_models", "axis_place", "axis_summary",
		"axis_reservations", "read_file", "list_directory",
	}
	for _, name := range readOnly {
		if !isReadOnlyTool(name) {
			t.Errorf("expected %q to be read-only", name)
		}
	}
	notReadOnly := []string{"run_shell", "unknown", "", "consult_model"}
	for _, name := range notReadOnly {
		if isReadOnlyTool(name) {
			t.Errorf("expected %q to NOT be read-only", name)
		}
	}
}

func TestAgentModelConcurrentAccess(t *testing.T) {
	a := New(Config{Endpoint: "http://localhost:11434", Model: "start", MaxTokens: 4096})
	done := make(chan struct{})

	// A writer like the console /model switch, and a reader like the
	// statusline footer: must be race-free under -race.
	go func() {
		defer close(done)
		for i := 0; i < 2000; i++ {
			a.SetBackend(a.Backend(), BackendLocal, 0, fmt.Sprintf("model-%d", i%7))
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
			_ = a.Model()
		}
	}
}

// usageResponse creates streaming chunks whose final chunk carries real
// token counts, like a modern Ollama daemon reports.
func usageResponse(promptTokens, evalTokens int, text string) []mockStreamChunk {
	return []mockStreamChunk{
		{Message: mockChunkMessage{Role: "assistant", Content: text}, Done: false},
		{Done: true, PromptEvalCount: promptTokens, EvalCount: evalTokens},
	}
}

func TestAgentTurn0FailureCleansUpUserPrompt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal server error", http.StatusInternalServerError)
	}))
	defer server.Close()

	agent := New(Config{
		Endpoint: server.URL,
		Model:    "test-model",
	})

	initialLen := agent.Conversation().Len()

	err := agent.Run(context.Background(), "hello")
	if err == nil {
		t.Fatal("expected error from 500 response, got nil")
	}

	if got := agent.Conversation().Len(); got != initialLen {
		t.Fatalf("conversation length after turn 0 error = %d, want initial %d (user prompt must be removed on failure)", got, initialLen)
	}
}

func TestDispatchFleetExecRequiresRunner(t *testing.T) {
	a := New(Config{
		Confirm: alwaysConfirm(),
		Output:  &bytes.Buffer{},
		ToolContext: NewToolContext(&RuntimeView{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "lab-5"}},
			},
		}, nil),
	})
	args := json.RawMessage(mustJSON(t, map[string]any{
		"nodes":   []string{"lab-5"},
		"command": "uname -a",
	}))
	_, err := a.dispatchFleetExec(context.Background(), args)
	if err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("expected not-configured error, got %v", err)
	}
}

func TestDispatchFleetExecUsesGuardedRunner(t *testing.T) {
	var mu sync.Mutex
	var sawNodes []string
	var sawCmd string
	a := New(Config{
		Confirm: alwaysConfirm(),
		Output:  &bytes.Buffer{},
		ToolContext: NewToolContext(&RuntimeView{
			Snapshot: &models.ClusterSnapshot{
				Nodes: []models.NodeFacts{{Name: "lab-5"}, {Name: "lab-6"}},
			},
		}, nil),
		RunOnNode: func(_ context.Context, node, command string) (string, error) {
			mu.Lock()
			sawNodes = append(sawNodes, node)
			sawCmd = command
			mu.Unlock()
			return `{"ok":true}`, nil
		},
	})
	args := json.RawMessage(mustJSON(t, map[string]any{
		"nodes":   []string{"lab-5", "lab-6"},
		"command": "uptime",
	}))
	out, err := a.dispatchFleetExec(context.Background(), args)
	if err != nil {
		t.Fatalf("dispatchFleetExec: %v", err)
	}
	if sawCmd != "uptime" || len(sawNodes) != 2 {
		t.Fatalf("runner saw nodes=%v cmd=%q", sawNodes, sawCmd)
	}
	if !strings.Contains(out, "lab-5") || !strings.Contains(out, "lab-6") {
		t.Fatalf("unexpected fleet output: %q", out)
	}
}
