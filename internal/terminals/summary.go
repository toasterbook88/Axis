package terminals

import (
	"fmt"
	"strings"
	"time"
)

// ListTotals is the authoritative count of a terminal listing.
// Callers report these numbers. They do not re-sum pane arrays.
type ListTotals struct {
	Hosts            int       `json:"hosts"`
	Live             int       `json:"live"`
	Cached           int       `json:"cached"`
	Disabled         int       `json:"disabled"`
	Unreachable      int       `json:"unreachable"`
	HerdrUnavailable int       `json:"herdr_unavailable"`
	Error            int       `json:"error"`
	Other            int       `json:"other"`
	Panes            int       `json:"panes"`
	CurrentPanes     int       `json:"current_panes"`
	LastSeenPanes    int       `json:"last_seen_panes"`
	NotObservedHosts int       `json:"not_observed_hosts"`
	OldestLastSeen   time.Time `json:"oldest_last_seen,omitzero"`
	TranscriptRefs   int       `json:"transcript_refs"`
	ReadAllowed      int       `json:"read_allowed"`
}

// HostRollup is one enrolled computer, without pane titles or directories.
type HostRollup struct {
	Node           string         `json:"node"`
	Status         string         `json:"status"`
	Evidence       string         `json:"evidence"`
	AgentStatuses  map[string]int `json:"agent_statuses,omitempty"`
	Panes          int            `json:"panes"`
	Agents         map[string]int `json:"agents,omitempty"`
	TranscriptRefs int            `json:"transcript_refs"`
	ReadAllowed    int            `json:"read_allowed"`
	ErrorCode      string         `json:"error_code,omitempty"`
	ObservedAt     time.Time      `json:"observed_at,omitzero"`
	Stale          bool           `json:"stale"`
}

// ListSummary is the count a model or a person should quote.
type ListSummary struct {
	// Keep the report and totals before variable-length host rows so a clipped
	// conversation message still contains the figures.
	Report string       `json:"report"`
	Totals ListTotals   `json:"totals"`
	Hosts  []HostRollup `json:"hosts"`
}

// PaneIndex is the smallest pane record that can target a later status or read.
// Titles, working directories, and process lists stay out of the model context.
type PaneIndex struct {
	PaneID           string `json:"pane_id"`
	TerminalID       string `json:"terminal_id"`
	Agent            string `json:"agent,omitempty"`
	AgentStatus      string `json:"agent_status,omitempty"`
	ReadAllowed      bool   `json:"read_allowed"`
	HasTranscriptRef bool   `json:"has_transcript_ref"`
}

// ListToolResult is what axis_terminal_list and MCP terminal_list return.
// Panes is set only when the caller named a node, even when its index is empty.
type ListToolResult struct {
	ObservedAt time.Time   `json:"observed_at"`
	Summary    ListSummary `json:"summary"`
	Panes      []PaneIndex `json:"panes,omitzero"`
}

// summarizeList counts hosts and panes. The returned Report is the sentence
// to quote. Empty agent names count as "unlabeled".
func summarizeList(hosts []HostInventory) ListSummary {
	s := ListSummary{Hosts: make([]HostRollup, 0, len(hosts))}
	s.Totals.Hosts = len(hosts)
	for _, h := range hosts {
		switch h.HostStatus {
		case HostStatusLive:
			s.Totals.Live++
		case HostStatusCached:
			s.Totals.Cached++
		case HostStatusDisabled:
			s.Totals.Disabled++
		case HostStatusUnreachable:
			s.Totals.Unreachable++
		case HostStatusHerdrUnavailable:
			s.Totals.HerdrUnavailable++
		case HostStatusError:
			s.Totals.Error++
		default:
			s.Totals.Other++
		}
		roll := HostRollup{
			Node:      h.Node,
			Status:    h.HostStatus,
			Panes:     len(h.Panes),
			ErrorCode: h.ErrorCode,
			Stale:     h.Stale,
			Evidence:  inventoryEvidence(h),
		}
		switch roll.Evidence {
		case "current":
			roll.ObservedAt = h.ObservedAt
			s.Totals.CurrentPanes += roll.Panes
		case "last_seen":
			roll.ObservedAt = h.ObservedAt
			s.Totals.LastSeenPanes += roll.Panes
			if roll.Panes > 0 && (s.Totals.OldestLastSeen.IsZero() || h.ObservedAt.Before(s.Totals.OldestLastSeen)) {
				s.Totals.OldestLastSeen = h.ObservedAt.UTC()
			}
		default:
			s.Totals.NotObservedHosts++
		}
		if len(h.Panes) > 0 {
			roll.Agents = make(map[string]int)
			roll.AgentStatuses = make(map[string]int)
		}
		for _, p := range h.Panes {
			roll.Agents[AgentLabel(p.Agent)]++
			status := strings.TrimSpace(p.AgentStatus)
			if status == "" {
				status = "unknown"
			}
			roll.AgentStatuses[status]++
			if p.ReadAllowed {
				roll.ReadAllowed++
			}
			if hasTranscriptRef(p) {
				roll.TranscriptRefs++
			}
		}
		s.Totals.Panes += roll.Panes
		s.Totals.ReadAllowed += roll.ReadAllowed
		s.Totals.TranscriptRefs += roll.TranscriptRefs
		s.Hosts = append(s.Hosts, roll)
	}
	s.Report = formatListReport(s.Totals)
	return s
}

