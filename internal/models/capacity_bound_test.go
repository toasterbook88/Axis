package models

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCapacityViewBoundsPersistedConflictReason(t *testing.T) {
	long := strings.Repeat("é", 4096) // multi-byte, so a byte cut could split a rune
	in := []NodeFacts{{Name: "alpha", Status: StatusComplete, CapacityConflict: long,
		Resources: &Resources{RAMTotalMB: 8192, RAMFreeMB: 4096}}}

	got := CapacityView(in)[0].CapacityConflict
	if got == "" || len(got) > maxCapacityConflictLen || !utf8.ValidString(got) {
		t.Fatalf("reason not bounded to a valid string of at most %d bytes: len=%d valid=%v", maxCapacityConflictLen, len(got), utf8.ValidString(got))
	}
	if in[0].CapacityConflict != long {
		t.Fatal("CapacityView must not mutate its input")
	}

	s := &ClusterSnapshot{Nodes: in}
	s.RecheckCapacity()
	for _, w := range s.Warnings {
		if w.Kind == "identity_conflict" && len(w.Message) > maxCapacityConflictLen+len("capacity excluded: ") {
			t.Fatalf("warning carries an unbounded reason: %d bytes", len(w.Message))
		}
	}
	if s.Nodes[0].CapacityEligible() {
		t.Fatal("a capped reason must still exclude the node")
	}
}

func TestRecheckCapacityRebuildsPersistedConflictWarnings(t *testing.T) {
	long := strings.Repeat("x", 4096)
	s := &ClusterSnapshot{
		Nodes: []NodeFacts{{Name: "alpha", Status: StatusComplete, CapacityConflict: long,
			Resources: &Resources{RAMTotalMB: 8192}}},
		Warnings: []Warning{
			{Node: "alpha", Kind: "identity_conflict", Message: "capacity excluded: " + long},
			{Node: "gone", Kind: "identity_conflict", Message: "capacity excluded: duplicate stable ID"},
			{Node: "alpha", Kind: "ram_pressure", Message: "unrelated"},
		},
	}
	s.RecheckCapacity()

	var conflicts []Warning
	unrelated := false
	for _, w := range s.Warnings {
		switch w.Kind {
		case "identity_conflict":
			conflicts = append(conflicts, w)
		case "ram_pressure":
			unrelated = true
		}
	}
	if len(conflicts) != 1 || conflicts[0].Node != "alpha" {
		t.Fatalf("want one identity_conflict warning for alpha, rebuilt from the rechecked rows: %+v", conflicts)
	}
	if len(conflicts[0].Message) > maxCapacityConflictLen+len("capacity excluded: ") {
		t.Fatalf("persisted warning not bounded: %d bytes", len(conflicts[0].Message))
	}
	if !unrelated {
		t.Fatal("warnings of other kinds must be kept")
	}
}

func TestRecheckCapacityIgnoresStaleTargetOnUnobservedRow(t *testing.T) {
	s := &ClusterSnapshot{Nodes: []NodeFacts{
		{Name: "delta", Status: StatusUnreachable, ReservationTargetID: "id-x"},
		{Name: "alpha", Status: StatusComplete, Identity: NewNodeIdentity("one", "fixture"),
			ReservationTargetID: "id-x", Resources: &Resources{RAMTotalMB: 8192}},
	}}
	s.RecheckCapacity()

	if got := s.Nodes[0].CapacityConflict; got != "" {
		t.Fatalf("a row that observed nothing cannot contradict its target: %q", got)
	}
	if got := s.Nodes[1].CapacityConflict; got != "target does not match observation" {
		t.Fatalf("an observed row with another target must still conflict: %q", got)
	}
	for _, w := range s.Warnings {
		if w.Kind == "identity_conflict" && w.Node == "delta" {
			t.Fatalf("unexpected conflict warning for the unobserved row: %+v", w)
		}
	}
}

func TestCapacityViewBoundsReasonWithoutRuneStart(t *testing.T) {
	in := []NodeFacts{{Name: "alpha", Status: StatusComplete, CapacityConflict: strings.Repeat("\x80", 200),
		Resources: &Resources{RAMTotalMB: 8192}}}
	got := CapacityView(in)[0]
	if got.CapacityConflict == "" || len(got.CapacityConflict) > maxCapacityConflictLen || !utf8.ValidString(got.CapacityConflict) {
		t.Fatalf("reason not replaced by a bounded valid string: len=%d %q", len(got.CapacityConflict), got.CapacityConflict)
	}
	if got.CapacityEligible() {
		t.Fatal("the node must stay excluded")
	}
}

func TestCapacityViewKeepsShortConflictReason(t *testing.T) {
	in := []NodeFacts{{Name: "alpha", Status: StatusComplete, CapacityConflict: "duplicate stable ID",
		Resources: &Resources{RAMTotalMB: 8192}}}
	if got := CapacityView(in)[0].CapacityConflict; got != "duplicate stable ID" {
		t.Fatalf("short reason changed: %q", got)
	}
}
