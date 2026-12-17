package modelplan

import (
	"cmp"
	"fmt"
	"math"
	"math/bits"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	engineQualified = "qualified"
	engineCanary    = "canary-only"
	engineUnknown   = "unknown"
	engineRefused   = "refused"
	engineFailed    = "failed"
)

type EnginePlan struct {
	Schema                string            `json:"schema"`
	ID                    string            `json:"id"`
	CreatedAt             time.Time         `json:"created_at"`
	PublicationID         string            `json:"publication_id"`
	PolicyRevision        string            `json:"policy_revision"`
	ApprovedPolicyDigest  string            `json:"approved_policy_digest"`
	EffectivePolicyDigest string            `json:"effective_policy_digest"`
	Status                string            `json:"status"`
	Reason                string            `json:"reason,omitempty"`
	Candidates            []EngineCandidate `json:"candidates"`
	Selected              *EngineSelection  `json:"selected,omitempty"`
}

type EngineCandidate struct {
	Key               string              `json:"key"`
	ReceiptDigest     string              `json:"receipt_digest"`
	ReceiptID         string              `json:"receipt_id"`
	NodeID            string              `json:"node_id"`
	DeviceID          string              `json:"device_id,omitempty"`
	ArtifactSHA256    string              `json:"artifact_sha256"`
	EngineSHA256      string              `json:"engine_sha256"`
	ProfileID         string              `json:"profile_id"`
	Status            string              `json:"status"`
	Reason            string              `json:"reason"`
	RAMAvailableMB    int64               `json:"ram_available_mb,omitempty"`
	VRAMAvailableMB   *int64              `json:"vram_available_mb,omitempty"`
	MarginBasisPoints int64               `json:"margin_basis_points,omitempty"`
	Qualification     EngineQualification `json:"qualification"`
}

type EngineQualification struct {
	Capabilities     []string            `json:"capabilities"`
	PeakRAMMB        int64               `json:"peak_ram_mb"`
	PeakVRAMMB       int64               `json:"peak_vram_mb,omitempty"`
	KVCacheMB        int64               `json:"kv_cache_mb"`
	RuntimeScratchMB int64               `json:"runtime_scratch_mb"`
	Performance      *ProfilePerformance `json:"performance,omitempty"`
}

type EngineSelection struct {
	ReceiptID         string              `json:"receipt_id"`
	ReceiptDigest     string              `json:"receipt_digest"`
	NodeID            string              `json:"node_id"`
	Node              string              `json:"node"`
	DeviceFingerprint string              `json:"device_fingerprint,omitempty"`
	Artifact          IntentArtifact      `json:"artifact"`
	Engine            IntentEngine        `json:"engine"`
	Profile           IntentLaunchProfile `json:"profile"`
	Port              string              `json:"port_observation"`
	Supervisor        string              `json:"supervisor_observation"`
	Gateway           string              `json:"gateway_observation"`
}

type evaluatedProfile struct {
	candidate   EngineCandidate
	selection   EngineSelection
	capturedAt  time.Time
	current     bool
	receipt     ProfileReceipt
	nodes       []models.NodeFacts
	deviceLimit *int64
}

// worstMeasurement is the conservative current evidence for one launch.
// Peaks use the higher figure. Performance uses the higher time to first
// token and the lower decode rate, judged separately, and only from
// benchmarks that use the approved protocol. A missing benchmark or a
// different protocol leaves the launch unmeasured only when every
// approved-protocol measurement meets the operator thresholds. A recorded
// miss is kept.
type worstMeasurement struct {
	peakRAM, peakVRAM, kv, scratch int64
	peaksSet                       bool
	ttft, decode                   int64
	protocol                       string
	perfSet                        bool
	perfMissing                    bool
}

