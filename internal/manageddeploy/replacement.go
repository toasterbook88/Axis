package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const ReplacementSchema = "axis.engine-replacement/v1"

// ReplacementRoute binds the registered backend separately from the gateway
// writer that owns a route. One writer may own several deployments.
type ReplacementRoute struct {
	RouteVersion
	DeploymentID string `json:"deployment_id,omitempty"`
	InvocationID string `json:"invocation_id,omitempty"`
}

type ReplacementRoutes struct {
	GatewayID string             `json:"gateway_id"`
	Mode      string             `json:"mode"`
	Before    []ReplacementRoute `json:"before"`
}

type ReplacementDecision struct {
	Schema                     string                   `json:"schema"`
	Action                     string                   `json:"action"`
	DeploymentID               string                   `json:"deployment_id"`
	OperationID                string                   `json:"operation_id"`
	Generation                 uint64                   `json:"generation"`
	ExpectedInvocationSequence uint64                   `json:"expected_invocation_sequence"`
	ApplyDecisionSHA256        string                   `json:"apply_decision_sha256"`
	ManifestSHA256             string                   `json:"manifest_sha256"`
	PredecessorReceiptSHA256   string                   `json:"predecessor_receipt_sha256"`
	Target                     Target                   `json:"target"`
	ReservationID              string                   `json:"reservation_id"`
	ReservationOwner           reservation.ManagedOwner `json:"reservation_owner"`
	Routes                     ReplacementRoutes        `json:"routes"`
	IssuedAt                   time.Time                `json:"issued_at"`
	ExpiresAt                  time.Time                `json:"expires_at"`
}

// ReplacementSigningInput separates replacement signatures from apply signatures.
func ReplacementSigningInput(decision []byte) []byte {
	return append([]byte(ReplacementSchema+"\x00"), decision...)
}

func (p *Preparer) decodeReplacement(decision, signature []byte) (ReplacementDecision, error) {
	var d ReplacementDecision
	if len(decision) == 0 || len(decision) > maxApproval || len(signature) != ed25519.SignatureSize {
		return d, ErrApproval
	}
	raw := slices.Clone(decision)
	if !ed25519.Verify(p.operator, ReplacementSigningInput(raw), signature) || persist.DecodeStrictJSON(raw, &d) != nil {
		return ReplacementDecision{}, ErrApproval
	}
	o := d.ReservationOwner
	if d.Schema != ReplacementSchema || d.Action != "replace" || !validOperationID(d.OperationID) ||
		!validOperationID(d.DeploymentID) || !validOperationID(o.OperationID) || o.OperationID == d.OperationID ||
		d.DeploymentID != o.DeploymentID || d.Generation == 0 || d.Generation != o.Generation ||
		d.ReservationID != o.ReservationID() || !validDigest(d.ApplyDecisionSHA256) || d.ApplyDecisionSHA256 != o.DecisionSHA256 ||
		!validDigest(d.ManifestSHA256) || !validDigest(d.PredecessorReceiptSHA256) ||
		d.ExpectedInvocationSequence == 0 || d.ExpectedInvocationSequence == math.MaxUint64 ||
		d.Target != p.target || d.Routes.GatewayID != p.gatewayID ||
		d.IssuedAt.IsZero() || !d.IssuedAt.Before(d.ExpiresAt) {
		return ReplacementDecision{}, ErrApproval
	}
	scope := RouteScope{GatewayID: d.Routes.GatewayID, Mode: d.Routes.Mode}
	for _, route := range d.Routes.Before {
		scope.Before = append(scope.Before, route.RouteVersion)
	}
	if !validRoutes(scope) {
		return ReplacementDecision{}, ErrApproval
	}
	for _, route := range d.Routes.Before {
		// Reserve two revisions for restoration and subsequent cleanup.
		// A currently present route also requires a withdrawal.
		required := uint64(2)
		if route.State == "present" {
			if route.DeploymentID != d.DeploymentID || !validID(route.InvocationID) {
				return ReplacementDecision{}, ErrApproval
			}
			required++
		} else if route.DeploymentID != "" || route.InvocationID != "" {
			return ReplacementDecision{}, ErrApproval
		}
		if route.State == "never-created" || *route.Epoch > math.MaxUint64-required {
			return ReplacementDecision{}, fmt.Errorf("%w: alias has no eligible replacement revision", ErrApproval)
		}
	}
	return d, nil
}

