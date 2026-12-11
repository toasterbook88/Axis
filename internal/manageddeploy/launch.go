package manageddeploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

var (
	ErrLaunchState   = errors.New("managed supervisor state cannot be verified")
	ErrLaunchPending = errors.New("managed supervisor accepted the start and is awaiting activation")
)

type LaunchKey struct {
	EffectID       string `json:"effect_id"`
	DeploymentID   string `json:"deployment_id"`
	OperationID    string `json:"operation_id"`
	Generation     uint64 `json:"generation"`
	DecisionSHA256 string `json:"decision_sha256"`
	ManifestSHA256 string `json:"manifest_sha256"`
	NodeID         string `json:"node_id"`
	Supervisor     string `json:"supervisor"`
	Namespace      string `json:"namespace"`
	Unit           string `json:"unit"`
	Domain         string `json:"domain"`
	UID            uint32 `json:"uid"`
}

type LaunchDispatch struct {
	Key            LaunchKey      `json:"key"`
	Manifest       LaunchManifest `json:"manifest"`
	PublisherUID   uint32         `json:"publisher_uid"`
	Environment    []string       `json:"environment"`
	DispatchBefore time.Time      `json:"dispatch_before"`
	withFence      func(context.Context, LaunchDispatch, func() error) error
}

type Invocation struct {
	Key              LaunchKey `json:"key"`
	ManagerIdentity  string    `json:"manager_identity"`
	InvocationID     string    `json:"invocation_id"`
	ProcessStart     string    `json:"process_start"`
	Cgroup           string    `json:"cgroup,omitempty"`
	PID              int       `json:"pid"`
	ExecutableSHA256 string    `json:"executable_sha256"`
	ArtifactSHA256   string    `json:"artifact_sha256"`
	Argv             []string  `json:"argv"`
	Environment      []string  `json:"environment"`
}

type SupervisorState struct {
	// NeverAccepted means the owner proved no start for this effect key was
	// accepted and that no pending or foreign job can race the dispatch. An
	// exited or collected job can still have an accepted effect. The zero
	// value is unknown.
	NeverAccepted bool
	// Pending requires a durably accepted native job that is still activating.
	Pending    bool
	Invocation *Invocation
}

// ManagedSupervisor is the target's trusted effect owner. Observe must read
// actual supervisor and process properties and identify any foreign job or
// pending start. Start must deduplicate the durable effect key, compare the
// fence, local identity and dispatch deadline at acceptance, and enforce the
// protected manifest and publisher. Queued starts must use the same guard.
type ManagedSupervisor interface {
	Observe(context.Context, LaunchKey) (SupervisorState, error)
	Start(context.Context, LaunchDispatch) error
}

