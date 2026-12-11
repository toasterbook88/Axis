package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

const claimsSchema = "axis.engine-replacement-intents/v2"

// ReplacementIntent identifies a reserved successor sequence. Every external
// effect still requires its own owner fence, evidence and durable receipt.
type ReplacementIntent struct {
	OperationID    string                    `json:"operation_id"`
	DeploymentID   string                    `json:"deployment_id"`
	Generation     uint64                    `json:"generation"`
	Sequence       uint64                    `json:"sequence"`
	DecisionSHA256 string                    `json:"decision_sha256"`
	ClaimedAt      time.Time                 `json:"claimed_at"`
	NativeEffectID string                    `json:"native_effect_id"`
	RouteEffects   []ReplacementRouteEffects `json:"route_effects"`
}

type ReplacementRouteEffects struct {
	Alias    string `json:"alias"`
	Withdraw string `json:"withdraw,omitempty"`
	Restore  string `json:"restore"`
	Cleanup  string `json:"cleanup"`
}

type replacementClaimRecord struct {
	Intent    ReplacementIntent `json:"intent"`
	Decision  []byte            `json:"decision"`
	Signature []byte            `json:"signature"`
}

type replacementClaims struct {
	Schema        string                            `json:"schema"`
	PairID        string                            `json:"pair_id"`
	Records       map[string]replacementClaimRecord `json:"records"`
	needsRepair   bool
	RecordsSHA256 string `json:"records_sha256"`
}

func claimsPath(path, pairID string) string {
	return bootstrapPath(path, pairID) + ".claims"
}

// An intent is single assignment for this pair and predecessor. The journal
// and these immutable records must be backed up and restored as one authority.
// Restoring an older complete authority requires external writer exclusion.
func predecessorClaimPath(path string, first initialInvocation) string {
	return path + ".first." + strings.TrimPrefix(first.Key.EffectID, "sha256:")
}

func (c *replacementClaims) checksum() (string, error) {
	data, err := json.Marshal(c.Records)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

func (s replacementStore) stageClaims(sel replacementSelector) error {
	c := replacementClaims{Schema: claimsSchema, PairID: sel.PairID, Records: map[string]replacementClaimRecord{}}
	c.RecordsSHA256 = digest([]byte("{}"))
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	// Before publishing the selector only the exact empty store is valid.
	return s.immutable(claimsPath(s.p.path, sel.PairID), data)
}

func replacementIntent(pairID, decisionHash string, d ReplacementDecision, at time.Time) ReplacementIntent {
	effect := func(stage, alias string) string {
		return digest([]byte(claimsSchema + "\x00" + pairID + "\x00" + decisionHash + "\x00" + stage + "\x00" + alias))
	}
	r := ReplacementIntent{OperationID: d.OperationID, DeploymentID: d.DeploymentID, Generation: d.Generation,
		Sequence: d.ExpectedInvocationSequence + 1, DecisionSHA256: decisionHash, ClaimedAt: at, NativeEffectID: effect("native", "")}
	for _, route := range d.Routes.Before {
		item := ReplacementRouteEffects{Alias: route.Alias, Restore: effect("restore", route.Alias), Cleanup: effect("cleanup", route.Alias)}
		if route.State == "present" {
			item.Withdraw = effect("withdraw", route.Alias)
		}
		r.RouteEffects = append(r.RouteEffects, item)
	}
	return r
}

func (s replacementStore) readClaims(sel replacementSelector, pair replacementPair) (replacementClaims, error) {
	var c replacementClaims
	path := claimsPath(s.p.path, sel.PairID)
	data, err := s.read(path)
	if err != nil {
		return c, err
	}
	if persist.DecodeStrictJSON(data, &c) != nil || c.Schema != claimsSchema || c.PairID != sel.PairID || c.Records == nil ||
		len(c.Records) > len(pair.controller.First) || (sel.State == "preparing" && len(c.Records) != 0) {
		return c, ErrJournal
	}
	checksum, err := c.checksum()
	if err != nil || checksum != c.RecordsSHA256 {
		return c, ErrJournal
	}
	// Recover an immutable intent whose index update was interrupted or whose
	// index was separately restored to an older valid revision. An indexed
	// operation missing its immutable record always fails closed.
	indexed := len(c.Records)
	native, err := s.h.decode(pair.native.Original)
	if err != nil {
		return c, err
	}
	ops, err := s.p.decodeJournal(pair.controller.Original)
	if err != nil {
		return c, err
	}
	for deployment, first := range pair.controller.First {
		raw, err := s.read(predecessorClaimPath(path, first))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return c, err
		}
		if sel.State != "active" {
			return c, ErrJournal
		}
		var rec replacementClaimRecord
		if persist.DecodeStrictJSON(raw, &rec) != nil {
			return c, ErrJournal
		}
		d, err := s.p.decodeReplacement(rec.Decision, rec.Signature)
		if err != nil {
			return c, err
		}
		if d.DeploymentID != deployment || d.PredecessorReceiptSHA256 != first.ReceiptSHA256 ||
			rec.Intent.ClaimedAt.Before(d.IssuedAt) || !rec.Intent.ClaimedAt.Before(d.ExpiresAt) {
			return c, ErrJournal
		}
		if _, err := s.p.matchFirstReplacement(ops, native, d); err != nil {
			return c, err
		}
		want := replacementIntent(sel.PairID, digest(rec.Decision), d, rec.Intent.ClaimedAt)
		wantBytes, err := json.Marshal(replacementClaimRecord{Intent: want, Decision: rec.Decision, Signature: rec.Signature})
		if err != nil || !bytes.Equal(wantBytes, raw) {
			return c, ErrJournal
		}
		if existing, ok := c.Records[d.OperationID]; ok {
			b, err := json.Marshal(existing)
			if err != nil || !bytes.Equal(b, raw) {
				return c, ErrJournal
			}
			indexed--
		} else {
			c.Records[d.OperationID] = rec
			c.needsRepair = true
		}
	}
	if indexed != 0 {
		return c, ErrJournal
	}
	// A process may have lost the post-rename directory sync or its reply.
	return c, s.syncParent(path)
}

