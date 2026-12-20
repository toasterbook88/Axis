package llmrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/secrets"
)

const (
	defaultProbeTimeout   = 3 * time.Second
	maxProbeResponseBytes = 1 << 20
)

// BackendProbe is the result of probing a configured AI backend.
type BackendProbe struct {
	// Preserve the response classification even if the body is truncated.
	// Text rendering only. The JSON/YAML contract and routing use OK as before.
	httpStatus int
	canceled   bool

	Backend   string `json:"backend" yaml:"backend"`
	Kind      string `json:"kind" yaml:"kind"`
	BaseURL   string `json:"base_url" yaml:"base_url"`
	ProbedURL string `json:"probed_url,omitempty" yaml:"probed_url,omitempty"`
	OK        bool   `json:"ok" yaml:"ok"`
	// Skipped is true when this backend was not probed because the caller's
	// overall context was already done. OK is false and Message explains why;
	// callers must not treat Skipped as an observed backend failure.
	Skipped bool          `json:"skipped,omitempty" yaml:"skipped,omitempty"`
	Latency time.Duration `json:"latency" yaml:"latency"`
	Message string        `json:"message,omitempty" yaml:"message,omitempty"`
	Models  []string      `json:"models,omitempty" yaml:"models,omitempty"`
	Node    string        `json:"node,omitempty" yaml:"node,omitempty"`
	Enabled bool          `json:"enabled" yaml:"enabled"`
}

// StatusLabel describes what this probe observed without implying that an
// HTTP rejection or a skipped check means the server is unreachable.
func (p BackendProbe) StatusLabel() string {
	switch {
	case !p.Enabled:
		return "disabled"
	case p.Skipped:
		return "unprobed"
	case p.OK:
		return "ok"
	case p.httpStatus == http.StatusUnauthorized:
		return "auth-required"
	case p.httpStatus == http.StatusForbidden:
		return "forbidden"
	case p.canceled || p.httpStatus != 0 || p.ProbedURL == "":
		return "error"
	default:
		return "down"
	}
}

// ProbeBackend checks reachability and lists models when possible.
// It never panics; failures set OK=false with Message.
func ProbeBackend(ctx context.Context, b config.AIBackendConfig, client *http.Client) BackendProbe {
	return ProbeBackendForNodes(ctx, b, client, nil)
}

// ProbeBackendForNodes checks a backend using viewer-relative node locality
// from nodes.yaml when available. This keeps a backend's on-box BaseURL for
// its owning node and uses AdvertiseURL for peers.
func ProbeBackendForNodes(ctx context.Context, b config.AIBackendConfig, client *http.Client, nodes *config.Config) BackendProbe {
	out := BackendProbe{
		Backend: b.Name,
		Kind:    b.Kind,
		BaseURL: b.BaseURL,
		Node:    b.Node,
		Enabled: b.IsEnabled(),
	}
	if !b.IsEnabled() {
		out.Message = "disabled"
		return out
	}
	if client == nil {
		client = &http.Client{Timeout: defaultProbeTimeout}
	}
	if ctx == nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.Background(), defaultProbeTimeout)
		defer cancel()
	}

	if err := ctx.Err(); err != nil {
		return skippedBackendProbe(b, err)
	}
	start := time.Now()
	url, err := probeURL(b, nodes)
	if err != nil {
		out.Message = err.Error()
		out.Latency = time.Since(start)
		return out
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		out.Message = err.Error()
		out.Latency = time.Since(start)
		return out
	}
	out.ProbedURL = url
	if key := resolveBackendAPIKey(b); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := client.Do(req)
	out.Latency = time.Since(start)
	if err != nil {
		if ctx.Err() == context.Canceled {
			// Dispatch already occurred. Retain the attempted URL and latency.
			out.canceled = true
			out.Message = ctx.Err().Error()
			return out
		}
		out.Message = err.Error()
		return out
	}
	defer resp.Body.Close()
	out.httpStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		out.Message = fmt.Sprintf("HTTP %d", resp.StatusCode)
		return out
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeResponseBytes))
	if err != nil {
		out.Message = err.Error()
		return out
	}

	models, parseErr := parseModelList(b.Kind, body)
	if parseErr != nil {
		// Reachable but body unexpected — still mark OK for openai hubs that vary.
		out.OK = true
		out.Message = "reachable; model list parse incomplete: " + parseErr.Error()
		return out
	}
	out.OK = true
	out.Models = models
	out.Message = fmt.Sprintf("%d model(s)", len(models))
	return out
}

// ProbeAllBackends probes each backend sequentially (stable order as configured).
func ProbeAllBackends(ctx context.Context, cfg *config.AIConfig, client *http.Client) []BackendProbe {
	return ProbeAllBackendsForNodes(ctx, cfg, client, nil)
}

// ProbeAllBackendsForNodes probes each backend sequentially, resolving
// backend node bindings against nodes.yaml when available.
//
// Each enabled backend gets its own defaultProbeTimeout budget derived with
// context.WithoutCancel so a slow earlier backend cannot cancel later probes
// via a shared parent deadline. When the caller's context is already done
// before a backend starts, that backend is recorded as Skipped instead of
// probed, and remaining backends are skipped the same way.
func ProbeAllBackendsForNodes(ctx context.Context, cfg *config.AIConfig, client *http.Client, nodes *config.Config) []BackendProbe {
	if cfg == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out := make([]BackendProbe, 0, len(cfg.Backends))
	for _, b := range cfg.Backends {
		if err := ctx.Err(); err != nil {
			out = append(out, skippedBackendProbe(b, err))
			continue
		}
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultProbeTimeout)
		out = append(out, ProbeBackendForNodes(probeCtx, b, client, nodes))
		cancel()
	}
	return out
}