// CheckFirstReplacement checks the signed decision against the target's v1
// journal, retained capacity and native activation history. Success verifies
// historical identity only. Claiming the successor requires the v2 stores
// and fresh stop, capacity and gateway evidence under their effect fences.
func (p *Preparer) CheckFirstReplacement(ctx context.Context, historyPath string, decision, signature []byte) error {
	d, err := p.decodeReplacement(decision, signature)
	if err != nil {
		return err
	}
	if d.ExpectedInvocationSequence != 1 {
		return ErrConflict
	}
	s, err := p.replacementStore(historyPath)
	if err != nil {
		return err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.read(s.p.path)
	if err != nil {
		return err
	}
	var nativeState nativeStartFile
	var header struct{ Schema string }
	if json.Unmarshal(data, &header) != nil {
		return ErrJournal
	}
	if header.Schema == selectorSchema {
		pair, err := s.selected(data)
		if err != nil {
			return err
		}
		data = pair.controller.Original
		nativeState, err = s.h.decode(pair.native.Original)
		if err != nil {
			return err
		}
	} else {
		rawNative, err := s.read(s.h.path)
		if err != nil {
			return err
		}
		nativeState, err = s.h.decode(rawNative)
		if err != nil {
			return err
		}
	}
	claim, err := p.firstReplacementAuthority(data, nativeState, d)
	if err != nil {
		return err
	}
	if err := p.checkRetained(claim, d); err != nil {
		return err
	}
	if err := s.syncParent(s.h.path); err != nil {
		return fmt.Errorf("%w: sync original native history: %w", ErrLaunchState, err)
	}
	if err := s.syncParent(p.path); err != nil {
		return fmt.Errorf("%w: sync original journal: %w", ErrJournal, err)
	}
	now := p.now()
	if now.Before(d.IssuedAt) || !now.Before(d.ExpiresAt) {
		return ErrExpired
	}
	return ctx.Err()
}

// firstReplacementAuthority verifies the immutable original sources supplied
// by the locked journal and native history, or their selected v2 bootstraps.
func (p *Preparer) firstReplacementAuthority(data []byte, nativeState nativeStartFile, d ReplacementDecision) (reservation.ManagedClaim, error) {
	if d.ExpectedInvocationSequence != 1 {
		return reservation.ManagedClaim{}, ErrConflict
	}
	state, err := p.decodeJournal(data)
	if err != nil {
		return reservation.ManagedClaim{}, err
	}
	// Hash the exact stored started object in the validated v1 journal.
	// Re-encoding the invocation could hide a byte-level receipt substitution.
	var wire struct {
		Operations map[string]struct{ Started json.RawMessage } `json:"operations"`
	}
	if err := json.Unmarshal(data, &wire); err != nil || digest(wire.Operations[d.ReservationOwner.OperationID].Started) != d.PredecessorReceiptSHA256 {
		return reservation.ManagedClaim{}, ErrConflict
	}
	return p.matchFirstReplacement(state, nativeState, d)
}

func (p *Preparer) matchFirstReplacement(state journal, nativeState nativeStartFile, d ReplacementDecision) (reservation.ManagedClaim, error) {
	if d.ExpectedInvocationSequence != 1 {
		return reservation.ManagedClaim{}, ErrConflict
	}
	record, exists := state.Operations[d.ReservationOwner.OperationID]
	_, reused := state.Operations[d.OperationID]
	if !exists || reused || record.Started == nil || record.Receipt.DeploymentID != d.DeploymentID ||
		record.Receipt.Generation != d.Generation || record.Receipt.DecisionHash != d.ApplyDecisionSHA256 ||
		record.ReservationID != d.ReservationID {
		return reservation.ManagedClaim{}, ErrConflict
	}
	original, err := verifyRequest(record.Request, p.operator, p.target, p.gatewayID)
	if err != nil {
		return reservation.ManagedClaim{}, err
	}
	if original.decision.ManifestSHA256 != d.ManifestSHA256 || original.decision.Routes.Mode != d.Routes.Mode ||
		len(original.decision.Routes.Before) != len(d.Routes.Before) {
		return reservation.ManagedClaim{}, ErrConflict
	}
	aliases := make(map[string]bool, len(original.decision.Routes.Before))
	for _, route := range original.decision.Routes.Before {
		aliases[route.Alias] = true
	}
	for _, route := range d.Routes.Before {
		if !aliases[route.Alias] || (route.State == "present" && route.InvocationID != record.Started.InvocationID) {
			return reservation.ManagedClaim{}, ErrConflict
		}
	}
	claim := p.reservationClaim(original, record.Receipt)
	inv := record.Started
	native, ok := nativeState.Effects[inv.Key.EffectID]
	if !ok || native.Dispatch.Key != inv.Key || native.Activation == nil || !native.Activation.matchesInvocation(*inv) ||
		native.Activation.ActivatedAt.After(d.IssuedAt) || !slices.Equal(inv.Environment, native.Dispatch.Environment) ||
		inv.ArtifactSHA256 != original.manifest.Artifact.SHA256 || inv.ExecutableSHA256 != original.manifest.Engine.SHA256 ||
		!slices.Equal(inv.Argv, original.manifest.Argv) {
		return reservation.ManagedClaim{}, ErrLaunchState
	}
	return claim, nil
}

func (p *Preparer) checkRetained(claim reservation.ManagedClaim, d ReplacementDecision) error {
	held, err := p.readCapacityReceipt(claim)
	if err != nil {
		return err
	}
	if held == nil || held.Node != claim.Node || held.ID != d.ReservationID || claim.Owner != d.ReservationOwner {
		return ErrConflict
	}
	return nil
}
