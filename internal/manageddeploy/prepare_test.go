package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const fixtureGateway = "gateway.example.test"

var fixtureTime = time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

type routeCheck func(context.Context, RouteScope) error

func (check routeCheck) CheckManagedRoutes(ctx context.Context, scope RouteScope) error {
	return check(ctx, scope)
}

func TestPreparePersistsClaimAndResumesExactExpiredRequest(t *testing.T) {
	for _, device := range []models.AcceleratorType{models.AcceleratorMetal, models.AcceleratorCUDA} {
		t.Run(string(device), func(t *testing.T) {
			fixture := newFixture(t, device)
			var calls int
			check := routeCheck(func(_ context.Context, scope RouteScope) error {
				calls++
				if scope.GatewayID != fixtureGateway || len(scope.Before) != 1 || scope.Before[0].State != "never-created" {
					t.Fatalf("wrong gateway scope: %+v", scope)
				}
				return nil
			})
			first := fixture.open(t, check)
			req := fixture.sign(t)
			receipt, err := first.Prepare(t.Context(), req)
			if err != nil || receipt.Generation != 1 || receipt.ClaimedAt != fixtureTime || receipt.DecisionHash != digest(req.Decision) {
				t.Fatalf("first claim: %+v, %v", receipt, err)
			}
			fixture.now = fixtureTime.Add(time.Hour)
			freshProcess := fixture.open(t, check)
			got, err := freshProcess.Prepare(t.Context(), req)
			if err != nil || got != receipt || calls != 1 {
				t.Fatalf("restart replay: %+v, %v, %d gateway calls", got, err, calls)
			}
			fixture.decision.Recovery = "restore-prior-within-approval"
			if _, err := freshProcess.Prepare(t.Context(), fixture.sign(t)); !errors.Is(err, ErrConflict) {
				t.Fatalf("operation ID reuse: %v", err)
			}
			fixture.decision.OperationID = "other-operation"
			if _, err := freshProcess.Prepare(t.Context(), fixture.sign(t)); !errors.Is(err, ErrConflict) {
				t.Fatalf("unresolved generation was superseded: %v", err)
			}
		})
	}
}

func TestPrepareRefusesMismatchedApprovalBeforeConsultingGateway(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *approvalFixture) Request
		want   error
	}{
		{"invalid signature", func(t *testing.T, f *approvalFixture) Request {
			req := f.sign(t)
			req.Signature[0] ^= 0x01
			return req
		}, ErrApproval},
		{"equivalent plan JSON with different bytes", func(t *testing.T, f *approvalFixture) Request {
			req := f.sign(t)
			req.Plan = append(req.Plan, '\n')
			return req
		}, ErrApproval},
		{"different manifest", func(t *testing.T, f *approvalFixture) Request {
			f.decision.ManifestSHA256 = digest([]byte("different manifest"))
			return f.sign(t)
		}, ErrApproval},
		{"different target account", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Target.UID++
			return f.sign(t)
		}, ErrApproval},
		{"different listener", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Port++
			return f.sign(t)
		}, ErrApproval},
		{"different gateway", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Routes.GatewayID = "untrusted.example.test"
			return f.sign(t)
		}, ErrApproval},
		{"implicit route epoch", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Routes.Before[0].Epoch = nil
			return f.sign(t)
		}, ErrApproval},
		{"invalid absence epoch", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Routes.Before[0].State = "absent"
			return f.sign(t)
		}, ErrApproval},
		{"duplicate alias", func(t *testing.T, f *approvalFixture) Request {
			f.decision.Routes.Before = append(f.decision.Routes.Before, f.decision.Routes.Before[0])
			return f.sign(t)
		}, ErrApproval},
		{"missing prior generation", func(t *testing.T, f *approvalFixture) Request {
			f.decision.ExpectedGeneration = new(uint64(1))
			return f.sign(t)
		}, ErrConflict},
		{"expired", func(t *testing.T, f *approvalFixture) Request {
			f.now = f.decision.ExpiresAt
			return f.sign(t)
		}, ErrExpired},
		{"old plan and fresh approval", func(t *testing.T, f *approvalFixture) Request {
			f.now = fixtureTime.Add(5 * time.Minute)
			f.decision.IssuedAt = f.now
			f.decision.ExpiresAt = f.now.Add(time.Minute)
			return f.sign(t)
		}, ErrStalePlan},
		{"superseded policy", func(t *testing.T, f *approvalFixture) Request {
			var plan modelplan.EnginePlan
			if err := json.Unmarshal(f.plan, &plan); err != nil {
				t.Fatal(err)
			}
			plan.ApprovedPolicyDigest = digest([]byte("superseded policy"))
			f.plan = marshal(t, plan)
			f.decision.PlanSHA256 = digest(f.plan)
			return f.sign(t)
		}, ErrStalePlan},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newFixture(t, models.AcceleratorMetal)
			p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
				t.Fatal("rejected request reached gateway")
				return nil
			}))
			if _, err := p.Prepare(t.Context(), tt.change(t, fixture)); !errors.Is(err, tt.want) {
				t.Fatalf("expected %v, got %v", tt.want, err)
			}
			assertNoClaim(t, p)
		})
	}
}

