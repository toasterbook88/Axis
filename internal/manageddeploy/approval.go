// Package manageddeploy implements the target-side admission and operation
// state for AXIS-managed inference deployments.
package manageddeploy

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const (
	ApprovalSchema = "axis.engine-approval/v1"
	manifestSchema = "axis.engine-launch-manifest/v1"
	maxPlanBytes   = 16 << 20
	maxApproval    = 64 << 10
)

var ErrApproval = errors.New("invalid managed deployment approval")

// Request carries the exact operator-approved plan and detached signed decision.
type Request struct {
	Plan      []byte `json:"plan"`
	Decision  []byte `json:"decision"`
	Signature []byte `json:"signature"`
}

type Target struct {
	NodeID                    string     `json:"node_id"`
	UID                       uint32     `json:"uid"`
	GID                       uint32     `json:"gid,omitempty"`
	SupplementaryGroupsSHA256 string     `json:"supplementary_groups_sha256,omitempty"`
	Supervisor                string     `json:"supervisor"`
	Namespace                 string     `json:"namespace"`
	Bind                      netip.Addr `json:"bind"`
}

// SupplementaryGroupsDigest binds a numeric group set into the signed target.
// A set containing the root group is ineligible.
func SupplementaryGroupsDigest(groups []uint32) (string, error) {
	if slices.Contains(groups, 0) {
		return "", fmt.Errorf("%w: root cannot be a supplementary payload group", ErrApproval)
	}
	sorted := append([]uint32{}, groups...)
	slices.Sort(sorted)
	encoded, err := json.Marshal(slices.Compact(sorted))
	if err != nil {
		return "", err
	}
	return digest(encoded), nil
}

type RouteVersion struct {
	Alias string  `json:"alias"`
	State string  `json:"state"` // never-created, absent (tombstoned), or present
	Epoch *uint64 `json:"epoch"`
	Owner string  `json:"owner,omitempty"`
}

type RouteScope struct {
	GatewayID string         `json:"gateway_id"`
	Mode      string         `json:"mode"` // canary or production
	Before    []RouteVersion `json:"before"`
}

type Decision struct {
	Schema             string     `json:"schema"`
	Action             string     `json:"action"`
	DeploymentID       string     `json:"deployment_id"`
	OperationID        string     `json:"operation_id"`
	PlanID             string     `json:"plan_id"`
	PlanSHA256         string     `json:"plan_sha256"`
	ManifestSHA256     string     `json:"manifest_sha256"`
	Target             Target     `json:"target"`
	Port               int        `json:"port"`
	Routes             RouteScope `json:"routes"`
	ExpectedGeneration *uint64    `json:"expected_generation"`
	IssuedAt           time.Time  `json:"issued_at"`
	ExpiresAt          time.Time  `json:"expires_at"`
	Recovery           string     `json:"recovery"` // none or restore-prior-within-approval
}

// LaunchManifest is the versioned projection of the selected planner profile.
// Supervisors must use this projection rather than an independently supplied
// executable, device or launch profile.
type LaunchManifest struct {
	Schema       string                        `json:"schema"`
	Target       Target                        `json:"target"`
	Artifact     modelplan.IntentArtifact      `json:"artifact"`
	Engine       modelplan.IntentEngine        `json:"engine"`
	Profile      modelplan.IntentLaunchProfile `json:"profile"`
	Device       string                        `json:"device_fingerprint,omitempty"`
	TotalContext int                           `json:"total_context"`
	PeakRAMMB    int64                         `json:"peak_ram_mb"`
	PeakVRAMMB   int64                         `json:"peak_vram_mb"`
	Argv         []string                      `json:"argv"`
	Environment  string                        `json:"environment_policy"`
}

type ManifestPreview struct {
	PlanID         string         `json:"plan_id"`
	PlanSHA256     string         `json:"plan_sha256"`
	ManifestSHA256 string         `json:"manifest_sha256"`
	Manifest       LaunchManifest `json:"manifest"`
}

