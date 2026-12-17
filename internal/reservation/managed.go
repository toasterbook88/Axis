package reservation

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

var ErrManagedHold = errors.New("reservation: managed hold requires the deployment authority")

const managedIDPrefix = "managed/"

// ManagedOwner identifies the exact prepared operation that owns a hold.
type ManagedOwner struct {
	DeploymentID   string `json:"deployment_id"`
	OperationID    string `json:"operation_id"`
	Generation     uint64 `json:"generation"`
	DecisionSHA256 string `json:"decision_sha256"`
}

// ManagedHold remains charged until the deployment authority proves that its
// generation is fenced and no longer has pending starts, processes or listeners.
type ManagedHold struct {
	Owner             ManagedOwner `json:"owner"`
	DeviceFingerprint string       `json:"device_fingerprint,omitempty"`
	RAMLimitMB        int64        `json:"ram_limit_mb"`
	VRAMLimitMB       int64        `json:"vram_limit_mb,omitempty"`
}

type ManagedClaim struct {
	Owner             ManagedOwner
	Node              string
	TargetStableID    string
	DeviceFingerprint string
	RAMMB             int64
	VRAMMB            int64
	DispatchBefore    time.Time
}

func (owner ManagedOwner) ReservationID() string {
	return managedIDPrefix + owner.OperationID
}

// ManagedObservation is collected by the local admission authority for the
// exact target. On unified-memory hosts the device and VRAM values are empty.
type ManagedObservation struct {
	TargetStableID      string
	DeviceFingerprint   string
	MemoryTopology      models.MemoryTopology
	RAMTotalMB          int64
	RAMFreeMB           int64
	VRAMTotalMB         int64
	VRAMFreeMB          int64
	ObservedAt          time.Time
	MaxAge              time.Duration
	HeadroomBasisPoints int64
}

// ManagedAdmission is a trusted effect-owner dependency. The claim must stay
// inside the current operation's generation fence until this transaction
// exits. The implementation must qualify all writers of this exact path and
// provide current target-local observations for the approved claim.
type ManagedAdmission interface {
	AdmissionForClaim(context.Context, string, ManagedClaim) (ManagedObservation, error)
}

// ReserveManaged grants host RAM and, when applicable, per-device VRAM in the
// same transaction used by ordinary reservations. The caller must own the
// current deployment fence for the entire call.
func (l *Ledger) ReserveManaged(ctx context.Context, claim ManagedClaim, authority ManagedAdmission) (*Entry, error) {
	store, err := BindManagedLedger(Path())
	if err != nil {
		return nil, err
	}
	return l.ReserveManagedAt(ctx, store, claim, authority)
}

// ReserveManagedAt uses one qualified ledger and lock for the whole transaction.
func (l *Ledger) ReserveManagedAt(ctx context.Context, store *ManagedLedger, claim ManagedClaim, authority ManagedAdmission) (*Entry, error) {
	if store == nil || authority == nil || !validOwner(claim.Owner) || !canonicalTarget(claim.TargetStableID) || claim.DispatchBefore.IsZero() ||
		(claim.DeviceFingerprint != "" && !validFingerprint(claim.DeviceFingerprint)) ||
		claim.VRAMMB < 0 || (claim.VRAMMB > 0) != (claim.DeviceFingerprint != "") {
		return nil, ErrManagedHold
	}
	entry := Entry{ID: claim.Owner.ReservationID(), Node: claim.Node, TargetStableID: claim.TargetStableID,
		OwnerExecID: claim.Owner.OperationID, OwnerSurface: "managed-deployment", RAMMB: claim.RAMMB, VRAMMB: claim.VRAMMB,
		Managed: ManagedHold{Owner: claim.Owner, DeviceFingerprint: claim.DeviceFingerprint}}
	return l.reserve(ctx, store.path, entry, grantWindow{before: claim.DispatchBefore}, store, func(ctx context.Context) (ManagedObservation, error) {
		return authority.AdmissionForClaim(ctx, store.path, claim)
	})
}

func validOwner(owner ManagedOwner) bool {
	return owner.Generation > 0 && strings.TrimSpace(owner.DeploymentID) != "" &&
		strings.TrimSpace(owner.OperationID) != "" && validFingerprint(owner.DecisionSHA256)
}

