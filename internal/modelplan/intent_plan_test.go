package modelplan

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func enginePlanFixture(t *testing.T) (Intent, Evidence, *models.ClusterSnapshot, time.Time) {
	t.Helper()
	now := time.Date(2032, 12, 5, 10, 1, 0, 0, time.UTC)
	observed := now.Add(-2 * time.Second)
	policy := EnginePolicy{
		Revision: "test-policy", PublicationMaxAgeSeconds: 60, ReceiptMaxAgeSeconds: 300,
		DeviceMeasurementMaxAgeSeconds: 60, HeadroomBasisPoints: new(int64(1000)),
		MaxTTFTMS: 500, MinDecodeTokensPerSec: 20, BenchmarkProtocolSHA256: fixtureDigest("a"),
	}
	digest, err := intentFingerprint(policy)
	if err != nil {
		t.Fatal(err)
	}
	intent := Intent{
		Schema: ModelIntentSchema, ArtifactDigests: []string{fixtureDigest("b")}, RequiredCapabilities: []string{"chat", "streaming"},
		ContextTokensPerRequest: 4096, ConcurrentRequests: 1, PolicyRevision: policy.Revision,
	}
	evidence := Evidence{Schema: EngineEvidenceSchema, Policy: policy}
	snapshot := &models.ClusterSnapshot{
		Publication: &models.PublicationEnvelope{
			ID: "fixture-publication", Source: "daemon-cache", AssembledAt: now.Add(-time.Second),
			Facts: models.PublicationFactsEvidence{Available: true, ObservedAt: observed},
			Ledger: models.PublicationLedgerEvidence{Available: true, Digest: fixtureDigest("e"),
				Admission: &models.PublicationAdmission{Digest: fixtureDigest("f"), Nodes: map[string]models.NodeAdmissionCommitment{}}},
		},
	}
	refreshFixtureAdmission(t, snapshot)
	for _, key := range []string{"cuda", "metal"} {
		const artifactSize = 1024 * 1024 * 1024
		node := models.NodeFacts{
			Name: "node-" + key, Status: models.StatusComplete, CollectedAt: observed,
			RuntimeEvidence: models.RuntimeEvidence{ObservedAt: observed, Coverage: models.RuntimeObserved},
			Identity:        &models.NodeIdentity{StableID: "physical-" + key}, ReservationTargetID: "physical-" + key,
			Resources: &models.Resources{RAMTotalMB: 32768, RAMFreeMB: 16000,
				Volumes: []models.Volume{{Mount: "/models", Kind: "local"}}},
			DiskWeights: []models.DiskWeight{{Path: "/models/fixture.gguf", Volume: "/models", Bytes: artifactSize, Format: "gguf"}},
			Tools: []models.ToolInfo{{
				Name: "llama-server", Path: "/opt/bin/llama-server", Version: "1.1.1",
				ResolvedPath: "/opt/llama/bin/llama-server", VersionLine: "version: 1.1.1 (build 12977, commit 1579b0254)",
			}},
		}
		record := ProfileReceipt{
			ID: "receipt-" + key, NodeID: node.Identity.StableID, CapturedAt: now.Add(-time.Second),
			ExpiresAt: now.Add(time.Minute), PolicyDigest: digest,
			Artifact: IntentArtifact{Path: "/models/fixture.gguf", Volume: "/models", SHA256: fixtureDigest("b"), Bytes: artifactSize},
			Engine:   IntentEngine{Name: "llama.cpp", Path: node.Tools[0].ResolvedPath, Version: node.Tools[0].VersionLine, SHA256: fixtureDigest("c")},
			Profile: IntentLaunchProfile{ID: "one-slot", Accelerator: models.AcceleratorType(key), ContextPerSlot: 4096,
				Slots: 1, GPULayers: 99, BatchSize: 512, MicroBatchSize: 128, Port: 8080},
			Capabilities: []string{"streaming", "chat"}, PeakRAMMB: 2048, KVCacheMB: 512, RuntimeScratchMB: 256,
			Performance: &ProfilePerformance{BenchmarkProtocolSHA256: policy.BenchmarkProtocolSHA256, TTFTMS: 300, DecodeTokensPerSec: 50},
		}
		if key == "cuda" {
			node.OS = "linux"
			node.Resources.MemoryTopology = models.MemoryTopologyStandard
			node.Resources.GPUs = []models.GPUInfo{
				{Vendor: "nvidia", Index: new(1), IndexSource: "nvidia-smi", DeviceFingerprint: fixtureDigest("d"),
					VRAMMB: 16384, VRAMFreeMB: 13000, VRAMFreeMeasured: true, Capabilities: []string{"cuda"}},
				{Vendor: "nvidia", Index: new(0), IndexSource: "nvidia-smi", DeviceFingerprint: fixtureDigest("0"),
					VRAMMB: 16384, VRAMFreeMB: 800, VRAMFreeMeasured: true, Capabilities: []string{"cuda"}},
			}
			record.Profile.Supervisor = models.SupervisorSystemdSystem
			record.Profile.DeviceSelector = "CUDA0"
			record.Profile.SplitMode = "none"
			record.Device = &DeviceMeasurement{Fingerprint: fixtureDigest("d"), Index: new(0), ObservedAt: observed,
				FreeMB: new(int64(12500)), TotalMB: 16384}
			record.PeakVRAMMB = 4096
		} else {
			node.OS = "darwin"
			node.Resources.MemoryTopology = models.MemoryTopologyUnified
			node.Resources.GPUs = []models.GPUInfo{{Vendor: "apple", Capabilities: []string{"metal"}}}
			record.Profile.Supervisor = "launchd"
			record.PeakRAMMB = 8192
		}
		snapshot.Nodes = append(snapshot.Nodes, node)
		evidence.Receipts = append(evidence.Receipts, record)
	}
	return intent, evidence, snapshot, now
}

