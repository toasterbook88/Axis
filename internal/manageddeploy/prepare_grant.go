package manageddeploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// PrepareGatewayOwner is the independently authenticated canonical namespace
// authority. HoldPrepare atomically compares the full vector and retains its
// fence until the terminal outcome or the decision's expiry, whichever comes
// first; the exact late finish is still recorded. A terminal abort also prevents later issuance if the request never arrived.
// Each call carries the operator-signed decision, so the owner can verify the
// intent against the enrolled operator key instead of trusting the caller.
type PrepareGatewayOwner interface {
	HoldPrepare(context.Context, SignedDecision, PrepareGrantIntent) (PrepareGrant, error)
	FinishPrepare(context.Context, SignedDecision, PrepareGrantIntent, PrepareOutcome) (PrepareClosure, error)
}

// SignedDecision is the operator approval exactly as signed. The plan is not
// sent to the gateway owner.
type SignedDecision struct {
	Decision  []byte `json:"decision"`
	Signature []byte `json:"signature"`
}

func signedDecision(req Request) SignedDecision {
	return SignedDecision{Decision: slices.Clone(req.Decision), Signature: slices.Clone(req.Signature)}
}

type PrepareGrantIntent struct {
	ID             string   `json:"id"`
	OperationID    string   `json:"operation_id"`
	DeploymentID   string   `json:"deployment_id"`
	DecisionSHA256 string   `json:"decision_sha256"`
	Target         Target   `json:"target"`
	GatewayID      string   `json:"gateway_id"`
	Generation     uint64   `json:"generation"`
	Aliases        []string `json:"aliases"`
}

type PrepareGrant struct {
	IntentID string `json:"intent_id"`
	GrantID  string `json:"grant_id"`
}

type PrepareOutcome struct {
	IntentID      string `json:"intent_id"`
	GrantID       string `json:"grant_id,omitempty"`
	ReceiptSHA256 string `json:"receipt_sha256,omitempty"`
	Abort         string `json:"abort,omitempty"`
}

type PrepareClosure struct {
	IntentID      string `json:"intent_id"`
	OutcomeSHA256 string `json:"outcome_sha256"`
}

type prepareGrantRecord struct {
	Request       Request            `json:"request"`
	Intent        PrepareGrantIntent `json:"intent"`
	StoreIdentity string             `json:"store_identity"`
	Outcome       *PrepareOutcome    `json:"outcome,omitempty"`
	Closure       *PrepareClosure    `json:"closure,omitempty"`
	// Reconciliation retires a stranded record by operator decision.
	Reconciliation *ReconciledPrepare `json:"reconciliation,omitempty"`
}

// releasesDeployment reports whether a record no longer reserves its
// deployment ID: a closed abort, or a record the operator reconciled.
func (r prepareGrantRecord) releasesDeployment() bool {
	return r.Reconciliation != nil || (r.Closure != nil && r.Outcome.Abort != "")
}

// prepareOwnerCallTimeout bounds each gateway owner call made while the
// journal lock is held, so a delayed owner cannot block expiry recovery by
// another handler for longer than this.
var prepareOwnerCallTimeout = 15 * time.Second

// boundedOwnerCall runs one owner call under prepareOwnerCallTimeout and
// returns at the deadline even when the owner ignores its context. A reply
// that arrives later is discarded, so it can neither hold the journal lock
// nor drive a commit; the record stays open for an exact retry.
func boundedOwnerCall[T any](ctx context.Context, call func(context.Context) (T, error)) (T, error) {
	callCtx, cancel := context.WithTimeout(ctx, prepareOwnerCallTimeout)
	defer cancel()
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := call(callCtx)
		done <- result{value, err}
	}()
	select {
	case r := <-done:
		return r.value, r.err
	case <-callCtx.Done():
		var zero T
		return zero, callCtx.Err()
	}
}

type prepareGrantAuthority struct {
	owner      PrepareGatewayOwner
	generation uint64
	store      boundStores
}

