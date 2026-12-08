package llmrouter

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/toasterbook88/axis/internal/config"
)

// Authentication and window evidence both belong to the endpoint examined.
var metadataClient = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

// metadataRoot keeps the configured service prefix, removing only a final /v1.
// Reject userinfo and non-path suffixes rather than reusing them in a probe.
func metadataRoot(baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return ""
	}
	host := u.Host
	if !strings.Contains(host, "%") { // IPv6 zone names can be case sensitive.
		host = strings.ToLower(host)
	}
	if u.Scheme == "http" {
		host = strings.TrimSuffix(host, ":80")
	} else {
		host = strings.TrimSuffix(host, ":443")
	}
	path := strings.TrimSuffix(strings.TrimRight(u.EscapedPath(), "/"), "/v1")
	u.Host, u.Path, u.RawPath = host, "", ""
	return u.String() + path
}

// Read one extra byte so a valid JSON prefix of an oversized response
// cannot be mistaken for a complete measurement.
func metadataGet(ctx context.Context, endpoint, key string) ([]byte, error) {
	body, err := limitedUpstreamGet(ctx, metadataClient, endpoint, key, maxProbeResponseBytes+1)
	if len(body) > maxProbeResponseBytes {
		return nil, errors.New("metadata response exceeds size limit")
	}
	return body, err
}

func propsContext(ctx context.Context, root, key string) int {
	if root == "" {
		return 0
	}
	body, err := metadataGet(ctx, root+"/props", key)
	if err != nil {
		return 0
	}
	var payload struct {
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.DefaultGenerationSettings.NCtx <= 0 {
		return 0
	}
	return payload.DefaultGenerationSettings.NCtx
}

// ServedContext reads a direct endpoint's active llama.cpp window without
// credentials. Zero means /props did not report a positive serving window.
func ServedContext(ctx context.Context, baseURL string) int {
	return propsContext(ctx, metadataRoot(baseURL), "")
}

// ConfiguredContext samples one configured endpoint. window is the smallest
// positive observation; incompleteRoute means a routed target could have an
// unmeasured deployment. Callers apply their fallback separately.
func ConfiguredContext(ctx context.Context, b config.AIBackendConfig, nodes *config.Config, model string) (window int, incompleteRoute bool) {
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	root := metadataRoot(b.BaseURL)
	switch b.Kind {
	case config.AIBackendLlamaCPP:
		return propsContext(ctx, root, resolveBackendAPIKey(b)), false
	case config.AIBackendOpenAICompatible:
		if root == "" || !hubOnThisMachine(b, nodes) {
			return 0, true
		}
	default:
		return 0, false
	}

	key := resolveBackendAPIKey(b)
	body, err := metadataGet(ctx, root+"/model/info", key)
	if err != nil {
		var se statusError
		if errors.As(err, &se) && (se.code == http.StatusNotFound || se.code == http.StatusMethodNotAllowed) {
			return propsContext(ctx, root, key), false
		}
		return 0, true
	}

	var listing struct {
		Data []json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &listing) != nil || model == "" {
		return 0, true
	}
	// Only the exact group is eligible. Other groups can still reveal that
	// an eligible /props URL serves more than one forwarded model.
	identities := map[string]string{}
	eligible := map[string]bool{}
	for _, raw := range listing.Data {
		if ctx.Err() != nil {
			return 0, true
		}
		alias, dep := windowDeployment(raw)
		root := metadataRoot(dep.apiBase)
		if alias == model {
			eligible[root] = true
		}
		if previous, ok := identities[root]; ok && previous != dep.model {
			identities[root] = "" // ambiguous, even if a later row repeats one ID
		} else {
			identities[root] = dep.model
		}
	}
	for _, root := range slices.Sorted(maps.Keys(eligible)) {
		if ctx.Err() != nil {
			return window, true
		}
		if root == "" || identities[root] == "" {
			incompleteRoute = true
			continue
		}
		n := propsContext(ctx, root, "")
		if n == 0 {
			incompleteRoute = true
		} else if window == 0 || n < window {
			window = n
		}
	}
	return window, incompleteRoute || len(eligible) == 0
}

// A malformed row cannot certify a model, but its alias and address (when
// present) still determine which observations are incomplete or ambiguous.
func windowDeployment(raw json.RawMessage) (string, upstreamDeployment) {
	var row modelInfoEntry
	if json.Unmarshal(raw, &row) == nil {
		return row.ModelName, row.deployment()
	}
	var group struct {
		ModelName string `json:"model_name"`
	}
	var address struct {
		LiteLLMParams struct {
			APIBase string `json:"api_base"`
		} `json:"litellm_params"`
	}
	_ = json.Unmarshal(raw, &group)
	_ = json.Unmarshal(raw, &address)
	return group.ModelName, upstreamDeployment{apiBase: address.LiteLLMParams.APIBase}
}
