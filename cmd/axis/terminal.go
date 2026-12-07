package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/terminals"
)

// Stub seam for cmd/axis unit tests.
var newTerminalsService = func(localOnly bool) (*terminals.Service, error) {
	if localOnly {
		return terminals.NewService(nil), nil
	}
	cfg, err := config.Load(config.DefaultConfigPath())
	if err != nil {
		return nil, ExitCodeError{Code: ExitErrConfigLoad, Message: err.Error()}
	}
	return terminals.NewService(cfg), nil
}

func terminalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "terminal",
		Short:        "Read-only cross-machine Herdr terminal awareness",
		Long:         "List and inspect Herdr terminal panes across enrolled AXIS nodes over SSH (read-only, host opt-in required via ~/.axis/terminals.yaml).",
		SilenceUsage: true,
	}
	cmd.AddCommand(terminalListCmd())
	cmd.AddCommand(terminalStatusCmd())
	cmd.AddCommand(terminalReadCmd())
	return cmd
}

func terminalListCmd() *cobra.Command {
	var (
		node       string
		session    string
		cachedOnly bool
		localOnly  bool
		format     string
	)
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List Herdr panes across enrolled nodes (or locally with --local)",
		RunE: func(cmd *cobra.Command, args []string) error {
			localJSON := localOnly && strings.EqualFold(format, "json")
			svc, err := newTerminalsService(localOnly)
			if err != nil {
				return err
			}
			res, err := svc.List(cmd.Context(), terminals.ListOptions{
				Node:       node,
				Session:    session,
				CachedOnly: cachedOnly,
				Local:      localOnly,
			})
			if err != nil {
				return ExitCodeError{Code: ExitErrGeneric, Message: err.Error()}
			}
			if !localJSON && localOnly && len(res.Hosts) == 1 && res.Hosts[0].ErrorCode == terminals.ErrCodeInvalidRequest {
				return ExitCodeError{Code: ExitErrGeneric, Message: res.Hosts[0].Error}
			}
			if strings.EqualFold(format, "json") {
				if localOnly && len(res.Hosts) == 1 {
					return writeCompactJSON(cmd.OutOrStdout(), res.Hosts[0])
				}
				return printOutput(cmd.OutOrStdout(), res, "json")
			}
			return renderTerminalListText(cmd.OutOrStdout(), res)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Filter to a single enrolled node")
	cmd.Flags().StringVar(&session, "session", "", "Herdr session name (default: host policy / env / default)")
	cmd.Flags().BoolVar(&cachedOnly, "cached-only", false, "Read ~/.axis/terminals-cache.json without SSH")
	cmd.Flags().BoolVar(&localOnly, "local", false, "Query the local Herdr socket directly without SSH")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text or json")
	return cmd
}

func terminalStatusCmd() *cobra.Command {
	var (
		node             string
		session          string
		paneID           string
		expectTerminalID string
		localOnly        bool
		format           string
	)
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Fetch live metadata for a single Herdr pane",
		RunE: func(cmd *cobra.Command, args []string) error {
			localJSON := localOnly && strings.EqualFold(format, "json")
			if !localJSON && strings.TrimSpace(paneID) == "" {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--pane is required"}
			}
			if !localOnly && strings.TrimSpace(node) == "" {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--node is required unless --local is set"}
			}
			svc, err := newTerminalsService(localOnly)
			if err != nil {
				return err
			}
			resp, err := svc.Status(cmd.Context(), terminals.StatusOptions{
				Node:             node,
				Session:          session,
				PaneID:           paneID,
				ExpectTerminalID: expectTerminalID,
				Local:            localOnly,
			})
			if err != nil {
				return ExitCodeError{Code: ExitErrGeneric, Message: err.Error()}
			}
			if !localJSON && localOnly && resp.ErrorCode == terminals.ErrCodeInvalidRequest {
				return ExitCodeError{Code: ExitErrGeneric, Message: resp.Error}
			}
			if strings.EqualFold(format, "json") {
				return writeCompactJSON(cmd.OutOrStdout(), resp)
			}
			return renderTerminalStatusText(cmd.OutOrStdout(), resp)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Enrolled target node (required unless --local is set)")
	cmd.Flags().StringVar(&session, "session", "", "Herdr session name")
	cmd.Flags().StringVar(&paneID, "pane", "", "Herdr pane ID (e.g., w1:p1)")
	cmd.Flags().StringVar(&expectTerminalID, "expect-terminal-id", "", "Expected terminal_id from prior listing (returns pane_changed on mismatch)")
	cmd.Flags().BoolVar(&localOnly, "local", false, "Query the local Herdr socket directly without SSH")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text or json")
	return cmd
}

func terminalReadCmd() *cobra.Command {
	var (
		node             string
		session          string
		paneID           string
		expectTerminalID string
		source           string
		lines            int
		sinceRaw         string
		limit            int
		localOnly        bool
		format           string
	)
	cmd := &cobra.Command{
		Use:   "read",
		Short: "Read bounded, redacted transcript turns or passive visible screen output from a pane",
		RunE: func(cmd *cobra.Command, args []string) error {
			localJSON := localOnly && strings.EqualFold(format, "json")
			if !localJSON && strings.TrimSpace(paneID) == "" {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--pane is required"}
			}
			if !localOnly && strings.TrimSpace(node) == "" {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--node is required unless --local is set"}
			}
			if !localJSON {
				if err := terminals.ValidateReadSource(source); err != nil {
					return ExitCodeError{Code: ExitErrGeneric, Message: err.Error()}
				}
			}
			var since *time.Time
			if strings.TrimSpace(sinceRaw) != "" {
				parsed, err := parseSinceArg(sinceRaw, time.Now().UTC())
				if err != nil {
					if localJSON {
						effSess := strings.TrimSpace(session)
						if effSess == "" {
							effSess = terminals.DefaultSessionName
						} else if terminals.ValidateSessionName(effSess) != nil {
							effSess = ""
						}
						safePane := paneID
						if terminals.ValidatePaneID(safePane) != nil {
							safePane = ""
						}
						errResp := terminals.PaneReadResponse{
							Node:             "local",
							Session:          effSess,
							PaneID:           safePane,
							Source:           terminals.SourceUnavailable,
							ObservedAt:       time.Now().UTC(),
							TranscriptStatus: terminals.TranscriptNotRequested,
							ErrorCode:        terminals.ErrCodeInvalidRequest,
							Error:            terminals.RedactError(err),
							Untrusted:        true,
						}
						if capErr := terminals.EnforceSerializedCap(&errResp, terminals.MaxSerializedBytes); capErr != nil {
							errResp.Error = "invalid --since parameter"
							_ = terminals.EnforceSerializedCap(&errResp, terminals.MaxSerializedBytes)
						}
						return writeCompactJSON(cmd.OutOrStdout(), errResp)
					}
					return ExitCodeError{Code: ExitErrGeneric, Message: err.Error()}
				}
				since = &parsed
			}
			svc, err := newTerminalsService(localOnly)
			if err != nil {
				return err
			}
			resp, err := svc.Read(cmd.Context(), terminals.ReadOptions{
				Node:             node,
				Session:          session,
				PaneID:           paneID,
				ExpectTerminalID: expectTerminalID,
				Source:           source,
				Lines:            lines,
				Since:            since,
				Limit:            limit,
				Local:            localOnly,
			})
			if err != nil {
				return ExitCodeError{Code: ExitErrGeneric, Message: err.Error()}
			}
			if !localJSON && localOnly && resp.ErrorCode == terminals.ErrCodeInvalidRequest {
				return ExitCodeError{Code: ExitErrGeneric, Message: resp.Error}
			}
			if strings.EqualFold(format, "json") {
				return writeCompactJSON(cmd.OutOrStdout(), resp)
			}
			return renderTerminalReadText(cmd.OutOrStdout(), resp)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Enrolled target node (required unless --local is set)")
	cmd.Flags().StringVar(&session, "session", "", "Herdr session name")
	cmd.Flags().StringVar(&paneID, "pane", "", "Herdr pane ID (e.g., w1:p1)")
	cmd.Flags().StringVar(&expectTerminalID, "expect-terminal-id", "", "Expected terminal_id from prior listing (returns pane_changed on mismatch)")
	cmd.Flags().StringVar(&source, "source", terminals.SourceAuto, "Read source: auto, transcript, or visible")
	cmd.Flags().IntVar(&lines, "lines", 0, "Visible screen lines (default 40, max 120)")
	cmd.Flags().StringVar(&sinceRaw, "since", "", "Filter transcript turns since RFC3339 timestamp or duration (e.g., 24h, 30m)")
	cmd.Flags().IntVar(&limit, "limit", 0, "Maximum transcript turns (default 8, max 25)")
	cmd.Flags().BoolVar(&localOnly, "local", false, "Query the local Herdr socket directly without SSH")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text or json")
	return cmd
}

func parseSinceArg(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if d, err := time.ParseDuration(s); err == nil {
		if d < 0 {
			return time.Time{}, fmt.Errorf("invalid --since duration %q: must be positive", raw)
		}
		return now.Add(-d).UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid --since %q: expected duration (e.g. 24h) or RFC3339 timestamp", raw)
}

func writeCompactJSON(out io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(b))
	return err
}

func renderTerminalListText(out io.Writer, res terminals.ListResponse) error {
	if res.Summary.Report != "" {
		fmt.Fprintf(out, "TOTALS %s\n", res.Summary.Report)
	}
	for _, h := range res.Hosts {
		staleTag := ""
		if h.Stale {
			staleTag = " (stale)"
		}
		obs := "never"
		if !h.ObservedAt.IsZero() {
			obs = h.ObservedAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "HOST %s [%s%s] session=%s observed=%s panes=%d\n",
			h.Node, h.HostStatus, staleTag, h.Session, obs, len(h.Panes))
		if h.Error != "" {
			fmt.Fprintf(out, "  error (%s): %s\n", h.ErrorCode, h.Error)
		}
		for _, p := range h.Panes {
			agent := p.Agent
			if agent == "" {
				agent = "shell"
			}
			readState := "read=ok"
			if !p.ReadAllowed {
				readState = "read=denied(" + p.ReadDeniedReason + ")"
			}
			fmt.Fprintf(out, "  %s  tid=%s  %s/%s  %s  cwd=%s  title=%q\n",
				p.PaneID, p.TerminalID, agent, p.AgentStatus, readState, p.CWD, p.Title)
		}
	}
	return nil
}

func renderTerminalStatusText(out io.Writer, resp terminals.PaneStatusResponse) error {
	if resp.ErrorCode != "" {
		fmt.Fprintf(out, "%s %s (%s): %s (%s)\n", resp.Node, resp.PaneID, resp.HostStatus, resp.ErrorCode, resp.Error)
		if resp.TerminalID != "" {
			fmt.Fprintf(out, "  current terminal_id=%s\n", resp.TerminalID)
		}
		return nil
	}
	if resp.Pane == nil {
		fmt.Fprintf(out, "%s %s (%s): no pane data\n", resp.Node, resp.PaneID, resp.HostStatus)
		return nil
	}
	p := resp.Pane
	agent := p.Agent
	if agent == "" {
		agent = "shell"
	}
	fmt.Fprintf(out, "%s/%s %s tid=%s agent=%s status=%s rev=%d read_allowed=%v\n",
		p.Node, p.Session, p.PaneID, p.TerminalID, agent, p.AgentStatus, p.Revision, p.ReadAllowed)
	if len(p.LiveProcs) > 0 {
		fmt.Fprintf(out, "  procs: %s\n", strings.Join(p.LiveProcs, ", "))
	}
	if p.CWD != "" {
		fmt.Fprintf(out, "  cwd: %s\n", p.CWD)
	}
	if p.Title != "" {
		fmt.Fprintf(out, "  title: %s\n", p.Title)
	}
	return nil
}

func renderTerminalReadText(out io.Writer, resp terminals.PaneReadResponse) error {
	fmt.Fprintf(out, "PANE %s/%s %s tid=%s source=%s observed=%s truncated=%v redactions=%d untrusted=%v\n",
		resp.Node, resp.Session, resp.PaneID, resp.TerminalID, resp.Source,
		resp.ObservedAt.UTC().Format(time.RFC3339), resp.Truncated, resp.Redactions, resp.Untrusted)
	if resp.TranscriptNote != "" {
		fmt.Fprintf(out, "transcript (%s): %s\n", resp.TranscriptStatus, resp.TranscriptNote)
	}
	if resp.ErrorCode != "" {
		fmt.Fprintf(out, "error (%s): %s\n", resp.ErrorCode, resp.Error)
		return nil
	}
	if resp.Source == terminals.SourceTranscript {
		for _, turn := range resp.Turns {
			ts := "?"
			if turn.Timestamp != nil {
				ts = turn.Timestamp.UTC().Format(time.RFC3339)
			}
			fmt.Fprintf(out, "[%s %s] %s\n", ts, turn.Role, turn.Text)
		}
		return nil
	}
	if resp.Excerpt != "" {
		fmt.Fprintln(out, resp.Excerpt)
	}
	return nil
}