func TestPrepareChecksGatewayAndRechecksExpiryBeforeClaiming(t *testing.T) {
	fixture := newFixture(t, models.AcceleratorCUDA)
	req := fixture.sign(t)
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
		return errors.New("registry has no conditional writer")
	}))
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("unqualified gateway: %v", err)
	}
	assertNoClaim(t, p)
	p = fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
		fixture.now = fixture.decision.ExpiresAt
		return nil
	}))
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired during gateway check: %v", err)
	}
	assertNoClaim(t, p)
}

func TestPrepareJournalLockRespectsContext(t *testing.T) {
	fixture := newFixture(t, models.AcceleratorCUDA)
	check := routeCheck(func(context.Context, RouteScope) error { return nil })
	p := fixture.open(t, check)
	req := fixture.sign(t)
	// Another holder, such as ReserveCapacity waiting on the gateway.
	release, err := persist.LockFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.Prepare(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("held journal lock: want deadline exceeded, got %v", err)
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("journal lock ignored the deadline: %s", waited)
	}
	release()
	if receipt, err := p.Prepare(t.Context(), req); err != nil || receipt.Generation != 1 {
		t.Fatalf("claim after release: %+v, %v", receipt, err)
	}
}

func TestPrepareRacingClaimsTakeOneGeneration(t *testing.T) {
	for _, sameOperation := range []bool{false, true} {
		name := "competing operations"
		if sameOperation {
			name = "same operation"
		}
		t.Run(name, func(t *testing.T) {
			fixture := newFixture(t, models.AcceleratorCUDA)
			first := fixture.sign(t)
			if !sameOperation {
				fixture.decision.OperationID = "competing-operation"
			}
			second := fixture.sign(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ready := make(chan struct{})
			var reached atomic.Int32
			check := routeCheck(func(ctx context.Context, _ RouteScope) error {
				if reached.Add(1) == 2 {
					close(ready)
				}
				select {
				case <-ready:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			preparers := []*Preparer{fixture.open(t, check), fixture.open(t, check)}
			var wg sync.WaitGroup
			var receipts [2]Prepared
			var errs [2]error
			for i, req := range []Request{first, second} {
				wg.Go(func() { receipts[i], errs[i] = preparers[i].Prepare(ctx, req) })
			}
			wg.Wait()
			if sameOperation {
				if errs[0] != nil || errs[1] != nil || receipts[0] != receipts[1] || receipts[0].Generation != 1 {
					t.Fatalf("exact concurrent retry: %v, %v", receipts, errs)
				}
			} else if !(errs[0] == nil && errors.Is(errs[1], ErrConflict) || errs[1] == nil && errors.Is(errs[0], ErrConflict)) {
				t.Fatalf("expected one claim and one conflict: %v, %v", receipts, errs)
			}
			journal, err := preparers[0].readJournal()
			if err != nil || len(journal.Operations) != 1 {
				t.Fatalf("expected one durable operation: %v, count %d", err, len(journal.Operations))
			}
		})
	}
}

func TestPrepareRefusesMissingCorruptAndIndirectState(t *testing.T) {
	fixture := newFixture(t, models.AcceleratorMetal)
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
		t.Fatal("untrustworthy journal reached gateway")
		return nil
	}))
	req := fixture.sign(t)
	if err := os.Rename(p.path, p.path+".saved"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("missing journal: %v", err)
	}
	if err := os.Symlink(p.path+".saved", p.path); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("symlink journal: %v", err)
	}
	if err := persist.WritePrivateFileAtomic(p.path, []byte(`{"schema":`)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("corrupt journal: %v", err)
	}
}

