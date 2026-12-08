package main

import (
	"context"
	"strings"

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
	if target.Protocol != agent.ProtocolOpenAI || target.SecurityClass != agent.BackendLocal {
		return 0, false
	}
	name, configured := strings.CutPrefix(target.ProviderName, "ai-backend:")
	if !configured {
		return llmrouter.ServedContext(ctx, target.Endpoint), false
	}
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil || cfg == nil {
		return 0, true
	}
	b, ok := cfg.FindBackend(name)
	// A removed or rebound configuration cannot certify the existing connection.
	if !ok || target.Endpoint == "" || strings.TrimRight(target.Endpoint, "/") != strings.TrimRight(b.BaseURL, "/") {
		return 0, true
	}
	return llmrouter.ConfiguredContext(ctx, b, nodes, target.Model)
}