func refreshFixtureAdmission(t *testing.T, snapshot *models.ClusterSnapshot) {
	t.Helper()
	admission := snapshot.Publication.Ledger.Admission
	digest, err := models.FingerprintAdmission(admission.Nodes)
	if err != nil {
		t.Fatal(err)
	}
	admission.Digest = digest
}

func fixtureDigest(nibble string) string { return "sha256:" + strings.Repeat(nibble, 64) }

func TestPlanEngineUsesScopedVRAMAndChargesUnknownDeviceOnSameHost(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	intent.AllowedNodeIDs = []string{"physical-cuda"}
	commitments := snapshot.Publication.Ledger.Admission.Nodes
	commitments["physical-cuda"] = models.NodeAdmissionCommitment{VRAMMB: 11000, DeviceVRAMMB: map[string]int64{
		fixtureDigest("0"): 9000,
	}}
	refreshFixtureAdmission(t, snapshot)
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Status != engineQualified || plan.Selected.DeviceFingerprint != fixtureDigest("d") {
		t.Fatalf("another device's bound capacity blocked qualification: %+v, %v", plan, err)
	}
	for _, candidate := range plan.Candidates {
		if candidate.Status == engineQualified && (candidate.VRAMAvailableMB == nil || *candidate.VRAMAvailableMB != 10500) {
			t.Fatalf("remaining device capacity did not account for unbound VRAM: %+v", candidate)
		}
	}
	commitments["physical-cuda"].DeviceVRAMMB[fixtureDigest("0")] = 12000
	refreshFixtureAdmission(t, snapshot)
	if _, err := PlanEngine(intent, evidence, snapshot, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("device totals exceeding host VRAM commitment were accepted: %v", err)
	}
}

func TestPlanEngineRequiresSystemScopeForCUDA(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	intent.AllowedNodeIDs = []string{"physical-cuda"}
	for i := range evidence.Receipts {
		if evidence.Receipts[i].Profile.Accelerator == models.AcceleratorCUDA {
			evidence.Receipts[i].Profile.Supervisor = "systemd-user"
		}
	}
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || plan.Selected != nil || plan.Status == engineQualified {
		t.Fatalf("a historical user-manager profile qualified for a new managed system deployment: %+v, %v", plan, err)
	}
}

