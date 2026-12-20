package llmrouter

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/toasterbook88/axis/internal/config"
)

// RoleRouteDecision is the advisory output of role resolution.
// It is dry-run: AXIS does not send the user prompt here.
type RoleRouteDecision struct {
	// Role is the requested role name, or empty when resolving a bare model id.
	Role string `json:"role,omitempty" yaml:"role,omitempty"`

	// Backend is the selected backend name.
	Backend string `json:"backend" yaml:"backend"`

	// Model is the model id to request from the backend.
	Model string `json:"model" yaml:"model"`

	// Endpoint is the backend base URL.
	Endpoint string `json:"endpoint" yaml:"endpoint"`

	// Kind is the backend kind (ollama, openai-compatible, ...).
	Kind string `json:"kind" yaml:"kind"`

	// Node is an optional nodes.yaml binding from the backend config.
	Node string `json:"node,omitempty" yaml:"node,omitempty"`

	// Probed is true when live health probes ran. When false,
	// Healthy and ModelPresent are unset and must not be treated as failures.
	Probed bool `json:"probed" yaml:"probed"`

	// Healthy is true when the chosen backend probe succeeded.
	// Only meaningful when Probed is true.
	Healthy bool `json:"healthy" yaml:"healthy"`

	// ModelPresent is true when the probe listed the model (when list available).
	// Only meaningful when Probed is true.
	ModelPresent bool `json:"model_present" yaml:"model_present"`

	// Confidence is [0,1] based on health + model listing.
	Confidence float64 `json:"confidence" yaml:"confidence"`

	// Reasoning lists evaluation steps in order.
	Reasoning []string `json:"reasoning" yaml:"reasoning"`

	// Fallbacks lists remaining prefer backends after the selection.
	Fallbacks []string `json:"fallbacks,omitempty" yaml:"fallbacks,omitempty"`

	// Probes holds per-backend probe snapshots used for this decision.
	Probes []BackendProbe `json:"probes,omitempty" yaml:"probes,omitempty"`

	// Upstreams holds the checks of the servers behind a hub's listed model
	// (see checkModelUpstreams). Empty when no check ran.
	Upstreams []UpstreamCheck `json:"upstreams,omitempty" yaml:"upstreams,omitempty"`
}

// ResolveRoleOptions controls route resolution.
type ResolveRoleOptions struct {
	// Role is a configured role name. Mutually exclusive with Model-only path when set.
	Role string

	// Model overrides the role's model when non-empty.
	Model string

	// SkipProbe skips network health checks (config-only preference order).
	SkipProbe bool

	// RequireModelListed rejects backends whose probe returned a non-empty model
	// list that does not include the requested model. Empty or unparsed lists are
	// still accepted (hubs may lazy-load). Has no effect when SkipProbe is true.
	RequireModelListed bool

	// HTTPClient is optional; used for probes.
	HTTPClient *http.Client

	// NodeConfig resolves backend node bindings relative to this AXIS process.
	// Nil preserves conservative hostname-only fallback behavior.
	NodeConfig *config.Config
}

// ErrModelUnlisted is returned when RequireModelListed is set and no healthy
// backend advertises the requested model in a non-empty list.
var ErrModelUnlisted = fmt.Errorf("requested model not listed on any healthy backend")

