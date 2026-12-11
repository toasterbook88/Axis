package manageddeploy

import (
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/toasterbook88/axis/internal/persist"
)

// ReadManifestPreview reads explicitly supplied inputs for operator review.
// These inputs do not establish the target helper's local trust configuration.
func ReadManifestPreview(planPath, targetPath string) (ManifestPreview, error) {
	plan, err := readPreviewInput(planPath, maxPlanBytes)
	if err != nil {
		return ManifestPreview{}, fmt.Errorf("read engine plan: %w", err)
	}
	data, err := readPreviewInput(targetPath, maxApproval)
	if err != nil {
		return ManifestPreview{}, fmt.Errorf("read manifest target: %w", err)
	}
	var target Target
	if err := persist.DecodeStrictJSON(data, &target); err != nil {
		return ManifestPreview{}, fmt.Errorf("decode manifest target: %w", err)
	}
	return PreviewManifest(plan, target)
}

func readPreviewInput(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("input must be a bounded regular file")
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("input exceeds size limit")
	}
	return data, nil
}