func (w *worstMeasurement) fold(r ProfileReceipt, protocol string) {
	if !w.peaksSet {
		w.peakRAM, w.peakVRAM, w.kv, w.scratch = r.PeakRAMMB, r.PeakVRAMMB, r.KVCacheMB, r.RuntimeScratchMB
		w.peaksSet = true
	} else {
		w.peakRAM = max(w.peakRAM, r.PeakRAMMB)
		w.peakVRAM = max(w.peakVRAM, r.PeakVRAMMB)
		w.kv = max(w.kv, r.KVCacheMB)
		w.scratch = max(w.scratch, r.RuntimeScratchMB)
	}
	stats := r.Performance
	if stats == nil || stats.BenchmarkProtocolSHA256 != protocol {
		w.perfMissing = true
		return
	}
	if !w.perfSet {
		w.ttft = stats.TTFTMS
		w.decode = stats.DecodeTokensPerSec
		w.protocol = protocol
		w.perfSet = true
		return
	}
	w.ttft = max(w.ttft, stats.TTFTMS)
	if stats.DecodeTokensPerSec < w.decode {
		w.decode = stats.DecodeTokensPerSec
	}
}

// PlanEngine selects one artifact, engine, node, and typed launch profile from
// an explicit intent. The caller supplies one publication, one receipt bundle,
// and one clock value. Planning has no file or network dependencies.
func PlanEngine(intent Intent, evidence Evidence, snapshot *models.ClusterSnapshot, now time.Time) (EnginePlan, error) {
	if err := validateIntent(intent, evidence, now); err != nil {
		return EnginePlan{}, err
	}
	pub, err := enginePublication(snapshot, evidence.Policy, now)
	if err != nil {
		return EnginePlan{}, err
	}
	approved, err := intentFingerprint(evidence.Policy)
	if err != nil {
		return EnginePlan{}, err
	}
	effective := effectiveEnginePolicy(evidence.Policy, intent.ServingLimits)
	effectiveDigest, err := intentFingerprint(effective)
	if err != nil {
		return EnginePlan{}, err
	}

	nodes := make(map[string][]models.NodeFacts)
	for _, node := range models.DecisionView(snapshot.Nodes, now) {
		if node.Identity != nil {
			if node.CollectedAt.After(pub.Facts.ObservedAt) || node.RuntimeEvidence.ObservedAt.After(pub.Facts.ObservedAt) {
				node.CollectedAt = time.Time{}
			}
			id := models.NormalizeStableID(node.Identity.StableID)
			nodes[id] = append(nodes[id], node)
		}
	}
	for _, id := range intent.AllowedNodeIDs {
		if len(nodes[id]) == 0 {
			return EnginePlan{}, fmt.Errorf("%w: allowed node ID is absent from publication", ErrInvalidIntent)
		}
	}

	plan := EnginePlan{
		Schema: EnginePlanSchema, CreatedAt: now.UTC(), PublicationID: pub.ID,
		PolicyRevision: effective.Revision, ApprovedPolicyDigest: approved, EffectivePolicyDigest: effectiveDigest,
		Status: "no-selection", Reason: "no verified candidate satisfies the requested workload",
		Candidates: make([]EngineCandidate, 0, len(evidence.Receipts)),
	}
	deviceLimits := currentDeviceLimits(evidence.Receipts, nodes, effective, approved, now)
	byKey := make(map[string]evaluatedProfile)
	// A current receipt refuses its launch only when current receipts disagree
	// on failure or on capabilities. Measured numbers are not a conflict. Free
	// VRAM keeps the lower reading taken by currentDeviceLimits. The surviving
	// receipt is qualified again with the higher peaks and the worse
	// performance figures. An expired receipt or an old policy digest is not
	// current evidence.
	settingsOf := make(map[string]string)
	type currentLaunch struct {
		failed bool
		caps   string
	}
	launches := make(map[string]currentLaunch)
	worstOf := make(map[string]worstMeasurement)
	conflicted := make(map[string]bool)
	for _, receipt := range evidence.Receipts {
		observed := nodes[receipt.NodeID]
		if len(observed) == 1 && observed[0].CapacityConflict != "" {
			observed = nil
		}
		var deviceLimit *int64
		if receipt.Device != nil {
			if free, exists := deviceLimits[intentDeviceKey{receipt.NodeID, receipt.Device.Fingerprint}]; exists {
				deviceLimit = &free
			}
		}
		evaluated, err := evaluateProfile(receipt, intent, observed, pub.Ledger.Admission, effective, approved, now, deviceLimit)
		if err != nil {
			return EnginePlan{}, err
		}
		evaluated.capturedAt = receipt.CapturedAt
		evaluated.current = receiptIsCurrent(receipt, effective, approved, now)
		evaluated.receipt = receipt
		evaluated.nodes = observed
		evaluated.deviceLimit = deviceLimit
		key := evaluated.candidate.Key
		settings, _, err := launchSettingsFingerprint(receipt)
		if err != nil {
			return EnginePlan{}, fmt.Errorf("%w: fingerprint receipt: %v", ErrInvalidIntent, err)
		}
		settingsOf[key] = settings
		if evaluated.current {
			caps := strings.Join(sortedIntentSet(receipt.Capabilities), "\x00")
			if prev, seen := launches[settings]; seen && (prev.failed != receipt.Failed || prev.caps != caps) {
				conflicted[settings] = true
			} else if !seen {
				launches[settings] = currentLaunch{failed: receipt.Failed, caps: caps}
			}
			bound := worstOf[settings]
			bound.fold(receipt, effective.BenchmarkProtocolSHA256)
			worstOf[settings] = bound
		}
		if previous, exists := byKey[key]; exists && !preferEvaluated(evaluated, previous) {
			continue
		}
		byKey[key] = evaluated
	}
	for key, evaluated := range byKey {
		settings := settingsOf[key]
		if conflicted[settings] {
			evaluated.candidate.Status = engineRefused
			evaluated.candidate.Reason = "conflicting evidence for one launch configuration"
			byKey[key] = evaluated
			continue
		}
		worst, ok := worstOf[settings]
		if !ok || !evaluated.current {
			continue
		}
		applyWorstCurrentMeasurement(&evaluated, worst, intent, pub.Ledger.Admission, effective, approved, now)
		byKey[key] = evaluated
	}
	ordered := make([]evaluatedProfile, 0, len(byKey))
	for _, evaluated := range byKey {
		if slices.Contains(intent.ArtifactDigests, evaluated.candidate.ArtifactSHA256) {
			ordered = append(ordered, evaluated)
		}
	}
	slices.SortFunc(ordered, compareProfiles)

	for _, evaluated := range ordered {
		plan.Candidates = append(plan.Candidates, evaluated.candidate)
	}
	if len(ordered) > 0 && profileRank(ordered[0].candidate.Status) < 2 {
		selected := ordered[0]
		plan.Status = selected.candidate.Status
		plan.Reason = selected.candidate.Reason
		plan.Selected = &selected.selection
	}

	intent.ArtifactDigests = sortedIntentSet(intent.ArtifactDigests)
	intent.RequiredCapabilities = sortedIntentSet(intent.RequiredCapabilities)
	intent.AllowedNodeIDs = sortedIntentSet(intent.AllowedNodeIDs)
	plan.ID, err = intentFingerprint(struct {
		Intent          Intent
		ApprovedPolicy  string
		EffectivePolicy string
		Candidates      []EngineCandidate
		Selected        *EngineSelection
	}{intent, approved, effectiveDigest, plan.Candidates, plan.Selected})
	return plan, err
}

