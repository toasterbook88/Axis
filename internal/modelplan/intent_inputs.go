package modelplan

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const (
	ModelIntentSchema    = "axis.model-intent/v1"
	EngineEvidenceSchema = "axis.engine-evidence/v1"
	EnginePlanSchema     = "axis.engine-plan/v1"
)

var (
	ErrInvalidIntent     = errors.New("invalid model intent or evidence")
	ErrEnginePublication = errors.New("engine intent publication unavailable")
)

type Intent struct {
	Schema                  string         `json:"schema"`
	ArtifactDigests         []string       `json:"artifact_digests"`
	RequiredCapabilities    []string       `json:"required_capabilities"`
	ContextTokensPerRequest int            `json:"context_tokens_per_request"`
	ConcurrentRequests      int            `json:"concurrent_requests"`
	PolicyRevision          string         `json:"policy_revision"`
	ServingLimits           *ServingLimits `json:"serving_limits,omitempty"`
	AllowedNodeIDs          []string       `json:"allowed_node_ids,omitempty"`
}

type ServingLimits struct {
	MaxTTFTMS             *int64 `json:"max_ttft_ms,omitempty"`
	MinDecodeTokensPerSec *int64 `json:"min_decode_tokens_per_sec,omitempty"`
}

type EnginePolicy struct {
	Revision                       string `json:"revision"`
	PublicationMaxAgeSeconds       int64  `json:"publication_max_age_seconds"`
	ReceiptMaxAgeSeconds           int64  `json:"receipt_max_age_seconds"`
	DeviceMeasurementMaxAgeSeconds int64  `json:"device_measurement_max_age_seconds"`
	HeadroomBasisPoints            *int64 `json:"headroom_basis_points"`
	MaxTTFTMS                      int64  `json:"max_ttft_ms"`
	MinDecodeTokensPerSec          int64  `json:"min_decode_tokens_per_sec"`
	BenchmarkProtocolSHA256        string `json:"benchmark_protocol_sha256"`
}

type Evidence struct {
	Schema   string           `json:"schema"`
	Policy   EnginePolicy     `json:"policy"`
	Receipts []ProfileReceipt `json:"receipts"`
}

type ProfileReceipt struct {
	ID               string              `json:"id"`
	NodeID           string              `json:"node_id"`
	CapturedAt       time.Time           `json:"captured_at"`
	ExpiresAt        time.Time           `json:"expires_at"`
	PolicyDigest     string              `json:"policy_digest"`
	Artifact         IntentArtifact      `json:"artifact"`
	Engine           IntentEngine        `json:"engine"`
	Device           *DeviceMeasurement  `json:"device,omitempty"`
	Profile          IntentLaunchProfile `json:"profile"`
	Capabilities     []string            `json:"capabilities"`
	PeakRAMMB        int64               `json:"peak_ram_mb"`
	KVCacheMB        int64               `json:"kv_cache_mb"`
	RuntimeScratchMB int64               `json:"runtime_scratch_mb"`
	PeakVRAMMB       int64               `json:"peak_vram_mb,omitempty"`
	Performance      *ProfilePerformance `json:"performance,omitempty"`
	Failed           bool                `json:"failed,omitempty"`
}

