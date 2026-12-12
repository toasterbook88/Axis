package manageddeploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

var ErrChildActivation = errors.New("managed child activation denied")

// ActivationReceipt is written by the protected owner before returning the
// launch projection to exactly one locally authenticated supervisor child.
type ActivationReceipt struct {
	Key             LaunchKey `json:"key"`
	PID             int       `json:"pid"`
	ManagerIdentity string    `json:"manager_identity"`
	InvocationID    string    `json:"invocation_id"`
	ProcessStart    string    `json:"process_start"`
	Cgroup          string    `json:"cgroup,omitempty"`
	ActivatedAt     time.Time `json:"activated_at"`
}

type ActivationGrant struct {
	Receipt  ActivationReceipt `json:"receipt"`
	Dispatch LaunchDispatch    `json:"dispatch"`
}

func (a ActivationReceipt) matches(key LaunchKey) bool {
	return a.Key == key && a.PID > 1 && validID(a.ManagerIdentity) && validID(a.InvocationID) && validID(a.ProcessStart) &&
		(!isLinuxSystemd(key.Supervisor) || validID(a.Cgroup)) && !a.ActivatedAt.IsZero()
}

func (a ActivationReceipt) matchesInvocation(inv Invocation) bool {
	return a.matches(inv.Key) && a.PID == inv.PID && a.ManagerIdentity == inv.ManagerIdentity &&
		a.InvocationID == inv.InvocationID && a.ProcessStart == inv.ProcessStart && a.Cgroup == inv.Cgroup
}

func (p *Preparer) activateChild(ctx context.Context, h *NativeStartHistory, effectID string, inputs LaunchInputs,
	observe func(context.Context, LaunchKey, NativeJob) (ActivationReceipt, error)) (ActivationGrant, error) {
	var grant ActivationGrant
	if h == nil || h.target != p.target || !validDigest(effectID) || observe == nil {
		return grant, ErrChildActivation
	}
	// Keep the same lock order as controller-to-native acceptance. The current
	// deployment fence cannot change between verification and consumption.
	unlockJournal, err := p.lockJournal(ctx)
	if err != nil {
		return grant, err
	}
	defer unlockJournal()
	unlockHistory, err := h.lock(ctx)
	if err != nil {
		return grant, err
	}
	defer unlockHistory()
	state, err := h.read()
	if err != nil {
		return grant, err
	}
	record, ok := state.Effects[effectID]
	if !ok || record.Scheduled == nil || record.Activation != nil || record.Dispatch.PublisherUID != inputs.PublisherUID {
		return grant, ErrChildActivation
	}
	dispatch := record.Dispatch
	ctx, cancel := context.WithDeadline(ctx, dispatch.DispatchBefore)
	defer cancel()
	if err := p.checkNativeFence(ctx, dispatch.Key, inputs); err != nil {
		return grant, err
	}
	environment, err := inputs.environment(ctx, dispatch.Manifest)
	if err != nil || !slices.Equal(environment, dispatch.Environment) {
		return grant, fmt.Errorf("%w: the current device mapping differs from native acceptance", ErrChildActivation)
	}
	activation, err := observe(ctx, dispatch.Key, *record.Scheduled)
	if err != nil {
		return grant, err
	}
	activation.ActivatedAt = h.now().UTC()
	if !activation.matches(dispatch.Key) || activation.InvocationID != record.Scheduled.InvocationID ||
		activation.ManagerIdentity != record.Scheduled.ManagerIdentity || activation.ActivatedAt.Before(record.AcceptedAt) ||
		!activation.ActivatedAt.Before(dispatch.DispatchBefore) {
		return grant, fmt.Errorf("%w: invalid or expired child identity", ErrChildActivation)
	}
	if err := ctx.Err(); err != nil {
		return grant, err
	}
	if err := p.ledger.Check(); err != nil {
		return grant, err
	}
	record.Activation = &activation
	state.Effects[effectID] = record
	if err := h.write(state); err != nil {
		return grant, err
	}
	// A failed response leaves consumption durable. A replay cannot renew
	// the launch window or issue a second permit to this or another child.
	if err := ctx.Err(); err != nil {
		return grant, err
	}
	return ActivationGrant{Receipt: activation, Dispatch: dispatch}, nil
}