// Start dispatches the single launch authorized by a reserved operation. A
// verified receipt establishes process identity only. Readiness is a later gate.
// ErrLaunchPending allows a guarded child to consume the launch after this
// call releases the journal. Retrying reconciles the same accepted job.
func (p *Preparer) Start(ctx context.Context, req Request, supervisor ManagedSupervisor, inputs LaunchInputs) (*Invocation, error) {
	if supervisor == nil {
		return nil, ErrLaunchState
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
	record, exists := state.Operations[d.OperationID]
	if !exists || record.Receipt.DecisionHash != digest(req.Decision) || record.ReservationID == "" {
		return nil, fmt.Errorf("%w: no matching reserved generation", ErrConflict)
	}
	if err := inputs.verifyTarget(ctx, p.target); err != nil {
		return nil, err
	}
	claim := p.reservationClaim(verified, record.Receipt)
	held, err := p.readCapacityReceipt(claim)
	if err != nil {
		return nil, fmt.Errorf("%w: capacity hold: %w", ErrLaunchState, err)
	}
	if held == nil {
		return nil, fmt.Errorf("%w: the prepared generation's capacity hold is absent", ErrLaunchState)
	}
	key := launchKey(d, record.Receipt)
	observed, err := observeInvocation(ctx, supervisor, key, verified.manifest)
	if err != nil {
		if errors.Is(err, ErrLaunchPending) && (record.LaunchIntentID != key.EffectID || record.Started != nil) {
			return nil, fmt.Errorf("%w: pending native job has no current launch intent", ErrLaunchState)
		}
		return nil, err
	}
	if observed != nil {
		if record.LaunchIntentID == "" {
			return nil, fmt.Errorf("%w: preexisting process has no launch intent", ErrLaunchState)
		}
		if record.Started != nil {
			if !sameInvocation(record.Started, observed) {
				return nil, fmt.Errorf("%w: a replacement invocation requires restart reconciliation", ErrLaunchState)
			}
			if err := persist.SyncParentStrict(p.path); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrJournal, err)
			}
			return observed, nil
		}
		return p.recordStart(state, record, observed)
	}
	if record.Started != nil {
		return nil, fmt.Errorf("%w: previously started process is absent", ErrLaunchState)
	}
	if err := p.checkFresh(verified, p.now()); err != nil {
		return nil, err
	}
	dispatchCtx, cancelDispatch := context.WithDeadline(ctx, claim.DispatchBefore)
	defer cancelDispatch()
	if err := p.gateway.CheckManagedRoutes(dispatchCtx, d.Routes); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrGateway, err)
	}
	if err := inputs.verifyAssets(dispatchCtx, verified.manifest); err != nil {
		return nil, err
	}
	env, err := inputs.environment(dispatchCtx, verified.manifest)
	if err != nil {
		return nil, err
	}
	if err := p.checkFresh(verified, p.now()); err != nil {
		return nil, err
	}
	if record.LaunchIntentID == "" {
		record.LaunchIntentID = key.EffectID
		state.Operations[d.OperationID] = record
		if err := p.writeJournal(state); err != nil {
			return nil, err
		}
	} else if err := persist.SyncParentStrict(p.path); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	if err := inputs.verifyTarget(dispatchCtx, p.target); err != nil {
		return nil, err
	}
	if err := p.checkFresh(verified, p.now()); err != nil {
		return nil, err
	}
	if err := dispatchCtx.Err(); err != nil {
		return nil, err
	}
	manifest := verified.manifest
	manifest.Argv = slices.Clone(manifest.Argv)
	dispatch := LaunchDispatch{Key: key, Manifest: manifest, PublisherUID: inputs.PublisherUID,
		Environment: env, DispatchBefore: claim.DispatchBefore}
	revoke, err := bindNativeFence(&dispatch, func(ctx context.Context) error {
		return p.checkNativeFence(ctx, key, inputs)
	})
	if err != nil {
		return nil, err
	}
	defer revoke()
	if err := supervisor.Start(dispatchCtx, dispatch); err != nil {
		return nil, fmt.Errorf("%w: supervisor dispatch: %w", ErrLaunchState, err)
	}
	invocation, err := observeInvocation(ctx, supervisor, key, verified.manifest)
	if err != nil {
		return nil, err
	}
	if invocation == nil {
		return nil, fmt.Errorf("%w: no invocation observed after dispatch", ErrLaunchState)
	}
	return p.recordStart(state, record, invocation)
}

func (p *Preparer) checkNativeFence(ctx context.Context, key LaunchKey, inputs LaunchInputs) error {
	if err := p.ledger.Check(); err != nil {
		return err
	}
	state, err := p.readJournal()
	if err != nil {
		return err
	}
	// Child activation consumes the same fence as gated Start, so a pending
	// child that Start would refuse cannot be activated through the broker.
	if err := p.requirePrepareClosure(state, key.OperationID); err != nil {
		return err
	}
	record, ok := state.Operations[key.OperationID]
	if !ok || record.ReservationID == "" || record.LaunchIntentID != key.EffectID || record.Started != nil {
		return fmt.Errorf("%w: there is no current native launch fence", ErrLaunchState)
	}
	_, verified, err := p.verify(record.Request)
	if err != nil {
		return err
	}
	if launchKey(verified.decision, record.Receipt) != key {
		return fmt.Errorf("%w: prepared decision no longer matches the native effect", ErrLaunchState)
	}
	if err := inputs.verifyTarget(ctx, p.target); err != nil {
		return err
	}
	held, err := p.readCapacityReceipt(p.reservationClaim(verified, record.Receipt))
	if err != nil {
		return err
	}
	if held == nil {
		return fmt.Errorf("%w: native effect has no verified capacity hold", ErrLaunchState)
	}
	return p.checkFresh(verified, p.now())
}

