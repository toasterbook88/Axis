package models

import (
	"slices"
	"strings"
	"unicode/utf8"
)

func (n NodeFacts) ObservedStableID() string {
	if n.Identity == nil {
		return ""
	}
	return NormalizeStableID(n.Identity.StableID)
}

// ObservesIdentity reports whether a row is evidence about who answers to
// its name: a complete collection, or any row that reported a stable ID. An
// unreachable or partial row without an ID observed nothing, so it is "not
// observed", never a contradiction.
func (n NodeFacts) ObservesIdentity() bool {
	return n.Status == StatusComplete || n.ObservedStableID() != ""
}

// CapacityEligible applies after CapacityView checks the full observation set.
func (n NodeFacts) CapacityEligible() bool {
	return n.Status == StatusComplete && n.Resources != nil && n.CapacityConflict == "" && n.CapacityUnavailable == ""
}

// maxCapacityConflictLen bounds a persisted exclusion reason. Producers write
// short fixed strings; a cached or daemon snapshot read back is not trusted
// to, so readers cap it before it reaches warnings or output.
const maxCapacityConflictLen = 128

func boundCapacityConflict(reason string) string {
	if len(reason) <= maxCapacityConflictLen {
		return reason
	}
	cut := maxCapacityConflictLen
	for cut > 0 && !utf8.RuneStart(reason[cut]) {
		cut--
	}
	if cut == 0 {
		// No rune starts in range, so no prefix is valid text. The row
		// still conflicts; say so without echoing the bytes.
		return "invalid conflict reason"
	}
	return reason[:cut]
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
		reason := boundCapacityConflict(n.CapacityConflict)
		switch {
		case reason != "":
		case name == "" || names[name] > 1:
			reason = "missing or duplicate node name"
		case ids[id] > 1:
			reason = "duplicate stable ID"
		// Contradictory claims always conflict. A row that observed nothing
		// cannot contradict a single claim; it already has no capacity.
		case claimed && (claim == "" || (claim != id && n.ObservesIdentity())):
			reason = "unresolved name claim"
		case n.ReservationTargetID != "" && n.ReservationTargetID != id && n.ObservesIdentity():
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

// RestrictReservationTargets only revokes bindings. After CapacityView each
// surviving target has one owner. Its own name can still carry a historical
// charge without resource readings, but a suppressed alias needs an eligible
// owner. Recheck those aliases even though they have no visible row.
func RestrictReservationTargets(rows []NodeFacts, targets map[string]string) {
	if len(targets) == 0 {
		return
	}
	owners := make(map[string]*NodeFacts, len(rows))
	for i := range rows {
		n := &rows[i]
		name := strings.ToLower(strings.TrimSpace(n.Name))
		if targets[name] != n.ReservationTargetID {
			targets[name] = ""
		}
		// A new claim may dispute a suppressed name without changing the
		// visible owner's identity. A claim alone cannot add an alias.
		for alias, claimed := range n.ReservationNameClaims {
			alias = strings.ToLower(strings.TrimSpace(alias))
			if id := targets[alias]; id != "" && id != NormalizeStableID(claimed) {
				targets[alias] = ""
			}
		}
		if n.ReservationTargetID != "" {
			owners[n.ReservationTargetID] = n
		}
	}
	for name, id := range targets {
		owner := owners[id]
		if owner == nil || (!owner.CapacityEligible() && name != strings.ToLower(strings.TrimSpace(owner.Name))) {
			targets[name] = ""
		}
	}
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
	RestrictReservationTargets(s.Nodes, s.ReservationTargets)
	// Every identity_conflict warning derives from a row's reason. Rebuild
	// them from the rechecked rows so a persisted copy can neither carry an
	// unbounded reason nor outlive the conflict it reported.
	s.Warnings = slices.DeleteFunc(slices.Clone(s.Warnings), func(w Warning) bool { return w.Kind == "identity_conflict" })
	var total, free, reservable, allocatable int64
	restricted := false
	for _, n := range s.Nodes {
		if n.CapacityConflict != "" {
			s.Status = SnapshotDegraded
			AppendWarningIfMissing(s, Warning{Node: n.Name, Kind: "identity_conflict", Message: "capacity excluded: " + n.CapacityConflict})
		}
		if !n.CapacityEligible() {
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
