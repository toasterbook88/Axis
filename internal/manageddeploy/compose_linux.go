//go:build linux

package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

// managedCapacity is the reservation authority plus the RAM total installed
// on the ledger. *LocalCapacityAuthority implements it. A test fake can too,
// because TotalRAMMB is not a method a test can add to that concrete type.
type managedCapacity interface {
	reservation.ManagedAdmission
	TotalRAMMB(context.Context) (int64, error)
}

// managedComposeDeps holds the constructors and the uid, identity, and runtime
// seams. A nil constructor uses the production function. The broker and apply
// server stay nil until the serve loop exists, so a check=false call cannot
// open a socket by falling through to the real listeners.
type managedComposeDeps struct {
	EffectiveUID       func() int
	Identity           func(context.Context) *models.NodeIdentity
	OwnerOf            func(os.FileInfo) (uint32, bool)
	StateOwner         uint32
	RuntimeRoot        string
	EnsureRuntime      func(root string, owner uint32) error
	NewGateway         func(endpoint, id string, owner ed25519.PublicKey, client *http.Client) (*GatewayOwnerClient, error)
	NewPreparer        func(directory, ledgerPath string, target Target, gatewayID string, operator ed25519.PublicKey, gateway GatewayAdmission, policy AdmissionPolicy) (*Preparer, error)
	WithPrepareGateway func(base *Preparer, owner PrepareGatewayOwner, generation uint64) (*Preparer, error)
	NewCapacity        func(LocalCapacityConfig) (managedCapacity, error)
	NewHistory         func(path string, target Target) (*NativeStartHistory, error)
	NewObserver        func(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error)
	NewGuard           func(executable, checksum, socket string) (LinuxGuardProgram, error)
	VerifyGuard        func(context.Context, LinuxGuardProgram) error
	NewSupervisor      func(observer *LinuxSystemdObserver, guard LinuxGuardProgram) (ManagedSupervisor, error)
	CUDAUUIDs          func(context.Context) ([]string, error)
	NewApplier         func(preparer *Preparer, ledger *reservation.Ledger, capacity reservation.ManagedAdmission, supervisor ManagedSupervisor, inputs LaunchInputs) (*Applier, error)
	NewBroker          func(socketPath string, preparer *Preparer, observer *LinuxSystemdObserver, guard LinuxGuardProgram, inputs LaunchInputs) (*LinuxActivationBroker, error)
	NewServer          func(applier *Applier) (*LinuxApplyServer, error)
}

// managedComposition is the result of steps 1–7. Broker and Server are set
// only when check is false and both listener seams are present.
type managedComposition struct {
	Ledger   *reservation.Ledger
	Preparer *Preparer
	Applier  *Applier
	Broker   *LinuxActivationBroker
	Server   *LinuxApplyServer
	Inputs   LaunchInputs
}

