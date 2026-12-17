package daemon

import (
	"os"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshot"
)

func TestAdmissionRequiresTheCommittedLeaseNameInCurrentView(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	payload := []byte(`{"entries":[{"id":"existing","node":"old","target_stable_id":"target-a","ram_mb":1024}]}`)
	if err := os.WriteFile(reservation.Path(), payload, 0600); err != nil {
		t.Fatal(err)
	}
	node := func(name, stableID string, configured bool) models.NodeFacts {
		n := models.NodeFacts{Name: name, Identity: models.NewNodeIdentity(stableID, "fixture"), Status: models.StatusComplete}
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
	alias.Status = models.StatusPartial
	if got := publicationAdmission(snapshot.Build([]models.NodeFacts{owner, alias})); got != nil {
		t.Fatal("partial alias authorized admission")
	}
	ambiguous := append(current, node("old", "target-a", false))
	if got := publicationAdmission(snapshot.Build(ambiguous)); got != nil {
		t.Fatalf("published an admission with an ambiguous lease alias: %+v", got)
	}
}
