package main

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/modelinventory"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/secrets"
)

// collectModelChoices lists the models the agent can switch to: the
// snapshot's model catalog, enabled cloud providers, and ai.yaml roles.
//
// Catalog entries come from each node's own report, so the list is the same
// whichever node builds it. Remote entries are not probed here; probing from
// the caller's vantage is what made the list disagree across nodes. Only
// local llama.cpp/MLX residents get a localhost check, so a stale port on
// this machine is not offered as selectable.
func collectModelChoices(rt *runtimectx.Context) []ModelChoice {
	return collectRequestedChoices(rt, "")
}

func collectRequestedChoices(rt *runtimectx.Context, ref string) []ModelChoice {
	if rt == nil {
		rt = &runtimectx.Context{}
	}
	cfg, err := loadPickerPolicy()
	if err != nil {
		return []ModelChoice{{ID: policyErrorID, Model: "Invalid routing policy", Disabled: true, DisabledReason: err.Error()}}
	}
	// A durable ID may outlive its policy. Reject it before catalog probes.
	if strings.HasPrefix(ref, "managed:") {
		found := false
		if cfg != nil {
			for _, b := range cfg.Bindings {
				if ref == "managed:"+b.ID {
					found = true
					break
				}
			}
		}
		if !found {
			return nil
		}
	}
	choices := pickerCatalog(rt.Snapshot, rt.Config, cfg, time.Now())
	choices = append(choices, cloudProviderChoices(rt.Config)...)
	choices = append(choices, roleChoices(cfg, rt.Config, choices)...)
	localizeChoiceNodes(choices, rt.Snapshot)

	sort.Slice(choices, func(i, j int) bool {
		if choices[i].ProviderKind != choices[j].ProviderKind {
			return choices[i].ProviderKind < choices[j].ProviderKind
		}
		if choices[i].ProviderName != choices[j].ProviderName {
			return choices[i].ProviderName < choices[j].ProviderName
		}
		return choices[i].Model < choices[j].Model
	})
	return choices
}

func catalogModelChoices(snap *models.ClusterSnapshot) []ModelChoice {
	return pickerCatalog(snap, nil, nil, time.Now())
}

func pickerCatalog(snap *models.ClusterSnapshot, nodeCfg *config.Config, cfg *config.AIConfig, now time.Time) []ModelChoice {
	if snap == nil {
		snap = &models.ClusterSnapshot{}
	}
	nodes := make(map[string]models.NodeFacts, len(snap.Nodes))
	for _, n := range snap.Nodes {
		nodes[n.Name] = n
	}

	var choices []ModelChoice
	if cfg != nil {
		for _, binding := range cfg.Bindings {
			choices = append(choices, managedChoice(cfg, nodeCfg, binding))
		}
	}
	managedCount := len(choices)
	matches := make(map[string]int)
	usedIDs := map[string]bool{}
	for _, e := range modelinventory.Catalog(snap, "").Entries {
		if embeddingOnly(e.Capabilities) {
			continue
		}
		n := nodes[e.Node]
		stale := !pickerEvidenceCurrent(now, snap.Timestamp, n)
		if attachResident(choices[:managedCount], matches, e, n, stale) {
			continue
		}
		local := models.IsLocalNode(n)
		// The pre-catalog ID, so saved defaults and /model <id> still match;
		// a second entry for the same model on another port gains the port.
		id := e.Node + ":" + e.Engine + ":" + e.Model
		if usedIDs[id] {
			id = fmt.Sprintf("%s:%d", id, e.Port)
		}
		usedIDs[id] = true
		choice := ModelChoice{
			ID:              id,
			Model:           e.Model,
			Protocol:        agent.ProtocolOpenAI,
			ProviderName:    e.Engine,
			ProviderKind:    "local",
			Node:            e.Node,
			SecurityClass:   agent.BackendRemote,
			Loaded:          e.State == models.ModelCatalogLoaded,
			Listed:          e.State == models.ModelCatalogListed,
			Loading:         e.State == models.ModelCatalogLoading,
			CloudProxy:      e.Locality == models.ModelLocalityCloudProxy,
			UnknownLocality: e.Locality == models.ModelLocalityUnknown,
			Capabilities:    append([]string(nil), e.Capabilities...),
			Port:            e.Port,
			LoopbackOnly:    e.LoopbackOnly,
			ContextWindow:   e.ContextWindow,
		}
		if e.Engine == "ollama" {
			choice.Protocol = agent.ProtocolOllama
			if n.Ollama != nil && e.Port <= 0 { // a second Ollama carries its own port
				choice.Port = n.Ollama.Port
			}
		}
		if stale {
			choice.Loaded, choice.Loading, choice.Listed = false, false, false
			choice.Port, choice.ContextWindow, choice.Capabilities = 0, 0, nil
			choice.Disabled, choice.DisabledReason = true, "stale inventory observation"
			choices = append(choices, choice)
			continue
		}
		if local && e.Locality == models.ModelLocalityOnNode {
			choice.SecurityClass = agent.BackendLocal
		}
		if endpoint, err := resolveNodeEndpoint(n, choice.Port); err == nil {
			choice.Endpoint = endpoint
		} else {
			choice.Disabled, choice.DisabledReason = true, "no valid endpoint"
		}
		if e.Engine != "ollama" && (choice.Port <= 0 || choice.Port > 65535) {
			choice.Disabled, choice.DisabledReason = true, "no valid endpoint"
		}
		switch {
		case e.Engine == "apple-foundation-models" || e.Engine == "apple-pcc":
			choice.Disabled, choice.DisabledReason = true, "runs in-process; no HTTP endpoint"
		case e.State == models.ModelCatalogDown:
			choice.Disabled, choice.DisabledReason = true, "server not answering"
		case e.LoopbackOnly && !local && !tunnelCapable(nodeCfg, e.Node):
			choice.Disabled, choice.DisabledReason = true, "bound to loopback on its node"
		}
		choices = append(choices, choice)
	}
	probeLocalResidentChoices(choices, nodes)
	return choices
}

