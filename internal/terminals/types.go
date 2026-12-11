package terminals

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/config"
)

// HostStatus classifies the freshness and reachability of a host's terminal inventory.
const (
	HostStatusLive             = "live"
	HostStatusCached           = "cached"
	HostStatusUnreachable      = "unreachable"
	HostStatusHerdrUnavailable = "herdr_unavailable"
	HostStatusDisabled         = "disabled"
	HostStatusError            = "error"
)

// Domain error codes returned in structured JSON responses.
const (
	ErrCodePolicyError           = "policy_error"
	ErrCodeDisabled              = "disabled"
	ErrCodeHerdrUnavailable      = "herdr_unavailable"
	ErrCodePaneNotFound          = "pane_not_found"
	ErrCodePaneChanged           = "pane_changed"
	ErrCodeReadDenied            = "read_denied"
	ErrCodeTranscriptUnavailable = "transcript_unavailable"
	ErrCodeInvalidRequest        = "invalid_request"
	ErrCodeAxisNotFound          = "axis_not_found"
	ErrCodeRemoteExecFailed      = "remote_exec_failed"
	ErrCodeUnreachable           = "unreachable"
)

// Read source constants (v1 supports auto, transcript, and passive visible only).
const (
	SourceAuto        = "auto"
	SourceTranscript  = "transcript"
	SourceVisible     = "visible"
	SourceUnavailable = "unavailable"
)

// Transcript resolution statuses.
const (
	TranscriptResolved     = "resolved"
	TranscriptAmbiguous    = "ambiguous"
	TranscriptUnavailable  = "unavailable"
	TranscriptNotRequested = "not_requested"
)

// Operational limits.
const (
	DefaultSessionName  = "default"
	DefaultScreenLines  = 40
	MaxScreenLines      = 120
	DefaultTurnLimit    = 8
	MaxTurnLimit        = 25
	MaxSerializedBytes  = 16 * 1024       // 16 KiB final JSON cap
	MaxTranscriptScan   = 2 * 1024 * 1024 // 2 MiB tail scan from EOF
	DefaultConcurrency  = 4
	DefaultListTimeout  = 5 * time.Second
	DefaultReadTimeout  = 8 * time.Second
	DefaultSocketDialTO = 2 * time.Second
)