// SigningInput gives the external operator signer the exact bytes to sign.
func SigningInput(decision []byte) []byte {
	return append([]byte(ApprovalSchema+"\x00"), decision...)
}

func (m LaunchManifest) Digest() (string, error) {
	data, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return digest(data), nil
}

// PreviewManifest projects the exact plan into the launch manifest an operator
// can review before signing. It performs no filesystem or network IO.
func PreviewManifest(rawPlan []byte, target Target) (ManifestPreview, error) {
	plan, err := readPlan(rawPlan)
	if err != nil {
		return ManifestPreview{}, err
	}
	manifest, err := projectManifest(plan, target)
	if err != nil {
		return ManifestPreview{}, err
	}
	hash, err := manifest.Digest()
	if err != nil {
		return ManifestPreview{}, err
	}
	return ManifestPreview{PlanID: plan.ID, PlanSHA256: digest(rawPlan), ManifestSHA256: hash, Manifest: manifest}, nil
}

func readPlan(rawPlan []byte) (modelplan.EnginePlan, error) {
	var plan modelplan.EnginePlan
	if len(rawPlan) == 0 || len(rawPlan) > maxPlanBytes || persist.DecodeStrictJSON(rawPlan, &plan) != nil ||
		plan.Schema != modelplan.EnginePlanSchema || !validDigest(plan.ID) || plan.CreatedAt.IsZero() ||
		!validID(plan.PublicationID) || !validID(plan.PolicyRevision) || !validDigest(plan.ApprovedPolicyDigest) ||
		!validDigest(plan.EffectivePolicyDigest) ||
		(plan.Status != "qualified" && plan.Status != "canary-only") || plan.Selected == nil {
		return modelplan.EnginePlan{}, fmt.Errorf("%w: malformed or ineligible engine plan", ErrApproval)
	}
	return plan, nil
}

func projectManifest(plan modelplan.EnginePlan, target Target) (LaunchManifest, error) {
	s := plan.Selected
	p := s.Profile
	if !validTarget(target) || s.NodeID != target.NodeID || !validID(s.Node) || p.Supervisor != target.Supervisor ||
		s.Engine.Name != models.EngineLlamaCpp || !cleanAbsolute(s.Engine.Path) || s.Engine.Version == "" || !validDigest(s.Engine.SHA256) ||
		!artifactInVolume(s.Artifact) || !validDigest(s.Artifact.SHA256) || s.Artifact.Bytes <= 0 ||
		!validDigest(s.ReceiptDigest) || s.ReceiptID == "" || p.ID == "" || p.Port < 1 || p.Port > 65535 ||
		p.ContextPerSlot < 1 || p.Slots < 1 || p.ContextPerSlot > math.MaxInt32/p.Slots ||
		p.GPULayers < 1 || p.GPULayers > math.MaxInt32 || p.MicroBatchSize < 1 ||
		p.BatchSize < p.MicroBatchSize || p.BatchSize > math.MaxInt32 {
		return LaunchManifest{}, fmt.Errorf("%w: plan does not bind an eligible local launch profile", ErrApproval)
	}
	selectionKey, err := modelplan.SelectionKey(*s)
	if err != nil {
		return LaunchManifest{}, fmt.Errorf("%w: plan selection cannot be fingerprinted", ErrApproval)
	}
	var qualification modelplan.EngineQualification
	var matches int
	for _, candidate := range plan.Candidates {
		if candidate.Key == selectionKey && candidate.ReceiptID == s.ReceiptID && candidate.ReceiptDigest == s.ReceiptDigest && candidate.NodeID == target.NodeID &&
			candidate.ArtifactSHA256 == s.Artifact.SHA256 && candidate.EngineSHA256 == s.Engine.SHA256 &&
			candidate.ProfileID == p.ID && candidate.DeviceID == s.DeviceFingerprint && candidate.Status == plan.Status {
			qualification = candidate.Qualification
			matches++
		}
	}
	if matches != 1 || qualification.PeakRAMMB <= 0 || !eligibleDevice(s, qualification.PeakVRAMMB) {
		return LaunchManifest{}, fmt.Errorf("%w: missing or ambiguous qualified resource and device evidence", ErrApproval)
	}
	contextSize := p.ContextPerSlot * p.Slots
	argv := []string{s.Engine.Path, "-m", s.Artifact.Path, "--host", target.Bind.String(), "--port", strconv.Itoa(p.Port),
		"--ctx-size", strconv.Itoa(contextSize), "--parallel", strconv.Itoa(p.Slots), "--n-gpu-layers", strconv.Itoa(p.GPULayers),
		"--batch-size", strconv.Itoa(p.BatchSize), "--ubatch-size", strconv.Itoa(p.MicroBatchSize), "--fit", "off", "--no-kv-unified"}
	if p.Accelerator == models.AcceleratorCUDA {
		argv = append(argv, "--device", p.DeviceSelector, "--split-mode", p.SplitMode)
	}
	return LaunchManifest{Schema: manifestSchema, Target: target, Artifact: s.Artifact, Engine: s.Engine,
		Profile: p, Device: s.DeviceFingerprint, TotalContext: contextSize,
		PeakRAMMB: qualification.PeakRAMMB, PeakVRAMMB: qualification.PeakVRAMMB,
		Argv: argv, Environment: "axis.engine-environment/v1"}, nil
}

