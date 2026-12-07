package terminals

import (
	"fmt"
	"strings"
	"time"
)

// ListTotals is the authoritative count of a terminal listing.
// Callers report these numbers. They do not re-sum pane arrays.
type ListTotals struct {
	Hosts            int `json:"hosts"`
	Live             int `json:"live"`
	Cached           int `json:"cached"`
	Disabled         int `json:"disabled"`
	Unreachable      int `json:"unreachable"`
	HerdrUnavailable int `json:"herdr_unavailable"`
	Error            int `json:"error"`
	Other            int `json:"other"`
	Panes            int `json:"panes"`
	TranscriptRefs   int `json:"transcript_refs"`
	ReadAllowed      int `json:"read_allowed"`
}

// HostRollup is one enrolled computer, without pane titles or directories.
type HostRollup struct {
	Node           string         `json:"node"`
	Status         string         `json:"status"`
	Panes          int            `json:"panes"`
	Agents         map[string]int `json:"agents,omitempty"`
	TranscriptRefs int            `json:"transcript_refs"`
	ReadAllowed    int            `json:"read_allowed"`
	ErrorCode      string         `json:"error_code,omitempty"`
	ObservedAt     time.Time      `json:"observed_at"`
	Stale          bool           `json:"stale"`
}

// ListSummary is the count a model or a person should quote.
type ListSummary struct {
	Totals ListTotals   `json:"totals"`
	Hosts  []HostRollup `json:"hosts"`
	Report string       `json:"report"`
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
			Node:       h.Node,
			Status:     h.HostStatus,
			Panes:      len(h.Panes),
			ErrorCode:  h.ErrorCode,
			ObservedAt: h.ObservedAt,
			Stale:      h.Stale,
		}
		if len(h.Panes) > 0 {
			roll.Agents = make(map[string]int)
		}
		for _, p := range h.Panes {
			roll.Agents[agentLabel(p)]++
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

func formatListReport(t ListTotals) string {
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
	return fmt.Sprintf("%s (%s), %s, %d with a transcript reference, %d with read permission",
		countNoun(t.Hosts, "host"), strings.Join(parts, ", "), countNoun(t.Panes, "pane"), t.TranscriptRefs, t.ReadAllowed)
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
				Agent:            agentLabel(p),
				AgentStatus:      p.AgentStatus,
				ReadAllowed:      p.ReadAllowed,
				HasTranscriptRef: hasTranscriptRef(p),
			})
		}
	}
	return out
}

func agentLabel(p PaneSummary) string {
	if name := strings.TrimSpace(p.Agent); name != "" {
		return name
	}
	return "unlabeled"
}

func hasTranscriptRef(p PaneSummary) bool {
	return p.AgentSession != nil && strings.TrimSpace(p.AgentSession.Value) != ""
}
