package snapshotview

import (
	"maps"
	"os"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/state"
)

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	maps.Copy(out, in)
	return out
}

func cloneGPUInfos(gpus []models.GPUInfo) []models.GPUInfo {
	if gpus == nil {
		return nil
	}
	cloned := make([]models.GPUInfo, len(gpus))
	for i, gpu := range gpus {
		gpuCopy := gpu
		gpuCopy.Capabilities = append([]string(nil), gpu.Capabilities...)
		if gpu.Index != nil {
			index := *gpu.Index
			gpuCopy.Index = &index
		}
		cloned[i] = gpuCopy
	}
	return cloned
}

func Clone(snap *models.ClusterSnapshot) *models.ClusterSnapshot {
	if snap == nil {
		return nil
	}

	clone := *snap
	clone.ReservationTargets = maps.Clone(snap.ReservationTargets)
	if snap.Freshness != nil {
		freshness := *snap.Freshness
		clone.Freshness = &freshness
	}
	if snap.Publication != nil {
		publication := *snap.Publication
		if admission := publication.Ledger.Admission; admission != nil {
			copy := *admission
			copy.Nodes = maps.Clone(admission.Nodes)
			for id, commitment := range copy.Nodes {
				commitment.DeviceVRAMMB = maps.Clone(commitment.DeviceVRAMMB)
				copy.Nodes[id] = commitment
			}
			copy.ReservationNames = append([]string(nil), admission.ReservationNames...)
			publication.Ledger.Admission = &copy
		}
		clone.Publication = &publication
	}
	if snap.Vantage != nil {
		vantage := *snap.Vantage
		clone.Vantage = &vantage
	}
	clone.Nodes = make([]models.NodeFacts, len(snap.Nodes))
	for i, node := range snap.Nodes {
		nodeCopy := node
		if node.Identity != nil {
			identity := *node.Identity
			nodeCopy.Identity = &identity
		}
		nodeCopy.ReservationNameClaims = maps.Clone(node.ReservationNameClaims)
		if node.Resources != nil {
			res := *node.Resources
			res.GPUs = cloneGPUInfos(node.Resources.GPUs)
			nodeCopy.Resources = &res
		}
		nodeCopy.Addresses = append([]models.NetworkAddress(nil), node.Addresses...)
		nodeCopy.Tools = append([]models.ToolInfo(nil), node.Tools...)
		if node.Ollama != nil {
			ollama := *node.Ollama
			ollama.Models = append([]string(nil), node.Ollama.Models...)
			ollama.Catalog = models.CloneOllamaCatalog(node.Ollama.Catalog)
			nodeCopy.Ollama = &ollama
		}
		nodeCopy.ResidentModels = append([]models.ResidentModel(nil), node.ResidentModels...)
		for j := range nodeCopy.ResidentModels {
			r := &nodeCopy.ResidentModels[j]
			r.GPUIndices = append([]int(nil), r.GPUIndices...)
			r.Provenance = cloneStringMap(r.Provenance)
		}
		if node.AppleFM != nil {
			apple := *node.AppleFM
			apple.Capabilities = append([]string(nil), node.AppleFM.Capabilities...)
			apple.Provenance = cloneStringMap(node.AppleFM.Provenance)
			if node.AppleFM.PCC != nil {
				pcc := *node.AppleFM.PCC
				pcc.Capabilities = append([]string(nil), node.AppleFM.PCC.Capabilities...)
				apple.PCC = &pcc
			}
			nodeCopy.AppleFM = &apple
		}
		nodeCopy.DiskWeights = append([]models.DiskWeight(nil), node.DiskWeights...)
		if node.LocalEndpoints != nil {
			nodeCopy.LocalEndpoints = cloneLocalEndpoints(node.LocalEndpoints)
		}
		nodeCopy.Labels = cloneStringMap(node.Labels)
		if node.TurboQuant != nil {
			turbo := *node.TurboQuant
			turbo.Backends = append([]string(nil), node.TurboQuant.Backends...)
			turbo.Capabilities = append([]string(nil), node.TurboQuant.Capabilities...)
			nodeCopy.TurboQuant = &turbo
		}
		clone.Nodes[i] = nodeCopy
	}
	clone.Warnings = append([]models.Warning(nil), snap.Warnings...)
	return &clone
}

