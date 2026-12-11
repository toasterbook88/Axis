package manageddeploy

import (
	"context"
	"fmt"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// ReserveCapacity records the exact prepared generation's intent before
// requesting its hold. The journal fence stays locked until the canonical
// ledger returns and the receipt is persisted. No launch is scheduled here.
func (p *Preparer) ReserveCapacity(ctx context.Context, req Request, ledger *reservation.Ledger, authority reservation.ManagedAdmission) (*reservation.Entry, error) {
	if ledger == nil || authority == nil {
		return nil, reservation.ErrManagedHold
	}
	if err := p.ledger.Check(); err != nil {
		return nil, err
	}
	req, verified, err := p.verify(req)
	if err != nil {
		return nil, err
	}
	unlock, err := p.lockJournal(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	state, err := p.readJournal()
	if err != nil {
		return nil, err
	}
	d := verified.decision
	if err := p.requirePrepareClosure(state, d.OperationID); err != nil {
		return nil, err
	}
	record, ok := state.Operations[d.OperationID]
	if !ok || record.Receipt.DecisionHash != digest(req.Decision) {
		return nil, fmt.Errorf("%w: no matching prepared generation", ErrConflict)
	}
	claim := p.reservationClaim(verified, record.Receipt)
	if record.ReservationIntentID != "" {
		entry, err := p.readCapacityReceipt(claim)
		if err != nil {
			return nil, err
		}
		if entry != nil {
			if record.ReservationID != "" {
				if err := persist.SyncParentStrict(p.path); err != nil {
					return nil, fmt.Errorf("%w: %w", ErrJournal, err)
				}
				return entry, nil
			}
			return p.recordCapacity(state, record, entry)
		}
		if record.ReservationID != "" {
			return nil, fmt.Errorf("%w: previously committed managed capacity cannot be verified", ErrJournal)
		}
	}
	if err := p.checkFresh(verified, p.now()); err != nil {
		return nil, err
	}
	if err := p.gateway.CheckManagedRoutes(ctx, d.Routes); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGateway, err)
	}
	if err := p.checkFresh(verified, p.now()); err != nil {
		return nil, err
	}
	if record.ReservationIntentID == "" {
		record.ReservationIntentID = claim.Owner.ReservationID()
		state.Operations[d.OperationID] = record
		if err := p.writeJournal(state); err != nil {
			return nil, err
		}
	} else if err := persist.SyncParentStrict(p.path); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	entry, err := ledger.ReserveManagedAt(ctx, p.ledger, claim, authority)
	if err != nil {
		return nil, err
	}
	return p.recordCapacity(state, record, entry)
}

func (p *Preparer) reservationClaim(verified verifiedRequest, receipt Prepared) reservation.ManagedClaim {
	d := verified.decision
	owner := reservation.ManagedOwner{DeploymentID: d.DeploymentID, OperationID: d.OperationID,
		Generation: receipt.Generation, DecisionSHA256: receipt.DecisionHash}
	before := d.ExpiresAt
	if freshUntil := verified.planCreatedAt.Add(p.policy.MaxPlanAge); freshUntil.Before(before) {
		before = freshUntil
	}
	return reservation.ManagedClaim{Owner: owner, Node: verified.selectedNode, TargetStableID: p.target.NodeID,
		DeviceFingerprint: verified.manifest.Device, RAMMB: verified.manifest.PeakRAMMB, VRAMMB: verified.manifest.PeakVRAMMB,
		DispatchBefore: before}
}

func (p *Preparer) recordCapacity(state journal, record preparedRecord, entry *reservation.Entry) (*reservation.Entry, error) {
	record.ReservationID = entry.ID
	state.Operations[record.Receipt.OperationID] = record
	if err := p.writeJournal(state); err != nil {
		return nil, err
	}
	return entry, nil
}

func (p *Preparer) readCapacityReceipt(claim reservation.ManagedClaim) (*reservation.Entry, error) {
	entries, err := p.ledger.ReadEntries()
	if err != nil {
		return nil, fmt.Errorf("%w: read managed capacity: %w", ErrJournal, err)
	}
	for _, entry := range entries {
		if entry.ID != claim.Owner.ReservationID() {
			continue
		}
		if entry.Managed.Owner != claim.Owner || entry.TargetStableID != claim.TargetStableID ||
			entry.Managed.DeviceFingerprint != claim.DeviceFingerprint || entry.RAMMB != claim.RAMMB || entry.VRAMMB != claim.VRAMMB {
			return nil, fmt.Errorf("%w: committed managed capacity differs from the approved claim", ErrJournal)
		}
		return entry, nil
	}
	return nil, nil
}
