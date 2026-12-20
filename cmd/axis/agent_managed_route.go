package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
	"github.com/toasterbook88/axis/internal/modelinventory"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/secrets"
)

var errRoutePolicy = errors.New("routing policy does not permit this selection")

const policyErrorID = "policy:invalid"

func loadPickerPolicy() (*config.AIConfig, error) {
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil {
		return nil, fmt.Errorf("cannot load routing policy: %w", err)
	}
	if cfg != nil && (len(cfg.Bindings) > 0 || cfg.PolicyRevision != "") {
		if err := cfg.Validate(); err != nil {
			return nil, err
		}
	}
	return cfg, nil
}

func pickerEvidenceCurrent(now, snapshot time.Time, n models.NodeFacts) bool {
	return models.EvidenceCurrent(snapshot, now, models.CoreMaxAge) &&
		n.Status == models.StatusComplete && n.CoreIssue(now) == "" && n.RuntimeEvidence.Current(now)
}

func tunnelCapable(nodes *config.Config, name string) bool {
	n, ok := nodes.FindNode(name)
	if !ok || n.SSHPort < 0 || n.SSHPort > 65535 {
		return false
	}
	spec := n.SSHDialSpec()
	return strings.TrimSpace(spec.Host) != "" && strings.TrimSpace(spec.User) != ""
}

// Remote loopback is usable only via a staged, approved forward. Independent
// catalog lookups must never send a peer's credentials to this machine.
func remoteLoopback(cfg *config.AIConfig, b config.AIBackendConfig, nodes *config.Config) bool {
	for _, m := range cfg.Bindings {
		if m.Transport == config.TransportLoopback && strings.EqualFold(m.Backend, b.Name) {
			return !aiBackendIsLocal(b, nodes)
		}
	}
	return false
}

func managedChoice(cfg *config.AIConfig, nodes *config.Config, m config.ModelBinding) ModelChoice {
	b, _ := cfg.FindBackend(m.Backend) // binding validation checked the reference
	endpoint := chooseAICatalogEndpoint(b, nodes)
	r := &agent.ManagedRoute{Binding: m, Revision: cfg.PolicyRevision, ApprovedURL: endpoint, ServingNode: b.Node, BackendKind: b.Kind, KeyEnv: b.APIKeyEnv, KeyFile: b.APIKeyFile}
	c := ModelChoice{ID: "managed:" + m.ID, Model: m.WireModel, Protocol: agent.ProtocolOpenAI,
		ProviderName: "ai-backend:" + b.Name, ConfiguredBackendKind: b.Kind, ProviderKind: "local",
		Node: m.Node, SecurityClass: agent.BackendRemote, Managed: r, Endpoint: endpoint}
	if m.Transport == config.TransportLoopback && !aiBackendIsLocal(b, nodes) {
		u, _ := url.Parse(endpoint)
		r.TunnelPort, _ = strconv.Atoi(u.Port())
		c.LoopbackOnly = true
		// Never send a peer's traffic to this machine before opening its tunnel.
		c.Endpoint = ""
		if !tunnelCapable(nodes, b.Node) {
			c.Disabled, c.DisabledReason = true, "no SSH configuration for serving node "+b.Node
		}
	}
	return c
}

// The public catalog combines Ollama installations and residents by model.
// Check process ports too, before accepting any one merged row.
func conflictingResident(n models.NodeFacts, e models.ModelCatalogEntry) bool {
	for _, r := range n.ResidentModels {
		if strings.EqualFold(strings.TrimSpace(r.Runtime), e.Engine) && r.Name == e.Model && r.Port != e.Port && r.Port > 0 && e.Port > 0 {
			return true
		}
	}
	return false
}