func validFingerprint(fingerprint string) bool {
	digest, ok := strings.CutPrefix(fingerprint, "sha256:")
	return ok && len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == ""
}

func canonicalTarget(id string) bool {
	return id != "" && models.NormalizeStableID(id) == id
}

func boundEntry(entry Entry) bool {
	return canonicalTarget(entry.TargetStableID) && recordedEntry(entry)
}

// recordedEntry reports whether an ordinary lease can be stored in a managed
// ledger. A lease granted on a node without a verified identity has no target;
// it stays unresolved, so managed admission refuses while it exists.
func recordedEntry(entry Entry) bool {
	return strings.TrimSpace(entry.ID) != "" && strings.TrimSpace(entry.Node) != "" &&
		(entry.TargetStableID == "" || canonicalTarget(entry.TargetStableID)) && entry.RAMMB > 0 && entry.VRAMMB >= 0
}

func validManagedEntry(entry Entry) bool {
	hold := entry.Managed
	if !boundEntry(entry) || !validOwner(hold.Owner) || entry.ID != managedIDPrefix+hold.Owner.OperationID ||
		entry.OwnerExecID != hold.Owner.OperationID || entry.OwnerSurface != "managed-deployment" || entry.OwnerPID != 0 ||
		entry.CreatedAt.IsZero() || !entry.ExpiresAt.IsZero() || !entry.LastHeartbeat.IsZero() || hold.RAMLimitMB < entry.RAMMB {
		return false
	}
	if hold.DeviceFingerprint == "" {
		return entry.VRAMMB == 0 && hold.VRAMLimitMB == 0
	}
	return validFingerprint(hold.DeviceFingerprint) && entry.VRAMMB > 0 && hold.VRAMLimitMB >= entry.VRAMMB
}

type physicalCommitments struct {
	ram         int64
	ramLimit    int64
	totalVRAM   int64
	unboundVRAM int64
	deviceVRAM  map[string]int64
	deviceLimit map[string]int64
	unified     bool
}

// measureCommitments sums the physical commitments that share the managed
// target's host RAM and device VRAM. Managed admission is strict: the target
// must be verified and every commitment in the ledger must be bound to a
// physical target.
func measureCommitments(entries map[string]*Entry, target string) (physicalCommitments, error) {
	if !canonicalTarget(target) {
		return physicalCommitments{}, fmt.Errorf("%w: target identity is unavailable", ErrManagedHold)
	}
	for _, entry := range entries {
		if !boundEntry(*entry) {
			return physicalCommitments{}, fmt.Errorf("%w: unresolved physical commitment", ErrManagedHold)
		}
	}
	return sumCommitments(entries, func(entry Entry) bool { return entry.TargetStableID == target })
}

// measureOrdinaryCommitments sums the commitments an ordinary grant on node
// shares capacity with, using the same node or target match as the node
// budget. Ordinary grants keep the legacy interface: an unverified node and
// unbound leases elsewhere do not refuse the grant. A managed hold that the
// match attributes to this node still caps it.
func measureOrdinaryCommitments(entries map[string]*Entry, node, target string) (physicalCommitments, error) {
	return sumCommitments(entries, func(entry Entry) bool { return sameReservationTarget(entry, node, target) })
}

func sumCommitments(entries map[string]*Entry, shares func(Entry) bool) (physicalCommitments, error) {
	b := physicalCommitments{ramLimit: math.MaxInt64, deviceVRAM: map[string]int64{}, deviceLimit: map[string]int64{}}
	for _, entry := range entries {
		if !shares(*entry) {
			continue
		}
		hold := entry.Managed
		device := hold.DeviceFingerprint
		if entry.RAMMB > math.MaxInt64-b.ram || entry.VRAMMB > math.MaxInt64-b.totalVRAM {
			return physicalCommitments{}, fmt.Errorf("%w: physical commitment overflow", ErrManagedHold)
		}
		b.ram += entry.RAMMB
		b.totalVRAM += entry.VRAMMB
		if device == "" {
			b.unboundVRAM += entry.VRAMMB
		} else {
			b.deviceVRAM[device] += entry.VRAMMB
			if cap, exists := b.deviceLimit[device]; exists {
				b.deviceLimit[device] = min(cap, hold.VRAMLimitMB)
			} else {
				b.deviceLimit[device] = hold.VRAMLimitMB
			}
		}
		if hold != (ManagedHold{}) {
			b.ramLimit = min(b.ramLimit, hold.RAMLimitMB)
			b.unified = b.unified || device == ""
		}
	}
	return b, nil
}

