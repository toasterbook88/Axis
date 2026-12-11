package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"slices"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

const reconciliationSchema = "axis.prepare-reconciliation/v1"

// PrepareReconciliation is an operator-signed decision that retires one
// stranded prepare grant record. It names the record by operation ID, intent
// ID and decision digest, and is issued only after that decision expired.
type PrepareReconciliation struct {
	Schema         string    `json:"schema"`
	Target         Target    `json:"target"`
	GatewayID      string    `json:"gateway_id"`
	OperationID    string    `json:"operation_id"`
	IntentID       string    `json:"intent_id"`
	DecisionSHA256 string    `json:"decision_sha256"`
	Reason         string    `json:"reason"`
	IssuedAt       time.Time `json:"issued_at"`
}

// SignedReconciliation is a reconciliation document exactly as signed.
type SignedReconciliation struct {
	Document  []byte `json:"document"`
	Signature []byte `json:"signature"`
}

// ReconciledPrepare is the signed reconciliation kept on its record, so every
// later reader re-verifies it instead of trusting the journal field.
type ReconciledPrepare struct {
	Document  []byte `json:"document"`
	Signature []byte `json:"signature"`
}

// ReconciliationSigningInput separates reconciliation signatures from decision
// and replacement-decision signatures made with the same operator key.
func ReconciliationSigningInput(document []byte) []byte {
	return append([]byte(reconciliationSchema+"\x00"), document...)
}

func validReason(reason string) bool {
	switch reason {
	case "conflicting-owner-outcome", "re-enrolled", "expired-unstarted":
		return true
	}
	return false
}

// verifyReconciliation checks the signature, the strict document and its
// binding to this Preparer's target and gateway.
func (p *Preparer) verifyReconciliation(document, signature []byte) (PrepareReconciliation, error) {
	var doc PrepareReconciliation
	if len(document) == 0 || len(document) > maxApproval || len(signature) != ed25519.SignatureSize ||
		len(p.operator) != ed25519.PublicKeySize || !ed25519.Verify(p.operator, ReconciliationSigningInput(document), signature) {
		return doc, fmt.Errorf("%w: reconciliation signature", ErrApproval)
	}
	if persist.DecodeStrictJSON(document, &doc) != nil || doc.Schema != reconciliationSchema || !validReason(doc.Reason) ||
		doc.IssuedAt.IsZero() || !validID(doc.OperationID) || !validID(doc.IntentID) || !validDigest(doc.DecisionSHA256) {
		return doc, fmt.Errorf("%w: reconciliation document", ErrApproval)
	}
	if doc.Target != p.target || doc.GatewayID != p.gatewayID {
		return doc, fmt.Errorf("%w: reconciliation names another target", ErrApproval)
	}
	return doc, nil
}

// reconciliationEligible reports whether a record may be reconciled at the
// given time: its decision expired, it is not a closed abort, and its
// operation, if any, never reserved capacity or launched.
func reconciliationEligible(record prepareGrantRecord, op preparedRecord, prepared bool, decision Decision, at time.Time) bool {
	if at.Before(decision.ExpiresAt) {
		return false
	}
	if record.Closure != nil && record.Outcome != nil && record.Outcome.Abort != "" {
		return false
	}
	return !prepared || (op.ReservationID == "" && op.ReservationIntentID == "" && op.LaunchIntentID == "" && op.Started == nil)
}

// checkReconciliation re-verifies a stored reconciliation against its record.
func (p *Preparer) checkReconciliation(id string, record prepareGrantRecord, op preparedRecord, prepared bool, decision Decision) error {
	doc, err := p.verifyReconciliation(record.Reconciliation.Document, record.Reconciliation.Signature)
	if err != nil || doc.OperationID != id || doc.IntentID != record.Intent.ID || doc.DecisionSHA256 != record.Intent.DecisionSHA256 ||
		!reconciliationEligible(record, op, prepared, decision, doc.IssuedAt) {
		return ErrJournal
	}
	return nil
}

// ReconcilePrepare applies an operator-signed reconciliation to one stranded
// prepare grant record. A reconciled record is terminal: it never reaches
// capacity, launch or migration authority, and it no longer reserves its
// deployment ID. Replaying the same reconciliation returns nil.
func (p *Preparer) ReconcilePrepare(ctx context.Context, signed SignedReconciliation) error {
	if p.grants == nil {
		return ErrGateway
	}
	document, signature := slices.Clone(signed.Document), slices.Clone(signed.Signature)
	doc, err := p.verifyReconciliation(document, signature)
	if err != nil {
		return err
	}
	unlock, err := p.lockJournal(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := p.readJournal()
	if err != nil {
		return err
	}
	record, exists := state.PrepareGrants[doc.OperationID]
	if !exists || record.Intent.ID != doc.IntentID || record.Intent.DecisionSHA256 != doc.DecisionSHA256 {
		return fmt.Errorf("%w: reconciliation names no matching prepare record", ErrConflict)
	}
	if r := record.Reconciliation; r != nil {
		if bytes.Equal(r.Document, document) && bytes.Equal(r.Signature, signature) {
			return nil
		}
		return fmt.Errorf("%w: record is already reconciled", ErrConflict)
	}
	v, err := verifyRequest(record.Request, p.operator, p.target, p.gatewayID)
	if err != nil {
		return ErrJournal
	}
	op, prepared := state.Operations[doc.OperationID]
	if !reconciliationEligible(record, op, prepared, v.decision, doc.IssuedAt) ||
		!reconciliationEligible(record, op, prepared, v.decision, p.now()) {
		return fmt.Errorf("%w: record is not eligible for reconciliation", ErrConflict)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record.Reconciliation = &ReconciledPrepare{Document: document, Signature: signature}
	state.PrepareGrants[doc.OperationID] = record
	return p.writeJournal(state)
}
