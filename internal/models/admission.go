package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// FingerprintAdmission binds the complete capacity projection. JSON sorts map
// keys, so a change in map iteration cannot change the result.
func FingerprintAdmission(nodes map[string]NodeAdmissionCommitment) (string, error) {
	data, err := json.Marshal(nodes)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// VRAMFor returns the VRAM bound to the requested device plus legacy VRAM
// that has no device binding. Legacy commitments conservatively charge every
// physical device on their verified host.
func (c NodeAdmissionCommitment) VRAMFor(device string) (int64, bool) {
	unbound := c.VRAMMB
	for _, value := range c.DeviceVRAMMB {
		if value <= 0 || value > unbound {
			return 0, false
		}
		unbound -= value
	}
	if unbound < 0 {
		return 0, false
	}
	return unbound + c.DeviceVRAMMB[device], true
}