// Rejoin without probing unrelated choices. The operator can leave a picker
// open while a snapshot expires or another replica appears.
func refreshManagedEvidence(c *ModelChoice, rt *runtimectx.Context) {
	c.Loaded, c.Loading, c.Port, c.ContextWindow, c.Capabilities = false, false, 0, 0, nil
	if rt == nil || rt.Snapshot == nil {
		return
	}
	now := time.Now()
	rows := []ModelChoice{*c}
	matches := map[string]int{}
	for _, n := range rt.Snapshot.Nodes {
		if !strings.EqualFold(n.Name, c.Managed.Binding.Node) || !pickerEvidenceCurrent(now, rt.Snapshot.Timestamp, n) {
			continue
		}
		for _, e := range modelinventory.Catalog(&models.ClusterSnapshot{Nodes: []models.NodeFacts{n}}, "").Entries {
			if !embeddingOnly(e.Capabilities) {
				attachResident(rows, matches, e, n, false)
			}
		}
	}
	*c = rows[0]
}

// Match the exact observed selector. Neither the port nor descriptive labels
// can disambiguate two instances with the same selector.
func attachResident(choices []ModelChoice, counts map[string]int, e models.ModelCatalogEntry, n models.NodeFacts, stale bool) bool {
	for i := range choices {
		c := &choices[i]
		m := c.Managed.Binding
		if !strings.EqualFold(m.Node, e.Node) || m.Engine != e.Engine || m.RuntimeModel != e.Model {
			continue
		}
		if stale {
			return true
		}
		counts[c.ID]++
		if counts[c.ID] > 1 || conflictingResident(n, e) {
			c.Disabled, c.DisabledReason = true, "ambiguous runtime selector"
			c.Loaded, c.Loading, c.Port, c.ContextWindow = false, false, 0, 0
			c.Capabilities = nil
			return true
		}
		c.Port, c.ContextWindow = e.Port, e.ContextWindow
		c.Loaded, c.Loading = e.State == models.ModelCatalogLoaded, e.State == models.ModelCatalogLoading
		c.Capabilities = slices.Clone(e.Capabilities)
		return true
	}
	return false
}

// A saved identity may use the old catalog ID. A bare alias shared
// by replicas is insufficient to select a replica.
func managedRef(choices []ModelChoice, ref string) (ModelChoice, bool, error) {
	var found ModelChoice
	for _, c := range choices {
		if c.ID == policyErrorID {
			return ModelChoice{}, true, fmt.Errorf("%s", c.DisabledReason)
		}
		if c.Managed == nil {
			continue
		}
		m := c.Managed.Binding
		if ref == c.ID {
			found = c
			break
		}
		if strings.HasPrefix(ref, "managed:") {
			continue
		}
		legacy := m.Node + ":" + m.Engine + ":" + m.RuntimeModel
		suffix, hasPort := strings.CutPrefix(ref, legacy+":")
		port, err := strconv.ParseUint(suffix, 10, 16)
		if ref != legacy && !(hasPort && err == nil && port > 0) &&
			!slices.Contains(c.ManagedAliases, ref) && ref != "ai-model:"+m.Backend+":"+m.WireModel &&
			!strings.EqualFold(ref, m.ID) && !strings.EqualFold(ref, m.WireModel) && !strings.EqualFold(ref, m.RuntimeModel) {
			continue
		}
		if found.Managed != nil {
			return ModelChoice{}, true, fmt.Errorf("managed model %q is ambiguous; select a binding ID", ref)
		}
		found = c
	}
	if found.Disabled {
		return ModelChoice{}, true, fmt.Errorf("managed model %q unavailable: %s", ref, found.DisabledReason)
	}
	if found.Managed == nil && strings.HasPrefix(ref, "managed:") {
		return ModelChoice{}, true, fmt.Errorf("managed binding %q unavailable", ref)
	}
	return found, found.Managed != nil, nil
}

