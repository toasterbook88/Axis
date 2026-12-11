package manageddeploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
)

const nativeStartSchema = "axis.engine-native-starts/v1"

var ErrNativeStartAccepted = errors.New("managed supervisor already accepted the start effect")

// NativeStartHistory is the effect owner's durable acceptance record. A
// controller and its supervisor keep separate records: an absent native job
// alone cannot establish that a start was never accepted.
type NativeStartHistory struct {
	path   string
	target Target
	now    func() time.Time
}

type nativeStartRecord struct {
	AcceptedAt time.Time          `json:"accepted_at"`
	SHA256     string             `json:"dispatch_sha256"`
	Dispatch   LaunchDispatch     `json:"dispatch"`
	Scheduled  *NativeJob         `json:"scheduled,omitempty"`
	Activation *ActivationReceipt `json:"activation,omitempty"`
}

// NativeJob binds the scheduler's returned job ID to the invocation observed
// while that exact job remains pending in the privileged manager.
type NativeJob struct {
	JobID           uint64 `json:"job_id"`
	InvocationID    string `json:"invocation_id"`
	ManagerIdentity string `json:"manager_identity"`
}

func (j NativeJob) valid() bool {
	return j.JobID > 0 && validID(j.InvocationID) && validID(j.ManagerIdentity)
}

type nativeStartFile struct {
	Schema  string                       `json:"schema"`
	Target  Target                       `json:"target"`
	Effects map[string]nativeStartRecord `json:"effects"`
}

// NewNativeStartHistory opens an explicitly provisioned file in the dedicated
// target account's protected directory. Missing state is ambiguous.
func NewNativeStartHistory(path string, target Target) (*NativeStartHistory, error) {
	if !cleanAbsolute(path) || !validTarget(target) {
		return nil, ErrLaunchState
	}
	h := &NativeStartHistory{path: path, target: target, now: time.Now}
	if _, err := h.read(); err != nil {
		return nil, err
	}
	return h, nil
}

// AcceptStart writes the effect owner's acceptance before submitting the job.
// The caller must hold the deployment fence and the enqueue callback must
// submit only a guarded invocation. Errors after acceptance remain ambiguous
// and do not authorize enqueueing the same effect again.
func (h *NativeStartHistory) AcceptStart(ctx context.Context, dispatch LaunchDispatch, enqueue func(context.Context, LaunchDispatch) error) error {
	if enqueue == nil {
		return ErrLaunchState
	}
	return h.acceptWithFence(ctx, dispatch, func(ctx context.Context, dispatch LaunchDispatch) (*NativeJob, error) {
		return nil, enqueue(ctx, dispatch)
	})
}

// AcceptScheduledStart allows a protected scheduler to record the native job
// it submitted, before the guarded child can consume the acceptance. A
// missing queue receipt leaves the accepted effect closed to activation.
func (h *NativeStartHistory) AcceptScheduledStart(ctx context.Context, dispatch LaunchDispatch,
	enqueue func(context.Context, LaunchDispatch) (NativeJob, error)) error {
	if enqueue == nil {
		return ErrLaunchState
	}
	return h.acceptWithFence(ctx, dispatch, func(ctx context.Context, dispatch LaunchDispatch) (*NativeJob, error) {
		job, err := enqueue(ctx, dispatch)
		if err != nil {
			return nil, err
		}
		return &job, nil
	})
}

func (h *NativeStartHistory) acceptWithFence(ctx context.Context, dispatch LaunchDispatch,
	enqueue func(context.Context, LaunchDispatch) (*NativeJob, error)) error {
	if dispatch.withFence == nil || !validNativeDispatch(dispatch, h.target) {
		return ErrLaunchState
	}
	ctx, cancel := context.WithDeadline(ctx, dispatch.DispatchBefore)
	defer cancel()
	return dispatch.withFence(ctx, dispatch, func() error {
		return h.accept(ctx, dispatch, enqueue)
	})
}

