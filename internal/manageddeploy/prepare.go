package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

var (
	ErrExpired   = errors.New("managed deployment approval is outside its dispatch window")
	ErrStalePlan = errors.New("managed deployment plan is stale or uses a superseded policy")
	ErrConflict  = errors.New("managed deployment operation or generation conflicts")
	ErrGateway   = errors.New("managed deployment route authority is unavailable")
	ErrJournal   = errors.New("managed deployment journal cannot be verified")
)

const journalSchema = "axis.engine-operations/v1"

// GatewayAdmission is a trusted, read-only probe of the mutation authority.
// Success means all effective registry owners and serving workers enforce
// expected revisions and owners, the supplied before-state is current, and
// canary aliases are isolated. Every later mutation still needs its own CAS.
type GatewayAdmission interface {
	CheckManagedRoutes(context.Context, RouteScope) error
}

// AdmissionPolicy is installed by the target owner. The digest pins the
// approved planner policy. The age is a bound on the plan at claim time.
// Resource and identity observations must also be rechecked before dispatch.
type AdmissionPolicy struct {
	ApprovedDigest string
	MaxPlanAge     time.Duration
}

// Preparer claims a generation in the target-owned operation journal. A
// prepared receipt describes a claim only. It cannot authorize dispatch.
type Preparer struct {
	path      string
	ledger    *reservation.ManagedLedger
	target    Target
	gatewayID string
	operator  ed25519.PublicKey
	gateway   GatewayAdmission
	policy    AdmissionPolicy
	now       func() time.Time
	grants    *prepareGrantAuthority

	// Historical user-scope guest fixtures exercise native reconciliation.
	// allowUserSystemdFixture is set only by package tests that drive the
	// user-manager regression fixture; no exported constructor sets it, so a
	// production preparer refuses every new systemd-user claim.
	allowUserSystemdFixture bool
}

type Prepared struct {
	OperationID  string    `json:"operation_id"`
	DeploymentID string    `json:"deployment_id"`
	Generation   uint64    `json:"generation"`
	DecisionHash string    `json:"decision_sha256"`
	ClaimedAt    time.Time `json:"claimed_at"`
}

type preparedRecord struct {
	Receipt             Prepared    `json:"receipt"`
	Request             Request     `json:"request"`
	ReservationIntentID string      `json:"reservation_intent_id,omitempty"`
	ReservationID       string      `json:"reservation_id,omitempty"`
	LaunchIntentID      string      `json:"launch_intent_id,omitempty"`
	Started             *Invocation `json:"started,omitempty"`
}

type journal struct {
	Schema        string                        `json:"schema"`
	Target        Target                        `json:"target"`
	GatewayID     string                        `json:"gateway_id"`
	Operations    map[string]preparedRecord     `json:"operations"`
	PrepareGrants map[string]prepareGrantRecord `json:"prepare_grants,omitempty"`
}

// NewPreparer takes its trust roots and journal directory from the target
// service configuration. The directory must already be private and controlled
// by that service. No part of the directory or gateway comes from the request.
func NewPreparer(directory, ledgerPath string, target Target, gatewayID string, operator ed25519.PublicKey, gateway GatewayAdmission, policy AdmissionPolicy) (*Preparer, error) {
	if !validTarget(target) || !validID(gatewayID) || len(operator) != ed25519.PublicKeySize ||
		!validDigest(policy.ApprovedDigest) || policy.MaxPlanAge <= 0 {
		return nil, fmt.Errorf("%w: invalid local target, gateway, operator key or approval policy", ErrApproval)
	}
	if gateway == nil {
		return nil, ErrGateway
	}
	if !cleanAbsolute(directory) || directory == string(filepath.Separator) {
		return nil, fmt.Errorf("%w: journal directory must be an absolute private path", ErrJournal)
	}
	if err := checkJournalDirectory(directory); err != nil {
		return nil, err
	}
	ledger, err := reservation.BindManagedLedger(ledgerPath)
	if err != nil {
		return nil, err
	}
	return &Preparer{path: filepath.Join(directory, "operations.json"), ledger: ledger, target: target, gatewayID: gatewayID,
		operator: append(ed25519.PublicKey(nil), operator...), gateway: gateway, policy: policy, now: time.Now}, nil
}

