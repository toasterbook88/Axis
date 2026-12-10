package workload

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/toasterbook88/axis/internal/models"
)

// InferRequirements derives TaskRequirements from a task description string.
// It uses structured workload profiles to determine hardware and tool needs.
//
// An optional InferRequirementsOptions may be provided to inject a semantic
// Classifier. When a Classifier is present it determines the primary
// WorkloadClass; the legacy string-matcher is used only when the Classifier
// is nil or returns an error. All existing call-sites that pass no options
// continue to use the legacy path unchanged.
func InferRequirements(desc string, opts ...InferRequirementsOptions) models.TaskRequirements {
	reqs := models.TaskRequirements{
		Description: desc,
	}

	match := resolveWorkloadMatch(desc, opts)
	Apply(match, &reqs)

	// Context window inference (additive to profile)
	reqs.ContextWindowTokens = InferContextWindowTokens(desc)
	if reqs.ContextWindowTokens > 0 {
		reqs.PrefersTurboQuant = true
		if minForContext := LongContextMinRAM(reqs.ContextWindowTokens); minForContext > reqs.MinFreeRAMMB {
			reqs.MinFreeRAMMB = minForContext
		}
	}

	// Backend inference (preferences based on description keywords)
	InferBackends(desc, &reqs)

	// Explicit RAM inference (e.g. "needs 500GB RAM", "16 GB memory", "4096MB")
	if explicitRAM := parseExplicitRAM(desc); explicitRAM > reqs.MinFreeRAMMB {
		reqs.MinFreeRAMMB = explicitRAM
	}

	return reqs
}

// Apply populates TaskRequirements based on the matched workload class.
// It applies class defaults and a small set of explicit runtime/tool modifiers.
func Apply(match models.WorkloadProfileMatch, reqs *models.TaskRequirements) {
	reqs.Workload = match
	signals := analyzeDescription(reqs.Description)
	view := newDescriptionView(reqs.Description)

	if profile, ok := profileForClass(match.Class); ok {
		applyProfile(reqs, profile)
	}

	switch match.Class {
	case models.ClassAppleIntelligence:
		reqs.MinFreeRAMMB = 0
	case models.ClassLocalLLMInference, models.ClassLongContextInference:
		if floor := inferLocalLLMMinRAMMB(view); floor > reqs.MinFreeRAMMB {
			reqs.MinFreeRAMMB = floor
		}
		if signals.explicitOllama {
			addTools(reqs, "ollama")
		}
	}

	// Preserve strong explicit secondary requirements without reintroducing
	// broad substring aggregation.
	if signals.repo && match.Class != models.ClassRepoAnalysis {
		addTools(reqs, "git")
	}
	if signals.goBuild && match.Class != models.ClassGoBuild {
		addTools(reqs, "go", "git")
	}
	if signals.dockerBuild && match.Class != models.ClassDockerBuild {
		addTools(reqs, "docker")
	}
	if signals.explicitOllama && !contains(reqs.RequiredTools, "ollama") && !hasNonOllamaExplicitBackend(view) {
		addTools(reqs, "ollama")
	}
}

func contains(slice []string, s string) bool {
	for _, item := range slice {
		if strings.EqualFold(item, s) {
			return true
		}
	}
	return false
}

// InferBackends adds backend preferences based on keywords in the description.
func InferBackends(desc string, reqs *models.TaskRequirements) {
	d := newDescriptionView(desc)
	if d.hasAny("mlx", "mlx lm", "apple silicon", "mac studio", "macbook pro", "mac mini") {
		if !contains(reqs.PreferredBackends, "mlx") {
			reqs.PreferredBackends = append(reqs.PreferredBackends, "mlx")
		}
	}
	if d.hasAny("apple intelligence", "apple foundation models", "language model session") {
		if !contains(reqs.PreferredBackends, "apple-foundation-models") {
			reqs.PreferredBackends = append(reqs.PreferredBackends, "apple-foundation-models")
		}
	}
	if d.hasAny("llama cpp", "llama cli", "llama server") {
		if !contains(reqs.PreferredBackends, "llama.cpp") {
			reqs.PreferredBackends = append(reqs.PreferredBackends, "llama.cpp")
		}
	}
}

// InferContextWindowTokens derives a heuristic token count from description keywords.
func InferContextWindowTokens(desc string) int {
	d := newDescriptionView(desc)
	switch {
	case d.hasAny("million token", "million tokens", "1m context", "1m tokens"):
		return 1000000
	case d.has("512k"):
		return 512000
	case d.hasAny("256k", "200k"):
		return 256000
	case d.hasAny("128k", "long context", "book length", "needle in a haystack"):
		return 128000
	default:
		return 0
	}
}

// LongContextMinRAM returns the minimum RAM floor for a given token count.
func LongContextMinRAM(tokens int) int64 {
	switch {
	case tokens >= 1000000:
		return 12288
	case tokens >= 512000:
		return 8192
	case tokens >= 256000:
		return 6144
	case tokens >= 128000:
		return 6144 // Unified with profile floor
	default:
		return 0
	}
}

