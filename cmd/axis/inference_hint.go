package main

import (
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/secrets"
)

// Test seams for AI config / resolve.
var (
	inferenceAIPathFn    = config.DefaultAIConfigPath
	inferenceAILoadFn    = config.LoadAIOrEmpty
	inferenceResolveFn   = llmrouter.ResolveRole
	inferenceRoleMapFn   = llmrouter.RoleFromTaskDescription
	modelFromAIRoleFn    = modelFromAIRole
	inferenceHintTimeout = 3 * time.Second
	// Reuse agent probe seam when available; tests may override.
	inferenceProbeFn = func(url string) bool {
		return probeEndpointFn(url)
	}
	// inferenceListModelsFn reads a backend's live model list, with its API
	// key, the same way `axis ai backends` does.
	inferenceListModelsFn = func(ctx context.Context, b config.AIBackendConfig, nodeCfg *config.Config) ([]string, bool) {
		p := llmrouter.ProbeBackendForNodes(ctx, b, &http.Client{Timeout: inferenceHintTimeout}, nodeCfg)
		return p.Models, p.OK
	}
)

// appendInferenceRouteHints enriches a placement decision with advisory
// inference-route reasoning when ~/.axis/ai.yaml is present and the task
// maps to a configured role. Offline: SkipProbe true so placement stays
// cache-friendly and respects caller cancellation via ctx.
func appendInferenceRouteHints(ctx context.Context, decision *models.PlacementDecision, taskDesc string) {
	if decision == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil || cfg == nil || len(cfg.Backends) == 0 {
		return
	}

	role := inferenceRoleMapFn(taskDesc)
	if role == "" {
		return
	}
	if !roleConfigured(cfg, role) {
		// Stay silent when the mapped role is not in the operator's ai.yaml.
		return
	}

	rctx, cancel := context.WithTimeout(ctx, inferenceHintTimeout)
	defer cancel()
	// SkipProbe: placement is otherwise an offline decision; do not add live HTTP.
	dec, err := inferenceResolveFn(rctx, cfg, llmrouter.ResolveRoleOptions{
		Role:               role,
		SkipProbe:          true,
		RequireModelListed: false,
	})
	if err != nil {
		// Configured role but unusable prefer list — still quiet to avoid noise.
		return
	}
	decision.Reasoning = append(decision.Reasoning, llmrouter.FormatRouteReasoning(dec)...)
}

func roleConfigured(cfg *config.AIConfig, role string) bool {
	if cfg == nil {
		return false
	}
	if _, ok := cfg.Roles[role]; ok {
		return true
	}
	for name := range cfg.Roles {
		if strings.EqualFold(name, role) {
			return true
		}
	}
	return false
}

// modelFromAIRole returns the model id for a configured role (config-only, no probe).
// Empty when ai.yaml missing or role unknown.
func modelFromAIRole(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return ""
	}
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil || cfg == nil {
		return ""
	}
	if r, ok := cfg.Roles[role]; ok {
		return strings.TrimSpace(r.Model)
	}
	for name, r := range cfg.Roles {
		if strings.EqualFold(name, role) {
			return strings.TrimSpace(r.Model)
		}
	}
	return ""
}

// modelChoicesFromAIConfig builds agent catalog entries from ai.yaml roles.
// Resolves prefer order offline, then probes endpoints and marks unreachable
// entries Disabled. Dedupes by backend, endpoint and exact model. Resolves API keys for hubs.
func modelChoicesFromAIConfig(nodeCfg *config.Config) []ModelChoice {
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil {
		return nil
	}
	return roleChoices(cfg, nodeCfg, nil)
}