func checkManagedPolicy(ctx context.Context, rt *runtimectx.Context, c ModelChoice) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.Managed == nil && c.ProviderKind != "local" {
		return nil
	}
	cfg, err := loadPickerPolicy()
	if err != nil {
		return fmt.Errorf("%w: %w", errRoutePolicy, err)
	}
	var nodes *config.Config
	if rt != nil {
		nodes = rt.Config
	}
	if c.Managed == nil {
		// The picker may have been open when a policy was installed. A
		// previous catalog row must not bypass a newly protected selector.
		if cfg != nil {
			for _, m := range cfg.Bindings {
				resident := c.ProviderName == m.Engine && c.Model == m.RuntimeModel &&
					(strings.EqualFold(c.Node, m.Node) || c.Node == "" && strings.EqualFold(strings.SplitN(c.ID, ":", 2)[0], m.Node))
				backend := strings.EqualFold(c.ProviderName, "ai-backend:"+m.Backend)
				b, _ := cfg.FindBackend(m.Backend)
				if resident || backend && (c.Model == m.WireModel || remoteLoopback(cfg, b, nodes)) {
					return fmt.Errorf("%w: reselect managed binding %q", errRoutePolicy, m.ID)
				}
			}
		}
		return ctx.Err()
	}
	if cfg != nil && cfg.PolicyRevision == c.Managed.Revision {
		for _, m := range cfg.Bindings {
			if m != c.Managed.Binding {
				continue
			}
			current := managedChoice(cfg, nodes, m)
			refreshManagedEvidence(&current, rt)
			if !current.Disabled && *current.Managed == *c.Managed && current.ID == c.ID && current.Model == c.Model && current.ProviderName == c.ProviderName && current.Protocol == c.Protocol {
				return ctx.Err()
			}
		}
	}
	return fmt.Errorf("managed routing policy changed for %q; reselect the model", c.ID)
}

func managedKey(r *agent.ManagedRoute) (string, error) {
	key, err := secrets.ResolveOrEmpty(r.KeyEnv, r.KeyFile)
	if err != nil || key == "" && (r.KeyEnv != "" || r.KeyFile != "") {
		return "", fmt.Errorf("credential unavailable for managed backend %q", r.Binding.Backend)
	}
	return key, nil
}

// A successful HTTP status is insufficient. Require an exact ID from the
// approved endpoint. Never follow redirects or probe a raw candidate.
func resolveManagedRoute(ctx context.Context, rt *runtimectx.Context, c ModelChoice) (ModelChoice, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, startupReadyTimeout)
	defer cancel()
	if err := checkManagedPolicy(ctx, rt, c); err != nil {
		return c, nil, err
	}
	r := c.Managed
	c.Endpoint = r.ApprovedURL
	var closeTunnel func()
	if r.TunnelPort != 0 {
		node, ok := rt.Config.FindNode(r.ServingNode)
		if !ok {
			return c, nil, fmt.Errorf("missing SSH serving node")
		}
		port, stop, err := openModelTunnelFn(ctx, node, r.TunnelPort)
		if err != nil || port <= 0 || port > 65535 || stop == nil {
			if stop != nil {
				stop()
			}
			if err == nil {
				err = errors.New("invalid staged tunnel")
			}
			return c, nil, fmt.Errorf("managed SSH forward: %w", err)
		}
		closeTunnel = stop
		u, _ := url.Parse(r.ApprovedURL)
		u.Host = fmt.Sprintf("127.0.0.1:%d", port)
		c.Endpoint = u.String()
	}
	if err := verifyManagedModel(ctx, c); err != nil {
		if closeTunnel != nil {
			closeTunnel()
		}
		return c, nil, err
	}
	refreshManagedEvidence(&c, rt)
	if c.Disabled {
		if closeTunnel != nil {
			closeTunnel()
		}
		return c, nil, fmt.Errorf("%w: %s", errRoutePolicy, c.DisabledReason)
	}
	return c, closeTunnel, nil
}

func verifyManagedModel(ctx context.Context, c ModelChoice) error {
	r := c.Managed
	b := config.AIBackendConfig{Name: r.Binding.Backend, Kind: r.BackendKind, BaseURL: c.Endpoint, APIKeyEnv: r.KeyEnv, APIKeyFile: r.KeyFile}
	if _, err := managedKey(r); err != nil {
		return err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p := llmrouter.ProbeBackend(ctx, b, client)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !p.OK {
		return fmt.Errorf("managed backend %q: %s", b.Name, p.Message)
	}
	if !slices.Contains(p.Models, r.Binding.WireModel) {
		return fmt.Errorf("managed backend %q did not list exact model %q", b.Name, r.Binding.WireModel)
	}
	return nil
}
