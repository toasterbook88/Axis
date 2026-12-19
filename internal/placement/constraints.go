package placement

import (
	"strings"

	"github.com/toasterbook88/axis/internal/models"
)

// ApplyExplicitConstraints sets the operator objective and trims OS and Arch.
// A whitespace-only constraint becomes empty and does not filter.
func ApplyExplicitConstraints(reqs models.TaskRequirements, objective models.PlacementObjective, osName, archName string) models.TaskRequirements {
	reqs.Objective = objective
	reqs.OS = strings.TrimSpace(osName)
	reqs.Arch = strings.TrimSpace(archName)
	return reqs
}

// OverrideTrimmed returns the trimmed task value when it is non-empty.
// A missing or whitespace-only task value keeps the trimmed request value.
func OverrideTrimmed(request, task string) string {
	if v := strings.TrimSpace(task); v != "" {
		return v
	}
	return strings.TrimSpace(request)
}
