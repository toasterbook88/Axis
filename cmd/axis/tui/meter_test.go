package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/toasterbook88/axis/internal/models"
)

func TestMetersWithoutColor(t *testing.T) {
	for _, g := range []glyphSet{unicodeGlyphs, asciiGlyphs} {
		plain := func(f float64) string { return stripANSI(bar(f, 8, g, lipgloss.NewStyle())) }
		if plain(0) == plain(1) || plain(.25) != strings.Repeat(g.barFull, 2)+strings.Repeat(g.barEmpty, 6) {
			t.Fatalf("empty, quarter, full must be distinct: %q %q %q", plain(0), plain(.25), plain(1))
		}
	}
}

func TestSidebarMeterPreservesNamesAndMissingData(t *testing.T) {
	g := unicodeGlyphs
	n := models.NodeFacts{Name: "example", Status: models.StatusComplete}
	line := func() string { return stripANSI(sidebarNode(n, 31, g)) }
	if s := line(); !strings.Contains(s, "n/a") || strings.Contains(s, g.barFull) {
		t.Fatal(s)
	}
	n.Resources = &models.Resources{RAMTotalMB: 100, RAMFreeMB: 50}
	if s := line(); !strings.Contains(s, "50%") || !strings.Contains(s, g.barEmpty) || lipgloss.Width(s) != 31 {
		t.Fatal(s)
	}
	n.Name = "long-example-node-name"
	if s := line(); !strings.Contains(s, n.Name) || !strings.Contains(s, "50%") || lipgloss.Width(s) != 31 {
		t.Fatal(s)
	}
	n.Status = models.StatusUnreachable
	if s := line(); !strings.Contains(s, "down") || strings.Contains(s, "%") {
		t.Fatal(s)
	}
}