func enginePublication(snapshot *models.ClusterSnapshot, policy EnginePolicy, now time.Time) (*models.PublicationEnvelope, error) {
	if snapshot == nil || snapshot.Publication == nil {
		return nil, ErrEnginePublication
	}
	pub := snapshot.Publication
	if pub.Source != "daemon-cache" || pub.ID == "" || !pub.Facts.Available || pub.Facts.ObservedAt.IsZero() ||
		pub.AssembledAt.IsZero() || pub.Facts.ObservedAt.After(pub.AssembledAt) || pub.AssembledAt.After(now) ||
		now.Sub(pub.Facts.ObservedAt) > time.Duration(policy.PublicationMaxAgeSeconds)*time.Second ||
		!pub.Ledger.Available || pub.Ledger.Digest == "" || pub.Ledger.Admission == nil ||
		!validDigest(pub.Ledger.Admission.Digest) || pub.Ledger.Admission.Nodes == nil {
		return nil, fmt.Errorf("%w: missing, stale or inconsistent evidence", ErrEnginePublication)
	}
	admission := pub.Ledger.Admission
	digest, err := models.FingerprintAdmission(admission.Nodes)
	if err != nil || digest != admission.Digest {
		return nil, fmt.Errorf("%w: reservation projection digest mismatch", ErrEnginePublication)
	}
	for id, available := range admission.Nodes {
		_, valid := available.VRAMFor("")
		if !cleanStableID(id) || available.RAMMB < 0 || !valid {
			return nil, fmt.Errorf("%w: invalid reservation projection", ErrEnginePublication)
		}
		for device := range available.DeviceVRAMMB {
			if !validDigest(device) {
				return nil, fmt.Errorf("%w: invalid device commitment identity", ErrEnginePublication)
			}
		}
	}
	return pub, nil
}

