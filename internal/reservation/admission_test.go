package reservation

import (
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

func TestAdmissionRequiresCommittedValidLedger(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	if _, err := ReadAdmission(); err == nil {
		t.Fatal("a missing ledger established zero commitments")
	}
	for _, body := range []string{
		`{}`, `{"entries":null}`, `{"entries":[null]}`, `{"entries":[],"entries":[]}`,
		`{"entries":[{"id":"one","node":"old","target_stable_id":"target-a"}]}`,
		`{"entries":[{"id":"one","node":"old","target_stable_id":"target-a","ram_mb":null}]}`,
		`{"entries":[{"id":"one","node":"old","target_stable_id":"target-a","ram_mb":1,"vram_mb":null}]}`,
		`{"entries":[{"id":"same","node":"old","target_stable_id":"target-a","ram_mb":99},{"id":"same","node":"old","target_stable_id":"target-a","ram_mb":22}]}`,
		`{"entries":[{"id":"one","node":"old","ram_mb":99}]}`,
		`{"entries":[{"id":"one","node":"old","target_stable_id":"target-a","ram_mb":-1}]}`,
		`{"entries":[{"id":"one","node":"old","target_stable_id":"target-a","ram_mb":9223372036854775807},{"id":"two","node":"old","target_stable_id":"target-a","ram_mb":1}]}`,
	} {
		if err := os.WriteFile(Path(), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadAdmission(); err == nil {
			t.Errorf("invalid ledger accepted: %s", body)
		}
		got, err := os.ReadFile(Path())
		if err != nil || string(got) != body {
			t.Fatalf("admission read changed the ledger: %q, %v", got, err)
		}
		if _, err := os.Stat(Path() + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("read created a ledger lock: %v", err)
		}
	}
	if err := os.WriteFile(Path(), []byte(`{"entries":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAdmission()
	if err != nil || got.Digest == "" || len(got.Nodes) != 0 {
		t.Fatalf("explicit empty ledger = %+v, %v", got, err)
	}
}

func TestAdmissionChargesOriginalPhysicalTargetAfterNameReuse(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "first")
	ledger := NewLedger(DefaultLimits(), nil)
	now := time.Date(2042, 4, 3, 2, 1, 0, 0, time.UTC)
	ledger.now = func() time.Time { return now }
	node := func(name, id string) models.NodeFacts {
		return models.NodeFacts{
			Name: name, CollectedAt: now, Identity: &models.NodeIdentity{StableID: id}, Status: models.StatusComplete, ReservationTargetID: id,
			Resources: &models.Resources{RAMTotalMB: 8192},
		}
	}

	ledger.SetNodeLimits([]models.NodeFacts{node("old", "target-a")})
	first, err := reserveLegacyVRAM(ledger, Entry{ID: "first", Node: "old", RAMMB: 1024, VRAMMB: 64})
	if err != nil || first.TargetStableID != "target-a" {
		t.Fatalf("first reservation = %+v, %v", first, err)
	}
	now = now.Add(time.Hour)
	before, err := ReadAdmission()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(), []byte(`{"entries":[{"id":"first","node":"old","target_stable_id":"target-a","ram_mb":1024,"vram_mb":64,"last_heartbeat":"2042-04-03T02:02:00Z"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	heartbeat, err := ReadAdmission()
	if err != nil || heartbeat.Digest != before.Digest {
		t.Fatalf("a heartbeat changed the admission digest: %+v, %v", heartbeat, err)
	}
	ledger.SetNodeLimits([]models.NodeFacts{node("new", "target-a"), node("old", "target-b")})
	if _, err := ledger.Reserve(Entry{ID: "stale-plan", Node: "old", TargetStableID: "target-a", RAMMB: 512}); err == nil {
		t.Fatal("stale target identity accepted")
	}
	if _, err := ledger.Reserve(Entry{ID: "second", Node: "old", RAMMB: 512}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadAdmission()
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest == before.Digest || !reflect.DeepEqual(got.Nodes["target-a"], models.NodeAdmissionCommitment{RAMMB: 1024, VRAMMB: 64}) ||
		!reflect.DeepEqual(got.Nodes["target-b"], models.NodeAdmissionCommitment{RAMMB: 512}) {
		t.Fatalf("expected both physical commitments outside legacy parent credit: %+v", got)
	}
}