var (
	sessionNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
	paneIDRe      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:._-]{0,63}$`)
	terminalIDRe  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
	sessionIDRe   = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)
)

// ValidateSessionName checks that a Herdr session name is safe for paths and SSH args.
func ValidateSessionName(name string) error {
	if name == "" {
		return nil
	}
	if !sessionNameRe.MatchString(name) {
		return fmt.Errorf("invalid session name %q", name)
	}
	return nil
}

// ValidatePaneID checks that a Herdr pane ID is non-empty and shell-safe.
func ValidatePaneID(id string) error {
	if !paneIDRe.MatchString(id) {
		return fmt.Errorf("invalid pane id %q", id)
	}
	return nil
}

// ValidateTerminalID checks that an expected terminal ID is shell-safe when set.
func ValidateTerminalID(id string) error {
	if id == "" {
		return nil
	}
	if !terminalIDRe.MatchString(id) {
		return fmt.Errorf("invalid terminal id %q", id)
	}
	return nil
}

// ValidateSessionID checks that a native harness session ID is a single safe path segment.
func ValidateSessionID(id string) error {
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") {
		return fmt.Errorf("invalid session id %q", id)
	}
	if !sessionIDRe.MatchString(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	return nil
}

// ValidateReadSource checks that source is supported in v1 (auto, transcript, or visible).
func ValidateReadSource(src string) error {
	switch src {
	case "", SourceAuto, SourceTranscript, SourceVisible:
		return nil
	default:
		return fmt.Errorf("unsupported read source %q (v1 supports auto, transcript, visible)", src)
	}
}

// ComputeNodeIdentity returns a deterministic identity fingerprint for an
// enrolled NodeConfig so cached terminal state is invalidated if a node name
// is reassigned to a different host.
func ComputeNodeIdentity(n config.NodeConfig) string {
	var b strings.Builder
	b.WriteString("stable=")
	b.WriteString(strings.ToLower(strings.TrimSpace(n.StableID)))
	b.WriteString("|hosts=")
	hosts := n.DialHostnames()
	norm := make([]string, 0, len(hosts))
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h != "" {
			norm = append(norm, h)
		}
	}
	b.WriteString(strings.Join(norm, ","))
	b.WriteString(fmt.Sprintf("|port=%d|user=%s", n.EffectiveSSHPort(), strings.TrimSpace(n.SSHUser)))
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:16])
}

// SessionRef identifies a harness-native session attached to a pane.
type SessionRef struct {
	Source string `json:"source,omitempty"`
	Agent  string `json:"agent,omitempty"`
	Kind   string `json:"kind"`  // "id" or "path"
	Value  string `json:"value"` // exact session ID or file path
}

// PaneSummary holds redacted metadata for one Herdr pane (never terminal content).
type PaneSummary struct {
	Node             string      `json:"node"`
	Session          string      `json:"session"`
	PaneID           string      `json:"pane_id"`
	TerminalID       string      `json:"terminal_id"`
	WorkspaceID      string      `json:"workspace_id,omitempty"`
	TabID            string      `json:"tab_id,omitempty"`
	TabName          string      `json:"tab_name,omitempty"`
	Title            string      `json:"title,omitempty"`
	CWD              string      `json:"cwd,omitempty"`
	ForegroundCWD    string      `json:"foreground_cwd,omitempty"`
	Agent            string      `json:"agent,omitempty"`
	AgentStatus      string      `json:"agent_status"`
	LiveProcs        []string    `json:"live_procs,omitempty"`
	Revision         uint64      `json:"revision"`
	AgentSession     *SessionRef `json:"agent_session,omitempty"`
	ReadAllowed      bool        `json:"read_allowed"`
	ReadDeniedReason string      `json:"read_denied_reason,omitempty"`
	ObservedAt       time.Time   `json:"observed_at"`
}

// HostInventory is the per-host result of listing terminals.
type HostInventory struct {
	Node           string        `json:"node"`
	NodeIdentity   string        `json:"node_identity,omitempty"`
	Session        string        `json:"session"`
	ServerSocketID string        `json:"server_socket_id,omitempty"`
	HostStatus     string        `json:"host_status"`
	ObservedAt     time.Time     `json:"observed_at"`
	Stale          bool          `json:"stale"`
	ErrorCode      string        `json:"error_code,omitempty"`
	Error          string        `json:"error,omitempty"`
	Panes          []PaneSummary `json:"panes"`
}

// ListResponse aggregates per-host inventories for multi-host queries.
// Summary is filled by Service.List. Counts in Summary are the source of
// truth; callers must not re-sum Hosts.
type ListResponse struct {
	ObservedAt time.Time       `json:"observed_at"`
	Summary    ListSummary     `json:"summary"`
	Hosts      []HostInventory `json:"hosts"`
}

// PaneStatusResponse is the structured response for single-pane status checks.
type PaneStatusResponse struct {
	Node       string       `json:"node"`
	Session    string       `json:"session"`
	PaneID     string       `json:"pane_id"`
	TerminalID string       `json:"terminal_id,omitempty"`
	HostStatus string       `json:"host_status"`
	ObservedAt time.Time    `json:"observed_at"`
	Stale      bool         `json:"stale"`
	Pane       *PaneSummary `json:"pane,omitempty"`
	ErrorCode  string       `json:"error_code,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// TranscriptTurn represents a single chronological user or assistant message.
type TranscriptTurn struct {
	Timestamp    *time.Time `json:"timestamp,omitempty"`
	Role         string     `json:"role"`
	Text         string     `json:"text"`
	SourceFormat string     `json:"source_format"`
}

// PaneReadResponse is the structured, bounded, redacted response for pane content reads.
type PaneReadResponse struct {
	Node             string           `json:"node"`
	Session          string           `json:"session"`
	PaneID           string           `json:"pane_id"`
	TerminalID       string           `json:"terminal_id,omitempty"`
	Source           string           `json:"source"`
	ObservedAt       time.Time        `json:"observed_at"`
	Truncated        bool             `json:"truncated"`
	Redactions       int              `json:"redactions"`
	TranscriptStatus string           `json:"transcript_status"`
	TranscriptNote   string           `json:"transcript_note,omitempty"`
	Turns            []TranscriptTurn `json:"turns,omitempty"`
	Excerpt          string           `json:"excerpt,omitempty"`
	ErrorCode        string           `json:"error_code,omitempty"`
	Error            string           `json:"error,omitempty"`
	Untrusted        bool             `json:"untrusted"`
}

// ListOptions controls terminal discovery.
type ListOptions struct {
	Node       string
	Session    string
	CachedOnly bool
	Local      bool
}

// StatusOptions controls single-pane metadata lookup.
type StatusOptions struct {
	Node             string
	Session          string
	PaneID           string
	ExpectTerminalID string
	Local            bool
}

// ReadOptions controls single-pane content inspection.
type ReadOptions struct {
	Node             string
	Session          string
	PaneID           string
	ExpectTerminalID string
	Source           string // auto | transcript | visible
	Lines            int    // screen lines (default 40, max 120)
	Since            *time.Time
	Limit            int // transcript turns (default 8, max 25)
	Local            bool
}