func roleChoices(cfg *config.AIConfig, nodeCfg *config.Config, choices []ModelChoice) []ModelChoice {
	if cfg == nil || len(cfg.Roles) == 0 || len(cfg.Backends) == 0 {
		return nil
	}

	names := make([]string, 0, len(cfg.Roles))
	for name := range cfg.Roles {
		names = append(names, name)
	}
	sort.Strings(names)

	ctx, cancel := context.WithTimeout(context.Background(), inferenceHintTimeout)
	defer cancel()

	// listed returns a backend's live model list, read once per backend.
	// Track health separately from list contents. Protected backends
	// use this named probe instead of an anonymous URL health check.
	type modelList struct {
		models  []string
		healthy bool
	}
	lists := map[string]modelList{}
	listed := func(backend string) modelList {
		if l, ok := lists[backend]; ok {
			return l
		}
		var l modelList
		if b, ok := cfg.FindBackend(backend); ok {
			served, ok := inferenceListModelsFn(ctx, b, nodeCfg)
			l = modelList{models: served, healthy: ok}
		}
		lists[backend] = l
		return l
	}

	seen := map[[3]string]bool{}
	var out []ModelChoice
	for _, name := range names {
		dec, err := inferenceResolveFn(ctx, cfg, llmrouter.ResolveRoleOptions{
			Role:      name,
			SkipProbe: true,
		})
		if err != nil || dec.Model == "" || dec.Endpoint == "" {
			continue
		}
		// Use the resolved preference, which may follow disabled backends.
		matched := false
		for _, m := range cfg.Bindings {
			if strings.EqualFold(m.Backend, dec.Backend) && m.WireModel == dec.Model {
				for i := range choices {
					if choices[i].Managed != nil && choices[i].Managed.Binding.ID == m.ID {
						choices[i].ManagedAliases = append(choices[i].ManagedAliases, "ai-role:"+name)
					}
				}
				matched = true
				break
			}
		}
		if matched {
			continue
		}
		if b, ok := cfg.FindBackend(dec.Backend); ok {
			if remoteLoopback(cfg, b, nodeCfg) {
				continue
			}
			if ep := chooseAICatalogEndpoint(b, nodeCfg); ep != "" {
				dec.Endpoint = ep
			}
		}
		key := [3]string{strings.ToLower(dec.Backend), dec.Endpoint, dec.Model}
		if seen[key] {
			continue
		}
		seen[key] = true

		proto := agent.ProtocolOpenAI
		if dec.Kind == config.AIBackendOllama {
			proto = agent.ProtocolOllama
		}

		sec := agent.BackendRemote
		if llmrouter.EndpointIsClusterLocal(dec.Endpoint) {
			sec = agent.BackendLocal
		}

		disabled := false
		reason := ""
		bound := backendHasBindings(cfg, dec.Backend)
		if !bound && !probeAIEndpoint(dec.Kind, dec.Endpoint) {
			disabled, reason = true, "unreachable"
		} else if list := listed(dec.Backend); bound && !list.healthy {
			disabled, reason = true, "unreachable"
		} else if list.healthy && len(list.models) > 0 && !llmrouter.ModelListed(list.models, dec.Model) {
			disabled, reason = true, "not served by "+dec.Backend
		}

		// ProviderName encodes backend for API key lookup at BuildBackend time.
		providerName := "ai-role"
		if dec.Backend != "" {
			providerName = "ai-backend:" + dec.Backend
		}

		out = append(out, ModelChoice{
			ID:                    "ai-role:" + name,
			Model:                 dec.Model,
			Protocol:              proto,
			ProviderName:          providerName,
			ConfiguredBackendKind: dec.Kind,
			ProviderKind:          "local", // non-cloud protocol (matches remote ollama catalog entries)
			Node:                  dec.Node,
			Endpoint:              dec.Endpoint,
			SecurityClass:         sec,
			Disabled:              disabled,
			DisabledReason:        reason,
		})
	}
	return out
}

// chooseAICatalogEndpoint keeps BaseURL on-box and uses AdvertiseURL only
// when this process is not the backend's node. resolveNodeEndpoint is not
// involved — snapshot/IP reachability stays unchanged.
func chooseAICatalogEndpoint(b config.AIBackendConfig, nodeCfg *config.Config) string {
	if strings.TrimSpace(b.AdvertiseURL) == "" || aiBackendIsLocal(b, nodeCfg) {
		return b.BaseURL
	}
	return b.AdvertiseURL
}

func aiBackendIsLocal(b config.AIBackendConfig, nodeCfg *config.Config) bool {
	return llmrouter.BackendIsLocal(b, nodeCfg)
}

func probeAIEndpoint(kind, baseURL string) bool {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return false
	}
	var probeURL string
	switch kind {
	case config.AIBackendOllama:
		// TrimSuffix is already a no-op when the suffix is absent.
		base = strings.TrimSuffix(base, "/v1")
		probeURL = base + "/api/tags"
	default:
		if strings.HasSuffix(base, "/v1") {
			probeURL = base + "/models"
		} else {
			probeURL = base + "/v1/models"
		}
	}
	return inferenceProbeFn(probeURL)
}

func backendHasBindings(cfg *config.AIConfig, name string) bool {
	for _, m := range cfg.Bindings {
		if strings.EqualFold(m.Backend, name) {
			return true
		}
	}
	return false
}

// apiKeyForAIBackend resolves API key material for an ai.yaml backend.
// When providerName is "ai-backend:<name>", that name is authoritative (first
// match wins even if another backend shares the same base_url). Endpoint
// matching is only a fallback when no name is given.
func apiKeyForAIBackend(providerName, endpoint string) string {
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil || cfg == nil {
		return ""
	}
	backendName := ""
	if after, ok := strings.CutPrefix(providerName, "ai-backend:"); ok {
		backendName = after
	}
	if backendName != "" {
		for _, b := range cfg.Backends {
			if strings.EqualFold(b.Name, backendName) {
				return resolveBackendKey(b)
			}
		}
		return ""
	}
	for _, b := range cfg.Backends {
		// A shared URL, particularly loopback, proves no backend identity.
		if !backendHasBindings(cfg, b.Name) && endpoint != "" && urlsRoughlyEqual(b.BaseURL, endpoint) {
			return resolveBackendKey(b)
		}
	}
	return ""
}

func resolveBackendKey(b config.AIBackendConfig) string {
	key, err := secrets.ResolveOrEmpty(b.APIKeyEnv, b.APIKeyFile)
	if err != nil {
		return ""
	}
	return key
}

// urlsRoughlyEqual reports whether two base URLs name the same server. Case
// and trailing slashes are ignored, every loopback spelling is one host, and
// a trailing /v1 is optional, so the catalog's http://localhost:8080 matches
// an ai.yaml base_url of http://127.0.0.1:8080/v1.
func urlsRoughlyEqual(a, b string) bool {
	na := serverIdentity(a)
	return na != "" && na == serverIdentity(b)
}

func serverIdentity(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return strings.ToLower(strings.TrimRight(raw, "/"))
	}
	scheme, host, port := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname()), u.Port()
	if ip, err := netip.ParseAddr(host); host == "localhost" || (err == nil && ip.IsLoopback()) {
		host = "loopback"
	}
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[scheme]
	}
	path := strings.TrimSuffix(strings.TrimRight(strings.ToLower(u.Path), "/"), "/v1")
	return scheme + "://" + host + ":" + port + path
}