func skippedBackendProbe(b config.AIBackendConfig, err error) BackendProbe {
	msg := "probe skipped"
	if err != nil {
		msg = "probe skipped: " + err.Error()
	}
	return BackendProbe{
		Backend: b.Name,
		Kind:    b.Kind,
		BaseURL: b.BaseURL,
		Node:    b.Node,
		Enabled: b.IsEnabled(),
		Skipped: true,
		Message: msg,
	}
}

func resolveBackendAPIKey(b config.AIBackendConfig) string {
	key, err := secrets.ResolveOrEmpty(b.APIKeyEnv, b.APIKeyFile)
	if err != nil {
		return ""
	}
	return key
}

// effectiveProbeEndpoint keeps BaseURL on-box and uses AdvertiseURL only
// when this process is not the backend's node — same selection the agent
// catalog uses (chooseAICatalogEndpoint in cmd/axis).
func effectiveProbeEndpoint(b config.AIBackendConfig, nodes *config.Config) string {
	if strings.TrimSpace(b.AdvertiseURL) == "" {
		return b.BaseURL
	}
	if strings.TrimSpace(b.Node) == "" {
		return b.BaseURL
	}
	if BackendIsLocal(b, nodes) {
		return b.BaseURL
	}
	return b.AdvertiseURL
}

// BackendIsLocal reports whether a backend belongs to the machine running
// AXIS. A backend node is a nodes.yaml name, so resolve that seed before
// falling back to direct hostname matching for compatibility.
func BackendIsLocal(b config.AIBackendConfig, nodes *config.Config) bool {
	nodeName := strings.TrimSpace(b.Node)
	if nodeName == "" {
		return EndpointIsClusterLocal(b.BaseURL)
	}
	if nodes != nil {
		if node, ok := nodes.FindNode(nodeName); ok {
			return node.IsLocal()
		}
	}
	return models.IsLocalConfig(nodeName, nodeName, "")
}

// ViewLocality is viewer-relative: here (this process), peer (another
// enrolled node), cloud (public URL, no node). The backend name is not used.
func ViewLocality(b config.AIBackendConfig) string {
	return ViewLocalityForNodes(b, nil)
}

// ViewLocalityForNodes classifies a backend after resolving its optional node
// binding through nodes.yaml.
func ViewLocalityForNodes(b config.AIBackendConfig, nodes *config.Config) string {
	if strings.TrimSpace(b.Node) != "" {
		if BackendIsLocal(b, nodes) {
			return "here"
		}
		return "peer"
	}
	if EndpointIsClusterLocal(b.BaseURL) {
		return "here"
	}
	return "cloud"
}

func probeURL(b config.AIBackendConfig, nodes *config.Config) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(effectiveProbeEndpoint(b, nodes)), "/")
	if base == "" {
		return "", fmt.Errorf("empty base_url")
	}
	switch b.Kind {
	case config.AIBackendOllama:
		// Ollama native tags API (not under /v1). TrimSuffix is already a
		// no-op when the suffix is absent.
		base = strings.TrimSuffix(base, "/v1")
		return base + "/api/tags", nil
	case config.AIBackendOpenAICompatible, config.AIBackendLlamaCPP, config.AIBackendMLX:
		if strings.HasSuffix(base, "/v1") {
			return base + "/models", nil
		}
		return base + "/v1/models", nil
	default:
		return "", fmt.Errorf("unsupported kind %q", b.Kind)
	}
}

func parseModelList(kind string, body []byte) ([]string, error) {
	switch kind {
	case config.AIBackendOllama:
		var payload struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, err
		}
		out := make([]string, 0, len(payload.Models))
		for _, m := range payload.Models {
			if m.Name != "" {
				out = append(out, m.Name)
			}
		}
		return out, nil
	default:
		var payload struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			return nil, err
		}
		out := make([]string, 0, len(payload.Data))
		for _, m := range payload.Data {
			if m.ID != "" {
				out = append(out, m.ID)
			}
		}
		return out, nil
	}
}

// ModelListed reports whether model appears in probe models: an exact match, or the same name
// when one side carries no tag ("coder" matches "coder:latest" and "coder:7b"). Two different
// explicit tags never match: "coder:small" is not "coder:large".
func ModelListed(models []string, model string) bool {
	model = strings.TrimSpace(model)
	if model == "" || len(models) == 0 {
		return false
	}
	name, tag, tagged := splitModelTag(model)
	for _, m := range models {
		if m == model {
			return true
		}
		mName, mTag, mTagged := splitModelTag(m)
		if mName != name {
			continue
		}
		if !tagged || !mTagged || mTag == tag {
			return true
		}
	}
	return false
}

// splitModelTag splits "name:tag". Only the last path segment can carry a tag, so the port in
// "registry.example:5000/team/coder" is part of the name.
func splitModelTag(model string) (name, tag string, tagged bool) {
	slash := strings.LastIndex(model, "/")
	colon := strings.LastIndex(model, ":")
	if colon <= slash {
		return model, "", false
	}
	return model[:colon], model[colon+1:], true
}