// ClaimFirstReplacement reserves the first successor of an enrolled deployment.
// An exact retry reads its historical intent, including after the decision expires.
func (p *Preparer) ClaimFirstReplacement(ctx context.Context, historyPath string, decision, signature []byte) (ReplacementIntent, error) {
	var zero ReplacementIntent
	if len(decision) > maxApproval || len(signature) != ed25519.SignatureSize {
		return zero, ErrApproval
	}
	decision, signature = slices.Clone(decision), slices.Clone(signature)
	d, err := p.decodeReplacement(decision, signature)
	if err != nil {
		return zero, err
	}
	s, err := p.replacementStore(historyPath)
	if err != nil {
		return zero, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return zero, err
	}
	defer unlock()
	data, err := s.read(s.p.path)
	if err != nil {
		return zero, err
	}
	pair, err := s.selected(data)
	if err != nil {
		return zero, err
	}
	native, err := s.h.decode(pair.native.Original)
	if err != nil {
		return zero, err
	}
	claim, err := p.firstReplacementAuthority(pair.controller.Original, native, d)
	if err != nil {
		return zero, err
	}
	if err := p.checkRetained(claim, d); err != nil {
		return zero, err
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	c := pair.claims
	if prev, exists := c.Records[d.OperationID]; exists {
		if !bytes.Equal(prev.Decision, decision) || !bytes.Equal(prev.Signature, signature) {
			return zero, ErrConflict
		}
		if c.needsRepair {
			if err := s.persistClaims(c, maxReplacementStoreBytes, nil); err != nil {
				return zero, err
			}
		}
		return prev.Intent, nil
	}
	for _, prev := range c.Records {
		if prev.Intent.DeploymentID == d.DeploymentID {
			return zero, ErrConflict
		}
	}
	now := p.now().UTC()
	if now.Before(d.IssuedAt) || !now.Before(d.ExpiresAt) {
		return zero, ErrExpired
	}
	intent := replacementIntent(c.PairID, digest(decision), d, now)
	c.Records[d.OperationID] = replacementClaimRecord{Intent: intent, Decision: decision, Signature: signature}
	first := pair.controller.First[d.DeploymentID]
	if err := s.persistClaims(c, maxReplacementStoreBytes, func(path string) error {
		b, err := json.Marshal(c.Records[d.OperationID])
		if err != nil {
			return err
		}
		return s.immutable(predecessorClaimPath(path, first), b)
	}); err != nil {
		return zero, err
	}
	return intent, nil
}

// Check the complete encoded index before committing the immutable claim.
// A successful immutable write followed by a lost reply is recoverable from readClaims.
func (s replacementStore) persistClaims(c replacementClaims, limit int, beforeIndex func(string) error) error {
	var err error
	c.RecordsSHA256, err = c.checksum()
	if err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if len(b) > limit {
		return fmt.Errorf("%w: replacement index exceeds store limit", ErrJournal)
	}
	path := claimsPath(s.p.path, c.PairID)
	if beforeIndex != nil {
		if err := beforeIndex(path); err != nil {
			return err
		}
	}
	if err := s.write(path, b); err != nil {
		return fmt.Errorf("%w: persist replacement intent: %w", ErrJournal, err)
	}
	return nil
}
