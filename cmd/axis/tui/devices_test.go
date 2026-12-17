package tui

import (
	"github.com/charmbracelet/lipgloss"
	"strings"
	"testing"
)

func TestCompactReadings(t *testing.T) {
	for _, width := range []int{26, 32, 36, 40, 44, 48, 58, 60, 80, 120} {
		m := loadedModel(t, width, 18)
		lines := renderTable(m, width, 5)
		row := stripANSI(lines[1])
		if !strings.Contains(row, "54%") || !strings.Contains(row, "20%") || lipgloss.Width(row) != width {
			t.Errorf("%d: %s", width, row)
		}
		if !strings.Contains(stripANSI(lines[0]), "RAM") {
			t.Errorf("no RAM header at %d", width)
		}
		m.snapshot.Nodes[0].Resources = nil
		if s := stripANSI(renderTable(m, width, 5)[1]); strings.Contains(s, "%") || (!strings.Contains(s, "n/a") && !strings.Contains(s, "not observed")) {
			t.Errorf("unknown: %q", s)
		}
	}
}
func TestShortSidebarPreservesAlertCount(t *testing.T) {
	d := loadedModel(t, 128, 18)
	for len(d.snapshot.Nodes) < 15 {
		d.snapshot.Nodes = append(d.snapshot.Nodes, d.snapshot.Nodes[0])
	}
	for _, height := range []int{9, 12, 18, 21} {
		lines := renderSidebar(d, sidebarWidth, height)
		out := stripANSI(strings.Join(lines, "\n"))
		if !strings.Contains(out, "2 alerts") || !strings.Contains(out, "daemon-cache") || len(lines) != height {
			t.Errorf("height %d lost source or alerts", height)
		}
	}
}
