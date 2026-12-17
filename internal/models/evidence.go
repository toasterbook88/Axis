package models

import (
	"slices"
	"time"
)

const (
	CoreMaxAge         = 90 * time.Second
	RuntimeMaxAge      = 120 * time.Second
	RuntimeObserved    = "observed"
	RuntimeUnavailable = "unavailable"
	RuntimeExpired     = "expired"
)

// RuntimeEvidence covers positive findings from one direct collection. A
// missing tool or endpoint is not proof of absence or a free port.
type RuntimeEvidence struct {
	ObservedAt time.Time `json:"observed_at" yaml:"observed_at"`
	Coverage   string    `json:"coverage" yaml:"coverage"`
}

// RecordDirectRuntime uses the start of the direct sweep as a conservative
// lower bound. GPU and tool measurements can arrive in the first bundle.
// Never call this on a cached value or advance it at the end of a scan.
func (n *NodeFacts) RecordDirectRuntime(collectionErr error) {
	coverage := RuntimeObserved
	if collectionErr != nil || n.CollectedAt.IsZero() {
		coverage = RuntimeUnavailable
	}
	n.RuntimeEvidence = RuntimeEvidence{ObservedAt: n.CollectedAt, Coverage: coverage}
}

// EvidenceCurrent uses a half-open interval. Neither a future clock nor
// an omitted timestamp can establish that an observation is current.
func EvidenceCurrent(at, now time.Time, limit time.Duration) bool {
	return !at.IsZero() && !now.Before(at) && now.Before(at.Add(limit))
}

func (r RuntimeEvidence) Current(now time.Time) bool {
	return r.Coverage == RuntimeObserved && EvidenceCurrent(r.ObservedAt, now, RuntimeMaxAge)
}

func (n NodeFacts) CoreIssue(now time.Time) string {
	switch {
	case n.CapacityUnavailable != "":
		return n.CapacityUnavailable
	case n.CollectedAt.IsZero():
		return "missing core observation time"
	case n.CollectedAt.After(now):
		return "core observation from the future"
	case !EvidenceCurrent(n.CollectedAt, now, CoreMaxAge):
		return "expired core observation"
	case n.Resources == nil || n.Resources.RAMTotalMB <= 0 || n.Resources.RAMFreeMB < 0 || n.Resources.RAMFreeMB > n.Resources.RAMTotalMB:
		return "incomplete core memory evidence"
	}
	return ""
}

// ProjectedAt returns a restricted value without changing the source. A
// shallow copy of Resources is sufficient because nested values are removed,
// never edited. Preserve contact, identity and historical reservation charges.
func (n NodeFacts) ProjectedAt(now time.Time) NodeFacts {
	if n.Status == StatusComplete {
		n.CapacityUnavailable = n.CoreIssue(now)
	}
	runtimeOK := n.RuntimeEvidence.Current(now)
	if n.CapacityUnavailable != "" {
		n.RAMAllocatableMB = 0
	}
	if !runtimeOK || n.CapacityUnavailable != "" {
		if n.Resources != nil {
			res := *n.Resources
			if !runtimeOK {
				res.GPUs = nil
				res.GPUUtilPercent = nil
			}
			if n.CapacityUnavailable != "" {
				res.RAMAllocatableMB = 0
			}
			n.Resources = &res
		}
	}
	if !runtimeOK {
		if n.RuntimeEvidence.Coverage == RuntimeObserved {
			n.RuntimeEvidence.Coverage = RuntimeExpired
		} else if n.Status == StatusComplete && n.RuntimeEvidence.Coverage != RuntimeExpired {
			n.RuntimeEvidence.Coverage = RuntimeUnavailable
		}
		n.Tools = nil
		n.Ollama = nil
		n.AppleFM = nil
		n.TurboQuant = nil
		n.ResidentModels = nil
		n.LocalEndpoints = nil
		n.DiskWeights = nil
	}
	return n
}

// ProjectEvidence is for private snapshots. Never change the audit timestamp,
// publication metadata or the committed charge total.
func (s *ClusterSnapshot) ProjectEvidence(now time.Time) {
	if s == nil {
		return
	}
	for i := range s.Nodes {
		n := s.Nodes[i].ProjectedAt(now)
		s.Nodes[i] = n
		if n.CapacityUnavailable != "" {
			s.Status = SnapshotDegraded
			AppendWarningIfMissing(s, Warning{Kind: "core_evidence", Node: n.Name, Message: n.CapacityUnavailable})
		}
		if n.RuntimeEvidence.Coverage == RuntimeExpired || n.RuntimeEvidence.Coverage == RuntimeUnavailable {
			AppendWarningIfMissing(s, Warning{Kind: "runtime_evidence", Node: n.Name, Message: "runtime evidence " + n.RuntimeEvidence.Coverage})
		}
	}
	s.RecheckCapacity()
}

// DecisionView rechecks timestamped observations after delays in downstream
// planners. Undated raw rows remain usable for legacy advisory comparisons.
// Snapshot readers and the ledger independently require source timestamps.
func DecisionView(rows []NodeFacts, now time.Time) []NodeFacts {
	view := CapacityView(rows)
	var result []NodeFacts
	for i := range view {
		if view[i].CollectedAt.IsZero() && view[i].RuntimeEvidence == (RuntimeEvidence{}) {
			continue
		}
		if result == nil {
			result = slices.Clone(view)
		}
		result[i] = view[i].ProjectedAt(now)
	}
	if result != nil {
		return result
	}
	return view
}
