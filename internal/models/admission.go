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