// Prepare verifies the signed request and claims its expected generation. Exact
// replays return the original receipt, including after the approval expires,
// except a replay of a prepare grant the operator reconciled, which returns
// ErrGateway.
// Missing or ambiguous state never authorizes a replacement operation.
func (p *Preparer) Prepare(ctx context.Context, req Request) (Prepared, error) {
	req, verified, err := p.verify(req)
	if err != nil {
		return Prepared{}, err
	}
	if p.grants != nil {
		return p.prepareUnderGrant(ctx, verified, req)
	}
	if receipt, err := p.claim(ctx, verified, req, false); err != nil || receipt.Generation != 0 {
		return receipt, err
	}
	if err := p.gateway.CheckManagedRoutes(ctx, verified.decision.Routes); err != nil {
		return Prepared{}, fmt.Errorf("%w: %w", ErrGateway, err)
	}
	return p.claim(ctx, verified, req, true)
}

func (p *Preparer) claim(ctx context.Context, verified verifiedRequest, req Request, qualifiedGateway bool) (Prepared, error) {
	d := verified.decision
	unlock, err := p.lockJournal(ctx)
	if err != nil {
		return Prepared{}, err
	}
	defer unlock()
	state, err := p.readJournal()
	if err != nil {
		return Prepared{}, err
	}
	if len(state.PrepareGrants) != 0 {
		return Prepared{}, ErrGateway
	}
	hash := digest(req.Decision)
	if previous, exists := state.Operations[d.OperationID]; exists {
		if previous.Receipt.DecisionHash != hash {
			return Prepared{}, fmt.Errorf("%w: operation already has a different decision", ErrConflict)
		}
		// A prior write may have returned a directory sync error after rename.
		// Establish durability before treating a visible record as a receipt.
		if err := persist.SyncParentStrict(p.path); err != nil {
			return Prepared{}, fmt.Errorf("%w: %w", ErrJournal, err)
		}
		return previous.Receipt, nil
	}
	for _, previous := range state.Operations {
		if previous.Receipt.DeploymentID == d.DeploymentID {
			return Prepared{}, fmt.Errorf("%w: a prepared generation is already pending", ErrConflict)
		}
	}
	if *d.ExpectedGeneration != 0 {
		return Prepared{}, fmt.Errorf("%w: deployment has no matching prior generation", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return Prepared{}, err
	}
	now := p.now().UTC()
	if err := p.checkFresh(verified, now); err != nil {
		return Prepared{}, err
	}
	if !qualifiedGateway {
		return Prepared{}, nil
	}
	if err := p.ledger.Check(); err != nil {
		return Prepared{}, err
	}
	receipt := Prepared{OperationID: d.OperationID, DeploymentID: d.DeploymentID,
		Generation: *d.ExpectedGeneration + 1, DecisionHash: hash, ClaimedAt: now}
	state.Operations[d.OperationID] = preparedRecord{Receipt: receipt, Request: req}
	if err := p.writeJournal(state); err != nil {
		return Prepared{}, err
	}
	return receipt, nil
}

func (p *Preparer) verify(req Request) (Request, verifiedRequest, error) {
	if len(req.Plan) > maxPlanBytes || len(req.Decision) > maxApproval || len(req.Signature) != ed25519.SignatureSize {
		return Request{}, verifiedRequest{}, fmt.Errorf("%w: request size", ErrApproval)
	}
	req = Request{Plan: append([]byte(nil), req.Plan...), Decision: append([]byte(nil), req.Decision...),
		Signature: append([]byte(nil), req.Signature...)}
	verified, err := verifyRequest(req, p.operator, p.target, p.gatewayID)
	return req, verified, err
}

func (p *Preparer) lockJournal(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := checkJournalDirectory(filepath.Dir(p.path)); err != nil {
		return nil, err
	}
	if err := checkPrivate(p.path+".lock", false, true); err != nil {
		return nil, err
	}
	// A held journal lock must not outlive the caller's deadline: another
	// holder may be waiting on the gateway inside ReserveCapacity.
	if p.grants != nil {
		f, err := p.grants.store.owners[0].acquire(ctx)
		if err != nil {
			return nil, err
		}
		return func() { _ = f.Close() }, nil
	}
	unlock, err := persist.LockFileContext(ctx, p.path)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return unlock, nil
}

func (p *Preparer) checkFresh(verified verifiedRequest, now time.Time) error {
	d := verified.decision
	if d.Target.Supervisor == "systemd-user" && !p.allowUserSystemdFixture {
		return fmt.Errorf("%w: user-managed Linux receipts are available for reconciliation only", ErrApproval)
	}
	if now.Before(d.IssuedAt) || !now.Before(d.ExpiresAt) {
		return ErrExpired
	}
	if verified.approvedPolicyDigest != p.policy.ApprovedDigest || now.Sub(verified.planCreatedAt) >= p.policy.MaxPlanAge {
		return ErrStalePlan
	}
	return nil
}

func (p *Preparer) writeJournal(state journal) error {
	// The reserve follows the journal's open records, not the writer's mode,
	// so an ungated controller on the same journal cannot take the room.
	if p.grants != nil || len(state.PrepareGrants) != 0 {
		if err := reservePrepareResolution(state); err != nil {
			return err
		}
	}
	return p.writePrepareResolution(state)
}

// writePrepareResolution writes the journal without the resolution reserve
// check. Only a prepare outcome or closure, which consume their own reserve,
// use it directly.
func (p *Preparer) writePrepareResolution(state journal) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	if p.grants != nil {
		return p.grants.store.writeBound(p.path, data)
	}
	if err := persist.WritePrivateFileAtomic(p.path, data); err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	if err := persist.SyncParentStrict(p.path); err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return nil
}

