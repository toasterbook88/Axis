package manageddeploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/toasterbook88/axis/internal/persist"
)

// ReplacementEnrollment is provided by the protected target owner. It must
// hold exclusive enrollment authority throughout the callback and independently
// establish that all writers understand v2 or are permanently denied access to
// the unit and both stores. A stopped old process must not regain permission.
type ReplacementEnrollment interface {
	WithUpgradedWriters(context.Context, Target, func() error) error
}

const selectorSchema = "axis.engine-replacement-selector/v2"
const nativeMarkerSchema = "axis.engine-replacement-native-selector/v2"

type replacementSelector struct {
	Schema           string `json:"schema"`
	State            string `json:"state"`
	PairID           string `json:"pair_id"`
	ControllerSHA256 string `json:"controller_sha256"`
	NativeSHA256     string `json:"native_sha256"`
}

type initialInvocation struct {
	Sequence      uint64    `json:"sequence"`
	Key           LaunchKey `json:"key"`
	ReceiptSHA256 string    `json:"receipt_sha256"`
}

// Each immutable v2 bootstrap contains the full original bytes and its
// authoritative lineage index. Later replacement attempts have separate stores.
type replacementBootstrap struct {
	Schema   string                       `json:"schema"`
	PairID   string                       `json:"pair_id"`
	Original []byte                       `json:"original"`
	First    map[string]initialInvocation `json:"first"`
}

type replacementPair struct {
	claims     replacementClaims
	controller replacementBootstrap
	native     replacementBootstrap
}

type replacementStore struct {
	boundStores
	p          *Preparer
	h          *NativeStartHistory
	write      func(string, []byte) error
	syncParent func(string) error
}

func (p *Preparer) replacementStore(historyPath string) (replacementStore, error) {
	if !cleanAbsolute(historyPath) || historyPath == p.path || strings.HasPrefix(historyPath, p.path+".") || strings.HasPrefix(p.path, historyPath+".") {
		return replacementStore{}, ErrJournal
	}
	s := replacementStore{p: p, h: &NativeStartHistory{path: historyPath, target: p.target}}
	for _, path := range []string{p.path, historyPath} {
		owner, err := bindStoreOwner(path)
		if err != nil {
			return replacementStore{}, err
		}
		s.owners = append(s.owners, owner)
	}
	s.write = s.writeBound
	s.syncParent = s.syncStoreParent
	return s, nil
}

// MigrateReplacementStores is a privileged offline enrollment operation.
// Interrupted enrollment resumes from the controller selector. It cannot
// dispatch a model, mutate routes, or grant a replacement operation.
func (p *Preparer) MigrateReplacementStores(ctx context.Context, historyPath string, owner ReplacementEnrollment) error {
	s, err := p.replacementStore(historyPath)
	if err != nil {
		return err
	}
	return s.migrate(ctx, owner)
}

