//go:build linux

package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestRunManagedServeWithoutCheckNamesAMissingConfig(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	err := RunManagedServe(context.Background(), 0, missing, false)
	if err == nil || !strings.Contains(err.Error(), missing) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing configuration named before a listener opens", err)
	}
	if _, statErr := os.Lstat(missing); !os.IsNotExist(statErr) {
		t.Fatalf("config was created: %v", statErr)
	}
}

func TestComposeManagedTargetNamesAMissingHistoryBeforeConstructors(t *testing.T) {
	cfg, _ := composeFixture(t, false)
	var steps []string
	_, err := ComposeManagedTarget(context.Background(), cfg, composeRecordingDeps(t, cfg, &steps).managedComposeDeps, true)
	if err == nil || !strings.Contains(err.Error(), cfg.StartHistory) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want the missing history path", err)
	}
	if len(steps) != 0 {
		t.Fatalf("constructors ran before the history refusal: %v", steps)
	}
	if _, statErr := os.Lstat(cfg.StartHistory); !os.IsNotExist(statErr) {
		t.Fatalf("missing history was created: %v", statErr)
	}
}

func TestComposeManagedTargetRefusesANonRootSeamBeforeConstructors(t *testing.T) {
	cfg, _ := composeFixture(t, true)
	var steps []string
	deps := composeRecordingDeps(t, cfg, &steps)
	deps.EffectiveUID = func() int { return 5 }
	_, err := ComposeManagedTarget(context.Background(), cfg, deps.managedComposeDeps, true)
	if err == nil || !strings.Contains(err.Error(), "uid") {
		t.Fatalf("error = %v, want a uid refusal", err)
	}
	if len(steps) != 0 {
		t.Fatalf("constructors ran for a non-root seam: %v", steps)
	}
}

func TestComposeManagedTargetCheckStopsBeforeSockets(t *testing.T) {
	cfg, identity := composeFixture(t, true)
	var steps []string
	deps := composeRecordingDeps(t, cfg, &steps)
	got, err := ComposeManagedTarget(context.Background(), cfg, deps.managedComposeDeps, true)
	if err != nil {
		t.Fatal(err)
	}
	wantSteps := []string{"runtime", "gateway", "preparer", "prepare-gateway", "capacity", "history", "observer", "guard", "verify-guard", "supervisor", "applier"}
	if strings.Join(steps, ",") != strings.Join(wantSteps, ",") {
		t.Fatalf("steps = %v, want %v", steps, wantSteps)
	}
	if got.Broker != nil || got.Server != nil {
		t.Fatalf("check built a listener: broker=%v server=%v", got.Broker, got.Server)
	}
	if got.Preparer == nil || got.Preparer == deps.recordedBase || got.Applier == nil {
		t.Fatalf("applier preparer = %p, base = %p, bound = %p", got.Preparer, deps.recordedBase, deps.recordedBound)
	}
	if got.Preparer != deps.recordedBound {
		t.Fatalf("applier received %p, WithPrepareGateway returned %p", got.Preparer, deps.recordedBound)
	}
	if deps.recordedPolicy.MaxPlanAge != 900*time.Second {
		t.Fatalf("MaxPlanAge = %s, want 900s", deps.recordedPolicy.MaxPlanAge)
	}
	if deps.recordedProbe != time.Second {
		t.Fatalf("ProbeTimeout = %s, want 1s", deps.recordedProbe)
	}
	if deps.recordedPublisher != 0 {
		t.Fatalf("publisher uid = %d, want 0", deps.recordedPublisher)
	}
	observed := got.Inputs.localIdentity(context.Background())
	if observed == nil || observed.StableID != identity.StableID || observed.Source != identity.Source {
		t.Fatalf("launch identity = %+v, want the seam", observed)
	}
	uuids, err := got.Inputs.CUDAUUIDs(context.Background())
	if err != nil || len(uuids) != 1 || uuids[0] != "GPU-fixture" {
		t.Fatalf("cuda = %v, %v", uuids, err)
	}
	socket := filepath.Join(deps.RuntimeRoot, "axis-managed", "activation", "broker.sock")
	if deps.recordedSocket != socket {
		t.Fatalf("guard socket = %s, want %s", deps.recordedSocket, socket)
	}
	if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
		t.Fatalf("check created %s: %v", socket, statErr)
	}
	other, err := got.Ledger.Reserve(reservation.Entry{ID: "other", Node: "other-node", RAMMB: 1})
	if err == nil || other != nil || !strings.Contains(err.Error(), "capacity unknown") {
		t.Fatalf("foreign reserve = %v, %v, want capacity unknown", other, err)
	}
	named, err := got.Ledger.Reserve(reservation.Entry{ID: "named", Node: cfg.NodeName, RAMMB: 6144, TargetStableID: cfg.Target.NodeID})
	if err != nil || named == nil {
		t.Fatalf("named reserve = %v, %v, want the node installed from the probed total", named, err)
	}
	_, err = got.Ledger.Reserve(reservation.Entry{ID: "over", Node: cfg.NodeName, RAMMB: 1, TargetStableID: cfg.Target.NodeID})
	if err == nil || strings.Contains(err.Error(), "capacity unknown") {
		t.Fatalf("over-reserve = %v, want a ceiling refusal rather than an unknown node", err)
	}
}