// WithPrepareGateway binds a copy of the preparer to a provisioned permanent
// journal lock and enrolled gateway authority supplied by the target service.
func (p *Preparer) WithPrepareGateway(owner PrepareGatewayOwner, generation uint64) (*Preparer, error) {
	if owner == nil || generation == 0 || generation > 1<<63-1 {
		return nil, ErrGateway
	}
	bound, err := bindStoreOwner(p.path)
	if err != nil {
		return nil, err
	}
	preparer := *p
	preparer.grants = &prepareGrantAuthority{owner, generation, boundStores{owners: []storeOwner{bound}}}
	return &preparer, nil
}

func prepareIntent(req Request, d Decision, generation uint64) (PrepareGrantIntent, error) {
	if d.Routes.Mode != "canary" || *d.ExpectedGeneration != 0 || generation == 0 || generation > 1<<63-1 {
		return PrepareGrantIntent{}, ErrApproval
	}
	intent := PrepareGrantIntent{OperationID: d.OperationID, DeploymentID: d.DeploymentID, DecisionSHA256: digest(req.Decision),
		Target: d.Target, GatewayID: d.Routes.GatewayID, Generation: generation}
	for _, route := range d.Routes.Before {
		if route.State != "never-created" {
			return PrepareGrantIntent{}, ErrApproval
		}
		intent.Aliases = append(intent.Aliases, route.Alias)
	}
	intent.ID = prepareDigest("axis.prepare-intent/v1", intent)
	return intent, nil
}

func prepareDigest(domain string, value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		// Typed prepare records have no unsupported JSON fields. An invalid
		// target cannot produce a journal digest.
		return ""
	}
	return digest(append([]byte(domain+"\x00"), data...))
}

func (p *Preparer) validatePrepareGrants(state journal) error {
	deployments := make(map[string]bool, len(state.PrepareGrants))
	for id, record := range state.PrepareGrants {
		v, err := verifyRequest(record.Request, p.operator, p.target, p.gatewayID)
		if err != nil {
			return ErrJournal
		}
		intent, err := prepareIntent(record.Request, v.decision, record.Intent.Generation)
		if err != nil || intent.OperationID != id || prepareDigest("axis.prepare-record/v1", intent) !=
			prepareDigest("axis.prepare-record/v1", record.Intent) || !validID(record.StoreIdentity) {
			return ErrJournal
		}
		if p.grants != nil && record.StoreIdentity != p.grants.store.owners[0].identity() {
			return ErrJournal
		}
		operation, prepared := state.Operations[id]
		if err := record.validateOutcome(operation, prepared); err != nil {
			return err
		}
		if record.Reconciliation != nil {
			if err := p.checkReconciliation(id, record, operation, prepared, v.decision); err != nil {
				return err
			}
		}
		if !record.releasesDeployment() {
			if deployments[intent.DeploymentID] {
				return ErrJournal
			}
			deployments[intent.DeploymentID] = true
		}
	}
	return nil
}

func (r prepareGrantRecord) validateOutcome(op preparedRecord, prepared bool) error {
	outcome := r.Outcome
	if outcome == nil {
		if prepared || r.Closure != nil {
			return ErrJournal
		}
		return nil
	}
	if outcome.IntentID != r.Intent.ID {
		return ErrJournal
	}
	if outcome.Abort != "" {
		if prepared || (outcome.Abort != "expired" && outcome.Abort != "stale-plan") ||
			outcome.ReceiptSHA256 != "" || (outcome.GrantID != "" && !validID(outcome.GrantID)) {
			return ErrJournal
		}
	} else if !prepared || !validID(outcome.GrantID) || op.Receipt.DecisionHash != r.Intent.DecisionSHA256 ||
		outcome.ReceiptSHA256 != prepareDigest("axis.prepare-receipt/v1", op.Receipt) ||
		(r.Closure == nil && (op.ReservationIntentID != "" || op.LaunchIntentID != "")) {
		return ErrJournal
	}
	if r.Closure != nil && *r.Closure != closureFor(*outcome) {
		return ErrJournal
	}
	return nil
}