func (s replacementStore) lock(ctx context.Context) (func(), error) {
	controller, err := s.owners[0].acquire(ctx)
	if err != nil {
		return nil, err
	}
	native, err := s.owners[1].acquire(ctx)
	if err != nil {
		controller.Close()
		return nil, err
	}
	unlock := func() { native.Close(); controller.Close() }
	if err := s.checkOwners(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func (s replacementStore) migrate(ctx context.Context, owner ReplacementEnrollment) error {
	if owner == nil {
		return fmt.Errorf("%w: writer enrollment authority is unavailable", ErrJournal)
	}
	var activated bool
	err := owner.WithUpgradedWriters(ctx, s.p.target, func() error {
		unlock, err := s.lock(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		controller, err := s.read(s.p.path)
		if err != nil {
			return err
		}
		native, err := s.read(s.h.path)
		if err != nil {
			return err
		}
		var selector replacementSelector
		if persist.DecodeStrictJSON(controller, &selector) != nil || selector.Schema != selectorSchema {
			selector = s.selector(controller, native)
			pair, err := s.project(selector, controller, native)
			if err != nil {
				return err
			}
			if err := s.stage(selector, pair); err != nil {
				return err
			}
			if err := s.writeJSON(s.p.path, selector); err != nil {
				return err
			}
		}
		if _, err := s.verifyStage(selector); err != nil {
			return err
		}
		if err := s.activate(ctx, selector, native); err != nil {
			return err
		}
		activated = true
		return nil
	})
	if err == nil && !activated {
		return fmt.Errorf("%w: writer qualification did not complete enrollment", ErrJournal)
	}
	return err
}

func (s replacementStore) selector(controller, native []byte) replacementSelector {
	c, n := digest(controller), digest(native)
	// Paths come only from protected local configuration. NUL cannot occur in
	// a filesystem path or a SHA-256 digest.
	pairID := digest([]byte(selectorSchema + "\x00" + s.p.path + "\x00" + s.h.path + "\x00" + s.owners[0].identity() + "\x00" + s.owners[1].identity() + "\x00" + c + "\x00" + n))
	return replacementSelector{Schema: selectorSchema, State: "preparing", PairID: pairID, ControllerSHA256: c, NativeSHA256: n}
}

func (s replacementStore) activate(ctx context.Context, selector replacementSelector, currentNative []byte) error {
	// A prior preparing-selector rename can be visible even when its
	// directory fsync failed. Make that selector durable before marking
	// a native store that may reside on a different filesystem.
	if err := s.syncParent(s.p.path); err != nil {
		return err
	}
	marker := selector
	marker.Schema = nativeMarkerSchema
	marker.State = "selected-by-controller"
	markerData, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	if !bytes.Equal(currentNative, markerData) {
		if selector.State != "preparing" || digest(currentNative) != selector.NativeSHA256 {
			return ErrLaunchState
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.write(s.h.path, markerData); err != nil {
			return err
		}
	}
	if err := s.syncParent(s.h.path); err != nil {
		return err
	}
	if selector.State == "active" {
		return s.syncParent(s.p.path)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	selector.State = "active"
	return s.writeJSON(s.p.path, selector)
}

func (s replacementStore) writeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(data) > maxReplacementStoreBytes {
		return ErrJournal
	}
	return s.write(path, data)
}

func archivePath(path, hash string) string {
	return path + ".v1." + strings.TrimPrefix(hash, "sha256:")
}
func bootstrapPath(path, pairID string) string {
	return path + ".v2." + strings.TrimPrefix(pairID, "sha256:")
}

func (s replacementStore) stage(sel replacementSelector, pair replacementPair) error {
	for _, entry := range []struct {
		path, hash string
		bootstrap  replacementBootstrap
	}{
		{s.p.path, sel.ControllerSHA256, pair.controller}, {s.h.path, sel.NativeSHA256, pair.native},
	} {
		if err := s.immutable(archivePath(entry.path, entry.hash), entry.bootstrap.Original); err != nil {
			return err
		}
		data, err := json.Marshal(entry.bootstrap)
		if err != nil {
			return err
		}
		if err := s.immutable(bootstrapPath(entry.path, sel.PairID), data); err != nil {
			return err
		}
	}
	return s.stageClaims(sel)
}

func (s replacementStore) immutable(path string, want []byte) error {
	if len(want) > maxReplacementStoreBytes {
		return ErrJournal
	}
	data, err := s.read(path)
	switch {
	case err == nil:
		if !bytes.Equal(data, want) {
			return fmt.Errorf("%w: conflicting immutable store", ErrJournal)
		}
		return s.syncParent(path)
	case errors.Is(err, os.ErrNotExist):
		return s.write(path, want)
	default:
		return err
	}
}

func (s replacementStore) verifyStage(sel replacementSelector) (replacementPair, error) {
	var zero replacementPair
	if sel.Schema != selectorSchema || (sel.State != "active" && sel.State != "preparing") || !validDigest(sel.ControllerSHA256) || !validDigest(sel.NativeSHA256) || !validDigest(sel.PairID) {
		return zero, ErrJournal
	}
	controller, err := s.read(archivePath(s.p.path, sel.ControllerSHA256))
	if err != nil {
		return zero, err
	}
	native, err := s.read(archivePath(s.h.path, sel.NativeSHA256))
	if err != nil {
		return zero, err
	}
	expected := s.selector(controller, native)
	expected.State = sel.State
	if expected != sel {
		return zero, ErrJournal
	}
	pair, err := s.project(sel, controller, native)
	if err != nil {
		return zero, err
	}
	for _, entry := range []struct {
		path      string
		bootstrap replacementBootstrap
	}{{s.p.path, pair.controller}, {s.h.path, pair.native}} {
		want, err := json.Marshal(entry.bootstrap)
		if err != nil {
			return zero, err
		}
		got, err := s.read(bootstrapPath(entry.path, sel.PairID))
		if err != nil {
			return zero, err
		}
		if !bytes.Equal(want, got) {
			return zero, fmt.Errorf("%w: incompatible replacement bootstrap pair", ErrJournal)
		}
	}
	pair.claims, err = s.readClaims(sel, pair)
	if err != nil {
		return zero, err
	}
	return pair, nil
}

func (s replacementStore) project(sel replacementSelector, controller, native []byte) (replacementPair, error) {
	var zero replacementPair
	if len(controller) > 64<<20 || len(native) > maxPlanBytes {
		return zero, fmt.Errorf("%w: migration input exceeds the supported bootstrap size", ErrJournal)
	}
	ops, err := s.p.decodeJournal(controller)
	if err != nil {
		return zero, err
	}
	for _, prepare := range ops.PrepareGrants {
		if (prepare.Closure == nil && prepare.Reconciliation == nil) || prepare.StoreIdentity != s.owners[0].identity() {
			return zero, ErrJournal
		}
	}
	history, err := s.h.decode(native)
	if err != nil {
		return zero, err
	}
	var raw struct {
		Operations map[string]struct{ Started json.RawMessage } `json:"operations"`
	}
	if err := json.Unmarshal(controller, &raw); err != nil {
		return zero, err
	}
	pair := replacementPair{
		controller: replacementBootstrap{Schema: "axis.engine-operations-bootstrap/v2", PairID: sel.PairID, Original: controller, First: map[string]initialInvocation{}},
		native:     replacementBootstrap{Schema: "axis.engine-native-bootstrap/v2", PairID: sel.PairID, Original: native, First: map[string]initialInvocation{}},
	}
	for id, r := range ops.Operations {
		v, err := verifyRequest(r.Request, s.p.operator, s.p.target, s.p.gatewayID)
		if err != nil {
			return zero, err
		}
		if n, ok := history.Effects[r.LaunchIntentID]; ok && n.Dispatch.Key != launchKey(v.decision, r.Receipt) {
			return zero, ErrLaunchState
		}
		if r.Started == nil && ops.PrepareGrants[id].Reconciliation != nil {
			// A reconciled operation never reserved or launched, so it carries
			// no effect into the replacement store.
			continue
		}
		if r.Started == nil {
			// Enrollment cannot move a still-pending v1 apply onto a format
			// whose historical replay cannot complete that native operation.
			return zero, fmt.Errorf("%w: first apply is still pending", ErrLaunchPending)
		}
		inv := r.Started
		n, ok := history.Effects[r.LaunchIntentID]
		if !ok || n.Activation == nil || !n.Activation.matchesInvocation(*inv) || !slices.Equal(inv.Argv, v.manifest.Argv) ||
			!slices.Equal(inv.Environment, n.Dispatch.Environment) || inv.ArtifactSHA256 != v.manifest.Artifact.SHA256 ||
			inv.ExecutableSHA256 != v.manifest.Engine.SHA256 {
			return zero, ErrLaunchState
		}
		first := initialInvocation{Sequence: 1, Key: inv.Key, ReceiptSHA256: digest(raw.Operations[id].Started)}
		pair.controller.First[r.Receipt.DeploymentID] = first
		pair.native.First[r.LaunchIntentID] = first
	}
	for effect, n := range history.Effects {
		key := n.Dispatch.Key
		r, ok := ops.Operations[key.OperationID]
		if !ok || r.LaunchIntentID != effect || key.DecisionSHA256 != r.Receipt.DecisionHash ||
			key.DeploymentID != r.Receipt.DeploymentID || key.Generation != r.Receipt.Generation {
			return zero, ErrLaunchState
		}
	}
	return pair, nil
}

// selected reads an already-active pair under its two owner locks. A
// preparing selector has no current v2 authority. Recovery requires enrollment.
func (s replacementStore) selected(controller []byte) (replacementPair, error) {
	var sel replacementSelector
	if persist.DecodeStrictJSON(controller, &sel) != nil || sel.Schema != selectorSchema || sel.State != "active" {
		return replacementPair{}, ErrJournal
	}
	marker, err := s.read(s.h.path)
	if err != nil {
		return replacementPair{}, err
	}
	expected := sel
	expected.Schema = nativeMarkerSchema
	expected.State = "selected-by-controller"
	var actual replacementSelector
	if persist.DecodeStrictJSON(marker, &actual) != nil || actual != expected {
		return replacementPair{}, ErrLaunchState
	}
	if err := s.syncParent(s.h.path); err != nil {
		return replacementPair{}, err
	}
	if err := s.syncParent(s.p.path); err != nil {
		return replacementPair{}, err
	}
	return s.verifyStage(sel)
}

type HistoricalApply struct {
	Prepared           Prepared
	ReservationID      string
	FirstInvocation    *Invocation
	FirstReceiptSHA256 string
}

// ReadInitialApply retrieves the immutable first apply receipt of a migrated
// deployment. Its invocation, if present, is historical even if no later
// invocation is recorded. It never dispatches or refreshes live readiness.
func (p *Preparer) ReadInitialApply(ctx context.Context, historyPath string, req Request) (HistoricalApply, error) {
	s, err := p.replacementStore(historyPath)
	if err != nil {
		return HistoricalApply{}, err
	}
	req, verified, err := p.verify(req)
	if err != nil {
		return HistoricalApply{}, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return HistoricalApply{}, err
	}
	defer unlock()
	controller, err := s.read(p.path)
	if err != nil {
		return HistoricalApply{}, err
	}
	pair, err := s.selected(controller)
	if err != nil {
		return HistoricalApply{}, err
	}
	state, err := p.decodeJournal(pair.controller.Original)
	if err != nil {
		return HistoricalApply{}, err
	}
	if state.PrepareGrants[verified.decision.OperationID].Reconciliation != nil {
		return HistoricalApply{}, ErrGateway
	}
	r, ok := state.Operations[verified.decision.OperationID]
	if !ok || !bytes.Equal(req.Decision, r.Request.Decision) || !bytes.Equal(req.Signature, r.Request.Signature) || !bytes.Equal(req.Plan, r.Request.Plan) {
		return HistoricalApply{}, ErrConflict
	}
	if err := ctx.Err(); err != nil {
		return HistoricalApply{}, err
	}
	return HistoricalApply{Prepared: r.Receipt, ReservationID: r.ReservationID, FirstInvocation: r.Started,
		FirstReceiptSHA256: pair.controller.First[r.Receipt.DeploymentID].ReceiptSHA256}, nil
}