func TestPrepareRefusesCorruptStoredSignatureOnReplay(t *testing.T) {
	fixture := newFixture(t, models.AcceleratorCUDA)
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	req := fixture.sign(t)
	if _, err := p.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	state.Operations[fixture.decision.OperationID].Request.Signature[0] ^= 0x01
	if err := persist.WritePrivateFileAtomic(p.path, marshal(t, state)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("corrupt stored signature yielded replay: %v", err)
	}
}

func TestProjectManifestRejectsUnsupportedOrAmbiguousProfile(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*modelplan.EnginePlan)
	}{
		{"context overflow", func(plan *modelplan.EnginePlan) { plan.Selected.Profile.Slots = 1 << 30 }},
		{"device mismatch", func(plan *modelplan.EnginePlan) { plan.Selected.DeviceFingerprint = digest([]byte("other device")) }},
		{"unsafe GPU split", func(plan *modelplan.EnginePlan) { plan.Selected.Profile.SplitMode = "layer" }},
		{"duplicate qualification", func(plan *modelplan.EnginePlan) { plan.Candidates = append(plan.Candidates, plan.Candidates[0]) }},
		{"out-of-volume artifact", func(plan *modelplan.EnginePlan) { plan.Selected.Artifact.Path = "/candidate/other/reference.gguf" }},
		// Launch settings the qualifying receipt never measured: same total
		// context and resource budget, different slot split.
		{"unmeasured slot split", func(plan *modelplan.EnginePlan) {
			plan.Selected.Profile.Slots *= 2
			plan.Selected.Profile.ContextPerSlot /= 2
		}},
		{"unmeasured batch size", func(plan *modelplan.EnginePlan) { plan.Selected.Profile.BatchSize *= 2 }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newFixture(t, models.AcceleratorCUDA)
			var plan modelplan.EnginePlan
			if err := json.Unmarshal(fixture.plan, &plan); err != nil {
				t.Fatal(err)
			}
			tt.change(&plan)
			if _, err := PreviewManifest(marshal(t, plan), fixture.target); !errors.Is(err, ErrApproval) {
				t.Fatalf("unsafe profile accepted: %v", err)
			}
		})
	}
}

func TestPrepareCanaryOnlyPlanCannotClaimProductionAlias(t *testing.T) {
	fixture := newFixture(t, models.AcceleratorMetal)
	var plan modelplan.EnginePlan
	if err := json.Unmarshal(fixture.plan, &plan); err != nil {
		t.Fatal(err)
	}
	plan.Status = "canary-only"
	plan.Candidates[0].Status = plan.Status
	fixture.plan = marshal(t, plan)
	fixture.decision.PlanSHA256 = digest(fixture.plan)
	fixture.decision.Routes.Mode = "production"
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
		t.Fatal("canary attempted production route validation")
		return nil
	}))
	if _, err := p.Prepare(t.Context(), fixture.sign(t)); !errors.Is(err, ErrApproval) {
		t.Fatalf("unqualified production route: %v", err)
	}
	assertNoClaim(t, p)
}