func effectiveEnginePolicy(policy EnginePolicy, limits *ServingLimits) EnginePolicy {
	if limits != nil {
		if limits.MaxTTFTMS != nil {
			policy.MaxTTFTMS = min(policy.MaxTTFTMS, *limits.MaxTTFTMS)
		}
		if limits.MinDecodeTokensPerSec != nil {
			policy.MinDecodeTokensPerSec = max(policy.MinDecodeTokensPerSec, *limits.MinDecodeTokensPerSec)
		}
	}
	return policy
}

func sortedIntentSet(values []string) []string {
	out := append([]string{}, values...)
	slices.Sort(out)
	return out
}

func selectionForReceipt(receipt ProfileReceipt) EngineSelection {
	var deviceID string
	if receipt.Device != nil {
		deviceID = receipt.Device.Fingerprint
	}
	return EngineSelection{
		NodeID: receipt.NodeID, DeviceFingerprint: deviceID, Artifact: receipt.Artifact, Engine: receipt.Engine,
		Profile: receipt.Profile, Port: "unchecked", Supervisor: "unchecked", Gateway: "unchecked",
	}
}

func fingerprintProfile(receipt ProfileReceipt) (string, string, error) {
	key, err := intentFingerprint(selectionForReceipt(receipt))
	if err != nil {
		return "", "", err
	}
	receipt.ID = ""
	receipt.Capabilities = sortedIntentSet(receipt.Capabilities)
	observed, err := intentFingerprint(receipt)
	return key, observed, err
}

// launchSettingsFingerprint identifies a receipt's launch configuration.
// The second result is the receipt hash with the profile label and the
// receipt's own timestamps removed. Conflict does not use that hash.
func launchSettingsFingerprint(receipt ProfileReceipt) (string, string, error) {
	receipt.Profile.ID = ""
	receipt.CapturedAt = time.Time{}
	receipt.ExpiresAt = time.Time{}
	if receipt.Device != nil {
		device := *receipt.Device
		device.ObservedAt = time.Time{}
		receipt.Device = &device
	}
	return fingerprintProfile(receipt)
}

func receiptIsCurrent(r ProfileReceipt, policy EnginePolicy, approved string, now time.Time) bool {
	maxAge := time.Duration(policy.ReceiptMaxAgeSeconds) * time.Second
	return r.PolicyDigest == approved && !now.After(r.ExpiresAt) && now.Sub(r.CapturedAt) <= maxAge
}