func TestPlanEngineHardwareProfilesAndStableIdentity(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	result, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || result.Selected == nil || result.Status != engineQualified ||
		result.Selected.Profile.Accelerator != models.AcceleratorCUDA || result.Selected.DeviceFingerprint != fixtureDigest("d") ||
		result.Candidates[0].VRAMAvailableMB == nil || *result.Candidates[0].VRAMAvailableMB != 12500 {
		t.Fatalf("expected physical CUDA choice despite changed observed index: %+v, %v", result, err)
	}

	slices.Reverse(snapshot.Nodes)
	slices.Reverse(evidence.Receipts)
	slices.Reverse(intent.RequiredCapabilities)
	snapshot.Publication.ID = "refreshed-publication"
	snapshot.Publication.Ledger.Digest = fixtureDigest("2")
	repeated, err := PlanEngine(intent, evidence, snapshot, now.Add(time.Second))
	if err != nil || repeated.ID != result.ID {
		t.Fatalf("ordering, audit time or heartbeat changed plan identity: %s, %v", repeated.ID, err)
	}
	snapshot.Nodes[1].Resources.RAMFreeMB--
	changed, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || changed.ID == result.ID {
		t.Fatalf("changed capacity kept plan identity: %s, %v", changed.ID, err)
	}

	snapshot.Publication.Ledger.Admission.Nodes["physical-cuda"] = models.NodeAdmissionCommitment{VRAMMB: 10000}
	refreshFixtureAdmission(t, snapshot)
	switched, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil || switched.Selected == nil || switched.Selected.Profile.Accelerator != models.AcceleratorMetal ||
		switched.Candidates[0].VRAMAvailableMB != nil {
		t.Fatalf("expected unified memory after discrete commitments: %+v, %v", switched, err)
	}
}

func TestPlanEngineQualificationAndExclusions(t *testing.T) {
	for _, tc := range []struct {
		name, nodeStatus, planStatus string
		alter                        func(*Intent, *Evidence, *models.ClusterSnapshot, time.Time)
	}{
		{"lower published free memory", engineRefused, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Resources.GPUs[0].VRAMFreeMB = 4000
		}},
		{"duplicate device", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Resources.GPUs[1].DeviceFingerprint = s.Nodes[0].Resources.GPUs[0].DeviceFingerprint
		}},
		{"unverified benchmark", engineCanary, engineCanary, func(_ *Intent, e *Evidence, _ *models.ClusterSnapshot, _ time.Time) {
			e.Receipts[0].Performance.BenchmarkProtocolSHA256 = fixtureDigest("3")
		}},
		{"stricter intent", engineRefused, "no-selection", func(i *Intent, _ *Evidence, _ *models.ClusterSnapshot, _ time.Time) {
			i.ServingLimits = &ServingLimits{MaxTTFTMS: new(int64(200))}
		}},
		{"looser intent", engineQualified, engineQualified, func(i *Intent, _ *Evidence, _ *models.ClusterSnapshot, _ time.Time) {
			i.ServingLimits = &ServingLimits{MaxTTFTMS: new(int64(800))}
		}},
		{"port conflict", engineRefused, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].ResidentModels = []models.ResidentModel{{Port: 8080}}
		}},
		{"stale node", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, now time.Time) {
			s.Nodes[0].CollectedAt = now.Add(-61 * time.Second)
		}},
		{"future collector", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, now time.Time) {
			s.Nodes[0].CollectedAt = now
		}},
		{"different build with same short version", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Tools[0].VersionLine = "version: 1.1.1 (build 12978, commit 2679b0254)"
		}},
		{"no resolved executable path", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Tools[0].ResolvedPath = ""
		}},
		{"no exact version line", engineUnknown, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Tools[0].VersionLine = ""
		}},
		{"receipt names lexical executable alias", engineUnknown, "no-selection", func(_ *Intent, e *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			e.Receipts[0].Engine.Path = s.Nodes[0].Tools[0].Path
		}},
		{"receipt names short version", engineUnknown, "no-selection", func(_ *Intent, e *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			e.Receipts[0].Engine.Version = s.Nodes[0].Tools[0].Version
		}},
		{"insufficient host memory", engineRefused, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Resources.RAMFreeMB = 1024
		}},
		{"thermal guard", engineRefused, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Resources.ThermalState = "critical"
		}},
		{"failed profile", engineFailed, "no-selection", func(_ *Intent, e *Evidence, _ *models.ClusterSnapshot, _ time.Time) {
			e.Receipts[0].Failed = true
			e.Receipts[0].PeakRAMMB = 0
			e.Receipts[0].PeakVRAMMB = 0
			e.Receipts[0].Performance = nil
		}},
		{"unsupported engine", engineRefused, "no-selection", func(_ *Intent, e *Evidence, _ *models.ClusterSnapshot, _ time.Time) {
			e.Receipts[0].Engine.Name = "mlx"
			e.Receipts[0].Profile.GPULayers = 0
		}},
		{"memory pressure", engineRefused, "no-selection", func(_ *Intent, _ *Evidence, s *models.ClusterSnapshot, _ time.Time) {
			s.Nodes[0].Resources.MemoryPSIFullAvg10 = 71
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			intent, evidence, snapshot, now := enginePlanFixture(t)
			evidence.Receipts = evidence.Receipts[:1]
			tc.alter(&intent, &evidence, snapshot, now)
			plan, err := PlanEngine(intent, evidence, snapshot, now)
			if err != nil || len(plan.Candidates) != 1 || plan.Candidates[0].Status != tc.nodeStatus || plan.Status != tc.planStatus {
				t.Fatalf("plan = %+v, %v", plan, err)
			}
		})
	}
}