func closureFor(outcome PrepareOutcome) PrepareClosure {
	return PrepareClosure{IntentID: outcome.IntentID, OutcomeSHA256: prepareDigest("axis.prepare-outcome/v1", outcome)}
}

func (p *Preparer) prepareUnderGrant(ctx context.Context, v verifiedRequest, req Request) (Prepared, error) {
	intent, err := prepareIntent(req, v.decision, p.grants.generation)
	if err != nil {
		return Prepared{}, err
	}
	unlock, err := p.lockJournal(ctx)
	if err != nil {
		return Prepared{}, err
	}
	defer unlock()
	state, err := p.readJournal()
	if err != nil {
		return Prepared{}, err
	}
	record, exists := state.PrepareGrants[intent.OperationID]
	// A reconciled record is terminal, whatever its outcome says and under
	// any later enrollment. It never reaches the owner again.
	if exists && record.Reconciliation != nil {
		return Prepared{}, ErrGateway
	}
	if exists && record.Intent.ID != intent.ID {
		return Prepared{}, ErrConflict
	}
	if !exists {
		if err := p.recordPrepareIntent(&state, intent, req, v); err != nil {
			return Prepared{}, err
		}
		record = state.PrepareGrants[intent.OperationID]
	}
	if err := p.grants.store.syncStoreParent(p.path); err != nil {
		return Prepared{}, err
	}
	if record.Outcome == nil {
		if err := p.commitPrepareOutcome(ctx, state, &record, v); err != nil {
			return Prepared{}, err
		}
	}
	if record.Closure == nil {
		outcome := *record.Outcome
		closure, err := boundedOwnerCall(ctx, func(callCtx context.Context) (PrepareClosure, error) {
			return p.grants.owner.FinishPrepare(callCtx, signedDecision(record.Request), copyPrepareIntent(intent), outcome)
		})
		if err != nil {
			return Prepared{}, fmt.Errorf("%w: %w", ErrGateway, err)
		}
		if closure != closureFor(*record.Outcome) {
			return Prepared{}, ErrGateway
		}
		record.Closure = &closure
		state.PrepareGrants[intent.OperationID] = record
		if err := p.writePrepareResolution(state); err != nil {
			return Prepared{}, err
		}
	}
	switch record.Outcome.Abort {
	case "expired":
		return Prepared{}, ErrExpired
	case "stale-plan":
		return Prepared{}, ErrStalePlan
	}
	return state.Operations[intent.OperationID].Receipt, nil
}

func (p *Preparer) recordPrepareIntent(state *journal, intent PrepareGrantIntent, req Request, v verifiedRequest) error {
	for _, record := range state.Operations {
		if record.Receipt.OperationID == intent.OperationID || record.Receipt.DeploymentID == intent.DeploymentID {
			return ErrConflict
		}
	}
	for _, record := range state.PrepareGrants {
		if record.Intent.DeploymentID == intent.DeploymentID && !record.releasesDeployment() {
			return ErrConflict
		}
	}
	if err := p.checkFresh(v, p.now()); err != nil {
		return err
	}
	if err := p.ledger.Check(); err != nil {
		return err
	}
	if state.PrepareGrants == nil {
		state.PrepareGrants = make(map[string]prepareGrantRecord)
	}
	state.PrepareGrants[intent.OperationID] = prepareGrantRecord{Request: req, Intent: intent, StoreIdentity: p.grants.store.owners[0].identity()}
	if err := reservePrepareResolution(*state); err != nil {
		delete(state.PrepareGrants, intent.OperationID)
		return err
	}
	return p.writeJournal(*state)
}

// prepareResolutionSlack bounds the outcome, closure and operation receipt a
// prepare record still needs beyond a second copy of its request.
const prepareResolutionSlack = 16 << 10