func applyWorstCurrentMeasurement(evaluated *evaluatedProfile, worst worstMeasurement, intent Intent, admission *models.PublicationAdmission, policy EnginePolicy, approved string, now time.Time) {
	receipt := evaluated.receipt
	receipt.PeakRAMMB = worst.peakRAM
	receipt.PeakVRAMMB = worst.peakVRAM
	receipt.KVCacheMB = worst.kv
	receipt.RuntimeScratchMB = worst.scratch
	q := &evaluated.candidate.Qualification
	q.PeakRAMMB = worst.peakRAM
	q.PeakVRAMMB = worst.peakVRAM
	q.KVCacheMB = worst.kv
	q.RuntimeScratchMB = worst.scratch
	if worst.perfSet {
		perf := &ProfilePerformance{
			BenchmarkProtocolSHA256: worst.protocol,
			TTFTMS:                  worst.ttft,
			DecodeTokensPerSec:      worst.decode,
		}
		receipt.Performance = perf
		q.Performance = perf
	} else if worst.perfMissing {
		receipt.Performance = nil
		q.Performance = nil
	}
	evaluated.candidate.Status, evaluated.candidate.Reason = qualifyProfile(&evaluated.candidate, receipt, intent, evaluated.nodes, admission, policy, approved, now, evaluated.deviceLimit)
	// An omitted benchmark blocks production only after the present numbers
	// have been allowed to refuse the launch.
	if worst.perfMissing && evaluated.candidate.Status == engineQualified {
		receipt.Performance = nil
		q.Performance = nil
		evaluated.candidate.Status, evaluated.candidate.Reason = qualifyProfile(&evaluated.candidate, receipt, intent, evaluated.nodes, admission, policy, approved, now, evaluated.deviceLimit)
	}
}

// preferEvaluated keeps a current receipt ahead of an expired one, then the
// later capture, then the smaller receipt ID.
func preferEvaluated(next, previous evaluatedProfile) bool {
	if next.current != previous.current {
		return next.current
	}
	if !next.capturedAt.Equal(previous.capturedAt) {
		return next.capturedAt.After(previous.capturedAt)
	}
	return next.candidate.ReceiptID < previous.candidate.ReceiptID
}

func evaluateProfile(receipt ProfileReceipt, intent Intent, nodes []models.NodeFacts, admission *models.PublicationAdmission, policy EnginePolicy, approved string, now time.Time, deviceLimit *int64) (evaluatedProfile, error) {
	selection := selectionForReceipt(receipt)
	key, observed, err := fingerprintProfile(receipt)
	if err != nil {
		return evaluatedProfile{}, err
	}
	candidate := EngineCandidate{
		Key: key, ReceiptID: receipt.ID, ReceiptDigest: observed, NodeID: receipt.NodeID, DeviceID: selection.DeviceFingerprint,
		ArtifactSHA256: receipt.Artifact.SHA256, EngineSHA256: receipt.Engine.SHA256, ProfileID: receipt.Profile.ID,
		Qualification: EngineQualification{
			Capabilities: sortedIntentSet(receipt.Capabilities), Performance: receipt.Performance,
			PeakRAMMB: receipt.PeakRAMMB, PeakVRAMMB: receipt.PeakVRAMMB,
			KVCacheMB: receipt.KVCacheMB, RuntimeScratchMB: receipt.RuntimeScratchMB,
		},
	}
	candidate.Status, candidate.Reason = qualifyProfile(&candidate, receipt, intent, nodes, admission, policy, approved, now, deviceLimit)
	if len(nodes) == 1 {
		selection.Node = nodes[0].Name
	}
	selection.ReceiptID = receipt.ID
	selection.ReceiptDigest = observed
	return evaluatedProfile{candidate: candidate, selection: selection}, nil
}

