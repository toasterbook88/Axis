//go:build linux

package manageddeploy

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/persist"
)

const managedTargetMaxBytes = 64 << 10

// ManagedTargetConfig is the checked contents of one managed-target file.
// Durations are already scaled: a raw integer is not a time.Duration.
type ManagedTargetConfig struct {
	NodeName             string
	Target               Target
	JournalDirectory     string
	StartHistory         string
	LedgerPath           string
	SystemReserveMB      int64
	OperatorKey          ed25519.PublicKey
	GatewayID            string
	GatewayEndpoint      string
	OwnerKey             ed25519.PublicKey
	EnrollmentGeneration uint64
	ApprovedDigest       string
	Engine               modelplan.EnginePolicy
	MaxPlanAge           time.Duration
	PayloadGID           uint32
	GuardExecutable      string
	GuardSHA256          string
	ProbeTimeout         time.Duration
	RAMTotalMB           int64
}

type managedTargetDocument struct {
	NodeName          string                 `json:"node_name"`
	Target            Target                 `json:"target"`
	JournalDirectory  string                 `json:"journal_directory"`
	StartHistory      string                 `json:"start_history"`
	LedgerPath        string                 `json:"ledger_path"`
	SystemReserveMB   int64                  `json:"system_reserve_mb"`
	OperatorPublicKey string                 `json:"operator_public_key"`
	Gateway           managedGatewayDocument `json:"gateway"`
	Policy            managedPolicyDocument  `json:"policy"`
	PayloadGID        uint32                 `json:"payload_gid"`
	Guard             managedGuardDocument   `json:"guard"`
	ProbeTimeoutMS    int64                  `json:"probe_timeout_ms"`
}

type managedGatewayDocument struct {
	ID                   string `json:"id"`
	Endpoint             string `json:"endpoint"`
	OwnerPublicKey       string `json:"owner_public_key"`
	EnrollmentGeneration uint64 `json:"enrollment_generation"`
}

const maxPlanAgeSeconds = 86400

type managedPolicyDocument struct {
	ApprovedDigest    string                 `json:"approved_digest"`
	Engine            modelplan.EnginePolicy `json:"engine"`
	MaxPlanAgeSeconds int64                  `json:"max_plan_age_seconds"`
}

type managedGuardDocument struct {
	Executable string `json:"executable"`
	SHA256     string `json:"sha256"`
}

// LoadManagedTarget refuses a symlink, a foreign owner, a group- or
// world-writable file or parent, a file over 64 KiB, an unknown or missing
// key, and a value the service cannot admit. owner is the uid seam; the
// service passes 0. A nil ownerOf reads the real uid. ramTotalMB is the host
// total the reserve is compared with. The function does not create or modify
// the file.
func LoadManagedTarget(path string, owner uint32, ownerOf func(os.FileInfo) (uint32, bool), ramTotalMB int64) (ManagedTargetConfig, error) {
	if ownerOf == nil {
		ownerOf = managedStateOwner
	}
	info, err := os.Lstat(path)
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return ManagedTargetConfig{}, fmt.Errorf("%s: configuration is a symlink", path)
	}
	if !info.Mode().IsRegular() {
		return ManagedTargetConfig{}, fmt.Errorf("%s: configuration is not a regular file", path)
	}
	if err := matchStateOwner(path, info, owner, ownerOf); err != nil {
		return ManagedTargetConfig{}, err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return ManagedTargetConfig{}, fmt.Errorf("%s: configuration is writable by group or others", path)
	}
	if info.Size() > managedTargetMaxBytes {
		return ManagedTargetConfig{}, fmt.Errorf("%s: configuration is larger than 64 KiB", path)
	}
	parent := filepath.Dir(path)
	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", parent, err)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 || !parentInfo.IsDir() {
		return ManagedTargetConfig{}, fmt.Errorf("%s: not a real directory", parent)
	}
	if err := matchStateOwner(parent, parentInfo, owner, ownerOf); err != nil {
		return ManagedTargetConfig{}, err
	}
	if parentInfo.Mode().Perm()&0o022 != 0 {
		return ManagedTargetConfig{}, fmt.Errorf("%s: directory is writable by group or others", parent)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, managedTargetMaxBytes+1))
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if int64(len(data)) > managedTargetMaxBytes {
		return ManagedTargetConfig{}, fmt.Errorf("%s: configuration is larger than 64 KiB", path)
	}
	var present map[string]json.RawMessage
	if err := persist.DecodeStrictJSON(data, &present); err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	for _, key := range []string{
		"node_name", "target", "journal_directory", "start_history", "ledger_path",
		"system_reserve_mb", "operator_public_key", "gateway", "policy", "payload_gid",
		"guard", "probe_timeout_ms",
	} {
		if _, ok := present[key]; !ok {
			return ManagedTargetConfig{}, fmt.Errorf("%s: missing %s", path, key)
		}
	}
	var doc managedTargetDocument
	if err := persist.DecodeStrictJSON(data, &doc); err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return checkedManagedTarget(path, doc, ramTotalMB)
}

