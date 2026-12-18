package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// maxIneligibleListed bounds the per-node reasons in the context block.
const maxIneligibleListed = 10

// describeIneligibleNodes reports observed nodes that offer no usable
// capacity, so an outage never reads as an empty cluster. It applies the
// same evidence-age checks as the selector, so an expired row reports why.
func describeIneligibleNodes(nodes []models.NodeFacts, now time.Time) string {
	view := models.DecisionView(nodes, now)
	var b strings.Builder
	fmt.Fprintf(&b, "No eligible node: %d nodes observed, none complete and conflict-free.", len(view))
	for i, n := range view {
		if i == maxIneligibleListed {
			fmt.Fprintf(&b, "\n  - and %d more", len(view)-maxIneligibleListed)
			break
		}
		reason := string(n.Status)
		switch {
		case n.CapacityConflict != "":
			reason = "identity conflict: " + n.CapacityConflict
		case n.CapacityUnavailable != "":
			reason = "capacity unavailable: " + n.CapacityUnavailable
		case n.Status == models.StatusComplete && n.Resources == nil:
			reason = "no resource observation"
		}
		fmt.Fprintf(&b, "\n  - %s: %s", n.Name, reason)
	}
	return b.String()
}
