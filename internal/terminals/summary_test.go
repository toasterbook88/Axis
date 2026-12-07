package terminals

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTerminalListSummaryCountsAndPrivacy(t *testing.T) {
	observed := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	hosts := []HostInventory{
		{Node: "node-a", HostStatus: HostStatusLive, ObservedAt: observed, Panes: []PaneSummary{
			{PaneID: "w1:p1", TerminalID: "term_one", Agent: "agent-a", AgentStatus: "idle", Title: "hidden-title", CWD: "hidden-cwd", LiveProcs: []string{"hidden-process"}, AgentSession: &SessionRef{Kind: "id", Value: "hidden-id"}},
			{PaneID: "w1:p2", Agent: "agent-a", AgentStatus: "blocked", ReadAllowed: true, AgentSession: &SessionRef{Kind: "path", Value: "/hidden/session"}},
			{PaneID: "w1:p3", Agent: " ", ReadAllowed: true, AgentSession: &SessionRef{Kind: "id", Value: "  "}},
		}},
		{Node: "node-b", HostStatus: HostStatusCached, Stale: true},
		{Node: "node-c", HostStatus: HostStatusDisabled},
		{Node: "node-d", HostStatus: HostStatusUnreachable, Stale: true, ObservedAt: observed.Add(-time.Hour), ErrorCode: ErrCodeUnreachable, Error: "hidden-diagnostic", Panes: []PaneSummary{{PaneID: "w1:p4"}}},
		{Node: "node-e", HostStatus: HostStatusHerdrUnavailable},
		{Node: "node-f", HostStatus: HostStatusError},
		{Node: "node-g"}, {Node: "node-h", HostStatus: "new_status"},
	}

	res := finishList(ListResponse{ObservedAt: observed, Hosts: hosts})
	want := ListTotals{Hosts: 8, Live: 1, CurrentPanes: 3, LastSeenPanes: 1, NotObservedHosts: 6, OldestLastSeen: observed.Add(-time.Hour), Cached: 1, Disabled: 1, Unreachable: 1, HerdrUnavailable: 1, Error: 1, Other: 2, Panes: 4, TranscriptRefs: 2, ReadAllowed: 2}
	if res.Summary.Report != "8 hosts (1 live, 1 cached, 1 disabled, 1 unreachable, 1 Herdr unavailable, 1 error, 2 other), 3 current panes, 1 last-seen pane (oldest 2026-01-01T23:00:00Z), 6 hosts without an observed inventory. Returned records include 2 with a transcript reference and 2 with read permission." {
		t.Fatalf("unexpected report: %q", res.Summary.Report)
	}
	if res.Summary.Totals != want {
		t.Fatalf("totals = %+v, want %+v", res.Summary.Totals, want)
	}
	if got := res.Summary.Hosts[0]; !reflect.DeepEqual(got.Agents, map[string]int{"agent-a": 2, "unlabeled": 1}) || got.TranscriptRefs != 2 || got.ReadAllowed != 2 || got.AgentStatuses["blocked"] != 1 || got.Evidence != "current" {
		t.Fatalf("live host = %+v", got)
	}
	if got := res.Summary.Hosts[3]; !got.Stale || got.ObservedAt != hosts[3].ObservedAt || got.ErrorCode != ErrCodeUnreachable || got.Panes != 1 {
		t.Fatalf("stale host = %+v", got)
	}
	fleet := ToolListResult(res, false)
	node := ToolListResult(finishList(ListResponse{ObservedAt: observed, Hosts: hosts[:1]}), true)
	if len(node.Panes) != 3 || node.Panes[0] != (PaneIndex{PaneID: "w1:p1", TerminalID: "term_one", Agent: "agent-a", AgentStatus: "idle", HasTranscriptRef: true}) ||
		!node.Panes[1].HasTranscriptRef || !node.Panes[1].ReadAllowed || node.Panes[2].HasTranscriptRef || !node.Panes[2].ReadAllowed {
		t.Fatalf("node index = %+v", node.Panes)
	}
	for _, view := range []ListToolResult{fleet, node} {
		payload, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"hidden-", "/hidden/session", `"agent_session"`, `"live_procs"`, `"cwd"`, `"title"`} {
			if strings.Contains(string(payload), leak) {
				t.Fatalf("tool view exposes %q", leak)
			}
		}
		if view.Panes == nil && strings.Contains(string(payload), "w1:p") {
			t.Fatalf("fleet view exposes pane ID")
		}
	}
}

