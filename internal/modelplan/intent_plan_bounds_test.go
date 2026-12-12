package modelplan

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func candidateStatus(t *testing.T, plan EnginePlan, receiptID string) string {
	t.Helper()
	for _, c := range plan.Candidates {
		if c.ReceiptID == receiptID {
			return c.Status
		}
	}
	t.Fatalf("no candidate for receipt %s in %+v", receiptID, plan.Candidates)
	return ""
}

func receiptIndex(t *testing.T, e Evidence, id string) int {
	t.Helper()
	i := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == id })
	if i < 0 {
		t.Fatalf("fixture has no receipt %s", id)
	}
	return i
}

// The receipt age bound is inclusive: a receipt exactly ReceiptMaxAge old
// still qualifies, and one nanosecond older is unknown, not an error.
func TestPlanEngineReceiptAgeBoundIsInclusive(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	i := receiptIndex(t, evidence, "receipt-metal")
	maxAge := time.Duration(evidence.Policy.ReceiptMaxAgeSeconds) * time.Second
	evidence.Receipts[i].CapturedAt = now.Add(-maxAge)
	evidence.Receipts[i].ExpiresAt = now
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || candidateStatus(t, plan, "receipt-metal") != engineQualified {
		t.Fatalf("receipt at exactly its max age: err %v, plan %+v", err, plan)
	}
	evidence.Receipts[i].CapturedAt = now.Add(-maxAge - time.Nanosecond)
	plan, err = PlanEngine(intent, evidence, snapshot, now)
	if err != nil || candidateStatus(t, plan, "receipt-metal") != engineUnknown {
		t.Fatalf("receipt one tick past its max age: err %v, plan %+v", err, plan)
	}
}

// Publication times out of order are a publication failure (exit 6); a
// publication exactly at its max age is accepted.
func TestPlanEnginePublicationTimeOrdering(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	pub := snapshot.Publication
	observed, assembled := pub.Facts.ObservedAt, pub.AssembledAt

	pub.Facts.ObservedAt = assembled.Add(time.Nanosecond)
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("facts observed after assembly: err %v, want ErrEnginePublication", err)
	}
	pub.Facts.ObservedAt = observed
	pub.AssembledAt = now.Add(time.Nanosecond)
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("assembled after now: err %v, want ErrEnginePublication", err)
	}
	maxAge := time.Duration(evidence.Policy.PublicationMaxAgeSeconds) * time.Second
	pub.Facts.ObservedAt, pub.AssembledAt = now.Add(-maxAge), now.Add(-maxAge)
	if _, err := PlanEngine(intent, evidence, snapshot, now); err != nil {
		t.Fatalf("publication at exactly its max age: err %v, want accepted", err)
	}
	pub.Facts.ObservedAt = now.Add(-maxAge - time.Nanosecond)
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("publication one tick past its max age: err %v, want ErrEnginePublication", err)
	}
}

// A receipt that expires before it was captured makes the bundle invalid
// (exit 2), the same class as a capture in the future.
func TestPlanEngineRefusesExpiryBeforeCapture(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	i := receiptIndex(t, evidence, "receipt-metal")
	evidence.Receipts[i].ExpiresAt = evidence.Receipts[i].CapturedAt.Add(-time.Nanosecond)
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrInvalidIntent) {
		t.Fatalf("expiry before capture: err %v, want ErrInvalidIntent", err)
	}
}

// Every ordering of three candidates in two comparability groups (a
// measured and a canary-only Metal profile, plus CUDA) yields the same plan
// identity and candidate order.
func TestPlanEngineIsIndependentOfCandidateOrder(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	canary := evidence.Receipts[receiptIndex(t, evidence, "receipt-metal")]
	canary.ID = "receipt-metal-canary"
	canary.Profile.ID = "small-batch"
	canary.Profile.BatchSize = 256
	canary.Performance = nil
	evidence.Receipts = append(evidence.Receipts, canary)

	base, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil {
		t.Fatal(err)
	}
	if got := candidateStatus(t, base, "receipt-metal-canary"); got != engineCanary {
		t.Fatalf("fixture canary candidate status %q, want %q", got, engineCanary)
	}
	order := func(p EnginePlan) []string {
		var ids []string
		for _, c := range p.Candidates {
			ids = append(ids, c.ReceiptID)
		}
		return ids
	}
	want := order(base)
	perms := [][]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}}
	original := slices.Clone(evidence.Receipts)
	for _, p := range perms {
		for k, j := range p {
			evidence.Receipts[k] = original[j]
		}
		slices.Reverse(snapshot.Nodes)
		got, err := PlanEngine(intent, evidence, snapshot, now)
		if err != nil || got.ID != base.ID || !slices.Equal(order(got), want) {
			t.Fatalf("permutation %v: id %s want %s, order %v want %v, err %v", p, got.ID, base.ID, order(got), want, err)
		}
	}
}

// Apple unified memory is one pool: a reservation's vram_mb is charged
// against it alongside ram_mb, so a VRAM-only commitment still consumes the
// memory a Metal candidate needs.
func TestPlanEngineChargesVRAMCommitmentsAgainstUnifiedMemory(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	var reservable int64
	for _, n := range snapshot.Nodes {
		if n.Identity.StableID == "physical-metal" {
			reservable = n.ReservableRAM()
		}
	}
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || candidateStatus(t, plan, "receipt-metal") != engineQualified {
		t.Fatalf("baseline metal candidate: %v, %+v", err, plan)
	}
	snapshot.Publication.Ledger.Admission.Nodes["physical-metal"] = models.NodeAdmissionCommitment{RAMMB: 1, VRAMMB: reservable - 1024}
	refreshFixtureAdmission(t, snapshot)
	plan, err = PlanEngine(intent, evidence, snapshot, now)
	if err != nil || candidateStatus(t, plan, "receipt-metal") != engineRefused {
		t.Fatalf("VRAM commitment on unified memory was not charged: %v, %+v", err, plan.Candidates)
	}
}

// A profile label does not separate launch configurations: a failed receipt
// with identical launch settings under another profile ID still conflicts
// with the success, and neither label can be selected.
func TestPlanEngineConflictIgnoresProfileLabel(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	metal := receiptIndex(t, e, "receipt-metal")
	failed := e.Receipts[metal]
	failed.ID = "receipt-metal-relabelled-failure"
	failed.Profile.ID = "renamed-profile"
	failed.Failed = true
	e.Receipts = append(e.Receipts, failed)
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected == nil || plan.Selected.Profile.Accelerator != models.AcceleratorCUDA {
		t.Fatalf("unrelated candidate must still be selected: %+v, %v", plan, err)
	}
	for _, id := range []string{"receipt-metal", "receipt-metal-relabelled-failure"} {
		if got := candidateStatus(t, plan, id); got != engineRefused {
			t.Fatalf("%s status %q, want refused for conflicting evidence", id, got)
		}
	}
}
