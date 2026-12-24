package placement

import (
	"fmt"
	"slices"
	"strings"

	"github.com/toasterbook88/axis/internal/models"
)

func appendPlatformConstraints(reasons []string, reqs models.TaskRequirements, n models.NodeFacts) []string {
	if reqs.RequireGPU && !hasComputeGPU(n) {
		reasons = append(reasons, "no cuda, metal or rocm GPU observed")
	}
	reasons = appendPlatformConstraint(reasons, "os", reqs.OS, n.OS, false)
	return appendPlatformConstraint(reasons, "arch", reqs.Arch, n.Arch, true)
}

// hasComputeGPU reports whether n has a GPU with a compute backend. Display
// adapters without one, such as integrated Intel graphics or a server's
// management VGA chip, do not count.
func hasComputeGPU(n models.NodeFacts) bool {
	return n.Resources != nil && slices.ContainsFunc(n.Resources.GPUs, func(g models.GPUInfo) bool {
		return g.HasCapability("cuda") || g.HasCapability("metal") || g.HasCapability("rocm")
	})
}

func appendPlatformConstraint(reasons []string, kind, need, have string, aliasArch bool) []string {
	need = strings.TrimSpace(need)
	if need == "" {
		return reasons
	}
	have = strings.TrimSpace(have)
	if have == "" {
		return append(reasons, fmt.Sprintf("%s unobserved: need %s", kind, need))
	}
	matched := need == have
	if aliasArch {
		matched = sameArch(need, have)
	}
	if matched {
		return reasons
	}
	return append(reasons, fmt.Sprintf("%s mismatch: need %s, have %s", kind, need, have))
}

func sameArch(need, have string) bool {
	if need == have {
		return true
	}
	return archPair(need) != "" && archPair(need) == archPair(have)
}

func archPair(s string) string {
	switch s {
	case "amd64", "x86_64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	default:
		return ""
	}
}