type approvalFixture struct {
	dir      string
	now      time.Time
	target   Target
	plan     []byte
	decision Decision
	operator ed25519.PrivateKey
	policy   AdmissionPolicy
	engine   modelplan.EnginePolicy // the policy the planner approved, for configs
}

func newFixture(t *testing.T, accelerator models.AcceleratorType) *approvalFixture {
	t.Helper()
	return newFixtureAt(t, accelerator, fixtureTime)
}

func newFixtureAt(t *testing.T, accelerator models.AcceleratorType, now time.Time) *approvalFixture {
	t.Helper()
	target := Target{NodeID: "example-node", UID: 1234, Supervisor: "launchd", Namespace: "example-managed", Bind: netip.MustParseAddr("192.0.2.9")}
	// The hermetic toolchain can place its temporary files beneath a shared
	// group-writable checkout. Use an independently protected fixture path.
	assetDir := protectedTemp(t)
	artifactPath, enginePath := filepath.Join(assetDir, "reference.gguf"), filepath.Join(assetDir, "llama-server")
	weightBytes, engineBytes := bytes.Repeat([]byte("w"), 1024), []byte("fixture executable bytes")
	if err := os.WriteFile(artifactPath, weightBytes, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(enginePath, engineBytes, 0o555); err != nil {
		t.Fatal(err)
	}
	artifact := modelplan.IntentArtifact{SHA256: digest(weightBytes), Path: artifactPath, Volume: assetDir, Bytes: int64(len(weightBytes))}
	engine := modelplan.IntentEngine{SHA256: digest(engineBytes), Path: enginePath, Name: models.EngineLlamaCpp, Version: "version: 1.1.1 (test build)"}
	return newTargetFixture(t, accelerator, now, target, artifact, engine)
}

func newTargetFixture(t *testing.T, accelerator models.AcceleratorType, now time.Time, target Target,
	artifact modelplan.IntentArtifact, engine modelplan.IntentEngine) *approvalFixture {
	t.Helper()
	_, operator, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	profile := modelplan.IntentLaunchProfile{ID: "profile", Accelerator: accelerator, ContextPerSlot: 2048, Slots: 2,
		GPULayers: 12, BatchSize: 128, MicroBatchSize: 64, Port: 49230, Supervisor: target.Supervisor}
	plannedAt := now.Add(-time.Minute)
	observed := plannedAt.Add(-time.Second)
	node := models.NodeFacts{Name: "example-node", OS: "darwin", Status: models.StatusComplete, CollectedAt: observed,
		RuntimeEvidence: models.RuntimeEvidence{ObservedAt: observed, Coverage: models.RuntimeObserved},
		Identity:        &models.NodeIdentity{StableID: target.NodeID}, ReservationTargetID: target.NodeID,
		Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192, MemoryTopology: models.MemoryTopologyUnified,
			GPUs:    []models.GPUInfo{{Vendor: "apple", Capabilities: []string{"metal"}}},
			Volumes: []models.Volume{{Mount: artifact.Volume, Kind: "local"}}},
		DiskWeights: []models.DiskWeight{{Path: artifact.Path, Volume: artifact.Volume, Bytes: artifact.Bytes, Format: "gguf"}},
		Tools: []models.ToolInfo{{Name: "llama-server", Path: engine.Path, Version: "1.1.1",
			ResolvedPath: engine.Path, VersionLine: engine.Version}}}
	var device *modelplan.DeviceMeasurement
	var fingerprint string
	var vramMB int64
	if accelerator == models.AcceleratorCUDA {
		if target.Supervisor != "systemd-user" && target.Supervisor != models.SupervisorSystemdSystem {
			target.Supervisor = models.SupervisorSystemdSystem
			target.GID = target.UID
			target.SupplementaryGroupsSHA256, _ = SupplementaryGroupsDigest([]uint32{target.GID})
		}
		profile.Supervisor, profile.DeviceSelector, profile.SplitMode = models.SupervisorSystemdSystem, "CUDA0", "none"
		fingerprint, vramMB = models.NVIDIADeviceFingerprint(target.NodeID, fixtureGPUUUID), 1024
		device = &modelplan.DeviceMeasurement{Fingerprint: fingerprint, Index: new(int), TotalMB: 4096, FreeMB: new(int64(4096)), ObservedAt: observed}
		node.OS, node.Resources.MemoryTopology = "linux", models.MemoryTopologyStandard
		node.Resources.GPUs = []models.GPUInfo{{Vendor: "nvidia", Index: new(int), IndexSource: "nvidia-smi", DeviceFingerprint: fingerprint,
			VRAMMB: 4096, VRAMFreeMB: 4096, VRAMFreeMeasured: true, Capabilities: []string{"cuda"}}}
	}
	policy := modelplan.EnginePolicy{Revision: "test-policy", PublicationMaxAgeSeconds: 30, ReceiptMaxAgeSeconds: 30,
		DeviceMeasurementMaxAgeSeconds: 30, HeadroomBasisPoints: new(int64), MaxTTFTMS: 500,
		MinDecodeTokensPerSec: 20, BenchmarkProtocolSHA256: digest([]byte("benchmark"))}
	intent := modelplan.Intent{Schema: modelplan.ModelIntentSchema, PolicyRevision: policy.Revision, ArtifactDigests: []string{artifact.SHA256}, RequiredCapabilities: []string{},
		ContextTokensPerRequest: profile.ContextPerSlot, ConcurrentRequests: profile.Slots}
	evidence := modelplan.Evidence{Schema: modelplan.EngineEvidenceSchema, Policy: policy, Receipts: []modelplan.ProfileReceipt{{
		ID: "receipt", NodeID: target.NodeID, CapturedAt: observed, ExpiresAt: plannedAt.Add(time.Minute), PolicyDigest: digest(marshal(t, policy)),
		Artifact: artifact, Engine: engine, Device: device, Profile: profile, PeakRAMMB: 2048, PeakVRAMMB: vramMB, KVCacheMB: 128, RuntimeScratchMB: 128,
		Performance: &modelplan.ProfilePerformance{BenchmarkProtocolSHA256: policy.BenchmarkProtocolSHA256, TTFTMS: 250, DecodeTokensPerSec: 30},
	}}}
	admission := &models.PublicationAdmission{Nodes: map[string]models.NodeAdmissionCommitment{}}
	admission.Digest, err = models.FingerprintAdmission(admission.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := &models.ClusterSnapshot{Nodes: []models.NodeFacts{node}, Publication: &models.PublicationEnvelope{
		ID: "test-publication", Source: "daemon-cache", AssembledAt: plannedAt, Facts: models.PublicationFactsEvidence{Available: true, ObservedAt: observed},
		Ledger: models.PublicationLedgerEvidence{Available: true, Digest: admission.Digest, Admission: admission},
	}}
	plan, err := modelplan.PlanEngine(intent, evidence, snapshot, plannedAt)
	if err != nil || plan.Status != "qualified" {
		t.Fatalf("planner fixture did not qualify: %v, %+v", err, plan)
	}
	if target.Supervisor == "systemd-user" {
		// Exercise the historical user-scope records without issuing new
		// user-scope qualifications through the real planner.
		plan.Selected.Profile.Supervisor = target.Supervisor
		// A real historical plan carried a candidate key that matched its
		// selection; keep the edited fixture consistent with that.
		key, err := modelplan.SelectionKey(*plan.Selected)
		if err != nil || len(plan.Candidates) != 1 {
			t.Fatalf("historical fixture key: %v, %d candidates", err, len(plan.Candidates))
		}
		plan.Candidates[0].Key = key
	}
	planData := marshal(t, plan)
	preview, err := PreviewManifest(planData, target)
	manifest := preview.Manifest
	if err != nil || manifest.TotalContext != 4096 || manifest.Device != fingerprint || manifest.PeakVRAMMB != vramMB {
		t.Fatalf("bad manifest: %+v, %v", manifest, err)
	}
	decision := Decision{Schema: ApprovalSchema, Action: "apply", DeploymentID: "example-deployment", OperationID: "example-operation",
		PlanID: preview.PlanID, PlanSHA256: preview.PlanSHA256, ManifestSHA256: preview.ManifestSHA256, Target: target, Port: profile.Port,
		Routes:             RouteScope{GatewayID: fixtureGateway, Mode: "canary", Before: []RouteVersion{{Alias: "canary-alias", State: "never-created", Epoch: new(uint64)}}},
		ExpectedGeneration: new(uint64), IssuedAt: now.Add(-time.Second), ExpiresAt: now.Add(time.Minute), Recovery: "none"}
	dir := protectedTemp(t)
	state := journal{Schema: journalSchema, Target: target, GatewayID: fixtureGateway, Operations: make(map[string]preparedRecord)}
	if err := persist.WritePrivateFileAtomic(filepath.Join(dir, "operations.json"), marshal(t, state)); err != nil {
		t.Fatal(err)
	}
	return &approvalFixture{dir: dir, now: now, target: target, plan: planData, decision: decision, operator: operator,
		policy: AdmissionPolicy{ApprovedDigest: plan.ApprovedPolicyDigest, MaxPlanAge: 2 * time.Minute}, engine: policy}
}

// protectedTemp is a private directory under /tmp, independent of TMPDIR.
// Callers that bind a Unix socket use it because sockaddr_un holds 108 bytes
// including the trailing NUL, and t.TempDir plus a long test name exceeds that.
func protectedTemp(t *testing.T) string {
	t.Helper()
	temp, err := os.MkdirTemp("/tmp", "axis-managed-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(temp) })
	resolved, err := filepath.EvalSymlinks(temp)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func TestPrepareRefusesJournalUnderWritableAncestor(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	parent := protectedTemp(t)
	if err := os.Chmod(parent, 0o770); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(parent, "state")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := NewPreparer(directory, reservation.Path(), f.target, fixtureGateway, f.operator.Public().(ed25519.PublicKey),
		routeCheck(func(context.Context, RouteScope) error { return nil }), f.policy); !errors.Is(err, ErrJournal) {
		t.Fatalf("accepted a private journal under a replaceable ancestor: %v", err)
	}
}

func TestPrepareCancelsWhileAnOperationHoldsTheJournal(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	p := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	unlock, err := persist.LockFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	req := f.sign(t)
	go func() {
		_, err := p.Prepare(ctx, req)
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("unexpected lock result: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not honor the lock wait deadline")
	}
}

func (f *approvalFixture) sign(t *testing.T) Request {
	t.Helper()
	decision := marshal(t, f.decision)
	return Request{Plan: append([]byte(nil), f.plan...), Decision: decision, Signature: ed25519.Sign(f.operator, SigningInput(decision))}
}

func (f *approvalFixture) open(t *testing.T, gateway GatewayAdmission) *Preparer {
	t.Helper()
	lock, err := persist.OpenPrivateFile(reservation.Path()+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := NewPreparer(f.dir, reservation.Path(), f.target, fixtureGateway, f.operator.Public().(ed25519.PublicKey), gateway, f.policy)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return f.now }
	p.allowUserSystemdFixture = f.target.Supervisor == "systemd-user"
	return p
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func assertNoClaim(t *testing.T, p *Preparer) {
	t.Helper()
	state, err := p.readJournal()
	if err != nil || len(state.Operations) != 0 {
		t.Fatalf("rejection changed the journal: %v, count %d", err, len(state.Operations))
	}
}
