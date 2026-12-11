//go:build !linux && !darwin

package modelplan

import "errors"

func readIntentFiles(string) ([]byte, []byte, error) {
	return nil, nil, errors.New("descriptor-based engine evidence reads are unavailable on this platform")
}
