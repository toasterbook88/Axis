package llmrouter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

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

// deploymentIdentity compares ports and literal addresses numerically. Keep the
// configured URL spelling for the actual request, including its Host header.
func deploymentIdentity(root string) string {
	u, err := url.Parse(root)
	if err != nil {
		return root
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() == "" {
			ip = ip.Unmap()
		}
		host = ip.String()
		if ip.Is6() {
			host = "[" + host + "]"
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return ""
		}
		if !(u.Scheme == "http" && n == 80 || u.Scheme == "https" && n == 443) {
			host += ":" + strconv.FormatUint(n, 10)
		}
	}
	u.Host = host
	return u.String()
}

// SameMetadataEndpoint compares configured and bound endpoints, preserving the
// origin and service path while accepting the optional final OpenAI /v1.
func SameMetadataEndpoint(a, b string) bool {
	// Preserve the HTTP Host header spelling. Two virtual hosts can serve
	// different windows even when their addresses map to the same TCP socket.
	withoutVersion := func(raw string) string {
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(raw), "/"), "/v1")
	}
	return withoutVersion(a) == withoutVersion(b) && metadataRoot(a) != "" && metadataRoot(b) != ""

}

// Read one extra byte so a valid JSON prefix of an oversized response
// cannot be mistaken for a complete measurement.
func metadataGet(ctx context.Context, endpoint, key string) ([]byte, error) {
	// Honor the caller's deadline only. A nested two-second timeout would
	// restart the budget for each /props after a hang.
	body, err := getLimitedBody(ctx, metadataClient, endpoint, key, maxProbeResponseBytes+1)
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
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	return propsContext(ctx, metadataRoot(baseURL), "")
}

// ConfiguredContext samples one configured endpoint. window is the smallest
// positive observation; incompleteRoute means a routed target could have an
// unmeasured deployment. Callers apply their fallback separately.
func ConfiguredContext(ctx context.Context, b config.AIBackendConfig, nodes *config.Config, model string) (window int, incompleteRoute bool) {
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()
	routed := b.Kind == config.AIBackendOpenAICompatible
	if !routed && b.Kind != config.AIBackendLlamaCPP {
		return 0, false
	}
	root := metadataRoot(b.BaseURL)
	if ctx.Err() != nil || root == "" {
		return 0, routed
	}
	key, err := config.ReadMetadata(ctx, func() (string, error) {
		if !hubOnThisMachine(b, nodes) {
			return "", errors.New("configured backend has no same-machine locality proof")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return metadataKey(b)
	})
	if err != nil {
		return 0, routed
	}
	if !routed {
		return propsContext(ctx, root, key), false
	}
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
	eligible := map[string]string{} // identity to a reported URL
	for _, raw := range listing.Data {
		if sharedDeadlineElapsed(ctx) {
			return 0, true
		}
		alias, dep := windowDeployment(raw)
		root := metadataRoot(dep.apiBase)
		id := deploymentIdentity(root)
		if alias == model {
			if previous, ok := eligible[id]; !ok || root < previous {
				eligible[id] = root
			}
		}
		if previous, ok := identities[id]; ok && previous != dep.model {
			identities[id] = "" // ambiguous, even if a later row repeats one ID
		} else {
			identities[id] = dep.model
		}
	}
	for _, id := range slices.Sorted(maps.Keys(eligible)) {
		if sharedDeadlineElapsed(ctx) {
			return window, true
		}
		if id == "" || identities[id] == "" {
			incompleteRoute = true
			continue
		}
		n := propsContext(ctx, eligible[id], "")
		if n == 0 {
			incompleteRoute = true
		} else if window == 0 || n < window {
			window = n
		}
		if ctx.Err() != nil {
			return window, true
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

// Match the configured environment-then-file lookup while keeping optional
// metadata sampling independent of slow mounts and blocking special files.
func metadataKey(b config.AIBackendConfig) (string, error) {
	key := strings.TrimSpace(os.Getenv(b.APIKeyEnv))
	if key != "" || b.APIKeyFile == "" {
		return key, nil
	}
	path := b.APIKeyFile
	if relative, ok := strings.CutPrefix(path, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = home + string(os.PathSeparator) + relative
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("credential source is not a regular file")
	}
	// Beyond this size the key itself exceeds the metadata response bound.
	body, err := io.ReadAll(io.LimitReader(f, maxProbeResponseBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) > maxProbeResponseBytes {
		return "", errors.New("credential file exceeds metadata size limit")
	}
	return strings.TrimSpace(string(body)), nil
}

// sharedDeadlineElapsed is true when the caller cancelled or the configured
// two-second selection budget has already run out. ctx.Err() can still be
// nil for a moment after that clock.
func sharedDeadlineElapsed(ctx context.Context) bool {
	if ctx.Err() != nil {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) <= 0
}
