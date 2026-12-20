package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

// modelWindowLimit computes the binding's budget limit. Only a fresh, complete
// runtime observation may raise the default. Catalog and partial evidence cap it.
func modelWindowLimit(ctx context.Context, target ModelChoice, rt *runtimectx.Context, callerLimit int) int {
	if callerLimit <= 0 {
		callerLimit = defaultAgentMaxTokens
	}
	var nodes *config.Config
	if rt != nil {
		nodes = rt.Config
	}
	window, partial := probeModelWindow(ctx, target, nodes)
	if partial {
		if window <= 0 || window > defaultAgentMaxTokens {
			window = defaultAgentMaxTokens
		}
	} else if window <= 0 {
		window = callerLimit
	}
	if target.ContextWindow > 0 {
		window = min(window, target.ContextWindow)
	}
	return window
}

// probeModelWindow returns observed evidence and whether the route may have
// additional deployments whose serving windows are unknown.
func probeModelWindow(ctx context.Context, target ModelChoice, nodes *config.Config) (int, bool) {
	// A managed endpoint has just been verified. Do not open another metadata
	// connection outside its approved path or raise its budget from a pooled alias.
	if target.Managed != nil {
		return 0, true
	}
	if target.Protocol != agent.ProtocolOpenAI {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	name, configured := strings.CutPrefix(target.ProviderName, "ai-backend:")
	if !configured {
		if target.ProviderName != "llama.cpp" || target.SecurityClass != agent.BackendLocal || target.Node != "" {
			return 0, false
		}
		return llmrouter.ServedContext(ctx, target.Endpoint), false
	}
	path := inferenceAIPathFn()
	load := inferenceAILoadFn
	b, err := config.ReadMetadata(ctx, func() (config.AIBackendConfig, error) {
		if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
			return config.AIBackendConfig{}, errors.New("AI config is not a regular file")
		}
		cfg, err := load(path)
		if err != nil {
			return config.AIBackendConfig{}, err
		}
		if cfg == nil {
			return config.AIBackendConfig{}, errors.New("configured backend is unavailable")
		}
		b, ok := cfg.FindBackend(name)
		if !ok || (target.ConfiguredBackendKind != "" && target.ConfiguredBackendKind != b.Kind) {
			return config.AIBackendConfig{}, errors.New("backend configuration changed")
		}
		selected := chooseAICatalogEndpoint(b, nodes)
		// Advertised URLs belong to peers. A key for the private base is never
		// sent to that address, even if its hostname resolves on this machine.
		if !llmrouter.SameMetadataEndpoint(selected, target.Endpoint) || !llmrouter.SameMetadataEndpoint(selected, b.BaseURL) {
			return config.AIBackendConfig{}, errors.New("bound endpoint is not the configured base")
		}
		return b, nil
	})
	if err != nil {
		// In the absence of a verified binding, only the kind selected originally
		// can distinguish a known direct target from a potentially incomplete hub.
		kind := target.ConfiguredBackendKind
		return 0, kind == "" || kind == config.AIBackendOpenAICompatible
	}
	return llmrouter.ConfiguredContext(ctx, b, nodes, target.Model)
}
