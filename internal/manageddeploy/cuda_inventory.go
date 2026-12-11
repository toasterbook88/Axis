package manageddeploy

import (
	"context"
	"errors"
	"strings"
)

// cudaInventoryTimeout bounds one inventory read by the same limit as a
// capacity probe, so a hung nvidia-smi cannot spend a guard's request budget.
var cudaInventoryTimeout = maxProbeTimeout

// LocalCUDAUUIDs reads the local CUDA inventory for one launch through the
// same nvidia-smi probe the capacity authority uses. It refuses an inventory
// it cannot verify instead of returning a partial list.
func LocalCUDAUUIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, cudaInventoryTimeout)
	defer cancel()
	out, err := nvidiaQuery(ctx)
	if err != nil {
		return nil, errors.New("nvidia-smi failed")
	}
	var uuids []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		cells := strings.Split(line, ",")
		uuid := strings.TrimSpace(cells[0])
		if len(cells) != 3 || uuid == "" {
			return nil, errors.New("nvidia-smi inventory is malformed")
		}
		uuids = append(uuids, uuid)
	}
	if len(uuids) == 0 {
		return nil, errors.New("nvidia-smi reported no devices")
	}
	return uuids, nil
}