func eligibleDevice(s *modelplan.EngineSelection, vramMB int64) bool {
	switch p := s.Profile; p.Accelerator {
	case models.AcceleratorMetal:
		return p.Supervisor == "launchd" && s.DeviceFingerprint == "" && p.DeviceSelector == "" && p.SplitMode == "" && vramMB == 0
	case models.AcceleratorCUDA:
		return isLinuxSystemd(p.Supervisor) && validDigest(s.DeviceFingerprint) && p.DeviceSelector == "CUDA0" && p.SplitMode == "none" && vramMB > 0
	default:
		return false
	}
}

type verifiedRequest struct {
	decision             Decision
	planCreatedAt        time.Time
	approvedPolicyDigest string
	selectedNode         string
	manifest             LaunchManifest
}

func verifyRequest(req Request, key ed25519.PublicKey, target Target, gatewayID string) (verifiedRequest, error) {
	if !validSignature(req, key) {
		return verifiedRequest{}, fmt.Errorf("%w: detached signature", ErrApproval)
	}
	v, err := decodeApplyRequest(req)
	if err != nil {
		return verifiedRequest{}, err
	}
	if v.decision.Target != target || v.decision.Routes.GatewayID != gatewayID {
		return verifiedRequest{}, fmt.Errorf("%w: target or gateway scope", ErrApproval)
	}
	return v, nil
}

// decodeApplyRequest correlates the decision with the supplied plan. Admission
// separately verifies the signature and the target's configured trust roots.
func decodeApplyRequest(req Request) (verifiedRequest, error) {
	var decision Decision
	if persist.DecodeStrictJSON(req.Decision, &decision) != nil {
		return verifiedRequest{}, fmt.Errorf("%w: decision encoding", ErrApproval)
	}
	if decision.Schema != ApprovalSchema || decision.Action != "apply" || !validOperationID(decision.DeploymentID) || !validOperationID(decision.OperationID) ||
		!validRoutes(decision.Routes) ||
		decision.ExpectedGeneration == nil || *decision.ExpectedGeneration == math.MaxUint64 ||
		decision.IssuedAt.IsZero() || !decision.IssuedAt.Before(decision.ExpiresAt) ||
		(decision.Recovery != "none" && decision.Recovery != "restore-prior-within-approval") {
		return verifiedRequest{}, fmt.Errorf("%w: decision scope or validity interval", ErrApproval)
	}
	plan, err := readPlan(req.Plan)
	if err != nil {
		return verifiedRequest{}, err
	}
	if decision.PlanID != plan.ID || decision.PlanSHA256 != digest(req.Plan) || plan.CreatedAt.After(decision.IssuedAt) ||
		(plan.Status == "canary-only" && decision.Routes.Mode != "canary") {
		return verifiedRequest{}, fmt.Errorf("%w: plan identity, chronology or route scope", ErrApproval)
	}
	manifest, err := projectManifest(plan, decision.Target)
	if err != nil {
		return verifiedRequest{}, err
	}
	manifestHash, err := manifest.Digest()
	if err != nil {
		return verifiedRequest{}, err
	}
	if decision.ManifestSHA256 != manifestHash || decision.Port != manifest.Profile.Port {
		return verifiedRequest{}, fmt.Errorf("%w: launch manifest or listener does not match", ErrApproval)
	}
	return verifiedRequest{decision: decision, planCreatedAt: plan.CreatedAt, approvedPolicyDigest: plan.ApprovedPolicyDigest,
		selectedNode: plan.Selected.Node, manifest: manifest}, nil
}