func TestComposeManagedTargetWithoutCheckCallsSeamedListeners(t *testing.T) {
	cfg, _ := composeFixture(t, true)
	var steps []string
	deps := composeRecordingDeps(t, cfg, &steps)
	got, err := ComposeManagedTarget(context.Background(), cfg, deps.managedComposeDeps, false)
	if err != nil {
		t.Fatal(err)
	}
	if got.Broker == nil || got.Server == nil || got.Server.applier != got.Applier {
		t.Fatalf("listeners = broker %v server %v applier %p", got.Broker, got.Server, got.Applier)
	}
	if deps.brokerPreparer != deps.recordedBound || got.Preparer != deps.recordedBound {
		t.Fatalf("broker preparer = %p, bound = %p", deps.brokerPreparer, deps.recordedBound)
	}
	socket := filepath.Join(deps.RuntimeRoot, "axis-managed", "activation", "broker.sock")
	if _, statErr := os.Lstat(socket); !os.IsNotExist(statErr) {
		t.Fatalf("seamed broker created %s: %v", socket, statErr)
	}
}

type composeCapacity struct{}

func (composeCapacity) TotalRAMMB(context.Context) (int64, error) { return 8192, nil }

func (composeCapacity) AdmissionForClaim(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
	return reservation.ManagedObservation{}, nil
}

type composeSupervisor struct{}

func (composeSupervisor) Observe(context.Context, LaunchKey) (SupervisorState, error) {
	return SupervisorState{}, nil
}

func (composeSupervisor) Start(context.Context, LaunchDispatch) error { return nil }

type composeDeps struct {
	managedComposeDeps
	recordedBase      *Preparer
	recordedBound     *Preparer
	recordedPolicy    AdmissionPolicy
	recordedProbe     time.Duration
	recordedPublisher uint32
	recordedSocket    string
	brokerPreparer    *Preparer
}