func applyProfile(reqs *models.TaskRequirements, profile Profile) {
	if profile.MinFreeRAMMB > reqs.MinFreeRAMMB {
		reqs.MinFreeRAMMB = profile.MinFreeRAMMB
	}
	if profile.PrefersTurboQuant {
		reqs.PrefersTurboQuant = true
	}
	addTools(reqs, profile.RequiredTools...)
	addBackends(reqs, profile.PreferredBackends...)
}

func addTools(reqs *models.TaskRequirements, tools ...string) {
	for _, tool := range tools {
		if !contains(reqs.RequiredTools, tool) {
			reqs.RequiredTools = append(reqs.RequiredTools, tool)
		}
	}
}

func addBackends(reqs *models.TaskRequirements, backends ...string) {
	for _, backend := range backends {
		if !contains(reqs.PreferredBackends, backend) {
			reqs.PreferredBackends = append(reqs.PreferredBackends, backend)
		}
	}
}

func inferLocalLLMMinRAMMB(d descriptionView) int64 {
	switch {
	case d.has("70b"):
		return 12288
	case d.hasAny("13b", "14b", "32b", "34b", "heavy"):
		return 8192
	case d.hasAny("7b", "8b"):
		return 4096
	case d.hasAny("inference", "llm", "ollama"):
		return 6144
	default:
		return 0
	}
}

func hasNonOllamaExplicitBackend(d descriptionView) bool {
	return d.hasAny(
		"mlx",
		"llama cpp",
		"llama server",
		"llama cli",
		"apple intelligence",
		"apple foundation models",
	)
}

// resolveWorkloadMatch selects the primary WorkloadClass for a description.
//
// When opts contains a non-nil Match it is returned immediately. This lets
// callers reuse an existing semantic classification without paying for a
// second classifier invocation.
//
// When opts contains a non-nil Classifier it delegates to that classifier and
// uses the result if no error is returned. On error it falls through to the
// legacy string-matcher so the caller is never left without a classification.
//
// The legacy path (matchFromSignals + analyzeDescription) is always used when
// no opts are provided — preserving the behaviour of all existing call-sites.
func resolveWorkloadMatch(desc string, opts []InferRequirementsOptions) models.WorkloadProfileMatch {
	if len(opts) > 0 && opts[0].Match != nil {
		return *opts[0].Match
	}
	if len(opts) > 0 && opts[0].Classifier != nil {
		match, err := opts[0].Classifier.ClassifyWorkload(
			context.Background(), desc, opts[0].ExtraContext,
		)
		if err == nil {
			return match
		}
		// Classifier failed — fall through to legacy.
	}
	return matchFromSignals(analyzeDescription(desc))
}

// explicitRAMRegex matches both keyword-led forms ("needs 500GB RAM",
// "minimum of 16 GB") and bare unit-attached forms ("16 GB memory", "4096MB")
// promised by InferRequirements' doc comment. The keyword is optional and may
// be followed by "of"; the size unit is always required immediately after the
// number so plain numbers ("run 16 parallel jobs", "item 32 of 64") never
// match. A number followed by a size unit that is not memory ("the 16 gb file
// downloaded") can still match — unit-attached matching is the deliberate
// trade-off to keep the documented bare forms parsing.
//
// RE2 has no lookbehind, so the number is anchored by alternatives instead:
// keyword-led, start of string, or a preceding character that is not a word
// character, comma, or period. The last rule keeps a number from matching as
// the suffix of a larger numeric token — "needs 1,024MB RAM" and
// "needs .5GB RAM" do not match (they yield 0), never a partial value like
// 24MB or 5120MB.
var explicitRAMRegex = regexp.MustCompile(`(?i)(?:\b(?:needs|needing|requiring|requires|min|minimum)\s*(?:of\s*)?|^|[^\w.,])(\d+(?:\.\d+)?)\s*(tb|tib|gb|gib|mb|mib)(?:\s*(?:of\s*)?(?:free\s*)?(?:ram|memory))?\b`)

// parseExplicitRAM extracts requested RAM values in MB from natural language descriptions.
func parseExplicitRAM(desc string) int64 {
	matches := explicitRAMRegex.FindAllStringSubmatch(desc, -1)
	var maxRAM int64
	for _, m := range matches {
		if len(m) < 3 || m[1] == "" {
			continue
		}
		numStr, unit := m[1], m[2]
		val, err := strconv.ParseFloat(numStr, 64)
		if err != nil || val <= 0 {
			continue
		}
		var mb int64
		switch strings.ToLower(unit) {
		case "tb", "tib":
			mb = int64(val * 1024 * 1024)
		case "gb", "gib":
			mb = int64(val * 1024)
		case "mb", "mib":
			mb = int64(val)
		}
		if mb > maxRAM {
			maxRAM = mb
		}
	}
	return maxRAM
}