func TestPlanEngineRejectsMissingOrMalformedEvidence(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	s.Publication.Ledger.Admission = nil
	if _, err := PlanEngine(i, e, s, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("missing admission = %v", err)
	}
	i, e, s, now = enginePlanFixture(t)
	s.Publication.Ledger.Admission.Nodes["physical-cuda"] = models.NodeAdmissionCommitment{VRAMMB: 1}
	if _, err := PlanEngine(i, e, s, now); !errors.Is(err, ErrEnginePublication) {
		t.Fatalf("unbound projection contents = %v", err)
	}
	i, e, s, now = enginePlanFixture(t)
	e.Receipts[0].CapturedAt = now.Add(time.Second)
	if _, err := PlanEngine(i, e, s, now); !errors.Is(err, ErrInvalidIntent) {
		t.Fatalf("future receipt = %v", err)
	}
}

// Conflicting evidence for one launch configuration (here a recorded failure
// beside an earlier success) refuses that configuration only. Other
// candidates still plan, and receipt order does not change the result.
func TestPlanEngineRefusesOnlyTheConflictingConfiguration(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	metal := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-metal" })
	failed := e.Receipts[metal]
	failed.ID = "receipt-metal-failed"
	failed.Failed = true
	e.Receipts = append(e.Receipts, failed)
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected == nil || plan.Selected.Profile.Accelerator != models.AcceleratorCUDA {
		t.Fatalf("unrelated candidate must still be selected: %+v, %v", plan, err)
	}
	var refused []EngineCandidate
	for _, c := range plan.Candidates {
		if c.Status == engineRefused && strings.Contains(c.Reason, "conflicting") {
			refused = append(refused, c)
		}
	}
	if len(refused) != 1 || refused[0].NodeID != "physical-metal" {
		t.Fatalf("want exactly the metal configuration refused for conflicting evidence: %+v", plan.Candidates)
	}
	slices.Reverse(e.Receipts)
	again, err := PlanEngine(i, e, s, now)
	if err != nil || again.ID != plan.ID {
		t.Fatalf("receipt order changed the plan: %s want %s, %v", again.ID, plan.ID, err)
	}
	e.Receipts = append(e.Receipts, e.Receipts[0])
	if _, err := PlanEngine(i, e, s, now); !errors.Is(err, ErrInvalidIntent) {
		t.Fatalf("a duplicate receipt ID must still invalidate the bundle: %v", err)
	}
}

