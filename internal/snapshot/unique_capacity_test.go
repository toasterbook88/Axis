package snapshot_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshot"
	"github.com/toasterbook88/axis/internal/snapshotview"
)

func observed(name, id string) models.NodeFacts {
	return models.NodeFacts{Name: name, CollectedAt: time.Now(), Status: models.StatusComplete,
		Epistemic: &models.EpistemicState{VerifiedBy: models.VerifiedByConfig},
		Identity:  &models.NodeIdentity{StableID: id},
		Resources: &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 8192}}
}

func TestUniqueCapacityPreservesRoutesAndCharges(t *testing.T) {
	a, b, c := observed("alpha", "shared"), observed("beta", " SHARED "), observed("gamma", "independent")
	for _, status := range []models.NodeStatus{models.StatusComplete, models.StatusPartial} {
		b.Status = status
		for _, rows := range [][]models.NodeFacts{{a, b, c}, {b, c, a}} {
			s := snapshot.Build(rows)
			if s.Status != models.SnapshotDegraded || s.Summary.TotalNodes != 3 || s.Summary.ReachableNodes != 3 || s.Summary.TotalRAMMB != 16384 || s.Summary.TotalFreeRAMMB != 8192 {
				t.Fatalf("coverage or totals: %+v", s.Summary)
			}
			warnings := map[string]bool{}
			for _, w := range s.Warnings {
				if w.Kind == "identity_conflict" {
					warnings[w.Node] = true
				}
			}
			if !warnings["alpha"] || !warnings["beta"] || len(warnings) != 2 || s.ReservationTargets["alpha"] != "" || s.ReservationTargets["beta"] != "" || s.ReservationTargets["gamma"] != "independent" {
				t.Fatalf("warnings=%v targets=%v", s.Warnings, s.ReservationTargets)
			}
			snapshotview.ApplyReservationEntries(s, nil, []reservation.Entry{{Node: "alpha", TargetStableID: "shared", RAMMB: 1024}, {Node: "gamma", TargetStableID: "independent", RAMMB: 512}}, true)
			if s.Summary.TotalReservedMB != 1536 || s.Summary.TotalReservableMB != 8192 || s.Summary.TotalAllocatableMB != 7680 {
				t.Fatalf("overlay: %+v", s.Summary)
			}
			for _, n := range s.Nodes {
				if n.Name == "gamma" {
					continue
				}
				if n.Resources.RAMTotalMB != 16384 || n.ReservationTargetID != "" || n.ReservableRAM() != 0 || n.RAMAllocatableMB != 0 || n.Resources.RAMAllocatableMB != 0 {
					t.Fatalf("unsafe metrics for %s", n.Name)
				}
			}
			for _, obj := range []models.PlacementObjective{models.PlacementObjectiveCapacity, models.PlacementObjectiveSpread} {
				exp := placement.ExplainPlacement(models.TaskRequirements{Objective: obj}, s.Nodes, nil)
				if exp.Decision.Node != "gamma" || len(exp.Eligible) != 1 || len(exp.Excluded) != 2 {
					t.Fatalf("placement: %+v", exp)
				}
				for _, x := range exp.Excluded {
					if !strings.Contains(strings.Join(x.Reasons, " "), "identity") {
						t.Errorf("missing conflict: %+v", x)
					}
				}
			}
		}
	}
	// A new sweep can restore one owner without removing the physical hold.
	s := snapshot.Build([]models.NodeFacts{b})
	if s.Summary.TotalRAMMB != 0 {
		t.Fatal("partial resource totals")
	}
	b.Status = models.StatusComplete
	s = snapshot.Build([]models.NodeFacts{b})
	snapshotview.ApplyReservationEntries(s, nil, []reservation.Entry{{Node: "alpha", TargetStableID: "shared", RAMMB: 1024}}, true)
	if s.Summary.TotalRAMMB != 16384 || s.Summary.TotalReservedMB != 1024 || s.Nodes[0].RAMReservedMB != 1024 || s.Summary.TotalAllocatableMB != 7168 {
		t.Fatalf("recovery: %+v", s.Summary)
	}
}

func TestUniqueCapacityProvenOwnerWithoutResources(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l := reservation.NewLedger(reservation.DefaultLimits(), nil)
	l.SetNodeLimits(snapshot.Build([]models.NodeFacts{observed("alpha", "one")}).Nodes)
	if _, err := l.Reserve(reservation.Entry{ID: "old", Node: "alpha", RAMMB: 12000}); err != nil {
		t.Fatal(err)
	}
	owner := observed("returned", "one")
	owner.Resources = nil
	s := snapshot.Build([]models.NodeFacts{observed("alpha", "two"), owner})
	l.SetNodeLimits(s.Nodes)
	snapshotview.ApplyReservationView(s, nil, l)
	if s.Nodes[1].RAMReservedMB != 12000 || l.NodeSummaryFor("returned").ReservedRAMMB != 12000 || s.Summary.TotalReservedMB != 12000 || l.AllocatableRAM("returned") != 0 {
		t.Fatalf("missing measurement changed charge or restored capacity: %+v", s.Summary)
	}
	if _, err := l.Reserve(reservation.Entry{ID: "new", Node: "alpha", RAMMB: 12000}); err != nil {
		t.Fatal(err)
	}
}