// reservePrepareResolution admits a journal only if every open prepare record
// can still be resolved within the bound store limit. A successful outcome
// writes the request again as the operation record, so a record without an
// outcome reserves its encoded request plus a fixed slack, and a record with
// an outcome but no closure reserves the slack. Every grant-enabled journal
// write except a resolution itself is checked, so capacity and Start writes
// cannot consume the promised room.
func reservePrepareResolution(state journal) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	need := len(data)
	for _, record := range state.PrepareGrants {
		// A closed or reconciled record never writes again.
		if record.Closure != nil || record.Reconciliation != nil {
			continue
		}
		need += prepareResolutionSlack
		if record.Outcome != nil {
			continue
		}
		request, err := json.Marshal(record.Request)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrJournal, err)
		}
		need += len(request)
	}
	if need > maxReplacementStoreBytes {
		return fmt.Errorf("%w: journal has no room to resolve another prepare", ErrJournal)
	}
	return nil
}

func (p *Preparer) commitPrepareOutcome(ctx context.Context, state journal, record *prepareGrantRecord, v verifiedRequest) error {
	intent := record.Intent
	outcome := PrepareOutcome{IntentID: intent.ID}
	fresh := p.checkFresh(v, p.now())
	if fresh == nil {
		grant, err := boundedOwnerCall(ctx, func(callCtx context.Context) (PrepareGrant, error) {
			return p.grants.owner.HoldPrepare(callCtx, signedDecision(record.Request), copyPrepareIntent(intent))
		})
		if err != nil {
			return fmt.Errorf("%w: %w", ErrGateway, err)
		}
		if grant.IntentID != intent.ID || !validID(grant.GrantID) {
			return ErrGateway
		}
		outcome.GrantID = grant.GrantID
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := p.now().UTC()
	if fresh == nil {
		fresh = p.checkFresh(v, now)
	}
	// The owner's hold lapses at the decision's expiry. Commit success only
	// while one bounded finish call can still reach the owner before then.
	if fresh == nil && !now.Add(prepareOwnerCallTimeout).Before(v.decision.ExpiresAt) {
		fresh = ErrExpired
	}
	switch {
	case errors.Is(fresh, ErrExpired):
		outcome.Abort = "expired"
	case errors.Is(fresh, ErrStalePlan):
		outcome.Abort = "stale-plan"
	case fresh != nil:
		return fresh
	default:
		if err := p.ledger.Check(); err != nil {
			return err
		}
		// Take the finish-window margin again after the ledger check, just
		// before the durable write.
		if !p.now().Add(prepareOwnerCallTimeout).Before(v.decision.ExpiresAt) {
			outcome.Abort = "expired"
			break
		}
		receipt := Prepared{OperationID: intent.OperationID, DeploymentID: intent.DeploymentID, Generation: 1,
			DecisionHash: intent.DecisionSHA256, ClaimedAt: now}
		outcome.ReceiptSHA256 = prepareDigest("axis.prepare-receipt/v1", receipt)
		state.Operations[intent.OperationID] = preparedRecord{Receipt: receipt, Request: record.Request}
	}
	record.Outcome = &outcome
	state.PrepareGrants[intent.OperationID] = *record
	return p.writePrepareResolution(state)
}

func copyPrepareIntent(intent PrepareGrantIntent) PrepareGrantIntent {
	intent.Aliases = slices.Clone(intent.Aliases)
	return intent
}

func (p *Preparer) requirePrepareClosure(state journal, id string) error {
	record, exists := state.PrepareGrants[id]
	if !exists && p.grants == nil {
		return nil
	}
	// A closure is usable only under the enrollment that issued it. After the
	// target rebinds to a later generation, an earlier closure grants nothing.
	if !exists || p.grants == nil || record.Reconciliation != nil || record.Closure == nil || record.Outcome.Abort != "" ||
		record.Intent.Generation != p.grants.generation {
		return ErrGateway
	}
	return p.grants.store.syncStoreParent(p.path)
}