func composeRecordingDeps(t *testing.T, cfg ManagedTargetConfig, steps *[]string) *composeDeps {
	t.Helper()
	deps := &composeDeps{}
	deps.EffectiveUID = func() int { return 0 }
	deps.Identity = func(context.Context) *models.NodeIdentity {
		return &models.NodeIdentity{StableID: cfg.Target.NodeID, Source: "fixture-source"}
	}
	deps.StateOwner = uint32(os.Getuid())
	deps.RuntimeRoot = t.TempDir()
	deps.EnsureRuntime = func(root string, owner uint32) error {
		*steps = append(*steps, "runtime")
		if root != deps.RuntimeRoot || owner != deps.StateOwner {
			t.Errorf("EnsureRuntime(%s, %d)", root, owner)
		}
		return nil
	}
	deps.NewGateway = func(endpoint, id string, owner ed25519.PublicKey, client *http.Client) (*GatewayOwnerClient, error) {
		*steps = append(*steps, "gateway")
		if endpoint != cfg.GatewayEndpoint || id != cfg.GatewayID || client == nil || client.Timeout != 10*time.Second {
			t.Errorf("gateway arguments = %s %s %v", endpoint, id, client)
		}
		return &GatewayOwnerClient{}, nil
	}
	deps.NewPreparer = func(directory, ledgerPath string, target Target, gatewayID string, operator ed25519.PublicKey, gateway GatewayAdmission, policy AdmissionPolicy) (*Preparer, error) {
		*steps = append(*steps, "preparer")
		deps.recordedPolicy = policy
		if directory != cfg.JournalDirectory || ledgerPath != cfg.LedgerPath || target != cfg.Target || gatewayID != cfg.GatewayID || gateway == nil {
			t.Errorf("preparer arguments do not match the config")
		}
		deps.recordedBase = &Preparer{gatewayID: "base"}
		return deps.recordedBase, nil
	}
	deps.WithPrepareGateway = func(base *Preparer, owner PrepareGatewayOwner, generation uint64) (*Preparer, error) {
		*steps = append(*steps, "prepare-gateway")
		if base != deps.recordedBase || owner == nil || generation != cfg.EnrollmentGeneration {
			t.Errorf("WithPrepareGateway base=%p generation=%d", base, generation)
		}
		deps.recordedBound = &Preparer{gatewayID: "bound"}
		return deps.recordedBound, nil
	}
	deps.NewCapacity = func(capacity LocalCapacityConfig) (managedCapacity, error) {
		*steps = append(*steps, "capacity")
		deps.recordedProbe = capacity.ProbeTimeout
		if capacity.LedgerPath != cfg.LedgerPath || capacity.ApprovedDigest != cfg.ApprovedDigest || capacity.Identity == nil {
			t.Errorf("capacity config does not match")
		}
		return composeCapacity{}, nil
	}
	deps.NewHistory = func(path string, target Target) (*NativeStartHistory, error) {
		*steps = append(*steps, "history")
		if path != cfg.StartHistory || target != cfg.Target {
			t.Errorf("history arguments = %s %+v", path, target)
		}
		return &NativeStartHistory{path: path, target: target}, nil
	}
	deps.NewObserver = func(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error) {
		*steps = append(*steps, "observer")
		if history == nil || payloadGID != cfg.PayloadGID {
			t.Errorf("observer gid = %d", payloadGID)
		}
		return &LinuxSystemdObserver{history: history, payloadGID: payloadGID}, nil
	}
	deps.NewGuard = func(executable, checksum, socket string) (LinuxGuardProgram, error) {
		*steps = append(*steps, "guard")
		deps.recordedSocket = socket
		if executable != cfg.GuardExecutable || checksum != cfg.GuardSHA256 {
			t.Errorf("guard arguments = %s %s", executable, checksum)
		}
		return LinuxGuardProgram{Path: executable, SHA256: checksum, arguments: func(LaunchKey) []string { return nil }}, nil
	}
	deps.VerifyGuard = func(_ context.Context, guard LinuxGuardProgram) error {
		*steps = append(*steps, "verify-guard")
		if guard.Path != cfg.GuardExecutable || guard.SHA256 != cfg.GuardSHA256 {
			t.Errorf("verified guard = %+v", guard)
		}
		return nil
	}
	deps.NewSupervisor = func(observer *LinuxSystemdObserver, guard LinuxGuardProgram) (ManagedSupervisor, error) {
		*steps = append(*steps, "supervisor")
		if observer == nil || guard.Path != cfg.GuardExecutable {
			t.Errorf("supervisor arguments")
		}
		return composeSupervisor{}, nil
	}
	deps.CUDAUUIDs = func(context.Context) ([]string, error) { return []string{"GPU-fixture"}, nil }
	deps.NewApplier = func(preparer *Preparer, ledger *reservation.Ledger, capacity reservation.ManagedAdmission, supervisor ManagedSupervisor, inputs LaunchInputs) (*Applier, error) {
		*steps = append(*steps, "applier")
		deps.recordedPublisher = inputs.PublisherUID
		if preparer != deps.recordedBound || ledger == nil || capacity == nil || supervisor == nil {
			t.Errorf("applier received preparer %p, want %p", preparer, deps.recordedBound)
		}
		return &Applier{preparer: preparer, ledger: ledger, capacity: capacity, supervisor: supervisor, inputs: inputs}, nil
	}
	deps.NewBroker = func(socketPath string, preparer *Preparer, observer *LinuxSystemdObserver, guard LinuxGuardProgram, inputs LaunchInputs) (*LinuxActivationBroker, error) {
		*steps = append(*steps, "broker")
		deps.brokerPreparer = preparer
		deps.recordedSocket = socketPath
		if preparer != deps.recordedBound {
			t.Errorf("broker preparer = %p, want %p", preparer, deps.recordedBound)
		}
		return &LinuxActivationBroker{}, nil
	}
	deps.NewServer = func(applier *Applier) (*LinuxApplyServer, error) {
		*steps = append(*steps, "server")
		if applier == nil {
			t.Errorf("server applier is nil")
		}
		return &LinuxApplyServer{applier: applier}, nil
	}
	return deps
}