func (p *Preparer) readJournal() (journal, error) {
	data, err := p.readJournalBytes()
	if err != nil {
		return journal{}, err
	}
	return p.decodeJournal(data)
}

func (p *Preparer) readJournalBytes() ([]byte, error) {
	if p.grants != nil {
		return p.grants.store.read(p.path)
	}
	// Require explicit journal provisioning. A lost journal must never be
	// interpreted as a new target with no prior operations.
	if err := checkPrivate(p.path, false, false); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p.path)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return data, nil
}

func (p *Preparer) decodeJournal(data []byte) (journal, error) {
	var state journal
	if persist.DecodeStrictJSON(data, &state) != nil || state.Schema != journalSchema || state.Target != p.target ||
		state.GatewayID != p.gatewayID || state.Operations == nil {
		return state, fmt.Errorf("%w: invalid operation record format", ErrJournal)
	}
	deployments := make(map[string]bool, len(state.Operations))
	for id, record := range state.Operations {
		r := record.Receipt
		var d Decision
		if id != r.OperationID || !validOperationID(id) || !validOperationID(r.DeploymentID) || r.Generation != 1 ||
			r.DecisionHash != digest(record.Request.Decision) || deployments[r.DeploymentID] ||
			!validSignature(record.Request, p.operator) || persist.DecodeStrictJSON(record.Request.Decision, &d) != nil || d.OperationID != id ||
			d.DeploymentID != r.DeploymentID || d.ExpectedGeneration == nil || *d.ExpectedGeneration != 0 ||
			d.Target != p.target || d.Routes.GatewayID != p.gatewayID || d.PlanSHA256 != digest(record.Request.Plan) ||
			r.ClaimedAt.Before(d.IssuedAt) || !r.ClaimedAt.Before(d.ExpiresAt) {
			return state, fmt.Errorf("%w: contradictory operation record", ErrJournal)
		}
		reservationID := (reservation.ManagedOwner{OperationID: id}).ReservationID()
		if (record.ReservationIntentID != "" && record.ReservationIntentID != reservationID) ||
			(record.ReservationID != "" && (record.ReservationID != reservationID || record.ReservationIntentID != reservationID)) {
			return state, fmt.Errorf("%w: contradictory reservation effect receipt", ErrJournal)
		}
		if record.LaunchIntentID != "" && (record.ReservationID == "" || record.LaunchIntentID != launchKey(d, r).EffectID) ||
			(record.Started != nil && (record.LaunchIntentID == "" || record.Started.Key != launchKey(d, r))) {
			return state, fmt.Errorf("%w: contradictory supervisor effect receipt", ErrJournal)
		}
		deployments[r.DeploymentID] = true
	}
	return state, p.validatePrepareGrants(state)
}

func checkPrivate(path string, directory, allowMissing bool) error {
	return checkPrivateOwner(path, uint32(os.Geteuid()), directory, allowMissing)
}

func checkPrivateOwner(path string, uid uint32, directory, allowMissing bool) error {
	info, err := os.Lstat(path)
	if allowMissing && errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok || owner.Uid != uid || info.Mode().Perm()&0o077 != 0 ||
		(directory && !info.IsDir()) || (!directory && (!info.Mode().IsRegular() || owner.Nlink != 1)) {
		return fmt.Errorf("%w: state path is not private, owned and of the expected type", ErrJournal)
	}
	return nil
}

func checkJournalDirectory(directory string) error {
	dir, err := openProtectedPath(directory, uint32(os.Geteuid()), true)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	defer dir.Close()
	return checkPrivate(directory, true, false)
}