func launchKey(d Decision, r Prepared) LaunchKey {
	base := digest([]byte(d.Target.Namespace + "\x00" + d.DeploymentID))[len("sha256:"):]
	uid := strconv.FormatUint(uint64(d.Target.UID), 10)
	unit, domain := models.ManagedSystemdUnitPrefix+base[:32]+".service", "user/"+uid
	switch d.Target.Supervisor {
	case "launchd":
		unit, domain = models.ManagedLaunchdLabelPrefix+base[:32], "gui/"+uid
	case models.SupervisorSystemdSystem:
		// Every system-scope target on a host shares the system slice, so
		// the payload UID joins the unit name to keep two accounts apart.
		scoped := digest([]byte(d.Target.Namespace + "\x00" + d.DeploymentID + "\x00" + uid))[len("sha256:"):]
		unit, domain = models.ManagedSystemdUnitPrefix+scoped[:32]+".service", "system"
	}
	return LaunchKey{EffectID: digest([]byte("axis.engine-start/v1\x00" + r.DecisionHash + "\x00" + strconv.FormatUint(r.Generation, 10))),
		DeploymentID: d.DeploymentID, OperationID: d.OperationID, Generation: r.Generation, DecisionSHA256: r.DecisionHash, ManifestSHA256: d.ManifestSHA256,
		NodeID: d.Target.NodeID, Supervisor: d.Target.Supervisor, Namespace: d.Target.Namespace, Unit: unit, Domain: domain, UID: d.Target.UID}
}

func observeInvocation(ctx context.Context, supervisor ManagedSupervisor, key LaunchKey, manifest LaunchManifest) (*Invocation, error) {
	state, err := supervisor.Observe(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect supervisor: %w", ErrLaunchState, err)
	}
	if state.Pending {
		if state.NeverAccepted || state.Invocation != nil {
			return nil, fmt.Errorf("%w: contradictory native pending state", ErrLaunchState)
		}
		return nil, ErrLaunchPending
	}
	if state.NeverAccepted && state.Invocation == nil {
		return nil, nil
	}
	inv := state.Invocation
	if state.NeverAccepted || !inv.matchesManifest(key, manifest) {
		return nil, fmt.Errorf("%w: missing or incompatible invocation identity", ErrLaunchState)
	}
	return inv, nil
}

func (inv *Invocation) matchesManifest(key LaunchKey, manifest LaunchManifest) bool {
	return inv != nil && inv.Key == key && inv.PID > 0 && validID(inv.ManagerIdentity) &&
		validID(inv.InvocationID) && validID(inv.ProcessStart) && (!isLinuxSystemd(key.Supervisor) || validID(inv.Cgroup)) &&
		inv.ExecutableSHA256 == manifest.Engine.SHA256 && inv.ArtifactSHA256 == manifest.Artifact.SHA256 &&
		slices.Equal(inv.Argv, manifest.Argv) && matchesEnvironment(manifest, inv.Environment)
}

func matchesEnvironment(manifest LaunchManifest, reported []string) bool {
	if manifest.Profile.Accelerator != models.AcceleratorCUDA {
		return slices.Equal(reported, []string{"LANG=C", "LC_ALL=C"})
	}
	if len(reported) != 3 || reported[0] != "LANG=C" || reported[1] != "LC_ALL=C" {
		return false
	}
	uuid, ok := strings.CutPrefix(reported[2], "CUDA_VISIBLE_DEVICES=")
	return ok && validDigest(manifest.Device) && models.NVIDIADeviceFingerprint(manifest.Target.NodeID, uuid) == manifest.Device &&
		uuid == strings.TrimSpace(uuid) && uuid == canonicalCUDAUUID(uuid)
}

func sameInvocation(previous, observed *Invocation) bool {
	return previous.Key == observed.Key && previous.ManagerIdentity == observed.ManagerIdentity &&
		previous.InvocationID == observed.InvocationID && previous.ProcessStart == observed.ProcessStart &&
		previous.Cgroup == observed.Cgroup && previous.PID == observed.PID && previous.ExecutableSHA256 == observed.ExecutableSHA256 &&
		previous.ArtifactSHA256 == observed.ArtifactSHA256 && slices.Equal(previous.Argv, observed.Argv) && slices.Equal(previous.Environment, observed.Environment)
}

func (p *Preparer) recordStart(state journal, record preparedRecord, invocation *Invocation) (*Invocation, error) {
	record.Started = invocation
	state.Operations[record.Receipt.OperationID] = record
	if err := p.writeJournal(state); err != nil {
		return nil, err
	}
	return invocation, nil
}