// ResolveRole picks a backend for a role using prefer order and optional probes.
// When role is empty and Model is set, every enabled backend is considered.
func ResolveRole(ctx context.Context, cfg *config.AIConfig, opts ResolveRoleOptions) (RoleRouteDecision, error) {
	if cfg == nil {
		return RoleRouteDecision{}, fmt.Errorf("AI config is nil")
	}

	roleName := strings.TrimSpace(opts.Role)
	modelOverride := strings.TrimSpace(opts.Model)

	var prefer []string
	model := modelOverride
	reasoning := []string{}

	if roleName != "" {
		role, ok := cfg.Roles[roleName]
		if !ok {
			// case-insensitive role lookup
			for k, v := range cfg.Roles {
				if strings.EqualFold(k, roleName) {
					role = v
					roleName = k
					ok = true
					break
				}
			}
		}
		if !ok {
			return RoleRouteDecision{}, fmt.Errorf("unknown role %q (configure roles in AI config)", roleName)
		}
		prefer = append([]string(nil), role.Prefer...)
		if model == "" {
			model = role.Model
		}
		reasoning = append(reasoning, fmt.Sprintf("role %q prefers %v model %q", roleName, prefer, model))
		if role.RequireArch != "" {
			reasoning = append(reasoning, fmt.Sprintf("role require_arch=%s (hint only; not enforced in this release)", role.RequireArch))
		}
	} else if model != "" {
		// Bare model: try all enabled backends in config order.
		for _, b := range cfg.Backends {
			if b.IsEnabled() {
				prefer = append(prefer, b.Name)
			}
		}
		reasoning = append(reasoning, fmt.Sprintf("no role; scanning enabled backends for model %q", model))
	} else {
		return RoleRouteDecision{}, fmt.Errorf("role or model is required")
	}

	if len(prefer) == 0 {
		return RoleRouteDecision{}, fmt.Errorf("no backends to evaluate")
	}

	var probes []BackendProbe
	attempted := false
	probeByName := map[string]BackendProbe{}
	if !opts.SkipProbe {
		for _, name := range prefer {
			b, ok := cfg.FindBackend(name)
			if !ok {
				reasoning = append(reasoning, fmt.Sprintf("skip %q: not in config", name))
				continue
			}
			p := ProbeBackendForNodes(ctx, b, opts.HTTPClient, opts.NodeConfig)
			probes = append(probes, p)
			attempted = attempted || p.ProbedURL != ""
			probeByName[strings.ToLower(name)] = p
		}
	} else {
		reasoning = append(reasoning, "skip_probe: selecting first enabled preferred backend without health checks")
	}

	var fallbacks []string
	var upstreams []UpstreamCheck
	// Why hubs that list the model were skipped, for the strict-mode error.
	upstreamDead, upstreamUnserved := false, false
	for i, name := range prefer {
		b, ok := cfg.FindBackend(name)
		if !ok {
			continue
		}
		if !b.IsEnabled() {
			reasoning = append(reasoning, fmt.Sprintf("skip %q: disabled", name))
			continue
		}

		if opts.SkipProbe {
			rest := remaining(prefer, i+1)
			return RoleRouteDecision{
				Role:       roleName,
				Backend:    b.Name,
				Model:      model,
				Endpoint:   b.BaseURL,
				Kind:       b.Kind,
				Node:       b.Node,
				Probed:     false,
				Healthy:    false,
				Confidence: 0.4,
				Reasoning:  append(reasoning, fmt.Sprintf("selected %q without probe", b.Name)),
				Fallbacks:  rest,
			}, nil
		}

		p, ok := probeByName[strings.ToLower(name)]
		if !ok {
			continue
		}
		if !p.OK {
			reasoning = append(reasoning, fmt.Sprintf("skip %q: %s (%s)", name, p.StatusLabel(), p.Message))
			continue
		}

		modelPresent := ModelListed(p.Models, model)
		var unlisted *UpstreamCheck
		if modelPresent {
			checks, checked, note := checkModelUpstreams(ctx, b, opts.HTTPClient, opts.NodeConfig, model)
			upstreams = append(upstreams, checks...)
			if note != "" {
				reasoning = append(reasoning, fmt.Sprintf("backend %q: %s", name, note))
			}
			if checked && !anyUpstreamOK(checks) {
				u, ok := firstUnlisted(checks)
				switch {
				case !ok:
					reasoning = append(reasoning, fmt.Sprintf("skip %q: model %q listed, but no upstream answers (%s: %s)",
						name, model, checks[0].APIBase, checks[0].Message))
					upstreamDead = true
					continue
				case opts.RequireModelListed:
					reasoning = append(reasoning, fmt.Sprintf("skip %q: model %q listed, but no upstream serves it (%s: %s)",
						name, model, u.APIBase, u.Message))
					upstreamUnserved = true
					continue
				default:
					// allow_unlisted: an upstream can serve a name it does not
					// list, so the hub stays selectable, as a lazy-load hub does.
					unlisted = &u
				}
			}
		}
		conf := 0.75
		if unlisted != nil {
			conf = 0.55
			reasoning = append(reasoning, fmt.Sprintf("backend %q healthy; model %q listed, but its upstream does not list %q — still selecting (allow_unlisted)",
				name, model, unlisted.Model))
		} else if modelPresent {
			conf = 0.95
			reasoning = append(reasoning, fmt.Sprintf("backend %q healthy; model %q listed", name, model))
		} else if len(p.Models) == 0 {
			conf = 0.7
			reasoning = append(reasoning, fmt.Sprintf("backend %q healthy; model list empty or unparsed — accepting", name))
		} else if opts.RequireModelListed {
			reasoning = append(reasoning, fmt.Sprintf("skip %q: model %q not listed (require_model_listed)", name, model))
			continue
		} else {
			conf = 0.55
			reasoning = append(reasoning, fmt.Sprintf("backend %q healthy; model %q not in list — still selecting (hub may lazy-load)", name, model))
		}

		// Only list remaining that were preferred after this one.
		fallbacks = append(fallbacks, remaining(prefer, i+1)...)

		return RoleRouteDecision{
			Role:         roleName,
			Backend:      b.Name,
			Model:        model,
			Endpoint:     b.BaseURL,
			Kind:         b.Kind,
			Node:         b.Node,
			Probed:       true,
			Healthy:      true,
			ModelPresent: modelPresent,
			Confidence:   conf,
			Reasoning:    reasoning,
			Fallbacks:    fallbacks,
			Probes:       probes,
			Upstreams:    upstreams,
		}, nil
	}

	// Strict mode: every healthy candidate was skipped for missing model.
	if opts.RequireModelListed && !opts.SkipProbe {
		sawHealthy := false
		for _, p := range probes {
			if p.OK && p.Enabled {
				sawHealthy = true
				break
			}
		}
		if sawHealthy {
			return RoleRouteDecision{
				Role:      roleName,
				Model:     model,
				Probed:    true,
				Reasoning: append(reasoning, fmt.Sprintf("no healthy backend lists model %q%s", model, upstreamSuffix(upstreamDead, upstreamUnserved))),
				Probes:    probes,
				Upstreams: upstreams,
			}, fmt.Errorf("%w: %q%s", ErrModelUnlisted, model, upstreamSuffix(upstreamDead, upstreamUnserved))
		}
	}

	// Nothing healthy: return first enabled prefer as degraded advisory.
	// Strict mode still fails — degraded advice without a listed model is not a success.
	if opts.RequireModelListed && !opts.SkipProbe {
		return RoleRouteDecision{
			Role:      roleName,
			Model:     model,
			Probed:    attempted,
			Reasoning: append(reasoning, "no healthy backend available under require_model_listed"),
			Probes:    probes,
			Upstreams: upstreams,
		}, fmt.Errorf("%w: %q (no healthy backend)", ErrModelUnlisted, model)
	}

	for _, name := range prefer {
		b, ok := cfg.FindBackend(name)
		if !ok || !b.IsEnabled() {
			continue
		}
		reasoning = append(reasoning, fmt.Sprintf("degraded: no healthy backend; advising first enabled prefer %q", b.Name))
		return RoleRouteDecision{
			Role:       roleName,
			Backend:    b.Name,
			Model:      model,
			Endpoint:   b.BaseURL,
			Kind:       b.Kind,
			Node:       b.Node,
			Probed:     attempted,
			Healthy:    false,
			Confidence: 0.2,
			Reasoning:  reasoning,
			Fallbacks:  remainingNames(prefer, b.Name),
			Probes:     probes,
			Upstreams:  upstreams,
		}, nil
	}

	return RoleRouteDecision{}, fmt.Errorf("no usable backend for role %q model %q", roleName, model)
}

func remaining(prefer []string, from int) []string {
	if from >= len(prefer) {
		return nil
	}
	return append([]string(nil), prefer[from:]...)
}

func remainingNames(prefer []string, selected string) []string {
	var out []string
	for _, p := range prefer {
		if !strings.EqualFold(p, selected) {
			out = append(out, p)
		}
	}
	return out
}

// upstreamSuffix explains a strict-mode failure caused by hubs whose upstreams
// did not answer (dead) or answered without the model (unserved).
func upstreamSuffix(dead, unserved bool) string {
	switch {
	case dead && unserved:
		return " (listed, but no upstream answers or serves it)"
	case dead:
		return " (listed, but no upstream answers)"
	case unserved:
		return " (listed, but no upstream serves it)"
	}
	return ""
}
