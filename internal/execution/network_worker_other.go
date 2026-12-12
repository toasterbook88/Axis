//go:build !linux

package execution

import (
	"context"
	"errors"
)

func networkTrustedExecutable(string) error { return errors.New("network guard requires Linux") }
func RunNetworkWorker(context.Context, NetworkWorkerRequest) (NetworkWorkerResult, error) {
	return NetworkWorkerResult{}, errors.New("network guard requires Linux/systemd/nftables")
}

func networkTrustedTool(string) (string, error) {
	return "", errors.New("network guard requires Linux")
}