func validSignature(req Request, key ed25519.PublicKey) bool {
	return len(req.Decision) > 0 && len(req.Decision) <= maxApproval && len(req.Signature) == ed25519.SignatureSize &&
		len(key) == ed25519.PublicKeySize && ed25519.Verify(key, SigningInput(req.Decision), req.Signature)
}

func validTarget(target Target) bool {
	return validID(target.NodeID) && models.NormalizeStableID(target.NodeID) == target.NodeID && target.UID > 0 &&
		validID(target.Namespace) && validSupervisorTarget(target) &&
		target.Bind.IsValid() && target.Bind.Zone() == "" && !target.Bind.Is4In6() &&
		!target.Bind.IsUnspecified() && !target.Bind.IsMulticast()
}

func validSupervisorTarget(target Target) bool {
	switch target.Supervisor {
	case models.SupervisorSystemdSystem:
		return target.GID > 0 && validDigest(target.SupplementaryGroupsSHA256)
	case "launchd", "systemd-user":
		return target.GID == 0 && target.SupplementaryGroupsSHA256 == ""
	default:
		return false
	}
}

func isLinuxSystemd(supervisor string) bool {
	return supervisor == "systemd-user" || supervisor == models.SupervisorSystemdSystem
}
func validRoutes(scope RouteScope) bool {
	if (scope.Mode != "canary" && scope.Mode != "production") || len(scope.Before) == 0 {
		return false
	}
	seen := make(map[string]bool, len(scope.Before))
	for _, route := range scope.Before {
		if !validID(route.Alias) || seen[route.Alias] || route.Epoch == nil || *route.Epoch == math.MaxUint64 {
			return false
		}
		seen[route.Alias] = true
		switch route.State {
		case "never-created":
			if *route.Epoch != 0 || route.Owner != "" {
				return false
			}
		case "absent":
			if *route.Epoch == 0 || route.Owner != "" {
				return false
			}
		case "present":
			if *route.Epoch == 0 || !validID(route.Owner) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validID(value string) bool {
	return len(value) > 0 && len(value) <= 256 && utf8.ValidString(value) && strings.TrimSpace(value) == value &&
		!strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r == 127 })
}

func validOperationID(value string) bool {
	return len(value) > 0 && len(value) <= 128 && strings.Trim(value, "abcdefghijklmnopqrstuvwxyz0123456789-_.") == "" &&
		(value[0] >= 'a' && value[0] <= 'z' || value[0] >= '0' && value[0] <= '9')
}

func artifactInVolume(artifact modelplan.IntentArtifact) bool {
	if !cleanAbsolute(artifact.Volume) || !cleanAbsolute(artifact.Path) || !strings.EqualFold(filepath.Ext(artifact.Path), ".gguf") {
		return false
	}
	relative, err := filepath.Rel(artifact.Volume, artifact.Path)
	return err == nil && relative != "." && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func cleanAbsolute(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\r\n\x00")
}

func validDigest(value string) bool {
	hexDigest, ok := strings.CutPrefix(value, "sha256:")
	return ok && len(hexDigest) == 2*sha256.Size && strings.Trim(hexDigest, "0123456789abcdef") == ""
}

func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}