// An expired failure for the same launch is not current evidence. It must not
// refuse the fresh success, and the fresh receipt must be the one selected.
func TestPlanEngineExpiredFailureDoesNotRefuseFreshReceipt(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	expired := e.Receipts[cuda]
	expired.CapturedAt = now.Add(-10 * time.Minute)
	expired.ExpiresAt = now.Add(-time.Minute)
	expired.Failed = true
	device := *e.Receipts[cuda].Device
	device.ObservedAt = expired.CapturedAt
	expired.Device = &device
	fresh := e.Receipts[cuda]
	fresh.ID = "receipt-cuda-refresh"
	e.Receipts[cuda] = expired
	e.Receipts = append(e.Receipts, fresh)
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected == nil || plan.Selected.ReceiptID != fresh.ID {
		t.Fatalf("fresh receipt must be selected: %+v, %v", plan.Selected, err)
	}
	for _, c := range plan.Candidates {
		if c.Status == engineRefused && strings.Contains(c.Reason, "conflicting") {
			t.Fatalf("expired failure refused the fresh launch: %+v", c)
		}
	}
	slices.Reverse(e.Receipts)
	again, err := PlanEngine(i, e, s, now)
	if err != nil || again.ID != plan.ID || again.Selected == nil || again.Selected.ReceiptID != fresh.ID {
		t.Fatalf("receipt order changed the refresh: %s want %s, %+v, %v", again.ID, plan.ID, again.Selected, err)
	}
}

// Capture time, expiry, and device observation time are not a conflicting
// outcome. Two current receipts that differ only in those fields keep the
// later capture.
func TestPlanEngineTimeOnlyRefreshIsNotAConflict(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected == nil || plan.Selected.ReceiptID != later.ID {
		t.Fatalf("later capture must be kept: %+v, %v", plan.Selected, err)
	}
	for _, c := range plan.Candidates {
		if strings.Contains(c.Reason, "conflicting") {
			t.Fatalf("timestamps alone refused the launch: %+v", c)
		}
	}
}

// Two current benchmarks of one launch are not a conflict. The higher time to
// first token and the lower decode rate are judged separately, including when
// they come from different receipts.
func TestPlanEngineUsesWorseCurrentPerformanceSeparately(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	laterPerf := *e.Receipts[cuda].Performance
	laterPerf.DecodeTokensPerSec = 10
	later.Performance = &laterPerf
	olderPerf := *e.Receipts[cuda].Performance
	olderPerf.TTFTMS = 800
	e.Receipts[cuda].Performance = &olderPerf
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineRefused || got.Reason != "measured performance does not meet operator thresholds" {
		t.Fatalf("worse performance must refuse the launch: %+v, %v", got, err)
	}
	if got.Qualification.Performance == nil || got.Qualification.Performance.TTFTMS != 800 || got.Qualification.Performance.DecodeTokensPerSec != 10 {
		t.Fatalf("want TTFT 800 and decode 10, got %+v", got.Qualification.Performance)
	}
	requireNoConflict(t, plan)
}

// A current receipt that omitted the benchmark keeps the launch unmeasured,
// even when an older current receipt for the same launch has a passing one.
func TestPlanEngineMissingCurrentBenchmarkStaysCanary(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	later.Performance = nil
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineCanary || got.Reason != "comparable performance measurement is required before production apply" || got.Qualification.Performance != nil {
		t.Fatalf("missing benchmark must stay canary: %+v, %v", got, err)
	}
	requireNoConflict(t, plan)
}

// A later receipt that omitted the benchmark must not hide an earlier current
// measurement that already misses the operator thresholds.
func TestPlanEngineMissingBenchmarkDoesNotHideThresholdMiss(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	miss := *e.Receipts[cuda].Performance
	miss.TTFTMS = 800
	miss.DecodeTokensPerSec = 10
	e.Receipts[cuda].Performance = &miss
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	later.Performance = nil
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineRefused || got.Reason != "measured performance does not meet operator thresholds" {
		t.Fatalf("a missing benchmark must not hide a threshold miss: %+v, %v", got, err)
	}
	if got.Qualification.Performance == nil || got.Qualification.Performance.TTFTMS != 800 || got.Qualification.Performance.DecodeTokensPerSec != 10 {
		t.Fatalf("want the failing TTFT 800 and decode 10 kept, got %+v", got.Qualification.Performance)
	}
	if plan.Selected != nil && plan.Selected.ReceiptID == later.ID {
		t.Fatalf("the refused launch was selected: %+v", plan.Selected)
	}
	requireNoConflict(t, plan)
}