func qualifyProfile(out *EngineCandidate, r ProfileReceipt, intent Intent, nodes []models.NodeFacts, admission *models.PublicationAdmission, policy EnginePolicy, approved string, now time.Time, deviceLimit *int64) (string, string) {
	switch {
	case r.Engine.Name != "llama.cpp":
		return engineRefused, "engine is unsupported"
	case len(intent.AllowedNodeIDs) > 0 && !slices.Contains(intent.AllowedNodeIDs, r.NodeID):
		return engineRefused, "node is excluded by intent"
	case r.PolicyDigest != approved:
		return engineUnknown, "receipt does not bind the approved policy"
	case now.After(r.ExpiresAt) || now.Sub(r.CapturedAt) > time.Duration(policy.ReceiptMaxAgeSeconds)*time.Second:
		return engineUnknown, "profile receipt has expired"
	case r.Failed:
		return engineFailed, "a verified profile failure is recorded"
	case len(nodes) != 1 || nodes[0].ReservationTargetID != r.NodeID:
		return engineUnknown, "node identity is absent or ambiguous"
	}

	node := nodes[0]
	if !node.CapacityEligible() || !node.RuntimeEvidence.Current(now) || node.CollectedAt.IsZero() ||
		node.CollectedAt.After(now) || now.Sub(node.CollectedAt) > time.Duration(policy.PublicationMaxAgeSeconds)*time.Second {
		return engineUnknown, "complete and current node facts are required"
	}
	if node.Resources.RAMTotalMB <= 0 || node.Resources.RAMFreeMB < 0 || node.Resources.RAMFreeMB > node.Resources.RAMTotalMB {
		return engineUnknown, "observed host memory is invalid"
	}
	if node.Resources.MemoryPSIFullAvg10 > 70 || node.Resources.ThermalState == "critical" {
		return engineRefused, "host memory pressure or thermal state is unsafe"
	}
	if !profileObserved(node, r) {
		return engineUnknown, "engine executable, build version or artifact is not observed on its recorded volume"
	}
	if r.Profile.ContextPerSlot != intent.ContextTokensPerRequest || r.Profile.Slots != intent.ConcurrentRequests {
		return engineRefused, "measured context or concurrency differs from intent"
	}
	for _, capability := range intent.RequiredCapabilities {
		if !slices.Contains(r.Capabilities, capability) {
			return engineRefused, "receipt does not verify a required capability"
		}
	}
	if occupiedIntentPort(node, r.Profile.Port) {
		return engineRefused, "listener port is occupied"
	}

	weightsMB := uint64((r.Artifact.Bytes-1)/(1024*1024) + 1)
	peakMB := uint64(r.PeakRAMMB) + uint64(r.PeakVRAMMB)
	buffersMB := uint64(r.KVCacheMB) + uint64(r.RuntimeScratchMB)
	if peakMB < weightsMB || peakMB-weightsMB < buffersMB {
		return engineRefused, "receipt underbudgets weights, KV cache, or runtime scratch memory"
	}
	commitment := admission.Nodes[r.NodeID]
	charged := commitment.RAMMB
	if node.Resources != nil && node.Resources.MemoryTopology == models.MemoryTopologyUnified {
		// Unified memory is one pool: device commitments consume host memory.
		charged = min(charged, math.MaxInt64-commitment.VRAMMB) + commitment.VRAMMB
	}
	host := max(0, node.ReservableRAM()-charged)
	out.RAMAvailableMB = host
	if r.Profile.Accelerator == models.AcceleratorCUDA {
		if free, known := intentVRAM(node, r.Device, policy, now); known {
			if deviceLimit != nil {
				free = min(free, *deviceLimit)
			}
			committed, _ := commitment.VRAMFor(r.Device.Fingerprint) // the publication already validated all totals
			device := max(0, free-committed)
			out.VRAMAvailableMB = &device
		}
	}
	keep := uint64(10000 - *policy.HeadroomBasisPoints)
	if host <= 0 || r.PeakRAMMB > fraction(host, keep, 10000) {
		return engineRefused, "committed host capacity cannot meet peak memory and policy headroom"
	}
	out.MarginBasisPoints = fraction(host-r.PeakRAMMB, 10000, uint64(host))

	switch r.Profile.Accelerator {
	case models.AcceleratorMetal:
		if node.OS != "darwin" || node.Resources.MemoryTopology != models.MemoryTopologyUnified ||
			r.Device != nil || r.PeakVRAMMB != 0 || r.Profile.DeviceSelector != "" || r.Profile.SplitMode != "" || r.Profile.Supervisor != "launchd" ||
			!slices.ContainsFunc(node.Resources.GPUs, func(gpu models.GPUInfo) bool { return gpu.HasCapability("metal") }) {
			return engineRefused, "profile does not bind Apple Metal unified memory and supervisor"
		}
	case models.AcceleratorCUDA:
		if node.OS != "linux" || node.Resources.MemoryTopology != models.MemoryTopologyStandard ||
			r.Profile.DeviceSelector != "CUDA0" || r.Profile.SplitMode != "none" || r.Profile.Supervisor != models.SupervisorSystemdSystem || r.PeakVRAMMB <= 0 {
			return engineRefused, "profile does not bind a single isolated Linux CUDA device and supervisor"
		}
		if out.VRAMAvailableMB == nil {
			return engineUnknown, "current measured free VRAM is not bound to the same physical device"
		}
		device := *out.VRAMAvailableMB
		if device <= 0 || r.PeakVRAMMB > fraction(device, keep, 10000) {
			return engineRefused, "committed device capacity cannot meet peak memory and policy headroom"
		}
		out.MarginBasisPoints = min(out.MarginBasisPoints, fraction(device-r.PeakVRAMMB, 10000, uint64(device)))
	default:
		return engineRefused, "accelerator is unsupported"
	}

	stats := r.Performance
	if stats == nil || stats.BenchmarkProtocolSHA256 != policy.BenchmarkProtocolSHA256 {
		return engineCanary, "comparable performance measurement is required before production apply"
	}
	if stats.TTFTMS > policy.MaxTTFTMS || stats.DecodeTokensPerSec < policy.MinDecodeTokensPerSec {
		return engineRefused, "measured performance does not meet operator thresholds"
	}
	return engineQualified, "artifact, build, hardware, profile and service limits are corroborated"
}

