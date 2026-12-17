package snapshot_test

import (
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/snapshot"
)

// pinnedWithoutObservation is a configured node whose collection did not
// complete: discovery still attaches its own name-to-pin claim, but the row
// carries no observed identity.
func pinnedWithoutObservation(name, pin string, status models.NodeStatus) models.NodeFacts {
	n := observed(name, "")
	n.Identity = nil
	n.Status = status
	if status == models.StatusUnreachable {
		n.Resources = nil
	}
	n.ReservationNameClaims = map[string]string{name: pin}
	return n
}

func identityConflicts(s *models.ClusterSnapshot) map[string]bool {
	out := map[string]bool{}
	for _, w := range s.Warnings {
		if w.Kind == "identity_conflict" {
			out[w.Node] = true
		}
	}
	return out
}

func TestUnobservedPinnedNodeIsNotAnIdentityConflict(t *testing.T) {
	alpha := observed("alpha", "id-a")
	alpha.ReservationNameClaims = map[string]string{"alpha": "id-a"}
	rows := []models.NodeFacts{
		alpha,
		pinnedWithoutObservation("delta", "id-d", models.StatusUnreachable),
		pinnedWithoutObservation("pi", "id-p", models.StatusPartial),
	}
	for _, in := range [][]models.NodeFacts{rows, {rows[2], rows[1], rows[0]}} {
		s := snapshot.Build(in)
		if got := identityConflicts(s); len(got) != 0 {
			t.Fatalf("a node that was not observed reported an identity conflict: %v", s.Warnings)
		}
		for _, n := range s.Nodes {
			if n.CapacityConflict != "" {
				t.Fatalf("%s: capacity_conflict %q for a node that was not observed", n.Name, n.CapacityConflict)
			}
			if n.Name != "alpha" && n.CapacityEligible() {
				t.Fatalf("%s: an incomplete node must still contribute no capacity", n.Name)
			}
		}
		if s.Summary.TotalRAMMB != 16384 || s.ReservationTargets["alpha"] != "id-a" {
			t.Fatalf("healthy pinned node lost capacity: summary=%+v targets=%v", s.Summary, s.ReservationTargets)
		}
	}
}

func TestUnobservedPinStillConflictsWithAnotherObservation(t *testing.T) {
	// A different physical machine answering to the pinned name is a real
	// contradiction even while the configured owner is unreachable.
	other := observed("delta", "id-other")
	other.Epistemic = &models.EpistemicState{VerifiedBy: models.VerifiedByMesh}
	down := pinnedWithoutObservation("delta", "id-d", models.StatusUnreachable)
	for _, in := range [][]models.NodeFacts{{down, other}, {other, down}} {
		if got := identityConflicts(snapshot.Build(in)); !got["delta"] {
			t.Fatalf("contradicting observation of a pinned name was not reported")
		}
	}
}

func TestUnobservedNodeWithMatchingLearnedAliasIsNotAConflict(t *testing.T) {
	// The node is down over SSH but still visible through mesh with its own
	// stable ID. That evidence confirms the pin; it must not disqualify the
	// configured owner or raise a conflict.
	alias := observed("delta", "id-d")
	alias.Epistemic = &models.EpistemicState{VerifiedBy: models.VerifiedByMesh}
	pinned := pinnedWithoutObservation("delta", "id-d", models.StatusUnreachable)
	unpinned := pinned
	unpinned.ReservationNameClaims = nil
	for _, down := range []models.NodeFacts{pinned, unpinned} {
		for _, in := range [][]models.NodeFacts{{down, alias}, {alias, down}} {
			s := snapshot.Build(in)
			if got := identityConflicts(s); len(got) != 0 {
				t.Fatalf("matching alias of an unreachable node reported a conflict: %v", s.Warnings)
			}
			for _, n := range s.Nodes {
				if n.CapacityConflict != "" || n.CapacityEligible() {
					t.Fatalf("%s: conflict=%q eligible=%v; want no conflict and no capacity", n.Name, n.CapacityConflict, n.CapacityEligible())
				}
			}
		}
	}
}

func TestCompleteNodeMissingPinnedIdentityStillConflicts(t *testing.T) {
	n := pinnedWithoutObservation("delta", "id-d", models.StatusComplete)
	s := snapshot.Build([]models.NodeFacts{n})
	if !identityConflicts(s)["delta"] || s.Nodes[0].CapacityEligible() {
		t.Fatalf("a complete row missing its pinned identity must stay ineligible: %+v", s.Nodes[0])
	}
}
