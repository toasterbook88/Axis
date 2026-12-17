package modelplan

import (
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestUniqueCapacityIntentRejectsNormalizedNameCollision(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	snapshot.Nodes[1].Name = " NODE-CUDA "
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Selected != nil {
		t.Fatalf("conflicting name selected: %+v, %v", plan.Selected, err)
	}
}

func TestIntentUnnamedAndReservedPortsStayUnchecked(t *testing.T) {
	for _, endpoints := range []*models.LocalEndpoints{
		{Candidates: []models.LocalEndpointCandidate{{Port: 8080, Reason: "no-model"}}},
		{SkippedReserved: []int{8080}},
	} {
		intent, evidence, snapshot, now := enginePlanFixture(t)
		snapshot.Nodes[0].LocalEndpoints = endpoints
		plan, err := PlanEngine(intent, evidence, snapshot, now)
		if err != nil || plan.Selected == nil || plan.Selected.ReceiptID != "receipt-cuda" {
			t.Fatalf("unchecked port observation refused the launch: selected=%+v err=%v", plan.Selected, err)
		}
	}
	intent, evidence, snapshot, now := enginePlanFixture(t)
	snapshot.Nodes[0].LocalEndpoints = &models.LocalEndpoints{Confirmed: []models.LocalEndpoint{{Port: 8080}}}
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	got := candidateByID(t, plan, "receipt-cuda")
	if err != nil || got.Status != engineRefused || got.Reason != "listener port is occupied" {
		t.Fatalf("confirmed listener must refuse the launch: %+v, %v", got, err)
	}
}

func TestIntentRefusesKnownOllamaListener(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	evidence.Receipts = evidence.Receipts[:1]
	snapshot.Nodes[0].Ollama = &models.OllamaInfo{
		Installed: true, Running: true, Listening: true, Port: evidence.Receipts[0].Profile.Port,
	}
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Status != "no-selection" || plan.Candidates[0].Reason != "listener port is occupied" {
		t.Fatalf("known Ollama listener: status=%q candidate=%q err=%v", plan.Status, plan.Candidates[0].Reason, err)
	}
}

func TestIntentIdentityBindsVRAMWhenHostCapacityRefuses(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	snapshot.Nodes[0].Resources.RAMFreeMB = 1000
	a, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || a.Selected == nil || a.Selected.NodeID != "physical-metal" {
		t.Fatalf("baseline: %v, %v", a, err)
	}
	snapshot.Nodes[0].Resources.GPUs[0].VRAMFreeMB = int(*evidence.Receipts[0].Device.FreeMB) - 1
	b, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || b.Selected == nil || b.Selected.NodeID != a.Selected.NodeID || a.ID == b.ID {
		t.Fatalf("same decision identity for a 1 MB change in measured CUDA capacity: equal=%v err=%v", a.ID == b.ID, err)
	}
}

func TestIntentRequiresExplicitCapabilities(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	intent.RequiredCapabilities = nil
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if !errors.Is(err, ErrInvalidIntent) {
		t.Fatalf("missing required_capabilities: status=%q err=%v", plan.Status, err)
	}
	intent.RequiredCapabilities = []string{}
	plan, err = PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Status != engineQualified {
		t.Fatalf("explicit empty required_capabilities: status=%q err=%v", plan.Status, err)
	}
}

func TestIntentRejectsConflictingContentForOnePath(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	original := evidence.Receipts[0]
	conflicting := original
	conflicting.ID = "conflicting-content"
	conflicting.Artifact.SHA256 = fixtureDigest("1")
	conflicting.Engine.SHA256 = fixtureDigest("2")
	intent.ArtifactDigests = append(intent.ArtifactDigests, conflicting.Artifact.SHA256)
	evidence.Receipts = []ProfileReceipt{original, conflicting}
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrInvalidIntent) {
		t.Fatalf("current receipts with conflicting content digests: %v, want ErrInvalidIntent", err)
	}
}

func TestIntentUsesLowerCurrentDeviceReadingAcrossProfiles(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	old := evidence.Receipts[0]
	newer := old
	newer.ID = "newer-low"
	newer.Device = new(*old.Device)
	newer.Device.FreeMB = new(int64(4000))
	newer.Device.ObservedAt = old.Device.ObservedAt.Add(time.Second)
	newer.Profile.BatchSize++
	evidence.Receipts = []ProfileReceipt{old, newer}
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Selected != nil {
		t.Fatalf("newer 4000 MB reading for device did not prevent selection: status=%s selected=%+v error=%v", plan.Status, plan.Selected, err)
	}
	evidence.Receipts[1].ExpiresAt = now.Add(-time.Nanosecond)
	plan, err = PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Selected == nil || plan.Selected.ReceiptID != old.ID {
		t.Fatalf("expired device reading affected current selection: %+v, %v", plan.Selected, err)
	}
}
