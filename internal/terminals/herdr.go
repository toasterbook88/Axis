package terminals

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// maxHerdrResponseBytes caps a single NDJSON response read from the Herdr Unix
// socket to prevent unbounded memory growth on oversized or unterminated replies.
const maxHerdrResponseBytes = 4 * 1024 * 1024

// ErrHerdrUnavailable indicates the Herdr Unix socket is missing or refused connection.
var ErrHerdrUnavailable = errors.New("herdr socket unavailable")

// RawPane is the decoded PaneInfo record from Herdr's session.snapshot.
type RawPane struct {
	PaneID                string      `json:"pane_id"`
	TerminalID            string      `json:"terminal_id"`
	WorkspaceID           string      `json:"workspace_id"`
	TabID                 string      `json:"tab_id"`
	Agent                 *string     `json:"agent"`
	AgentStatus           string      `json:"agent_status"`
	AgentSession          *SessionRef `json:"agent_session"`
	CWD                   *string     `json:"cwd"`
	ForegroundCWD         *string     `json:"foreground_cwd"`
	TerminalTitle         *string     `json:"terminal_title"`
	TerminalTitleStripped *string     `json:"terminal_title_stripped"`
	Label                 *string     `json:"label"`
	Revision              uint64      `json:"revision"`
	Focused               bool        `json:"focused"`
}

// RawTab is the decoded TabInfo record from Herdr's session.snapshot.
type RawTab struct {
	TabID       string  `json:"tab_id"`
	WorkspaceID string  `json:"workspace_id"`
	Label       *string `json:"label"`
	Title       *string `json:"title"`
	Name        *string `json:"name"`
}

// RawSnapshot is the decoded Herdr session.snapshot result.
type RawSnapshot struct {
	Version        string
	Protocol       int
	ServerSocketID string
	Panes          []RawPane
	TabNames       map[string]string
}

// RawReadResult is the decoded Herdr pane.read result.
type RawReadResult struct {
	PaneID    string
	Source    string
	Text      string
	Truncated bool
}

// Backend abstracts the local terminal multiplexer so unit tests and future
// Axis-owned runtimes can share the same host service logic.
type Backend interface {
	Snapshot(ctx context.Context, sockPath string) (*RawSnapshot, error)
	ProcessInfo(ctx context.Context, sockPath, paneID string) ([]string, error)
	ReadVisible(ctx context.Context, sockPath, paneID string, lines int) (*RawReadResult, error)
}

// HerdrSocketClient speaks protocol-22 NDJSON directly over a Herdr Unix socket.
type HerdrSocketClient struct {
	DialTimeout time.Duration
	reqCounter  atomic.Uint64
}

// NewHerdrSocketClient returns a direct Unix-socket client for Herdr.
func NewHerdrSocketClient() *HerdrSocketClient {
	return &HerdrSocketClient{DialTimeout: DefaultSocketDialTO}
}

type herdrRequest struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Params any    `json:"params"`
}

