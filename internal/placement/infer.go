package placement

import (
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/workload"
)

// InferRequirements derives TaskRequirements from a task description string.
// It delegates to the internal/workload package for structured profile matching.
//
// An optional InferRequirementsOptions may be provided to inject a semantic
// Classifier (optional semantic classifier). All existing call-sites that pass no
// options continue to use the legacy string-matcher path unchanged.
//
// The result carries the task's ObservationScope, which later constraints do
// not change.
func InferRequirements(desc string, opts ...workload.InferRequirementsOptions) models.TaskRequirements {
	reqs := workload.InferRequirements(desc, opts...)
	scope := ObservationScopeForRequirements("", reqs)
	reqs.ObservationScope = &scope
	return reqs
}
