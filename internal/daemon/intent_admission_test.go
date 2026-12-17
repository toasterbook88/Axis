package daemon

import (
	"os"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshot"
	"github.com/toasterbook88/axis/internal/snapshotview"
)

func TestAdmissionRequiresTheCommittedLeaseNameInCurrentView(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	payload := []byte(`{"entries":[{"id":"existing","node":"old","target_stable_id":"target-a","ram_mb":1024}]}`)
	if err := os.WriteFile(reservation.Path(), payload, 0600); err != nil {
		t.Fatal(err)
	}
	node := func(name, stableID string, configured bool) models.NodeFacts {
		n := models.NodeFacts{Name: name, CollectedAt: time.Now(), Identity: models.NewNodeIdentity(stableID, "fixture"), Status: models.StatusComplete}
		if configured {
			n.Role = "worker"
		}
		return n
	}
	current := []models.NodeFacts{node("replacement", "target-a", true), node("old", "target-b", true)}
	published := publicationAdmission(snapshot.Build(current))
	if published == nil || published.Nodes["target-a"].RAMMB != 1024 || published.Nodes["target-b"].RAMMB != 0 {
		t.Fatalf("historical hold moved to a different physical node: %+v", published)
	}
	if got := publicationAdmission(snapshot.Build(current[:1])); got != nil {
		t.Fatalf("published an admission with a missing lease alias: %+v", got)
	}
	owner, alias := current[0], node("old", "target-a", false)
	owner.Resources = &models.Resources{RAMTotalMB: 8192}
	s := snapshot.Build([]models.NodeFacts{alias, owner})
	if got := publicationAdmission(s); got == nil || got.Nodes["target-a"].RAMMB != 1024 || s.Summary.TotalRAMMB != 8192 || len(s.Nodes) != 1 {
		t.Fatalf("lost lease alias or double-counted capacity: %+v, %+v", got, s.Summary)
	}
	clone := owner
	clone.Name = "clone"
	if s := snapshot.Build([]models.NodeFacts{owner, alias, clone}); s.ReservationTargets["old"] != "" {
		t.Fatal("retained alias for conflicting target")
	}
	// The lease's original target is present, but its old name now aliases
	// another owner. A later conflict on that owner must revoke the alias.
	other := current[1]
	other.Name, other.Resources = "other", owner.Resources
	duplicate := other
	duplicate.Name, duplicate.ReservationTargetID = "duplicate", "target-b"
	reused := node("old", "target-b", false)
	unrelated := node("unrelated", "target-a", false)
	rows := []models.NodeFacts{owner, other, reused, unrelated}
	raw := snapshot.Build(rows)
	if publicationAdmission(raw) == nil || raw.ReservationTargets["old"] != "target-b" {
		t.Fatal("missing initial alias for current owner")
	}
	raw.Nodes = append(raw.Nodes, duplicate)
	snapshotview.ApplyReservationEntries(raw, nil, nil, true)
	fresh := snapshot.Build(append(rows, duplicate))
	for _, view := range []*models.ClusterSnapshot{raw, fresh} {
		if view.ReservationTargets["old"] != "" || view.ReservationTargets["unrelated"] != "target-a" || publicationAdmission(view) != nil {
			t.Fatalf("incorrect alias admission after conflict: %v", view.ReservationTargets)
		}
	}
	alias.Status = models.StatusPartial
	if got := publicationAdmission(snapshot.Build([]models.NodeFacts{owner, alias})); got != nil {
		t.Fatal("partial alias authorized admission")
	}
	ambiguous := append(current, node("old", "target-a", false))
	if got := publicationAdmission(snapshot.Build(ambiguous)); got != nil {
		t.Fatalf("published an admission with an ambiguous lease alias: %+v", got)
	}
}
