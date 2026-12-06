package terminals

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LocalService executes host-local terminal operations directly against the
// local Herdr Unix socket, enforcing default-deny opt-in, strict check order,
// post-read identity recheck (buffer-and-recheck), metadata/content redaction,
// and the final serialized byte cap.
type LocalService struct {
	Backend    Backend
	PolicyPath string
	SocketEnv  SocketEnv
	Now        func() time.Time
	NodeName   string
}

// NewLocalService creates a LocalService using the default Herdr socket client
// and ~/.axis/terminals.yaml policy path.
func NewLocalService(nodeName string) *LocalService {
	return &LocalService{
		Backend:    NewHerdrSocketClient(),
		PolicyPath: DefaultPolicyPath(),
		SocketEnv:  defaultSocketEnv(),
		Now:        func() time.Time { return time.Now().UTC() },
		NodeName:   nodeName,
	}
}

func (s *LocalService) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *LocalService) backend() Backend {
	if s.Backend != nil {
		return s.Backend
	}
	return NewHerdrSocketClient()
}

func (s *LocalService) socketEnv() SocketEnv {
	if s.SocketEnv.Getenv == nil && s.SocketEnv.HomeDir == "" {
		return defaultSocketEnv()
	}
	return s.SocketEnv
}

func (s *LocalService) nodeLabel(override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	if strings.TrimSpace(s.NodeName) != "" {
		return strings.TrimSpace(s.NodeName)
	}
	return "local"
}