func inventoryEvidence(h HostInventory) string {
	if !h.ObservedAt.IsZero() {
		switch {
		case h.HostStatus == HostStatusLive && !h.Stale:
			return "current"
		case h.HostStatus == HostStatusCached, h.HostStatus == HostStatusUnreachable && h.Stale && len(h.Panes) > 0:
			return "last_seen"
		}
	}
	return "not_observed"
}

func formatListReport(t ListTotals) string {
	if t.Hosts == 0 {
		return "no hosts observed"
	}
	parts := []string{fmt.Sprintf("%d live", t.Live)}
	for _, bucket := range []struct {
		count int
		label string
	}{
		{t.Cached, "cached"}, {t.Disabled, "disabled"}, {t.Unreachable, "unreachable"},
		{t.HerdrUnavailable, "Herdr unavailable"}, {t.Error, "error"}, {t.Other, "other"},
	} {
		if bucket.count != 0 {
			parts = append(parts, fmt.Sprintf("%d %s", bucket.count, bucket.label))
		}
	}
	countNoun := func(n int, noun string) string {
		if n != 1 {
			noun += "s"
		}
		return fmt.Sprintf("%d %s", n, noun)
	}
	history := countNoun(t.LastSeenPanes, "last-seen pane")
	if !t.OldestLastSeen.IsZero() {
		history += " (oldest " + t.OldestLastSeen.Format(time.RFC3339) + ")"
	}
	return fmt.Sprintf("%s (%s), %s, %s, %s without an observed inventory. Returned records include %d with a transcript reference and %d with read permission.",
		countNoun(t.Hosts, "host"), strings.Join(parts, ", "), countNoun(t.CurrentPanes, "current pane"), history, countNoun(t.NotObservedHosts, "host"), t.TranscriptRefs, t.ReadAllowed)
}

func finishList(res ListResponse) ListResponse {
	res.Summary = summarizeList(res.Hosts)
	return res
}

// ToolListResult projects a listing into the agent and MCP payload.
// includePanes is true only when the caller named a node. The pane index
// omits titles, working directories, and process lists.
func ToolListResult(res ListResponse, includePanes bool) ListToolResult {
	out := ListToolResult{ObservedAt: res.ObservedAt, Summary: res.Summary}
	if !includePanes {
		return out
	}
	out.Panes = make([]PaneIndex, 0)
	for _, h := range res.Hosts {
		for _, p := range h.Panes {
			out.Panes = append(out.Panes, PaneIndex{
				PaneID:           p.PaneID,
				TerminalID:       p.TerminalID,
				Agent:            AgentLabel(p.Agent),
				AgentStatus:      p.AgentStatus,
				ReadAllowed:      p.ReadAllowed,
				HasTranscriptRef: hasTranscriptRef(p),
			})
		}
	}
	return out
}

// AgentLabel groups empty Herdr agent labels as unlabeled.
func AgentLabel(value string) string {
	if name := strings.TrimSpace(value); name != "" {
		return name
	}
	return "unlabeled"
}

func hasTranscriptRef(p PaneSummary) bool {
	return p.AgentSession != nil && strings.TrimSpace(p.AgentSession.Value) != ""
}