// A current receipt on a different benchmark protocol must not relabel an
// approved-protocol miss or turn that miss into a canary.
func TestPlanEngineForeignProtocolDoesNotHideThresholdMiss(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	i.AllowedNodeIDs = []string{"physical-cuda"}
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	approved := e.Receipts[cuda].Performance.BenchmarkProtocolSHA256
	miss := *e.Receipts[cuda].Performance
	miss.TTFTMS = 800
	miss.DecodeTokensPerSec = 10
	e.Receipts[cuda].Performance = &miss
	other := e.Receipts[cuda]
	other.ID = "receipt-cuda-other"
	other.CapturedAt = now.Add(-time.Millisecond)
	other.ExpiresAt = now.Add(2 * time.Minute)
	otherDevice := *e.Receipts[cuda].Device
	otherDevice.ObservedAt = other.CapturedAt
	other.Device = &otherDevice
	foreign := miss
	foreign.BenchmarkProtocolSHA256 = fixtureDigest("3")
	foreign.TTFTMS = 100
	foreign.DecodeTokensPerSec = 80
	other.Performance = &foreign
	later := other
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	laterDevice := *e.Receipts[cuda].Device
	laterDevice.ObservedAt = later.CapturedAt
	later.Device = &laterDevice
	later.Performance = nil
	e.Receipts = append(e.Receipts, other, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineRefused || got.Reason != "measured performance does not meet operator thresholds" {
		t.Fatalf("a different protocol must not hide a threshold miss: %+v, %v", got, err)
	}
	perf := got.Qualification.Performance
	if perf == nil || perf.BenchmarkProtocolSHA256 != approved || perf.TTFTMS != 800 || perf.DecodeTokensPerSec != 10 {
		t.Fatalf("want the approved-protocol miss kept, got %+v", perf)
	}
	if plan.Selected != nil {
		t.Fatalf("the refused launch was selected: %+v", plan.Selected)
	}
	requireNoConflict(t, plan)
}

// The lower free-VRAM reading counts even when the newer receipt measured more.
func TestPlanEngineKeepsLowerCurrentFreeVRAM(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	olderDevice := *e.Receipts[cuda].Device
	olderDevice.FreeMB = new(int64(1000))
	e.Receipts[cuda].Device = &olderDevice
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineRefused || got.Reason != "committed device capacity cannot meet peak memory and policy headroom" {
		t.Fatalf("lower free VRAM must bind the newer receipt: %+v, %v", got, err)
	}
	requireNoConflict(t, plan)
}

// The higher current peak is the one that has to fit.
func TestPlanEngineUsesHigherCurrentPeak(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	later := e.Receipts[cuda]
	later.ID = "receipt-cuda-later"
	later.CapturedAt = now
	later.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	later.Device = &device
	e.Receipts[cuda].PeakRAMMB = 30000
	e.Receipts = append(e.Receipts, later)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, later.ID)
	if err != nil || got.Status != engineRefused || got.Reason != "committed host capacity cannot meet peak memory and policy headroom" || got.Qualification.PeakRAMMB != 30000 {
		t.Fatalf("higher peak must bind the newer receipt: %+v, %v", got, err)
	}
	requireNoConflict(t, plan)
}

func TestPlanEngineCapabilityDisagreementStillConflicts(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	other := e.Receipts[cuda]
	other.ID = "receipt-cuda-caps"
	other.CapturedAt = now
	other.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	other.Device = &device
	other.Capabilities = append(append([]string{}, other.Capabilities...), "embeddings")
	e.Receipts = append(e.Receipts, other)
	plan, err := PlanEngine(i, e, s, now)
	got := candidateByID(t, plan, other.ID)
	if err != nil || got.Status != engineRefused || !strings.Contains(got.Reason, "conflicting") || plan.Selected == nil || plan.Selected.Profile.Accelerator != models.AcceleratorMetal {
		t.Fatalf("capability disagreement must refuse only that launch: selected=%+v candidate=%+v err=%v", plan.Selected, got, err)
	}
}

func TestPlanEngineOldPolicyCannotRefuseFreshReceipt(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	cuda := slices.IndexFunc(e.Receipts, func(r ProfileReceipt) bool { return r.ID == "receipt-cuda" })
	stale := e.Receipts[cuda]
	stale.ID = "receipt-cuda-old-policy"
	stale.PolicyDigest = fixtureDigest("9")
	stale.Failed = true
	stale.CapturedAt = now
	stale.ExpiresAt = now.Add(2 * time.Minute)
	device := *e.Receipts[cuda].Device
	device.ObservedAt = now
	stale.Device = &device
	e.Receipts = append(e.Receipts, stale)
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected == nil || plan.Selected.ReceiptID != "receipt-cuda" {
		t.Fatalf("old policy must not refuse the fresh receipt: %+v, %v", plan.Selected, err)
	}
	requireNoConflict(t, plan)
}