// modelChoiceDetail is the one description every model picker shows: where
// the model runs, its engine, whether it is loaded, and whether requests
// leave the cluster. The reason is appended when the choice is disabled.
func modelChoiceDetail(c ModelChoice) string {
	var parts []string
	switch {
	case c.ProviderKind == "cloud":
		parts = append(parts, "cloud provider "+c.ProviderName)
	case c.Node == "":
		parts = append(parts, "this node", c.ProviderName)
	default:
		parts = append(parts, "node "+c.Node, c.ProviderName)
	}
	if c.Managed != nil {
		m := c.Managed.Binding
		parts = append(parts, "managed "+m.ID, m.Transport)
		if m.Quantization != "" {
			parts = append(parts, m.Quantization)
		}
		if m.ReplicaID != "" {
			parts = append(parts, "replica "+m.ReplicaID)
		}
		if !c.Loaded && !c.Loading {
			parts = append(parts, "load unknown")
		}
	}
	if c.Loaded {
		parts = append(parts, "loaded")
	}
	if c.Listed {
		parts = append(parts, "listed, not verified loaded")
	}
	if c.Loading {
		parts = append(parts, "loading")
	}
	if c.CloudProxy {
		parts = append(parts, "cloud proxy, leaves the cluster")
	}
	if c.UnknownLocality {
		parts = append(parts, "may proxy off the cluster")
	}
	detail := strings.Join(parts, " · ")
	if c.Disabled && c.DisabledReason != "" {
		detail += " (" + c.DisabledReason + ")"
	}
	return detail
}

// probeStatusFn returns the HTTP status for url, or 0 when nothing answered.
// It only explains a failed probe; it never enables a choice.
var probeStatusFn = func(url string) int {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get(url)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// embeddingOnly is true only when the engine reported capabilities and none
// of them is text completion. Unknown capabilities are not excluded.
func embeddingOnly(capabilities []string) bool {
	return len(capabilities) > 0 && slices.Contains(capabilities, "embedding") && !slices.Contains(capabilities, "completion")
}

// probeLocalResidentChoices disables local llama.cpp/MLX choices whose port
// does not answer on localhost. Probes run concurrently, one per endpoint.
// A loading choice is skipped: its /health 503 already proved the server is
// alive, and /v1/models fails until the model finishes loading.
func probeLocalResidentChoices(choices []ModelChoice, nodes map[string]models.NodeFacts) {
	targets := map[string][]int{}
	for i, c := range choices {
		if c.Managed != nil || c.Disabled || c.Loading || c.Protocol != agent.ProtocolOpenAI || !models.IsLocalNode(nodes[c.Node]) {
			continue
		}
		url := c.Endpoint + "/v1/models"
		targets[url] = append(targets[url], i)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for url, idxs := range targets {
		wg.Add(1)
		go func(url string, idxs []int) {
			defer wg.Done()
			if probeEndpointFn(url) {
				return
			}
			reason := "unreachable"
			if status := probeStatusFn(url); status == http.StatusUnauthorized || status == http.StatusForbidden {
				reason = "requires an API key"
			}
			mu.Lock()
			defer mu.Unlock()
			for _, i := range idxs {
				choices[i].Disabled, choices[i].DisabledReason = true, reason
			}
		}(url, idxs)
	}
	wg.Wait()
}

// localizeChoiceNodes clears Node for choices on this machine, matching the
// ModelTarget contract (empty Node = local), so the picker never labels the
// local node "remote".
func localizeChoiceNodes(choices []ModelChoice, snap *models.ClusterSnapshot) {
	if snap == nil {
		return
	}
	local := map[string]bool{}
	for _, n := range snap.Nodes {
		if models.IsLocalNode(n) {
			local[n.Name] = true
		}
	}
	for i := range choices {
		if local[choices[i].Node] {
			choices[i].Node = ""
		}
	}
}

func cloudProviderChoices(cfg *config.Config) []ModelChoice {
	if cfg == nil {
		return nil
	}
	var choices []ModelChoice
	for pName, pCfg := range cfg.AIProviders {
		if !pCfg.Enabled || !strings.EqualFold(pCfg.Type, "cloud") {
			continue
		}
		key, keyErr := secrets.ResolveOrEmpty(pCfg.APIKeyEnv, pCfg.APIKeyFile)
		disabled := keyErr != nil || key == ""
		reason := ""
		if disabled {
			reason = "API key not found"
		}
		for _, m := range pCfg.Models {
			if m.Name == "" {
				continue
			}
			choices = append(choices, ModelChoice{
				ID:             fmt.Sprintf("cloud:%s:%s", pName, m.Name),
				Model:          m.Name,
				Protocol:       agent.ProtocolCloud,
				ProviderName:   pName,
				ProviderKind:   "cloud",
				Endpoint:       pCfg.Endpoint,
				SecurityClass:  agent.BackendRemote,
				Disabled:       disabled,
				DisabledReason: reason,
			})
		}
	}
	return choices
}
