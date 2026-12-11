package snapshot

import (
	"testing"

	"github.com/toasterbook88/axis/internal/models"
)

func TestBuildRetainsReservationNameAmbiguityBeforeDeduplication(t *testing.T) {
	nodes := []models.NodeFacts{
		{Name: "shared", Role: "worker", Identity: models.NewNodeIdentity("target-a", "fixture"), Status: models.StatusComplete},
		{Name: "other", Role: "worker", Identity: models.NewNodeIdentity("target-b", "fixture"), Status: models.StatusComplete},
		{Name: "shared", Identity: models.NewNodeIdentity("target-b", "fixture"), Status: models.StatusComplete},
	}
	snap := Build(nodes)
	if len(snap.Nodes) != 2 || snap.Nodes[0].ReservationTargetID != "" || snap.Nodes[1].ReservationTargetID != "target-b" {
		t.Fatalf("reservation targets after deduplication: %+v", snap.Nodes)
	}
}