func profileObserved(node models.NodeFacts, receipt ProfileReceipt) bool {
	artifact := receipt.Artifact
	if !strings.EqualFold(filepath.Ext(artifact.Path), ".gguf") {
		return false
	}
	var tools, weights int
	for _, tool := range node.Tools {
		if tool.ResolvedPath != receipt.Engine.Path {
			continue
		}
		if tool.Name != "llama-server" || tool.VersionLine != receipt.Engine.Version {
			return false
		}
		tools++
	}
	var longest models.Volume
	count := 0
	for _, volume := range node.Resources.Volumes {
		if !absolutePath(volume.Mount) {
			continue
		}
		relative, err := filepath.Rel(volume.Mount, artifact.Path)
		if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, "../") {
			continue
		}
		if len(volume.Mount) > len(longest.Mount) {
			longest, count = volume, 1
		} else if len(volume.Mount) == len(longest.Mount) {
			count++
		}
	}
	if count != 1 || longest.Mount != artifact.Volume || longest.Kind != "local" {
		return false
	}
	for _, weight := range node.DiskWeights {
		if weight.Path != artifact.Path {
			continue
		}
		if weight.Volume != artifact.Volume || weight.Bytes != artifact.Bytes ||
			weight.Format != "gguf" || weight.Source == "hf-hub" || (weight.Kind != "" && weight.Kind != "model") {
			return false
		}
		weights++
	}
	return tools == 1 && weights == 1
}

func occupiedIntentPort(node models.NodeFacts, port int) bool {
	if ollama := node.Ollama; ollama != nil && ollama.Listening && ollama.Port == port {
		return true
	}
	if slices.ContainsFunc(node.ResidentModels, func(model models.ResidentModel) bool { return model.Port == port }) {
		return true
	}
	endpoints := node.LocalEndpoints
	return endpoints != nil && slices.ContainsFunc(endpoints.Confirmed, func(ep models.LocalEndpoint) bool { return ep.Port == port })
}

type intentDeviceKey struct{ nodeID, fingerprint string }

