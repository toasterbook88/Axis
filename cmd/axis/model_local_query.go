package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/secrets"
	"github.com/toasterbook88/axis/internal/transport"
)

// localQueryBackend deliberately does not use the role router. A query is
// pinned to an observed instance, and only its exact configured origin can
// receive the corresponding local key.
func localQueryBackend(node, origin string) (*config.AIBackendConfig, error) {
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil || cfg == nil {
		return nil, errors.New("cannot load local model backend configuration")
	}
	var match *config.AIBackendConfig
	for i := range cfg.Backends {
		b := &cfg.Backends[i]
		if !b.IsEnabled() || b.Node == "" || b.Node != node ||
			(b.Kind != config.AIBackendOpenAICompatible && b.Kind != config.AIBackendLlamaCPP) ||
			(b.BaseURL != origin && b.BaseURL != origin+"/v1") {
			continue
		}
		if match != nil {
			return nil, errors.New("ambiguous local model backend configuration")
		}
		match = b
	}
	return match, nil
}

func localQueryIdentity(node models.NodeFacts, cfgNode *config.NodeConfig) bool {
	if !models.IsLocalHost(node.Hostname) {
		return false
	}
	localID := models.CurrentLocalStableID()
	matchesID := func(id string) bool {
		return id == "" || (localID != "" && models.NormalizeStableID(id) == localID)
	}
	if node.Identity != nil && !matchesID(node.Identity.StableID) {
		return false
	}
	return cfgNode == nil || (cfgNode.Name == node.Name && matchesID(cfgNode.StableID) &&
		(cfgNode.Hostname == "" || models.IsLocalHost(cfgNode.Hostname)))
}

func queryLocalModel(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, instance models.ModelInstance, req modellife.QueryRequest) (modellife.QueryResult, error) {
	var empty modellife.QueryResult
	origin := fmt.Sprintf("http://127.0.0.1:%d", instance.Port)
	endpoint := origin + "/v1/chat/completions"
	if instance.Engine != "llama.cpp" {
		return modellife.QueryHTTP(ctx, endpoint, req, nil)
	}
	if instance.Node != node.Name || instance.Port <= 0 || instance.Port > 65535 {
		return empty, errors.New("invalid local model target")
	}
	b, err := localQueryBackend(node.Name, origin)
	if err != nil {
		return empty, err
	}
	if b == nil || (b.APIKeyEnv == "" && b.APIKeyFile == "") {
		return modellife.QueryHTTP(ctx, endpoint, req, nil)
	}
	if !localQueryIdentity(node, cfgNode) {
		return empty, errors.New("cannot verify local model node identity")
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if _, err := transport.NewLocalExecutor().Run(ctx, shellLlamaListenerGuard(instance.Port)); err != nil {
		if ctx.Err() != nil {
			return empty, ctx.Err()
		}
		return empty, errors.New("cannot verify local llama-server listener")
	}
	key, err := secrets.Resolve(b.APIKeyEnv, b.APIKeyFile)
	if err != nil {
		return empty, errors.New("cannot resolve local model backend credential")
	}
	client := &http.Client{
		Timeout:       60 * time.Second,
		Transport:     localModelTransport{endpoint: endpoint, key: key},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	result, err := modellife.QueryHTTP(ctx, endpoint, req, client)
	// The generic parser quotes response bodies in errors. An authenticated
	// server can reflect its request, so never forward those details to receipts.
	if ctx.Err() != nil {
		return empty, ctx.Err()
	}
	if err != nil || strings.Contains(result.Content, key) || strings.Contains(result.Model, key) {
		return modellife.QueryResult{Endpoint: endpoint, DurationMS: result.DurationMS}, errors.New("authenticated local model query failed")
	}
	return result, nil
}

type localModelTransport struct{ endpoint, key string }

func (t localModelTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.String() != t.endpoint {
		return nil, errors.New("unexpected local model endpoint")
	}
	r := req.Clone(req.Context())
	r.Header.Set("Authorization", "Bearer "+t.key)
	direct := &http.Transport{DisableKeepAlives: true}
	return direct.RoundTrip(r)
}
