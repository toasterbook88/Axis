package models

import (
	"slices"
	"strings"
)

func (n NodeFacts) ObservedStableID() string {
	if n.Identity == nil {
		return ""
	}
	return NormalizeStableID(n.Identity.StableID)
}

// CapacityEligible applies after CapacityView checks the full observation set.
func (n NodeFacts) CapacityEligible() bool {
	return n.Status == StatusComplete && n.Resources != nil && n.CapacityConflict == ""
}

// CapacityView checks names and observed identities independently. Count even
// incomplete or already disputed rows, or one conflict can hide another.
// The result can share unchanged observations with the input. Callers that
// mutate rows must own the input or clone it first.
func CapacityView(nodes []NodeFacts) []NodeFacts {
	names := make(map[string]int, len(nodes))
	ids := make(map[string]int, len(nodes))
	claims := make(map[string]string)
	for i := range nodes {
		n := &nodes[i]
		names[strings.ToLower(strings.TrimSpace(n.Name))]++
		if id := n.ObservedStableID(); id != "" {
			ids[id]++
		}
		for name, id := range n.ReservationNameClaims {
			MergeReservationNameClaim(claims, name, id)
		}
	}
	var view []NodeFacts
	for i := range nodes {
		n := &nodes[i]
		name := strings.ToLower(strings.TrimSpace(n.Name))
		id := n.ObservedStableID()
		claim, claimed := claims[name]
		reason := n.CapacityConflict
		switch {
		case reason != "":
		case name == "" || names[name] > 1:
			reason = "missing or duplicate node name"
		case ids[id] > 1:
			reason = "duplicate stable ID"
		case claimed && (claim == "" || claim != id):
			reason = "unresolved name claim"
		case n.ReservationTargetID != "" && n.ReservationTargetID != id:
			reason = "target does not match observation"
		}
		if reason == "" && n.Status == StatusComplete && n.Resources != nil {
			continue
		}
		if reason == n.CapacityConflict && n.ReservationTargetID == "" && n.RAMAllocatableMB == 0 && (n.Resources == nil || n.Resources.RAMAllocatableMB == 0) {
			continue
		}
		if view == nil {
			view = slices.Clone(nodes)
		}
		dst := &view[i]
		dst.CapacityConflict = reason
		if reason != "" || n.Status != StatusComplete {
			dst.ReservationTargetID = ""
		}
		dst.RAMAllocatableMB = 0
		if dst.Resources != nil && dst.Resources.RAMAllocatableMB != 0 {
			res := *dst.Resources
			res.RAMAllocatableMB = 0
			dst.Resources = &res
		}
	}
	if view != nil {
		return view
	}
	return nodes
}

// RecheckCapacity restricts an assembled or cached snapshot without
// retimestamping it or inferring new bindings or ledger commitments.
func (s *ClusterSnapshot) RecheckCapacity() {
	for i := range s.Nodes {
		n := &s.Nodes[i]
		if n.Status == StatusComplete && n.ObservedStableID() != "" && n.ReservationTargetID == "" && n.CapacityConflict == "" {
			n.CapacityConflict = "missing reservation binding"
		}
	}
	s.Nodes = CapacityView(s.Nodes)
	var total, free, reservable, allocatable int64
	restricted := false
	for _, n := range s.Nodes {
		if n.CapacityConflict != "" {
			s.Status = SnapshotDegraded
			AppendWarningIfMissing(s, Warning{Node: n.Name, Kind: "identity_conflict", Message: "capacity excluded: " + n.CapacityConflict})
		}
		if !n.CapacityEligible() {
			if s.ReservationTargets != nil && n.ReservationTargetID == "" {
				s.ReservationTargets[strings.ToLower(strings.TrimSpace(n.Name))] = ""
			}
			restricted = true
			continue
		}
		total += n.Resources.RAMTotalMB
		free += n.Resources.RAMFreeMB
		reservable += n.ReservableRAM()
		allocatable += n.RAMAllocatableMB
	}
	if restricted {
		s.Summary.TotalRAMMB = total
		s.Summary.TotalFreeRAMMB = free
		s.Summary.TotalReservableMB = min(s.Summary.TotalReservableMB, reservable)
		s.Summary.TotalAllocatableMB = min(s.Summary.TotalAllocatableMB, allocatable)
	}
}