// List implements host-local terminal discovery following the 6-step policy order.
func (s *LocalService) List(ctx context.Context, opts ListOptions) HostInventory {
	ts := s.now()
	node := s.nodeLabel(opts.Node)
	sess := strings.TrimSpace(opts.Session)
	if err := ValidateSessionName(opts.Session); err != nil {
		return HostInventory{
			Node:       node,
			Session:    "",
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}
	if sess == "" {
		sess = DefaultSessionName
	}

	// Step 1: Load and validate terminals.yaml (fail closed on both allow_list and allow_read).
	policy, err := LoadHostPolicy(s.PolicyPath)
	if err != nil {
		return HostInventory{
			Node:       node,
			Session:    sess,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodePolicyError,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}

	// Step 2: Enforce host-level opt-in BEFORE dialing Herdr.
	if !policy.AllowList {
		msg := "terminal listing disabled by host policy"
		if policy.Missing {
			msg = "terminal listing disabled (missing ~/.axis/terminals.yaml; set allow_list: true to opt in)"
		}
		return HostInventory{
			Node:       node,
			Session:    sess,
			HostStatus: HostStatusDisabled,
			ObservedAt: ts,
			ErrorCode:  ErrCodeDisabled,
			Error:      msg,
			Panes:      []PaneSummary{},
		}
	}

	// Step 3: Resolve socket path and query Herdr session.snapshot.
	effSess, sockPath, err := ResolveSocketPath(opts.Session, policy, s.socketEnv())
	if err != nil {
		return HostInventory{
			Node:       node,
			Session:    sess,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}

	snap, err := s.backend().Snapshot(ctx, sockPath)
	if err != nil {
		code := ErrCodeHerdrUnavailable
		status := HostStatusHerdrUnavailable
		if !isUnavailableErr(err) {
			code = ErrCodeRemoteExecFailed
			status = HostStatusError
		}
		return HostInventory{
			Node:       node,
			Session:    effSess,
			HostStatus: status,
			ObservedAt: ts,
			ErrorCode:  code,
			Error:      RedactError(err),
			Panes:      []PaneSummary{},
		}
	}

	// Step 4: Filter deny_list and build redacted PaneSummary records.
	panes := make([]PaneSummary, 0, len(snap.Panes))
	for _, raw := range snap.Panes {
		agent := firstNonEmptyPtr(raw.Agent)
		cwd := firstNonEmptyPtr(raw.CWD)
		fgCWD := firstNonEmptyPtr(raw.ForegroundCWD)
		if denied, _ := policy.MatchDenyList(raw.PaneID, agent, cwd, fgCWD); denied {
			continue
		}
		procs, procErr := s.backend().ProcessInfo(ctx, sockPath, raw.PaneID)
		if procErr != nil {
			// Per-pane degradation: never fail the whole host inventory if one pane closed mid-list.
			procs = nil
		}
		panes = append(panes, buildPaneSummary(node, effSess, raw, snap.TabNames[raw.TabID], procs, policy, ts))
	}

	return HostInventory{
		Node:           node,
		Session:        effSess,
		ServerSocketID: snap.ServerSocketID,
		HostStatus:     HostStatusLive,
		ObservedAt:     ts,
		Stale:          false,
		Panes:          panes,
	}
}

// Status implements host-local single-pane metadata lookup following the 6-step check order.
func (s *LocalService) Status(ctx context.Context, opts StatusOptions) PaneStatusResponse {
	ts := s.now()
	node := s.nodeLabel(opts.Node)
	sess := strings.TrimSpace(opts.Session)
	if err := ValidateSessionName(opts.Session); err != nil {
		return PaneStatusResponse{
			Node:       node,
			Session:    "",
			PaneID:     safeBoundedID(opts.PaneID),
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
		}
	}
	if sess == "" {
		sess = DefaultSessionName
	}
	if err := ValidatePaneID(opts.PaneID); err != nil {
		return PaneStatusResponse{
			Node:       node,
			Session:    sess,
			PaneID:     "",
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
		}
	}
	if err := ValidateTerminalID(opts.ExpectTerminalID); err != nil {
		return PaneStatusResponse{
			Node:       node,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
		}
	}

	// Step 1: Load/validate policy.
	policy, err := LoadHostPolicy(s.PolicyPath)
	if err != nil {
		return PaneStatusResponse{
			Node:       node,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodePolicyError,
			Error:      RedactError(err),
		}
	}

	// Step 2: Host-level opt-in before dialing Herdr.
	if !policy.AllowList {
		msg := "terminal listing disabled by host policy"
		if policy.Missing {
			msg = "terminal listing disabled (missing ~/.axis/terminals.yaml; set allow_list: true to opt in)"
		}
		return PaneStatusResponse{
			Node:       node,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusDisabled,
			ObservedAt: ts,
			ErrorCode:  ErrCodeDisabled,
			Error:      msg,
		}
	}

	// Step 3: Resolve socket and query snapshot.
	effSess, sockPath, err := ResolveSocketPath(opts.Session, policy, s.socketEnv())
	if err != nil {
		return PaneStatusResponse{
			Node:       node,
			Session:    sess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusError,
			ObservedAt: ts,
			ErrorCode:  ErrCodeInvalidRequest,
			Error:      RedactError(err),
		}
	}
	snap, err := s.backend().Snapshot(ctx, sockPath)
	if err != nil {
		code := ErrCodeHerdrUnavailable
		status := HostStatusHerdrUnavailable
		if !isUnavailableErr(err) {
			code = ErrCodeRemoteExecFailed
			status = HostStatusError
		}
		return PaneStatusResponse{
			Node:       node,
			Session:    effSess,
			PaneID:     opts.PaneID,
			HostStatus: status,
			ObservedAt: ts,
			ErrorCode:  code,
			Error:      RedactError(err),
		}
	}

	// Step 4: Resolve pane_id and check deny_list (returning pane_not_found with empty TerminalID).
	raw, found := findPane(snap.Panes, opts.PaneID)
	if !found {
		return PaneStatusResponse{
			Node:       node,
			Session:    effSess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusLive,
			ObservedAt: ts,
			ErrorCode:  ErrCodePaneNotFound,
			Error:      fmt.Sprintf("pane %q not found", opts.PaneID),
		}
	}
	agent := firstNonEmptyPtr(raw.Agent)
	cwd := firstNonEmptyPtr(raw.CWD)
	fgCWD := firstNonEmptyPtr(raw.ForegroundCWD)
	if denied, _ := policy.MatchDenyList(raw.PaneID, agent, cwd, fgCWD); denied {
		return PaneStatusResponse{
			Node:       node,
			Session:    effSess,
			PaneID:     opts.PaneID,
			HostStatus: HostStatusLive,
			ObservedAt: ts,
			ErrorCode:  ErrCodePaneNotFound,
			Error:      fmt.Sprintf("pane %q not found", opts.PaneID),
		}
	}

	// Step 5: Verify expected terminal_id (only after deny_list passed).
	if opts.ExpectTerminalID != "" && raw.TerminalID != opts.ExpectTerminalID {
		return PaneStatusResponse{
			Node:       node,
			Session:    effSess,
			PaneID:     opts.PaneID,
			TerminalID: raw.TerminalID,
			HostStatus: HostStatusLive,
			ObservedAt: ts,
			ErrorCode:  ErrCodePaneChanged,
			Error:      fmt.Sprintf("pane %q terminal_id changed (expected %q, got %q)", opts.PaneID, opts.ExpectTerminalID, raw.TerminalID),
		}
	}

	procs, procErr := s.backend().ProcessInfo(ctx, sockPath, raw.PaneID)
	if procErr != nil {
		procs = nil
	}
	summary := buildPaneSummary(node, effSess, raw, snap.TabNames[raw.TabID], procs, policy, ts)
	return PaneStatusResponse{
		Node:       node,
		Session:    effSess,
		PaneID:     opts.PaneID,
		TerminalID: raw.TerminalID,
		HostStatus: HostStatusLive,
		ObservedAt: ts,
		Pane:       &summary,
	}
}

// Read implements host-local pane content inspection with:
//   - strict 6-step host policy check order,
//   - passive visible-only screen source in v1,
//   - post-read buffer-and-recheck TOCTOU guard (re-verifying terminal_id and
//     deny_list after reading before releasing any buffered content),
//   - fail-closed best-effort redaction, and
//   - final JSON serialized 16 KiB cap.
func (s *LocalService) Read(ctx context.Context, opts ReadOptions) PaneReadResponse {
	ts := s.now()
	node := s.nodeLabel(opts.Node)
	sess := strings.TrimSpace(opts.Session)
	if sess == "" {
		sess = DefaultSessionName
	}
	failResp := func(effSess, paneID, tid, code, msg string) PaneReadResponse {
		cleanMsg, _ := Redact(msg)
		r := PaneReadResponse{
			Node:             node,
			Session:          effSess,
			PaneID:           paneID,
			TerminalID:       tid,
			Source:           SourceUnavailable,
			ObservedAt:       ts,
			TranscriptStatus: TranscriptNotRequested,
			ErrorCode:        code,
			Error:            cleanMsg,
			Untrusted:        true,
		}
		return finalizeBoundedReadResponse(r)
	}

	if err := ValidateSessionName(opts.Session); err != nil {
		return failResp("", safeBoundedID(opts.PaneID), "", ErrCodeInvalidRequest, "invalid session name")
	}
	if err := ValidatePaneID(opts.PaneID); err != nil {
		return failResp(sess, "", "", ErrCodeInvalidRequest, "invalid pane id")
	}
	if err := ValidateTerminalID(opts.ExpectTerminalID); err != nil {
		return failResp(sess, opts.PaneID, "", ErrCodeInvalidRequest, "invalid terminal id")
	}
	if err := ValidateReadSource(opts.Source); err != nil {
		return failResp(sess, opts.PaneID, "", ErrCodeInvalidRequest, err.Error())
	}
	src := opts.Source
	if src == "" {
		src = SourceAuto
	}

	// Step 1: Load and validate terminals.yaml.
	policy, err := LoadHostPolicy(s.PolicyPath)
	if err != nil {
		return failResp(sess, opts.PaneID, "", ErrCodePolicyError, err.Error())
	}

	// Step 2: Enforce host-level opt-in BEFORE dialing Herdr (read requires BOTH allow_list && allow_read).
	if !policy.AllowList {
		msg := "terminal read denied (allow_list is disabled by host policy)"
		if policy.Missing {
			msg = "terminal read denied (missing ~/.axis/terminals.yaml; set allow_list: true and allow_read: true to opt in)"
		}
		return failResp(sess, opts.PaneID, "", ErrCodeReadDenied, msg)
	}
	if !policy.AllowRead {
		return failResp(sess, opts.PaneID, "", ErrCodeReadDenied, "terminal read denied (allow_read not enabled in ~/.axis/terminals.yaml)")
	}

	// Step 3: Resolve socket and query Snapshot #1.
	effSess, sockPath, err := ResolveSocketPath(opts.Session, policy, s.socketEnv())
	if err != nil {
		return failResp(sess, opts.PaneID, "", ErrCodeInvalidRequest, err.Error())
	}
	snap1, err := s.backend().Snapshot(ctx, sockPath)
	if err != nil {
		code := ErrCodeHerdrUnavailable
		if !isUnavailableErr(err) {
			code = ErrCodeRemoteExecFailed
		}
		return failResp(effSess, opts.PaneID, "", code, err.Error())
	}

	// Step 4: Resolve pane_id and check deny_list (empty TerminalID on deny_list).
	raw1, found := findPane(snap1.Panes, opts.PaneID)
	if !found {
		return failResp(effSess, opts.PaneID, "", ErrCodePaneNotFound, fmt.Sprintf("pane %q not found", opts.PaneID))
	}
	agent := firstNonEmptyPtr(raw1.Agent)
	cwd := firstNonEmptyPtr(raw1.CWD)
	fgCWD := firstNonEmptyPtr(raw1.ForegroundCWD)
	if denied, _ := policy.MatchDenyList(raw1.PaneID, agent, cwd, fgCWD); denied {
		return failResp(effSess, opts.PaneID, "", ErrCodePaneNotFound, fmt.Sprintf("pane %q not found", opts.PaneID))
	}

	// Step 5: Verify expected terminal_id before reading.
	if opts.ExpectTerminalID != "" && raw1.TerminalID != opts.ExpectTerminalID {
		return failResp(effSess, opts.PaneID, raw1.TerminalID, ErrCodePaneChanged,
			fmt.Sprintf("pane %q terminal_id changed (expected %q, got %q)", opts.PaneID, opts.ExpectTerminalID, raw1.TerminalID))
	}

	// Step 6: Evaluate deny_read.
	if denied, reason := policy.MatchDenyRead(raw1.PaneID, agent, cwd, fgCWD); denied {
		return failResp(effSess, opts.PaneID, raw1.TerminalID, ErrCodeReadDenied, reason)
	}

	preTerminalID := raw1.TerminalID

	// Buffer the content read on the host (do not release until post-read recheck passes).
	buffered := PaneReadResponse{
		Node:             node,
		Session:          effSess,
		PaneID:           opts.PaneID,
		TerminalID:       preTerminalID,
		Source:           SourceUnavailable,
		ObservedAt:       ts,
		TranscriptStatus: TranscriptNotRequested,
		Untrusted:        true,
	}

	env := s.socketEnv()
	wantTranscript := src == SourceAuto || src == SourceTranscript
	if wantTranscript {
		tr := ResolveAndReadTranscript(env.HomeDir, agent, raw1.AgentSession, opts.Since, opts.Limit)
		cleanNote, _ := Redact(tr.Note)
		buffered.TranscriptStatus = tr.Status
		buffered.TranscriptNote = cleanNote
		if tr.Status == TranscriptResolved {
			buffered.Source = SourceTranscript
			buffered.Turns = tr.Turns
			buffered.Redactions += tr.Redactions
			buffered.Truncated = tr.Truncated
		} else if src == SourceTranscript {
			// Caller asked strictly for transcript without visible fallback.
			// Pane is live (TerminalID populated), so return transcript_unavailable
			// rather than pane_not_found.
			buffered.ErrorCode = ErrCodeTranscriptUnavailable
			if cleanNote != "" {
				buffered.Error = cleanNote
			} else {
				buffered.Error = "transcript unavailable"
			}
		}
	}

	needVisible := src == SourceVisible || (src == SourceAuto && buffered.Source != SourceTranscript)
	if needVisible {
		lines := opts.Lines
		if lines <= 0 {
			lines = DefaultScreenLines
		}
		if lines > MaxScreenLines {
			lines = MaxScreenLines
		}
		readRes, readErr := s.backend().ReadVisible(ctx, sockPath, opts.PaneID, lines)
		if readErr != nil {
			code := ErrCodeRemoteExecFailed
			if isUnavailableErr(readErr) {
				code = ErrCodeHerdrUnavailable
			} else if isPaneNotFoundRPC(readErr) {
				code = ErrCodePaneNotFound
			}
			return failResp(effSess, opts.PaneID, "", code, readErr.Error())
		}
		clean, n := Redact(readRes.Text)
		buffered.Source = SourceVisible
		buffered.Excerpt = clean
		buffered.Redactions += n
		buffered.Truncated = buffered.Truncated || readRes.Truncated
	}

	// Post-read TOCTOU recheck: confirm pane still exists, still has the exact same
	// terminal_id, and still passes deny_list/deny_read before releasing buffered content.
	snap2, err := s.backend().Snapshot(ctx, sockPath)
	if err != nil {
		code := ErrCodeHerdrUnavailable
		if !isUnavailableErr(err) {
			code = ErrCodeRemoteExecFailed
		}
		return failResp(effSess, opts.PaneID, "", code, fmt.Sprintf("post-read identity recheck failed: %v", err))
	}
	raw2, found2 := findPane(snap2.Panes, opts.PaneID)
	if !found2 {
		return failResp(effSess, opts.PaneID, "", ErrCodePaneNotFound, fmt.Sprintf("pane %q closed during read", opts.PaneID))
	}
	agent2 := firstNonEmptyPtr(raw2.Agent)
	cwd2 := firstNonEmptyPtr(raw2.CWD)
	fgCWD2 := firstNonEmptyPtr(raw2.ForegroundCWD)
	if denied, _ := policy.MatchDenyList(raw2.PaneID, agent2, cwd2, fgCWD2); denied {
		return failResp(effSess, opts.PaneID, "", ErrCodePaneNotFound, fmt.Sprintf("pane %q not found", opts.PaneID))
	}
	if raw2.TerminalID != preTerminalID {
		return failResp(effSess, opts.PaneID, raw2.TerminalID, ErrCodePaneChanged,
			fmt.Sprintf("pane %q changed during read (expected %q, got %q)", opts.PaneID, preTerminalID, raw2.TerminalID))
	}
	if denied, reason := policy.MatchDenyRead(raw2.PaneID, agent2, cwd2, fgCWD2); denied {
		return failResp(effSess, opts.PaneID, raw2.TerminalID, ErrCodeReadDenied, reason)
	}

	// Enforce final 16 KiB serialized JSON payload cap (accounting for JSON escaping).
	return finalizeBoundedReadResponse(buffered)
}

func safeBoundedID(id string) string {
	if err := ValidatePaneID(id); err != nil {
		return ""
	}
	return id
}

func finalizeBoundedReadResponse(resp PaneReadResponse) PaneReadResponse {
	if err := EnforceSerializedCap(&resp, MaxSerializedBytes); err == nil {
		return resp
	}
	// Last-resort guaranteed-bounded fallback if fixed metadata exceeded cap.
	fallback := PaneReadResponse{
		Node:             resp.Node,
		Session:          resp.Session,
		Source:           SourceUnavailable,
		ObservedAt:       resp.ObservedAt,
		Truncated:        true,
		TranscriptStatus: TranscriptNotRequested,
		ErrorCode:        resp.ErrorCode,
		Error:            "response exceeded serialized size cap",
		Untrusted:        true,
	}
	if fallback.ErrorCode == "" {
		fallback.ErrorCode = ErrCodeRemoteExecFailed
	}
	_ = EnforceSerializedCap(&fallback, MaxSerializedBytes)
	return fallback
}

func findPane(panes []RawPane, paneID string) (RawPane, bool) {
	for _, p := range panes {
		if p.PaneID == paneID {
			return p, true
		}
	}
	return RawPane{}, false
}

func isPaneNotFoundRPC(err error) bool {
	var rpcErr *herdrRPCError
	if errors.As(err, &rpcErr) && rpcErr.Code == "pane_not_found" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "pane_not_found")
}

func buildPaneSummary(node, sess string, raw RawPane, tabName string, liveProcs []string, policy HostPolicy, observedAt time.Time) PaneSummary {
	agent := firstNonEmptyPtr(raw.Agent)
	cwd := firstNonEmptyPtr(raw.CWD)
	fgCWD := firstNonEmptyPtr(raw.ForegroundCWD)
	title := firstNonEmptyPtr(raw.TerminalTitleStripped, raw.TerminalTitle, raw.Label)

	agentStatus := strings.TrimSpace(raw.AgentStatus)
	if agent == "" && (agentStatus == "" || agentStatus == "none") {
		agentStatus = "none"
	} else if agentStatus == "" {
		agentStatus = "unknown"
	}

	readAllowed := policy.AllowRead
	readDeniedReason := ""
	if !readAllowed {
		readDeniedReason = "allow_read not enabled"
	} else if denied, reason := policy.MatchDenyRead(raw.PaneID, agent, cwd, fgCWD); denied {
		readAllowed = false
		readDeniedReason = reason
	}

	// Outbound metadata redaction.
	cleanTitle, _ := Redact(title)
	cleanTab, _ := Redact(tabName)
	cleanCWD, _ := Redact(cwd)
	cleanFGCWD, _ := Redact(fgCWD)
	cleanDeniedReason, _ := Redact(readDeniedReason)

	// Clear AgentSession when ReadAllowed == false so non-readable panes never
	// leak native session IDs or transcript file paths; redact outbound session
	// strings when published while keeping raw.AgentSession intact for host-local reads.
	var sessRef *SessionRef
	if readAllowed && raw.AgentSession != nil {
		cp := *raw.AgentSession
		cp.Source, _ = Redact(cp.Source)
		cp.Agent, _ = Redact(cp.Agent)
		cp.Kind, _ = Redact(cp.Kind)
		cp.Value, _ = Redact(cp.Value)
		sessRef = &cp
	}

	return PaneSummary{
		Node:             node,
		Session:          sess,
		PaneID:           raw.PaneID,
		TerminalID:       raw.TerminalID,
		WorkspaceID:      raw.WorkspaceID,
		TabID:            raw.TabID,
		TabName:          cleanTab,
		Title:            cleanTitle,
		CWD:              cleanCWD,
		ForegroundCWD:    cleanFGCWD,
		Agent:            agent,
		AgentStatus:      agentStatus,
		LiveProcs:        liveProcs,
		Revision:         raw.Revision,
		AgentSession:     sessRef,
		ReadAllowed:      readAllowed,
		ReadDeniedReason: cleanDeniedReason,
		ObservedAt:       observedAt,
	}
}