// ComposeManagedTarget runs the startup checks and composition steps 1–7.
// check stops before the broker and the apply server, so it opens no socket.
func ComposeManagedTarget(ctx context.Context, cfg ManagedTargetConfig, deps managedComposeDeps, check bool) (managedComposition, error) {
	deps = deps.withDefaults()
	var none managedComposition
	if uid := deps.EffectiveUID(); uid != 0 {
		return none, fmt.Errorf("managed target service requires effective uid 0, got %d", uid)
	}
	identity := deps.Identity(ctx)
	if err := checkManagedLocalIdentity(cfg.Target, identity); err != nil {
		return none, err
	}
	if err := checkManagedPersistentState(cfg.JournalDirectory, cfg.LedgerPath, cfg.Target, cfg.GatewayID, cfg.OperatorKey, deps.StateOwner, deps.OwnerOf); err != nil {
		return none, err
	}
	if err := checkManagedHistory(cfg.StartHistory, cfg.Target, deps.StateOwner, deps.OwnerOf); err != nil {
		return none, err
	}
	if err := deps.EnsureRuntime(deps.RuntimeRoot, deps.StateOwner); err != nil {
		return none, err
	}

	gateway, err := deps.NewGateway(cfg.GatewayEndpoint, cfg.GatewayID, cfg.OwnerKey, &http.Client{Timeout: 10 * time.Second})
	if err != nil {
		return none, err
	}
	base, err := deps.NewPreparer(cfg.JournalDirectory, cfg.LedgerPath, cfg.Target, cfg.GatewayID, cfg.OperatorKey, gateway, AdmissionPolicy{
		ApprovedDigest: cfg.ApprovedDigest, MaxPlanAge: cfg.MaxPlanAge,
	})
	if err != nil {
		return none, err
	}
	preparer, err := deps.WithPrepareGateway(base, gateway, cfg.EnrollmentGeneration)
	if err != nil {
		return none, err
	}
	capacity, err := deps.NewCapacity(LocalCapacityConfig{
		LedgerPath: cfg.LedgerPath, Identity: deps.Identity, Policy: cfg.Engine,
		ApprovedDigest: cfg.ApprovedDigest, ProbeTimeout: cfg.ProbeTimeout,
	})
	if err != nil {
		return none, err
	}
	observedAt := time.Now().UTC()
	total, err := capacity.TotalRAMMB(ctx)
	if err != nil {
		return none, err
	}
	if total != cfg.RAMTotalMB || cfg.SystemReserveMB <= 0 || cfg.SystemReserveMB >= total {
		return none, fmt.Errorf("system_reserve_mb must be in [1, %d) and match the probed total %d", total, cfg.RAMTotalMB)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	ledger.SetNodeLimits([]models.NodeFacts{{
		Name: cfg.NodeName, Status: models.StatusComplete, Identity: identity,
		CollectedAt:         observedAt,
		ReservationTargetID: models.NormalizeStableID(identity.StableID),
		Resources:           &models.Resources{RAMTotalMB: total}, SystemReserveMB: cfg.SystemReserveMB,
	}})
	history, err := deps.NewHistory(cfg.StartHistory, cfg.Target)
	if err != nil {
		return none, err
	}
	observer, err := deps.NewObserver(history, cfg.PayloadGID)
	if err != nil {
		return none, err
	}
	socket := filepath.Join(deps.RuntimeRoot, "axis-managed", "activation", "broker.sock")
	guard, err := deps.NewGuard(cfg.GuardExecutable, cfg.GuardSHA256, socket)
	if err != nil {
		return none, err
	}
	// Every dispatch re-verifies the guard. Verifying it here as well makes a
	// guard that every dispatch would refuse fail --check instead of the
	// first apply, which would already hold its reservation.
	if err := deps.VerifyGuard(ctx, guard); err != nil {
		return none, fmt.Errorf("verify installed activation guard: %w", err)
	}
	supervisor, err := deps.NewSupervisor(observer, guard)
	if err != nil {
		return none, err
	}
	inputs := LaunchInputs{PublisherUID: 0, CUDAUUIDs: deps.CUDAUUIDs, localIdentity: deps.Identity}
	applier, err := deps.NewApplier(preparer, ledger, capacity, supervisor, inputs)
	if err != nil {
		return none, err
	}
	composed := managedComposition{Ledger: ledger, Preparer: preparer, Applier: applier, Inputs: inputs}
	if check {
		return composed, nil
	}
	if deps.NewBroker == nil || deps.NewServer == nil {
		return none, errors.New("managed serve listeners are not composed in this slice")
	}
	broker, err := deps.NewBroker(socket, preparer, observer, guard, inputs)
	if err != nil {
		return none, err
	}
	server, err := deps.NewServer(applier)
	if err != nil {
		return none, err
	}
	composed.Broker = broker
	composed.Server = server
	return composed, nil
}

func (d managedComposeDeps) withDefaults() managedComposeDeps {
	if d.EffectiveUID == nil {
		d.EffectiveUID = os.Geteuid
	}
	if d.Identity == nil {
		d.Identity = facts.LocalNodeIdentity
	}
	if d.OwnerOf == nil {
		d.OwnerOf = managedStateOwner
	}
	if d.RuntimeRoot == "" {
		d.RuntimeRoot = "/run"
	}
	if d.EnsureRuntime == nil {
		d.EnsureRuntime = ensureManagedRuntime
	}
	if d.NewGateway == nil {
		d.NewGateway = NewGatewayOwnerClient
	}
	if d.NewPreparer == nil {
		d.NewPreparer = NewPreparer
	}
	if d.WithPrepareGateway == nil {
		d.WithPrepareGateway = func(base *Preparer, owner PrepareGatewayOwner, generation uint64) (*Preparer, error) {
			return base.WithPrepareGateway(owner, generation)
		}
	}
	if d.NewCapacity == nil {
		d.NewCapacity = realManagedCapacity
	}
	if d.NewHistory == nil {
		d.NewHistory = NewNativeStartHistory
	}
	if d.NewObserver == nil {
		d.NewObserver = NewProtectedLinuxSystemdObserver
	}
	if d.NewGuard == nil {
		d.NewGuard = NewLinuxGuardProgram
	}
	if d.VerifyGuard == nil {
		d.VerifyGuard = verifyPublishedGuard
	}
	if d.NewSupervisor == nil {
		d.NewSupervisor = realManagedSupervisor
	}
	if d.CUDAUUIDs == nil {
		d.CUDAUUIDs = LocalCUDAUUIDs
	}
	if d.NewApplier == nil {
		d.NewApplier = NewApplier
	}
	return d
}

func realManagedCapacity(cfg LocalCapacityConfig) (managedCapacity, error) {
	return NewLocalCapacityAuthority(cfg)
}

func realManagedSupervisor(observer *LinuxSystemdObserver, guard LinuxGuardProgram) (ManagedSupervisor, error) {
	return NewLinuxSystemdSupervisor(observer, guard)
}