func TestUniqueCapacityHiddenLearnedCollision(t *testing.T) {
	a, b, c := observed("alpha", "one"), observed("ALPHA", "two"), observed("beta", "two")
	b.Epistemic.VerifiedBy = models.VerifiedByMesh
	c.Epistemic.VerifiedBy = models.VerifiedByMesh
	for _, rows := range [][]models.NodeFacts{{a, b, c}, {c, b, a}} {
		s := snapshot.Build(rows)
		if s.Summary.TotalRAMMB != 0 || placement.SelectBestNode(models.TaskRequirements{}, s.Nodes, nil).OK {
			t.Errorf("hidden learned collision: %+v", s.Summary)
		}
	}
}

func TestUniqueCapacityNoFirstLearnedOwner(t *testing.T) {
	a, b := observed("learned-a", "shared"), observed("learned-b", " SHARED ")
	a.Epistemic.VerifiedBy = models.VerifiedByMesh
	b.Epistemic.VerifiedBy = models.VerifiedByMesh
	b.Resources.RAMTotalMB *= 2
	for _, rows := range [][]models.NodeFacts{{a, b}, {b, a}} {
		s := snapshot.Build(rows)
		if s.Summary.TotalRAMMB != 0 || len(s.Nodes) != 2 || placement.SelectBestNode(models.TaskRequirements{}, s.Nodes, nil).OK {
			t.Fatalf("learned conflict: %+v", s.Summary)
		}
		l := reservation.NewLedger(reservation.DefaultLimits(), nil)
		l.SetNodeLimits(s.Nodes)
		if l.AllocatableRAM(a.Name) != 0 || l.AllocatableRAM(b.Name) != 0 {
			t.Fatal("learned identity obtained capacity")
		}
	}
}

func TestUniqueCapacityRechecksHiddenAliasClaims(t *testing.T) {
	owner, alias, other := observed("new", "one"), observed("old", "one"), observed("other", "two")
	alias.Epistemic.VerifiedBy = models.VerifiedByMesh
	for _, claim := range []string{" ONE ", "two", ""} {
		rows := []models.NodeFacts{owner, alias, other}
		raw := snapshot.Build(rows)
		claims := map[string]string{" OLD ": claim, "unknown": "one"}
		raw.Nodes[1].ReservationNameClaims = claims
		rows[2].ReservationNameClaims = claims
		raw.RecheckCapacity()
		want := ""
		if claim == " ONE " {
			want = "one"
		}
		for _, view := range []*models.ClusterSnapshot{raw, snapshot.Build(rows)} {
			targets := view.ReservationTargets
			if len(targets) != 3 || targets["old"] != want || targets["new"] != "one" || targets["other"] != "two" {
				t.Fatalf("claim %q produced targets %v", claim, targets)
			}
		}
	}
}

func TestUniqueCapacityConflictSurvivesProjection(t *testing.T) {
	a := observed("alpha", "one")
	hidden := observed("alpha", "two")
	hidden.Epistemic.VerifiedBy = models.VerifiedByMesh
	for _, pin := range []string{"two", ""} {
		pinned := a
		pinned.ReservationNameClaims = map[string]string{"ALPHA": pin}
		for _, rows := range [][]models.NodeFacts{{a, hidden}, {hidden, a}, {pinned}} {
			s := snapshot.Build(rows)
			if len(s.Nodes) != 1 || s.Summary.TotalRAMMB != 0 || s.ReservationTargets["alpha"] != "" {
				t.Fatalf("hidden conflict: %+v", s.Summary)
			}
			data, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var cached models.ClusterSnapshot
			if err = json.Unmarshal(data, &cached); err != nil {
				t.Fatal(err)
			}
			if placement.SelectBestNode(models.TaskRequirements{}, cached.Nodes, nil).OK {
				t.Fatal("cached conflict became eligible")
			}
			l := reservation.NewLedger(reservation.DefaultLimits(), nil)
			l.SetNodeLimits(cached.Nodes)
			if l.AllocatableRAM("alpha") != 0 {
				t.Fatal("serialized conflict regained ordinary capacity")
			}
		}
	}
	hidden.Identity = a.Identity
	if s := snapshot.Build([]models.NodeFacts{hidden, a}); len(s.Nodes) != 1 || s.Summary.TotalRAMMB != 16384 || s.Nodes[0].ReservationTargetID != "one" {
		t.Fatalf("matching learned duplicate: %+v", s.Summary)
	}
}