func (b physicalCommitments) vramOn(device string) int64 {
	return b.unboundVRAM + b.deviceVRAM[device]
}

func (b physicalCommitments) check(entry Entry) error {
	if entry.RAMMB > b.ramLimit-b.ram {
		return fmt.Errorf("%w: host RAM budget is committed", ErrManagedHold)
	}
	if entry.VRAMMB > math.MaxInt64-b.totalVRAM {
		return fmt.Errorf("%w: physical VRAM commitment overflow", ErrManagedHold)
	}
	if entry.VRAMMB > 0 && b.unified {
		return fmt.Errorf("%w: separate VRAM cannot be charged on a managed unified-memory host", ErrManagedHold)
	}
	if entry.VRAMMB > 0 && entry.Managed.DeviceFingerprint == "" {
		for device, limit := range b.deviceLimit {
			if entry.VRAMMB > limit-b.vramOn(device) {
				return fmt.Errorf("%w: a physical device budget is committed", ErrManagedHold)
			}
		}
	}
	return nil
}

func (b physicalCommitments) grantLimits(entry *Entry, obs ManagedObservation, now time.Time, totalRAM, systemReserve int64) error {
	if obs.TargetStableID != entry.TargetStableID || obs.DeviceFingerprint != entry.Managed.DeviceFingerprint ||
		obs.ObservedAt.IsZero() || obs.ObservedAt.After(now) || obs.MaxAge <= 0 || now.Sub(obs.ObservedAt) > obs.MaxAge ||
		obs.HeadroomBasisPoints < 0 || obs.HeadroomBasisPoints >= 10000 || obs.RAMTotalMB != totalRAM ||
		obs.RAMFreeMB < 0 || obs.RAMFreeMB > totalRAM || systemReserve < 0 || systemReserve >= totalRAM {
		return fmt.Errorf("%w: current target-local capacity is unavailable", ErrManagedHold)
	}
	availableRAM := min(totalRAM-systemReserve, obs.RAMFreeMB)
	entry.Managed.RAMLimitMB = min(b.ramLimit, withHeadroom(availableRAM, b.ram, obs.HeadroomBasisPoints))
	if entry.RAMMB > entry.Managed.RAMLimitMB-b.ram {
		return fmt.Errorf("%w: insufficient measured host RAM", ErrManagedHold)
	}
	device := entry.Managed.DeviceFingerprint
	if device == "" {
		if obs.MemoryTopology != models.MemoryTopologyUnified || obs.VRAMTotalMB != 0 || obs.VRAMFreeMB != 0 ||
			b.unboundVRAM != 0 || len(b.deviceVRAM) != 0 {
			return fmt.Errorf("%w: unified memory observation is inconsistent", ErrManagedHold)
		}
		return nil
	}
	if obs.MemoryTopology != models.MemoryTopologyStandard || obs.VRAMTotalMB <= 0 || obs.VRAMFreeMB < 0 || obs.VRAMFreeMB > obs.VRAMTotalMB {
		return fmt.Errorf("%w: current measured device memory is unavailable", ErrManagedHold)
	}
	used := b.vramOn(device)
	entry.Managed.VRAMLimitMB = withHeadroom(obs.VRAMFreeMB, used, obs.HeadroomBasisPoints)
	if cap, exists := b.deviceLimit[device]; exists {
		entry.Managed.VRAMLimitMB = min(cap, entry.Managed.VRAMLimitMB)
	}
	if entry.VRAMMB > entry.Managed.VRAMLimitMB-used {
		return fmt.Errorf("%w: insufficient measured device VRAM", ErrManagedHold)
	}
	return nil
}

func withHeadroom(available, committed, basisPoints int64) int64 {
	if committed >= available {
		return available
	}
	free := available - committed
	keep := 10000 - basisPoints
	return committed + free/10000*keep + free%10000*keep/10000
}