func checkedManagedTarget(path string, doc managedTargetDocument, ramTotalMB int64) (ManagedTargetConfig, error) {
	if !validID(doc.NodeName) {
		return ManagedTargetConfig{}, fmt.Errorf("%s: node_name is invalid", path)
	}
	if !validTarget(doc.Target) || doc.Target.Supervisor != "systemd-system" {
		return ManagedTargetConfig{}, fmt.Errorf("%s: target is not an approved systemd-system target", path)
	}
	for _, item := range []struct {
		name, value string
	}{
		{"journal_directory", doc.JournalDirectory},
		{"start_history", doc.StartHistory},
		{"ledger_path", doc.LedgerPath},
		{"guard.executable", doc.Guard.Executable},
	} {
		if !cleanAbsolute(item.value) {
			return ManagedTargetConfig{}, fmt.Errorf("%s: %s is not a clean absolute path", path, item.name)
		}
	}
	operator, err := decodeManagedKey(doc.OperatorPublicKey)
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: operator_public_key %w", path, err)
	}
	ownerKey, err := decodeManagedKey(doc.Gateway.OwnerPublicKey)
	if err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: gateway.owner_public_key %w", path, err)
	}
	if _, err := NewGatewayOwnerClient(doc.Gateway.Endpoint, doc.Gateway.ID, ownerKey, &http.Client{Timeout: 10 * time.Second}); err != nil {
		return ManagedTargetConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if doc.Gateway.EnrollmentGeneration == 0 || doc.Gateway.EnrollmentGeneration > uint64(math.MaxInt64) {
		return ManagedTargetConfig{}, fmt.Errorf("%s: enrollment_generation must be in [1, 2^63-1]", path)
	}
	digest, err := modelplan.PolicyDigest(doc.Policy.Engine)
	if err != nil || digest != doc.Policy.ApprovedDigest {
		return ManagedTargetConfig{}, fmt.Errorf("%s: policy digest differs from approved_digest", path)
	}
	// One day bounds an approval's freshness well below the Duration range,
	// so a mistyped value is refused here instead of wrapping silently.
	if doc.Policy.MaxPlanAgeSeconds <= 0 || doc.Policy.MaxPlanAgeSeconds > maxPlanAgeSeconds {
		return ManagedTargetConfig{}, fmt.Errorf("%s: max_plan_age_seconds must be in [1, %d]", path, maxPlanAgeSeconds)
	}
	if doc.ProbeTimeoutMS < 1 || doc.ProbeTimeoutMS > 2000 {
		return ManagedTargetConfig{}, fmt.Errorf("%s: probe_timeout_ms must be in [1, 2000]", path)
	}
	if doc.PayloadGID != doc.Target.GID {
		return ManagedTargetConfig{}, fmt.Errorf("%s: payload_gid differs from target.gid", path)
	}
	if !validDigest(doc.Guard.SHA256) {
		return ManagedTargetConfig{}, fmt.Errorf("%s: guard.sha256 is invalid", path)
	}
	if doc.SystemReserveMB <= 0 || ramTotalMB <= 0 || doc.SystemReserveMB >= ramTotalMB {
		return ManagedTargetConfig{}, fmt.Errorf("%s: system_reserve_mb must be in [1, %d)", path, ramTotalMB)
	}
	return ManagedTargetConfig{
		NodeName: doc.NodeName, Target: doc.Target, JournalDirectory: doc.JournalDirectory,
		StartHistory: doc.StartHistory, LedgerPath: doc.LedgerPath, SystemReserveMB: doc.SystemReserveMB,
		OperatorKey: append(ed25519.PublicKey(nil), operator...), GatewayID: doc.Gateway.ID,
		GatewayEndpoint: doc.Gateway.Endpoint, OwnerKey: append(ed25519.PublicKey(nil), ownerKey...),
		EnrollmentGeneration: doc.Gateway.EnrollmentGeneration, ApprovedDigest: doc.Policy.ApprovedDigest,
		Engine: doc.Policy.Engine, MaxPlanAge: time.Duration(doc.Policy.MaxPlanAgeSeconds) * time.Second,
		PayloadGID: doc.PayloadGID, GuardExecutable: doc.Guard.Executable, GuardSHA256: doc.Guard.SHA256,
		ProbeTimeout: time.Duration(doc.ProbeTimeoutMS) * time.Millisecond, RAMTotalMB: ramTotalMB,
	}, nil
}

func decodeManagedKey(encoded string) (ed25519.PublicKey, error) {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("must be a 32-byte Ed25519 key")
	}
	return ed25519.PublicKey(decoded), nil
}