type herdrEnvelope struct {
	ID     string          `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *herdrRPCError  `json:"error"`
}

type herdrRPCError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *herdrRPCError) Error() string {
	return fmt.Sprintf("herdr rpc %s: %s", e.Code, e.Message)
}

func isUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrHerdrUnavailable) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		if errors.Is(opErr.Err, syscall.ENOENT) || errors.Is(opErr.Err, syscall.ECONNREFUSED) || errors.Is(opErr.Err, os.ErrNotExist) {
			return true
		}
	}
	return false
}

func (c *HerdrSocketClient) call(ctx context.Context, sockPath, method string, params any) (json.RawMessage, error) {
	if strings.TrimSpace(sockPath) == "" {
		return nil, ErrHerdrUnavailable
	}
	dialTO := c.DialTimeout
	if dialTO <= 0 {
		dialTO = DefaultSocketDialTO
	}
	var d net.Dialer
	d.Timeout = dialTO
	conn, err := d.DialContext(ctx, "unix", sockPath)
	if err != nil {
		if isUnavailableErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrHerdrUnavailable, err)
		}
		return nil, fmt.Errorf("dial herdr socket: %w", err)
	}
	defer conn.Close()

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(DefaultListTimeout))
	}

	reqID := fmt.Sprintf("axis-%d", c.reqCounter.Add(1))
	payload, err := json.Marshal(herdrRequest{
		ID:     reqID,
		Method: method,
		Params: params,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal herdr request: %w", err)
	}
	payload = append(payload, '\n')
	if _, err := conn.Write(payload); err != nil {
		return nil, fmt.Errorf("write herdr request: %w", err)
	}

	// Cap a single NDJSON response to maxHerdrResponseBytes (4 MiB) while reading
	// so an oversized or unterminated socket reply cannot consume unbounded memory.
	limited := io.LimitReader(conn, maxHerdrResponseBytes+1)
	reader := bufio.NewReaderSize(limited, 64*1024)
	line, err := reader.ReadBytes('\n')
	if len(line) > maxHerdrResponseBytes {
		return nil, fmt.Errorf("herdr response exceeds %d byte limit", maxHerdrResponseBytes)
	}
	if err != nil {
		if !errors.Is(err, io.EOF) || len(line) == 0 {
			return nil, fmt.Errorf("read herdr response: %w", err)
		}
	}
	var env herdrEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return nil, fmt.Errorf("decode herdr response: %w", err)
	}
	if env.Error != nil {
		return nil, env.Error
	}
	return env.Result, nil
}

// Snapshot queries session.snapshot over the local Herdr Unix socket.
func (c *HerdrSocketClient) Snapshot(ctx context.Context, sockPath string) (*RawSnapshot, error) {
	raw, err := c.call(ctx, sockPath, "session.snapshot", struct{}{})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Type     string `json:"type"`
		Snapshot struct {
			Version  string    `json:"version"`
			Protocol int       `json:"protocol"`
			Panes    []RawPane `json:"panes"`
			Tabs     []RawTab  `json:"tabs"`
		} `json:"snapshot"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("decode session.snapshot: %w", err)
	}
	tabNames := make(map[string]string, len(wrap.Snapshot.Tabs))
	for _, t := range wrap.Snapshot.Tabs {
		name := firstNonEmptyPtr(t.Label, t.Name, t.Title)
		if name != "" {
			tabNames[t.TabID] = name
		}
	}
	return &RawSnapshot{
		Version:        wrap.Snapshot.Version,
		Protocol:       wrap.Snapshot.Protocol,
		ServerSocketID: socketFingerprint(sockPath),
		Panes:          wrap.Snapshot.Panes,
		TabNames:       tabNames,
	}, nil
}

// ProcessInfo queries pane.process_info for foreground process names.
func (c *HerdrSocketClient) ProcessInfo(ctx context.Context, sockPath, paneID string) ([]string, error) {
	raw, err := c.call(ctx, sockPath, "pane.process_info", map[string]any{
		"pane_id": paneID,
	})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Type        string `json:"type"`
		ProcessInfo struct {
			PaneID              string `json:"pane_id"`
			ForegroundProcesses []struct {
				PID  int      `json:"pid"`
				Name string   `json:"name"`
				Argv []string `json:"argv"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("decode pane.process_info: %w", err)
	}
	out := make([]string, 0, len(wrap.ProcessInfo.ForegroundProcesses))
	seen := make(map[string]bool)
	for _, proc := range wrap.ProcessInfo.ForegroundProcesses {
		name := strings.TrimSpace(proc.Name)
		if name == "" && len(proc.Argv) > 0 {
			name = filepath.Base(strings.TrimSpace(proc.Argv[0]))
		}
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// ReadVisible executes a strictly passive pane.read(source="visible") call.
func (c *HerdrSocketClient) ReadVisible(ctx context.Context, sockPath, paneID string, lines int) (*RawReadResult, error) {
	if lines <= 0 {
		lines = DefaultScreenLines
	}
	if lines > MaxScreenLines {
		lines = MaxScreenLines
	}
	raw, err := c.call(ctx, sockPath, "pane.read", map[string]any{
		"pane_id":    paneID,
		"source":     SourceVisible,
		"lines":      lines,
		"format":     "text",
		"strip_ansi": true,
	})
	if err != nil {
		return nil, err
	}
	var wrap struct {
		Type string `json:"type"`
		Read struct {
			PaneID    string `json:"pane_id"`
			Source    string `json:"source"`
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"read"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil {
		return nil, fmt.Errorf("decode pane.read: %w", err)
	}
	return &RawReadResult{
		PaneID:    wrap.Read.PaneID,
		Source:    wrap.Read.Source,
		Text:      wrap.Read.Text,
		Truncated: wrap.Read.Truncated,
	}, nil
}

func firstNonEmptyPtr(ptrs ...*string) string {
	for _, p := range ptrs {
		if p != nil {
			if s := strings.TrimSpace(*p); s != "" {
				return s
			}
		}
	}
	return ""
}
