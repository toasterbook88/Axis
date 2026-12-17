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

func TestCapacityViewKeepsShortConflictReason(t *testing.T) {
	in := []NodeFacts{{Name: "alpha", Status: StatusComplete, CapacityConflict: "duplicate stable ID",
		Resources: &Resources{RAMTotalMB: 8192}}}
	if got := CapacityView(in)[0].CapacityConflict; got != "duplicate stable ID" {
		t.Fatalf("short reason changed: %q", got)
	}
}