func composeFixture(t *testing.T, history bool) (ManagedTargetConfig, *models.NodeIdentity) {
	t.Helper()
	journalDir, ledgerPath, target := provisionManagedState(t)
	historyPath := filepath.Join(filepath.Dir(journalDir), "history", "native-starts.json")
	if history {
		if err := os.Mkdir(filepath.Dir(historyPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Dir(historyPath), 0o700); err != nil {
			t.Fatal(err)
		}
		body, err := json.Marshal(nativeStartFile{Schema: nativeStartSchema, Target: target, Effects: map[string]nativeStartRecord{}})
		if err != nil {
			t.Fatal(err)
		}
		writeExactFile(t, historyPath, 0o600, body)
	}
	operator, err := decodeManagedKey(managedKey(t))
	if err != nil {
		t.Fatal(err)
	}
	ownerKey, err := decodeManagedKey(managedKey(t))
	if err != nil {
		t.Fatal(err)
	}
	headroom := int64(500)
	policy := modelplan.EnginePolicy{Revision: "rev-1", DeviceMeasurementMaxAgeSeconds: 60, HeadroomBasisPoints: &headroom}
	digest, err := modelplan.PolicyDigest(policy)
	if err != nil {
		t.Fatal(err)
	}
	identity := &models.NodeIdentity{StableID: target.NodeID, Source: "fixture-source"}
	return ManagedTargetConfig{
		NodeName: "example-node", Target: target, JournalDirectory: journalDir, StartHistory: historyPath,
		LedgerPath: ledgerPath, SystemReserveMB: 2048, OperatorKey: operator, GatewayID: fixtureGateway,
		GatewayEndpoint: "https://gateway.example.invalid:8443", OwnerKey: ownerKey, EnrollmentGeneration: 1,
		ApprovedDigest: digest, Engine: policy, MaxPlanAge: 900 * time.Second, PayloadGID: target.GID,
		GuardExecutable: "/usr/local/libexec/axis/axis", GuardSHA256: "sha256:" + strings.Repeat("ab", 32),
		ProbeTimeout: time.Second, RAMTotalMB: 8192,
	}, identity
}

// A guard every dispatch would refuse (writable, wrong digest, not root's,
// not ELF) must fail --check, not the first apply.
func TestComposeManagedTargetRefusesAnUnverifiedGuardBeforeTheSupervisor(t *testing.T) {
	cfg, _ := composeFixture(t, true)
	var steps []string
	deps := composeRecordingDeps(t, cfg, &steps)
	deps.VerifyGuard = func(context.Context, LinuxGuardProgram) error {
		steps = append(steps, "verify-guard")
		return errors.New("the published Linux deployment asset is writable")
	}
	_, err := ComposeManagedTarget(context.Background(), cfg, deps.managedComposeDeps, true)
	if err == nil || !strings.Contains(err.Error(), "verify installed activation guard") || !strings.Contains(err.Error(), "writable") {
		t.Fatalf("err = %v, want the guard refusal", err)
	}
	if steps[len(steps)-1] != "verify-guard" {
		t.Fatalf("steps = %v, want to stop at verify-guard", steps)
	}
}

// The production default must really verify: a guard this non-root test owns
// is not published by root, so the default refuses it.
func TestComposeManagedTargetDefaultGuardVerificationRefusesAForeignOwner(t *testing.T) {
	cfg, _ := composeFixture(t, true)
	guard := filepath.Join(t.TempDir(), "axis")
	if err := os.WriteFile(guard, []byte("\x7fELF"), 0o555); err != nil {
		t.Fatal(err)
	}
	cfg.GuardExecutable = guard
	var steps []string
	deps := composeRecordingDeps(t, cfg, &steps)
	deps.VerifyGuard = nil
	_, err := ComposeManagedTarget(context.Background(), cfg, deps.managedComposeDeps, true)
	if err == nil || !strings.Contains(err.Error(), "verify installed activation guard") {
		t.Fatalf("err = %v, want the default verification to refuse a non-root guard", err)
	}
	for _, step := range steps {
		if step == "supervisor" {
			t.Fatalf("steps = %v, the supervisor was built after a refused guard", steps)
		}
	}
}