func TestTerminalListEmptyShape(t *testing.T) {
	res := finishList(ListResponse{})
	for _, named := range []bool{false, true} {
		buf, err := json.Marshal(ToolListResult(res, named))
		if err != nil {
			t.Fatal(err)
		}
		var view map[string]json.RawMessage
		if err := json.Unmarshal(buf, &view); err != nil {
			t.Fatal(err)
		}
		index, hasIndex := view["panes"]
		if hasIndex != named || (named && string(index) != "[]") {
			t.Fatalf("empty index: named=%v view=%s", named, buf)
		}
		if res.Summary.Report != "no hosts observed" || res.Summary.Totals != (ListTotals{}) || res.Summary.Hosts == nil {
			t.Fatalf("empty summary: %+v", res.Summary)
		}
	}
}

func TestTerminalListFleetPayloadSize(t *testing.T) {
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var hosts []HostInventory
	for n := 0; n < 3; n++ {
		node := fmt.Sprintf("node-%d", n)
		host := HostInventory{Node: node, Session: "default", HostStatus: HostStatusLive, ObservedAt: when}
		for i := 0; i < 10; i++ {
			host.Panes = append(host.Panes, PaneSummary{
				Node: node, Session: "default", PaneID: fmt.Sprintf("w1:p%d", i),
				TerminalID: fmt.Sprintf("term_%d_%d", n, i), Agent: "agent-a", AgentStatus: "idle",
				Title: "Compile the example project", CWD: "/example/project", ReadAllowed: true, ObservedAt: when,
			})
		}
		hosts = append(hosts, host)
	}
	// Both tools serialized the same two-field ListResponse before the rollup.
	legacy, err := json.Marshal(struct {
		ObservedAt time.Time       `json:"observed_at"`
		Hosts      []HostInventory `json:"hosts"`
	}{when, hosts})
	if err != nil {
		t.Fatal(err)
	}
	res := finishList(ListResponse{ObservedAt: when, Hosts: hosts})
	projected, err := json.Marshal(ToolListResult(res, false))
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary.Totals.Panes != 30 || len(projected) >= len(legacy) {
		t.Fatalf("unexpected result: %s", projected)
	}
	t.Logf("3 hosts x 10 panes, compact tool payload bytes: detailed=%d projected=%d", len(legacy), len(projected))
}

func TestTerminalListEvidenceClassifiesObservationTime(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name string
		host HostInventory
		want string
	}{
		{"fresh empty inventory", HostInventory{HostStatus: HostStatusLive, ObservedAt: now}, "current"},
		{"cache miss", HostInventory{HostStatus: HostStatusCached, Stale: true}, "not_observed"},
		{"known empty cached inventory", HostInventory{HostStatus: HostStatusCached, ObservedAt: now, Stale: true}, "last_seen"},
		{"unreachable with no retained panes", HostInventory{HostStatus: HostStatusUnreachable, ObservedAt: now, Stale: true}, "not_observed"},
		{"probe error timestamp", HostInventory{HostStatus: HostStatusError, ObservedAt: now}, "not_observed"},
		{"policy disabled", HostInventory{HostStatus: HostStatusDisabled, ObservedAt: now}, "not_observed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := summarizeList([]HostInventory{tc.host}).Hosts[0]
			if row.Evidence != tc.want || row.ObservedAt.IsZero() != (tc.want == "not_observed") {
				t.Fatalf("row = %+v", row)
			}
		})
	}
}

func TestTerminalListOldestLastSeenCountsOnlyRowsWithPanes(t *testing.T) {
	earlier := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	later := earlier.Add(time.Hour)
	empty := HostInventory{Node: "node-a", HostStatus: HostStatusCached, Stale: true, ObservedAt: earlier}
	withPane := HostInventory{Node: "node-b", HostStatus: HostStatusCached, Stale: true, ObservedAt: later, Panes: []PaneSummary{{PaneID: "w1:p1"}}}
	emptyOnly := summarizeList([]HostInventory{empty})
	if !emptyOnly.Totals.OldestLastSeen.IsZero() || strings.Contains(emptyOnly.Report, "oldest") || !emptyOnly.Hosts[0].ObservedAt.Equal(earlier) {
		t.Fatalf("cached empty inventory must keep its host timestamp only: %+v", emptyOnly)
	}
	for _, rows := range [][]HostInventory{{empty, withPane}, {withPane, empty}} {
		summary := summarizeList(rows)
		if !summary.Totals.OldestLastSeen.Equal(later) || !strings.Contains(summary.Report, "1 last-seen pane (oldest "+later.Format(time.RFC3339)+")") {
			t.Fatalf("oldest pane observation = %v, report = %q", summary.Totals.OldestLastSeen, summary.Report)
		}
	}
}