func bindNativeFence(dispatch *LaunchDispatch, check func(context.Context) error) (revoke func(), err error) {
	expected, err := json.Marshal(dispatch)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	revoked := false
	dispatch.withFence = func(ctx context.Context, proposed LaunchDispatch, accept func() error) error {
		mu.Lock()
		defer mu.Unlock()
		if revoked {
			return fmt.Errorf("%w: controller no longer holds the native dispatch fence", ErrLaunchState)
		}
		data, err := json.Marshal(proposed)
		if err != nil || digest(data) != digest(expected) {
			return fmt.Errorf("%w: native dispatch differs from the verified launch", ErrLaunchState)
		}
		if err := check(ctx); err != nil {
			return err
		}
		return accept()
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		revoked = true
	}, nil
}

func (h *NativeStartHistory) accept(ctx context.Context, dispatch LaunchDispatch, enqueue func(context.Context, LaunchDispatch) (*NativeJob, error)) error {
	unlock, err := h.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	state, err := h.read()
	if err != nil {
		return err
	}
	if _, accepted := state.Effects[dispatch.Key.EffectID]; accepted {
		return ErrNativeStartAccepted
	}
	for _, record := range state.Effects {
		if record.Dispatch.Key.Unit == dispatch.Key.Unit {
			return fmt.Errorf("%w: supervisor unit already has an accepted generation", ErrLaunchState)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := h.now().UTC()
	if !now.Before(dispatch.DispatchBefore) {
		return ErrExpired
	}
	encoded, err := json.Marshal(dispatch)
	if err != nil {
		return err
	}
	record := nativeStartRecord{AcceptedAt: now, SHA256: digest(encoded), Dispatch: dispatch}
	state.Effects[dispatch.Key.EffectID] = record
	if err := h.write(state); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !h.now().Before(dispatch.DispatchBefore) {
		return ErrExpired
	}
	job, err := enqueue(ctx, dispatch)
	if err != nil || job == nil {
		return err
	}
	if !job.valid() {
		return fmt.Errorf("%w: native scheduler did not report an owned job", ErrLaunchState)
	}
	record.Scheduled = job
	state.Effects[dispatch.Key.EffectID] = record
	return h.write(state)
}

func (h *NativeStartHistory) lock(ctx context.Context) (func(), error) {
	if err := checkJournalDirectory(filepath.Dir(h.path)); err != nil {
		return nil, err
	}
	if err := checkPrivate(h.path+".lock", false, true); err != nil {
		return nil, err
	}
	return persist.LockFileContext(ctx, h.path)
}

func (h *NativeStartHistory) write(state nativeStartFile) error {
	encodedState, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if len(encodedState) > maxPlanBytes {
		return fmt.Errorf("%w: native acceptance exceeds the readable history limit", ErrLaunchState)
	}
	if err := persist.WritePrivateFileAtomic(h.path, encodedState); err != nil {
		return fmt.Errorf("%w: persist native acceptance: %w", ErrLaunchState, err)
	}
	if err := persist.SyncParentStrict(h.path); err != nil {
		return fmt.Errorf("%w: sync native acceptance: %w", ErrLaunchState, err)
	}
	return nil
}

func (h *NativeStartHistory) lookup(key LaunchKey) (*LaunchDispatch, error) {
	record, err := h.lookupRecord(key)
	if err != nil || record == nil {
		return nil, err
	}
	return &record.Dispatch, nil
}

func (h *NativeStartHistory) lookupRecord(key LaunchKey) (*nativeStartRecord, error) {
	state, err := h.read()
	if err != nil {
		return nil, err
	}
	if record, ok := state.Effects[key.EffectID]; ok {
		if record.Dispatch.Key != key {
			return nil, fmt.Errorf("%w: native acceptance scope differs", ErrLaunchState)
		}
		if err := persist.SyncParentStrict(h.path); err != nil {
			return nil, fmt.Errorf("%w: sync native acceptance: %w", ErrLaunchState, err)
		}
		return &record, nil
	}
	for _, record := range state.Effects {
		if record.Dispatch.Key.Unit == key.Unit {
			return nil, fmt.Errorf("%w: native unit belongs to a different accepted effect", ErrLaunchState)
		}
	}
	return nil, nil
}

// historyActivationPending reports a start systemd has scheduled, the broker
// has not activated, and whose dispatch deadline is still ahead.
func historyActivationPending(state nativeStartFile, now time.Time) bool {
	for _, record := range state.Effects {
		if record.Scheduled != nil && record.Activation == nil && now.Before(record.Dispatch.DispatchBefore) {
			return true
		}
	}
	return false
}

// activationPending is the shutdown drain's view of this history. A history
// that cannot be read does not extend the drain.
func (h *NativeStartHistory) activationPending(now time.Time) bool {
	if h == nil {
		return false
	}
	state, err := h.read()
	if err != nil {
		return false
	}
	return historyActivationPending(state, now)
}

func (h *NativeStartHistory) read() (nativeStartFile, error) {
	var state nativeStartFile
	if err := checkJournalDirectory(filepath.Dir(h.path)); err != nil {
		return state, err
	}
	if err := checkPrivate(h.path, false, false); err != nil {
		return state, err
	}
	data, err := readBoundedInput(h.path, maxPlanBytes)
	if err != nil {
		return state, fmt.Errorf("%w: read native acceptance: %w", ErrLaunchState, err)
	}
	return h.decode(data)
}

func (h *NativeStartHistory) decode(data []byte) (nativeStartFile, error) {
	var state nativeStartFile
	if persist.DecodeStrictJSON(data, &state) != nil || state.Schema != nativeStartSchema || state.Target != h.target || state.Effects == nil {
		return state, fmt.Errorf("%w: invalid native acceptance history", ErrLaunchState)
	}
	units := make(map[string]bool, len(state.Effects))
	for id, record := range state.Effects {
		d := record.Dispatch
		encoded, err := json.Marshal(d)
		if err != nil || id != d.Key.EffectID || units[d.Key.Unit] || record.AcceptedAt.IsZero() ||
			!record.AcceptedAt.Before(d.DispatchBefore) || record.SHA256 != digest(encoded) || !validNativeDispatch(d, h.target) {
			return state, fmt.Errorf("%w: contradictory native acceptance", ErrLaunchState)
		}
		if record.Scheduled != nil && !record.Scheduled.valid() {
			return state, fmt.Errorf("%w: contradictory native job receipt", ErrLaunchState)
		}
		if record.Activation != nil && (record.Scheduled == nil || record.Activation.InvocationID != record.Scheduled.InvocationID ||
			record.Activation.ManagerIdentity != record.Scheduled.ManagerIdentity ||
			!record.Activation.matches(d.Key) || record.Activation.ActivatedAt.Before(record.AcceptedAt) || !record.Activation.ActivatedAt.Before(d.DispatchBefore)) {
			return state, fmt.Errorf("%w: contradictory child activation", ErrLaunchState)
		}
		units[d.Key.Unit] = true
	}
	return state, nil
}

func validNativeDispatch(d LaunchDispatch, target Target) bool {
	k := d.Key
	manifestHash, err := d.Manifest.Digest()
	return err == nil && manifestHash == k.ManifestSHA256 && d.Manifest.Schema == manifestSchema && d.Manifest.Target == target &&
		validNativeKey(k, target) && d.PublisherUID != target.UID && !d.DispatchBefore.IsZero() && matchesEnvironment(d.Manifest, d.Environment)
}

func validNativeKey(k LaunchKey, target Target) bool {
	if !validDigest(k.DecisionSHA256) || !validDigest(k.ManifestSHA256) || !validOperationID(k.DeploymentID) ||
		!validOperationID(k.OperationID) || k.Generation == 0 {
		return false
	}
	expected := launchKey(Decision{Target: target, DeploymentID: k.DeploymentID, OperationID: k.OperationID, ManifestSHA256: k.ManifestSHA256},
		Prepared{Generation: k.Generation, DecisionHash: k.DecisionSHA256})
	return k == expected
}