// ApplyReservationView overlays locally persisted reservations onto a snapshot
// so read paths can reason about allocatable RAM without requiring daemon-only
// semantics. When a ledger is supplied, it is authoritative including when it
// reports zero; state is used only by legacy callers without a ledger.
func ApplyReservationView(snap *models.ClusterSnapshot, st *state.ClusterState, ledger *reservation.Ledger) {
	if ledger == nil {
		ApplyReservationEntries(snap, st, nil, false)
		return
	}
	ApplyReservationEntries(snap, st, ledger.Entries(), true)
}

// ApplyReservationEntries applies one frozen reservation-authority view. The
// same entry slice can be fingerprinted for a publication envelope, ensuring
// the evidence and rendered capacity derive from exactly the same ledger read.
func ApplyReservationEntries(snap *models.ClusterSnapshot, st *state.ClusterState, entries []reservation.Entry, ledgerAvailable bool) {
	if snap != nil && snap.Publication != nil && snap.Publication.Ledger.Isolated {
		return // Only the issuer can replace this frozen overlay.
	}
	applyEntries(snap, st, entries, ledgerAvailable, os.Getenv("AXIS_EXECUTION_PARENT_ID"))
}

// ApplyIssuerEntries publishes every committed charge. A service's environment
// cannot establish a parent relationship for an independent client.
func ApplyIssuerEntries(snap *models.ClusterSnapshot, st *state.ClusterState, entries []reservation.Entry, ledgerAvailable bool) {
	applyEntries(snap, st, entries, ledgerAvailable, "")
}

func applyEntries(snap *models.ClusterSnapshot, st *state.ClusterState, entries []reservation.Entry, ledgerAvailable bool, parentID string) {
	if snap == nil {
		return
	}

	// Attribute each charge once, independently of how many route rows
	// remain. Lost and ambiguous targets retain their original name.
	snap.RecheckCapacity()
	reservedByNode := make(map[string]int64)
	owners := reservation.NewChargeOwners(snap.Nodes)
	if ledgerAvailable {
		adjusted := make(map[string]bool)
		for _, entry := range entries {
			name := owners.Node(entry)
			if parentID != "" && !adjusted[name] && entry.Managed == (reservation.ManagedHold{}) &&
				(entry.ID == parentID || entry.OwnerExecID == parentID) {
				adjusted[name] = true
				continue
			}
			reservedByNode[name] += entry.RAMMB
		}
	}
	// A zero from an available ledger is authoritative. Count each legacy
	// state entry once, even after its last route disappears.
	if !ledgerAvailable && st != nil && st.Nodes != nil {
		for name, ns := range st.Nodes {
			reservedByNode[owners.Node(reservation.Entry{Node: name})] += max(0, ns.ReservedMB)
		}
	}

	var totalReservable, totalReserved, totalAllocatable int64
	for _, amount := range reservedByNode {
		totalReserved += max(0, amount)
	}
	for i := range snap.Nodes {
		node := &snap.Nodes[i]
		node.RAMReservedMB = max(0, reservedByNode[node.Name])
		reservable := node.ReservableRAM()
		node.RAMAllocatableMB = max(reservable-node.RAMReservedMB, 0)
		totalReservable += reservable
		totalAllocatable += node.RAMAllocatableMB
	}

	snap.Summary.TotalReservableMB = totalReservable
	snap.Summary.TotalReservedMB = totalReserved
	snap.Summary.TotalAllocatableMB = totalAllocatable
}

func cloneLocalEndpoints(le *models.LocalEndpoints) *models.LocalEndpoints {
	out := *le
	out.Candidates = append([]models.LocalEndpointCandidate(nil), le.Candidates...)
	out.SkippedReserved = append([]int(nil), le.SkippedReserved...)
	out.Confirmed = make([]models.LocalEndpoint, len(le.Confirmed))
	for i, ep := range le.Confirmed {
		ep.Models = append([]models.LocalEndpointModel(nil), ep.Models...)
		ep.Provenance = cloneStringMap(ep.Provenance)
		out.Confirmed[i] = ep
	}
	return &out
}