// A fresh, policy-bound observation limits every profile for its physical
// device. Otherwise a different profile could qualify using a conflicting
// higher observation from the same evidence bundle.
func currentDeviceLimits(receipts []ProfileReceipt, nodes map[string][]models.NodeFacts, policy EnginePolicy, approved string, now time.Time) map[intentDeviceKey]int64 {
	limits := make(map[intentDeviceKey]int64)
	maxReceiptAge := time.Duration(policy.ReceiptMaxAgeSeconds) * time.Second
	for _, r := range receipts {
		observed := nodes[r.NodeID]
		if r.Device == nil || r.Profile.Accelerator != models.AcceleratorCUDA ||
			r.PolicyDigest != approved || now.After(r.ExpiresAt) || now.Sub(r.CapturedAt) > maxReceiptAge ||
			len(observed) != 1 || observed[0].Resources == nil || observed[0].ReservationTargetID != r.NodeID {
			continue
		}
		free, known := intentVRAM(observed[0], r.Device, policy, now)
		if !known {
			continue
		}
		key := intentDeviceKey{r.NodeID, r.Device.Fingerprint}
		if prior, exists := limits[key]; exists {
			free = min(free, prior)
		}
		limits[key] = free
	}
	return limits
}

func intentVRAM(node models.NodeFacts, receipt *DeviceMeasurement, policy EnginePolicy, now time.Time) (int64, bool) {
	maxAge := time.Duration(policy.DeviceMeasurementMaxAgeSeconds) * time.Second
	if receipt == nil || now.Sub(receipt.ObservedAt) > maxAge || now.Sub(node.CollectedAt) > maxAge {
		return 0, false
	}
	var selected *models.GPUInfo
	indices := make(map[int]struct{})
	identities := make(map[string]struct{})
	for i := range node.Resources.GPUs {
		gpu := &node.Resources.GPUs[i]
		if gpu.Vendor == "nvidia" {
			if gpu.Index == nil || *gpu.Index < 0 || gpu.IndexSource != "nvidia-smi" || !validDigest(gpu.DeviceFingerprint) {
				return 0, false
			}
			if _, duplicate := indices[*gpu.Index]; duplicate {
				return 0, false
			}
			indices[*gpu.Index] = struct{}{}
		}
		if gpu.DeviceFingerprint != "" {
			if _, duplicate := identities[gpu.DeviceFingerprint]; duplicate {
				return 0, false
			}
			identities[gpu.DeviceFingerprint] = struct{}{}
		}
		if gpu.DeviceFingerprint == receipt.Fingerprint {
			selected = gpu
		}
	}
	if selected == nil || selected.Vendor != "nvidia" || selected.Index == nil || *selected.Index < 0 ||
		selected.IndexSource != "nvidia-smi" || !selected.HasCapability("cuda") || !selected.VRAMFreeMeasured ||
		int64(selected.VRAMMB) != receipt.TotalMB || selected.VRAMFreeMB < 0 || selected.VRAMFreeMB > selected.VRAMMB {
		return 0, false
	}
	return min(int64(selected.VRAMFreeMB), *receipt.FreeMB), true
}

func fraction(value int64, multiplier, divisor uint64) int64 {
	hi, lo := bits.Mul64(uint64(value), multiplier)
	quotient, _ := bits.Div64(hi, lo, divisor)
	return int64(quotient)
}

func profileRank(status string) int {
	switch status {
	case engineQualified:
		return 0
	case engineCanary:
		return 1
	default:
		return 2
	}
}

func compareProfiles(a, b evaluatedProfile) int {
	x, y := a.candidate, b.candidate
	return cmp.Or(
		cmp.Compare(profileRank(x.Status), profileRank(y.Status)),
		cmp.Compare(y.MarginBasisPoints, x.MarginBasisPoints),
		cmp.Compare(x.NodeID, y.NodeID),
		cmp.Compare(x.DeviceID, y.DeviceID),
		cmp.Compare(x.EngineSHA256, y.EngineSHA256),
		cmp.Compare(x.ArtifactSHA256, y.ArtifactSHA256),
		cmp.Compare(x.ProfileID, y.ProfileID),
		cmp.Compare(x.Key, y.Key),
	)
}