func candidateByID(t *testing.T, plan EnginePlan, id string) EngineCandidate {
	t.Helper()
	for _, c := range plan.Candidates {
		if c.ReceiptID == id {
			return c
		}
	}
	t.Fatalf("no candidate for receipt %s in %+v", id, plan.Candidates)
	return EngineCandidate{}
}

func requireNoConflict(t *testing.T, plan EnginePlan) {
	t.Helper()
	for _, c := range plan.Candidates {
		if strings.Contains(c.Reason, "conflicting") {
			t.Fatalf("measured numbers refused the launch: %+v", c)
		}
	}
}

func TestPlanEngineRequiresUnambiguousArtifactAndCUDAFacts(t *testing.T) {
	for _, mutate := range []struct {
		name  string
		apply func(*models.NodeFacts)
	}{
		{"same path with different tool version", func(n *models.NodeFacts) {
			other := n.Tools[0]
			other.VersionLine = "version: 1.1.1 (other build)"
			n.Tools = append(n.Tools, other)
		}},
		{"same path with different weights", func(n *models.NodeFacts) {
			other := n.DiskWeights[0]
			other.Bytes++
			n.DiskWeights = append(n.DiskWeights, other)
		}},
		{"same mount with network volume", func(n *models.NodeFacts) {
			n.Resources.Volumes = append(n.Resources.Volumes, models.Volume{Mount: "/models", Kind: "network"})
		}},
		{"network mount shadows named root", func(n *models.NodeFacts) {
			n.Resources.Volumes = append(n.Resources.Volumes, models.Volume{Mount: "/models", Kind: "network"})
			n.Resources.Volumes[0].Mount = "/"
			n.DiskWeights[0].Volume = "/"
		}},
		{"repo directory reported as GGUF", func(n *models.NodeFacts) {
			n.DiskWeights[0].Source = "hf-hub"
		}},
		{"unindexed matching device", func(n *models.NodeFacts) {
			other := n.Resources.GPUs[0]
			other.Index = nil
			n.Resources.GPUs = append(n.Resources.GPUs, other)
		}},
		{"second NVIDIA device has no fingerprint", func(n *models.NodeFacts) {
			n.Resources.GPUs[1].DeviceFingerprint = ""
		}},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			i, e, s, now := enginePlanFixture(t)
			e.Receipts = e.Receipts[:1]
			if mutate.name == "network mount shadows named root" {
				e.Receipts[0].Artifact.Volume = "/"
			}
			mutate.apply(&s.Nodes[0])
			plan, err := PlanEngine(i, e, s, now)
			if err != nil || plan.Selected != nil || plan.Candidates[0].Status != engineUnknown {
				t.Fatalf("ambiguous evidence accepted: %+v, %v", plan, err)
			}
		})
	}
}

func TestPlanEngineVerifiesBudgetBeyondWeights(t *testing.T) {
	i, e, s, now := enginePlanFixture(t)
	e.Receipts = e.Receipts[1:]
	e.Receipts[0].PeakRAMMB = 1024
	plan, err := PlanEngine(i, e, s, now)
	if err != nil || plan.Selected != nil || !strings.Contains(plan.Candidates[0].Reason, "KV cache") {
		t.Fatalf("weights-only budget accepted: %+v, %v", plan, err)
	}
}

// PolicyDigest must be the digest PlanEngine stamps as the approved policy,
// because effect owners check their policy values against it.
func TestPolicyDigestMatchesThePlansApprovedDigest(t *testing.T) {
	intent, evidence, snapshot, now := enginePlanFixture(t)
	plan, err := PlanEngine(intent, evidence, snapshot, now)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := PolicyDigest(evidence.Policy)
	if err != nil || plan.ApprovedPolicyDigest == "" || digest != plan.ApprovedPolicyDigest {
		t.Fatalf("policy digest %q, plan approved %q: %v", digest, plan.ApprovedPolicyDigest, err)
	}
}
