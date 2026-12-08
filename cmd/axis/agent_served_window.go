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
	if target.Protocol != agent.ProtocolOpenAI {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	name, configured := strings.CutPrefix(target.ProviderName, "ai-backend:")
	if !configured {
		if target.SecurityClass != agent.BackendLocal || (target.Node != "" && !llmrouter.BackendIsLocal(config.AIBackendConfig{Node: target.Node, BaseURL: target.Endpoint}, nodes)) {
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
		if cfg != nil {
			if b, ok := cfg.FindBackend(name); ok {
				return b, nil
			}
		}
		return config.AIBackendConfig{}, errors.New("configured backend is unavailable")
	})
	if err != nil {
		return 0, target.SecurityClass == agent.BackendLocal
	}
	selected := chooseAICatalogEndpoint(b, nodes)
	if target.Endpoint == "" || strings.TrimRight(target.Endpoint, "/") != strings.TrimRight(selected, "/") {
		return 0, b.Kind == config.AIBackendOpenAICompatible
	}
	if b.Node != "" && !llmrouter.BackendIsLocal(b, nodes) {
		// Deployment addresses belong to the peer. A known direct peer keeps its
		// caller limit, and a peer hub cannot certify its model group here.
		return 0, b.Kind == config.AIBackendOpenAICompatible
	}
	if target.SecurityClass != agent.BackendLocal && b.Node == "" && b.Kind != config.AIBackendOpenAICompatible {
		return 0, false
	}
	// The active endpoint has been verified. Never use or forward a credential
	// to a different advertised address.
	b.BaseURL = selected
	return llmrouter.ConfiguredContext(ctx, b, nodes, target.Model)
}