type IntentArtifact struct {
	Path   string `json:"path"`
	Volume string `json:"volume"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type IntentEngine struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

type DeviceMeasurement struct {
	Fingerprint string    `json:"fingerprint"`
	Index       *int      `json:"index"`
	FreeMB      *int64    `json:"free_mb"`
	TotalMB     int64     `json:"total_mb"`
	ObservedAt  time.Time `json:"observed_at"`
}

type IntentLaunchProfile struct {
	ID             string                 `json:"id"`
	Accelerator    models.AcceleratorType `json:"accelerator"`
	ContextPerSlot int                    `json:"context_per_slot"`
	Slots          int                    `json:"slots"`
	GPULayers      int                    `json:"gpu_layers"`
	BatchSize      int                    `json:"batch_size"`
	MicroBatchSize int                    `json:"micro_batch_size"`
	Port           int                    `json:"port"`
	Supervisor     string                 `json:"supervisor"`
	DeviceSelector string                 `json:"device_selector,omitempty"`
	SplitMode      string                 `json:"split_mode,omitempty"`
}

type ProfilePerformance struct {
	BenchmarkProtocolSHA256 string `json:"benchmark_protocol_sha256"`
	TTFTMS                  int64  `json:"ttft_ms"`
	DecodeTokensPerSec      int64  `json:"decode_tokens_per_sec"`
}

func ReadEngineIntent(path string, now time.Time) (Intent, Evidence, error) {
	intentData, evidenceData, err := readIntentFiles(path)
	if err != nil {
		return Intent{}, Evidence{}, fmt.Errorf("%w: %v", ErrInvalidIntent, err)
	}
	var intent Intent
	if err := persist.DecodeStrictJSON(intentData, &intent); err != nil {
		return Intent{}, Evidence{}, fmt.Errorf("%w: intent: %v", ErrInvalidIntent, err)
	}
	var evidence Evidence
	if err := persist.DecodeStrictJSON(evidenceData, &evidence); err != nil {
		return Intent{}, Evidence{}, fmt.Errorf("%w: evidence: %v", ErrInvalidIntent, err)
	}
	if err := validateIntent(intent, evidence, now); err != nil {
		return Intent{}, Evidence{}, err
	}
	return intent, evidence, nil
}

func validateIntent(i Intent, e Evidence, now time.Time) error {
	if i.Schema != ModelIntentSchema || e.Schema != EngineEvidenceSchema {
		return fmt.Errorf("%w: unsupported schema", ErrInvalidIntent)
	}
	p := e.Policy
	if strings.TrimSpace(p.Revision) == "" || i.PolicyRevision != p.Revision ||
		!validAge(p.PublicationMaxAgeSeconds) || !validAge(p.ReceiptMaxAgeSeconds) || !validAge(p.DeviceMeasurementMaxAgeSeconds) ||
		p.HeadroomBasisPoints == nil || *p.HeadroomBasisPoints < 0 || *p.HeadroomBasisPoints >= 10000 ||
		p.MaxTTFTMS <= 0 || p.MinDecodeTokensPerSec <= 0 || !validDigest(p.BenchmarkProtocolSHA256) {
		return fmt.Errorf("%w: policy is incomplete or does not match intent revision", ErrInvalidIntent)
	}
	if i.ContextTokensPerRequest <= 0 || i.ConcurrentRequests <= 0 || len(i.ArtifactDigests) == 0 ||
		i.RequiredCapabilities == nil ||
		!uniqueStrings(i.ArtifactDigests, validDigest) || !uniqueStrings(i.RequiredCapabilities, cleanIdentifier) ||
		!uniqueStrings(i.AllowedNodeIDs, cleanStableID) || e.Receipts == nil {
		return fmt.Errorf("%w: requested artifacts, capabilities, nodes, or serving bounds", ErrInvalidIntent)
	}
	if limits := i.ServingLimits; limits != nil && ((limits.MaxTTFTMS != nil && *limits.MaxTTFTMS <= 0) ||
		(limits.MinDecodeTokensPerSec != nil && *limits.MinDecodeTokensPerSec <= 0)) {
		return fmt.Errorf("%w: serving thresholds must be positive", ErrInvalidIntent)
	}
	seen := make(map[string]struct{}, len(e.Receipts))
	type observedPath struct{ nodeID, path string }
	digests := make(map[observedPath]string, len(e.Receipts))
	maxAge := time.Duration(p.ReceiptMaxAgeSeconds) * time.Second
	for _, r := range e.Receipts {
		if _, exists := seen[r.ID]; exists {
			return fmt.Errorf("%w: duplicate receipt ID", ErrInvalidIntent)
		}
		seen[r.ID] = struct{}{}
		if err := validateReceipt(r, now); err != nil {
			return err
		}
		if !now.After(r.ExpiresAt) && now.Sub(r.CapturedAt) <= maxAge {
			// One current filesystem path on one node can attest only one
			// content digest, regardless of the profiles that reference it.
			for _, input := range [...]struct{ path, digest string }{
				{r.Artifact.Path, r.Artifact.SHA256}, {r.Engine.Path, r.Engine.SHA256},
			} {
				key := observedPath{r.NodeID, input.path}
				if previous := digests[key]; previous != "" && previous != input.digest {
					return fmt.Errorf("%w: conflicting current content receipts for a node path", ErrInvalidIntent)
				}
				digests[key] = input.digest
			}
		}
		// Conflicting evidence for one launch configuration refuses that
		// candidate during planning; it does not invalidate the bundle.
		if _, _, err := fingerprintProfile(r); err != nil {
			return fmt.Errorf("%w: fingerprint receipt: %v", ErrInvalidIntent, err)
		}
	}
	return nil
}

func validateReceipt(r ProfileReceipt, now time.Time) error {
	p := r.Profile
	if !cleanIdentifier(r.ID) || !cleanStableID(r.NodeID) || !validDigest(r.PolicyDigest) ||
		r.CapturedAt.IsZero() || r.CapturedAt.After(now) || r.ExpiresAt.IsZero() || r.ExpiresAt.Before(r.CapturedAt) ||
		!absolutePath(r.Artifact.Path) || !absolutePath(r.Artifact.Volume) || !validDigest(r.Artifact.SHA256) ||
		r.Artifact.Bytes <= 0 || !cleanIdentifier(r.Engine.Name) || !absolutePath(r.Engine.Path) ||
		strings.TrimSpace(r.Engine.Version) == "" || !validDigest(r.Engine.SHA256) ||
		!cleanIdentifier(p.ID) || p.ContextPerSlot <= 0 || p.Slots <= 0 ||
		p.Port <= 0 || p.Port > 65535 || !uniqueStrings(r.Capabilities, cleanIdentifier) ||
		r.PeakRAMMB < 0 || r.PeakVRAMMB < 0 || r.KVCacheMB < 0 || r.RuntimeScratchMB < 0 ||
		(!r.Failed && (r.PeakRAMMB == 0 || r.KVCacheMB == 0 || r.RuntimeScratchMB == 0)) {
		return fmt.Errorf("%w: malformed profile receipt", ErrInvalidIntent)
	}
	if r.Engine.Name == "llama.cpp" && (p.GPULayers <= 0 || p.BatchSize <= 0 || p.MicroBatchSize <= 0 || p.MicroBatchSize > p.BatchSize) {
		return fmt.Errorf("%w: malformed llama.cpp profile settings", ErrInvalidIntent)
	}
	if device := r.Device; device != nil && (!validDigest(device.Fingerprint) || device.Index == nil || *device.Index < 0 ||
		device.FreeMB == nil || *device.FreeMB < 0 || device.TotalMB <= 0 || *device.FreeMB > device.TotalMB ||
		device.ObservedAt.IsZero() || device.ObservedAt.After(r.CapturedAt)) {
		return fmt.Errorf("%w: malformed accelerator measurement", ErrInvalidIntent)
	}
	if stats := r.Performance; stats != nil && (!validDigest(stats.BenchmarkProtocolSHA256) ||
		stats.TTFTMS <= 0 || stats.DecodeTokensPerSec <= 0) {
		return fmt.Errorf("%w: malformed performance receipt", ErrInvalidIntent)
	}
	return nil
}

func validAge(seconds int64) bool {
	const maxDurationSeconds = int64((1<<63 - 1) / time.Second)
	return seconds > 0 && seconds <= maxDurationSeconds
}

func cleanIdentifier(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\r\n\x00")
}

func cleanStableID(s string) bool {
	return cleanIdentifier(s) && models.NormalizeStableID(s) == s
}

func uniqueStrings(values []string, valid func(string) bool) bool {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	for i, value := range sorted {
		if !valid(value) || (i > 0 && value == sorted[i-1]) {
			return false
		}
	}
	return true
}

func validDigest(s string) bool {
	digest, found := strings.CutPrefix(s, "sha256:")
	if !found || len(digest) != 2*sha256.Size || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func absolutePath(s string) bool {
	return filepath.IsAbs(s) && filepath.Clean(s) == s && !strings.ContainsAny(s, "\r\n\x00")
}

// PolicyDigest is the digest every engine plan carries as its approved policy
// digest, so an effect owner can check the policy values it is given.
func PolicyDigest(policy EnginePolicy) (string, error) {
	return intentFingerprint(policy)
}

func intentFingerprint(value any) (string, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
