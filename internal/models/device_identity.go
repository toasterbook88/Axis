package models

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// NVIDIADeviceFingerprint binds a physical GPU UUID to its host identity.
// Preserve the same normalization for facts and launch enforcement.
func NVIDIADeviceFingerprint(nodeID, uuid string) string {
	nodeID = NormalizeStableID(nodeID)
	uuid = strings.ToLower(strings.TrimSpace(uuid))
	if nodeID == "" || !strings.HasPrefix(uuid, "gpu-") || len(uuid) != 40 ||
		uuid[12] != '-' || uuid[17] != '-' || uuid[22] != '-' || uuid[27] != '-' {
		return ""
	}
	if decoded, err := hex.DecodeString(strings.ReplaceAll(uuid[4:], "-", "")); err != nil || len(decoded) != 16 {
		return ""
	}
	sum := sha256.Sum256([]byte("axis.nvidia-gpu/v1\x00" + nodeID + "\x00" + uuid))
	return "sha256:" + hex.EncodeToString(sum[:])
}
