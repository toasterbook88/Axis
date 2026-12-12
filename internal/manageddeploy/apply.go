package manageddeploy

import (
	"context"
	"errors"
	"fmt"

	"github.com/toasterbook88/axis/internal/reservation"
)

type ApplyStage string

const (
	ApplyPrepared     ApplyStage = "prepared"
	ApplyReserved     ApplyStage = "reserved"
	ApplyStartPending ApplyStage = "start_pending"
	ApplyStarted      ApplyStage = "started"
)

// ApplyReceipt reports the latest stage verified by this attempt. A partial
// receipt or an interrupted request does not establish absence of later effects.
type ApplyReceipt struct {
	Stage         ApplyStage  `json:"stage"`
	Prepared      *Prepared   `json:"prepared"`
	ReservationID string      `json:"reservation_id,omitempty"`
	Invocation    *Invocation `json:"invocation,omitempty"`
}

// Applier belongs to the protected target service. All authority is bound at
// startup. An apply request contains signed bytes, not dependency settings.
type Applier struct {
	preparer   *Preparer
	ledger     *reservation.Ledger
	capacity   reservation.ManagedAdmission
	supervisor ManagedSupervisor
	inputs     LaunchInputs
}

// NewApplier uses the preparer's qualified ledger path. The capacity authority
// requalifies that store and provides fresh physical capacity for each grant.
func NewApplier(preparer *Preparer, ledger *reservation.Ledger,
	capacity reservation.ManagedAdmission, supervisor ManagedSupervisor, inputs LaunchInputs) (*Applier, error) {
	if preparer == nil || preparer.ledger == nil || ledger == nil || capacity == nil || supervisor == nil {
		return nil, fmt.Errorf("protected apply dependencies are unavailable")
	}
	if err := preparer.ledger.Check(); err != nil {
		return nil, err
	}
	return &Applier{preparer: preparer, ledger: ledger, capacity: capacity, supervisor: supervisor, inputs: inputs}, nil
}

// Apply claims, reserves, and starts one authorized generation. A retry uses
// the same request to reconcile effects already accepted by their owners.
// Apply never changes a gateway route or releases capacity on failure.
func (a *Applier) Apply(ctx context.Context, req Request) (ApplyReceipt, error) {
	var receipt ApplyReceipt
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	if err := a.preparer.ledger.Check(); err != nil {
		return receipt, err
	}
	req, _, err := a.preparer.verify(req)
	if err != nil {
		return receipt, err
	}
	if err := a.inputs.verifyTarget(ctx, a.preparer.target); err != nil {
		return receipt, err
	}
	prepared, err := a.preparer.Prepare(ctx, req)
	if err != nil {
		return receipt, err
	}
	receipt.Stage, receipt.Prepared = ApplyPrepared, &prepared
	reserved, err := a.preparer.ReserveCapacity(ctx, req, a.ledger, a.capacity)
	if err != nil {
		return receipt, err
	}
	receipt.Stage, receipt.ReservationID = ApplyReserved, reserved.ID
	started, err := a.preparer.Start(ctx, req, a.supervisor, a.inputs)
	if errors.Is(err, ErrLaunchPending) {
		receipt.Stage = ApplyStartPending
	}
	if err != nil {
		return receipt, err
	}
	receipt.Stage, receipt.Invocation = ApplyStarted, started
	return receipt, nil
}
