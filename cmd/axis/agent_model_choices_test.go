package main

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/llmrouter"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

// catalogChoicesRuntime has a local node (matched by hostname) and a remote
// node with an Ollama catalog: a chat model, an embedding model, and a cloud
// proxy, one of them loaded.
func catalogChoicesRuntime(t *testing.T) *runtimectx.Context {
	t.Helper()
	hn, err := os.Hostname()
	if err != nil || hn == "" {
		t.Skip("hostname unavailable")
	}
	rt := &runtimectx.Context{
		Snapshot: &models.ClusterSnapshot{
			Nodes: []models.NodeFacts{
				{
					Name: "here", Hostname: hn, Status: models.StatusComplete,
					Ollama: &models.OllamaInfo{Installed: true, Port: 11434, Catalog: []models.OllamaModelEntry{
						{Name: "local-chat:1b", Capabilities: []string{"completion"}},
					}},
				},
				{
					Name: "worker", Hostname: "worker", SSHTarget: "198.51.100.7", Status: models.StatusComplete,
					Ollama: &models.OllamaInfo{Installed: true, Port: 11434, Catalog: []models.OllamaModelEntry{
						{Name: "coder:7b", Capabilities: []string{"completion", "tools"}},
						{Name: "embed:latest", Capabilities: []string{"embedding"}},
						{Name: "big:cloud", RemoteHost: "https://cloud.example.com:443", Capabilities: []string{"completion"}},
						{Name: "mystery:1b"}, // capabilities unknown
					}},
					ResidentModels: []models.ResidentModel{{Name: "coder:7b", Runtime: "ollama", Port: 11434}},
				},
				{Name: "gone", Status: models.StatusUnreachable, Error: "ssh: unable to authenticate"},
			},
		},
		Config: &config.Config{},
	}
	markPickerCurrent(rt.Snapshot)
	return rt
}

func markPickerCurrent(s *models.ClusterSnapshot) {
	s.Timestamp = time.Now()
	for i := range s.Nodes {
		n := &s.Nodes[i]
		n.CollectedAt = s.Timestamp
		n.Resources = &models.Resources{RAMTotalMB: 1024}
		n.RecordDirectRuntime(nil)
	}
}

func stubNoAIConfigAndRecordProbes(t *testing.T) map[string]bool {
	t.Helper()
	prevProbe, prevLoad := probeEndpointFn, inferenceAILoadFn
	t.Cleanup(func() { probeEndpointFn, inferenceAILoadFn = prevProbe, prevLoad })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return &config.AIConfig{}, nil }
	probed := map[string]bool{}
	var mu sync.Mutex // local choices are probed concurrently
	probeEndpointFn = func(url string) bool { mu.Lock(); defer mu.Unlock(); probed[url] = true; return true }
	return probed
}

func choiceByModel(t *testing.T, choices []ModelChoice, model string) (ModelChoice, bool) {
	t.Helper()
	for _, c := range choices {
		if c.Model == model {
			return c, true
		}
	}
	return ModelChoice{}, false
}

// Listing must not probe remote nodes: probing from the caller's vantage is
// what made the list differ from node to node.
func TestCollectModelChoicesDoesNotProbeRemoteNodes(t *testing.T) {
	probed := stubNoAIConfigAndRecordProbes(t)
	choices := collectModelChoices(catalogChoicesRuntime(t))
	for url := range probed {
		if !strings.Contains(url, "localhost") {
			t.Fatalf("listing probed remote endpoint %s", url)
		}
	}
	coder, ok := choiceByModel(t, choices, "coder:7b")
	if !ok || coder.Disabled || coder.Node != "worker" || coder.Port != 11434 || coder.Protocol != agent.ProtocolOllama {
		t.Fatalf("coder = %+v (found %v), want enabled ollama choice on worker:11434", coder, ok)
	}
	if !coder.Loaded {
		t.Fatalf("coder.Loaded = false, want true (resident)")
	}
}

func TestCollectModelChoicesExcludesEmbeddingOnlyModels(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	choices := collectModelChoices(catalogChoicesRuntime(t))
	if _, ok := choiceByModel(t, choices, "embed:latest"); ok {
		t.Fatal("embedding-only model offered as a chat model")
	}
	// Unknown capabilities are not evidence of "embedding only".
	if _, ok := choiceByModel(t, choices, "mystery:1b"); !ok {
		t.Fatal("model with unknown capabilities was dropped")
	}
}

func TestCollectModelChoicesFlagsCloudProxyAsRemote(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	choices := collectModelChoices(catalogChoicesRuntime(t))
	big, ok := choiceByModel(t, choices, "big:cloud")
	if !ok || !big.CloudProxy || big.SecurityClass != agent.BackendRemote {
		t.Fatalf("big = %+v, want cloud-proxy with remote security class", big)
	}
}

func TestCollectModelChoicesLabelsLocalNodeAsLocal(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	choices := collectModelChoices(catalogChoicesRuntime(t))
	local, ok := choiceByModel(t, choices, "local-chat:1b")
	if !ok || local.Node != "" || local.SecurityClass != agent.BackendLocal {
		t.Fatalf("local = %+v, want Node empty (local) and local security class", local)
	}
}

func TestModelChoiceDetailSaysWhereAndWhat(t *testing.T) {
	cases := []struct {
		choice ModelChoice
		want   string
	}{
		{ModelChoice{ProviderKind: "local", ProviderName: "ollama", Node: "", Loaded: true}, "this node · ollama · loaded"},
		{ModelChoice{ProviderKind: "local", ProviderName: "mlx", Node: "mac", Listed: true}, "node mac · mlx · listed, not verified loaded"},
		{ModelChoice{ProviderKind: "local", ProviderName: "ollama", Node: "worker", CloudProxy: true}, "node worker · ollama · cloud proxy, leaves the cluster"},
		{ModelChoice{ProviderKind: "local", ProviderName: "llama.cpp", Node: "worker", Disabled: true, DisabledReason: "unreachable"}, "node worker · llama.cpp (unreachable)"},
		{ModelChoice{ProviderKind: "cloud", ProviderName: "groq"}, "cloud provider groq"},
	}
	for _, tc := range cases {
		if got := modelChoiceDetail(tc.choice); got != tc.want {
			t.Errorf("modelChoiceDetail(%+v) = %q, want %q", tc.choice, got, tc.want)
		}
	}
}

// stubAIRole serves one ai.yaml role on a reachable backend whose live model
// list is listed/listOK.
func stubAIRole(t *testing.T, roleModel string, listed []string, listOK bool) {
	t.Helper()
	prevLoad, prevResolve, prevProbe, prevList := inferenceAILoadFn, inferenceResolveFn, inferenceProbeFn, inferenceListModelsFn
	t.Cleanup(func() {
		inferenceAILoadFn, inferenceResolveFn, inferenceProbeFn, inferenceListModelsFn = prevLoad, prevResolve, prevProbe, prevList
	})
	cfg := &config.AIConfig{
		Backends: []config.AIBackendConfig{{Name: "hub", Kind: config.AIBackendOpenAICompatible, BaseURL: "http://hub.example.com/v1"}},
		Roles:    map[string]config.AIRoleConfig{"default": {Prefer: []string{"hub"}, Model: roleModel}},
	}
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return cfg, nil }
	inferenceResolveFn = func(_ context.Context, _ *config.AIConfig, _ llmrouter.ResolveRoleOptions) (llmrouter.RoleRouteDecision, error) {
		return llmrouter.RoleRouteDecision{Role: "default", Backend: "hub", Model: roleModel, Endpoint: "http://hub.example.com/v1", Kind: config.AIBackendOpenAICompatible}, nil
	}
	inferenceProbeFn = func(string) bool { return true }
	inferenceListModelsFn = func(context.Context, config.AIBackendConfig, *config.Config) ([]string, bool) { return listed, listOK }
}

// A role whose model the backend does not serve must not be selectable; the
// hub answering is not evidence that this model exists behind it.
func TestModelChoicesFromAIConfigDisablesModelNotServedByBackend(t *testing.T) {
	stubAIRole(t, "chat-role", []string{"chat-27b", "qwen3-coder"}, true)
	choices := modelChoicesFromAIConfig(nil)
	if len(choices) != 1 || !choices[0].Disabled || choices[0].DisabledReason != "not served by hub" {
		t.Fatalf("choices = %+v, want one disabled 'not served by hub'", choices)
	}
}

func TestModelChoicesFromAIConfigKeepsServedModel(t *testing.T) {
	stubAIRole(t, "qwen3-coder", []string{"chat-27b", "qwen3-coder"}, true)
	choices := modelChoicesFromAIConfig(nil)
	if len(choices) != 1 || choices[0].Disabled {
		t.Fatalf("choices = %+v, want one enabled", choices)
	}
}

// When the list cannot be read (auth, empty answer), absence is unknown, not
// proven, so the role stays selectable.
func TestModelChoicesFromAIConfigKeepsRoleWhenListUnavailable(t *testing.T) {
	stubAIRole(t, "chat-role", nil, false)
	choices := modelChoicesFromAIConfig(nil)
	if len(choices) != 1 || choices[0].Disabled {
		t.Fatalf("choices = %+v, want enabled when the list is unavailable", choices)
	}
}

// A local server that answers 401 is up but keyed; "unreachable" would be false.
func TestCollectModelChoicesSaysKeyedLocalServerNeedsKey(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	prevOK, prevStatus := probeEndpointFn, probeStatusFn
	t.Cleanup(func() { probeEndpointFn, probeStatusFn = prevOK, prevStatus })
	probeEndpointFn = func(string) bool { return false }
	probeStatusFn = func(string) int { return http.StatusUnauthorized }

	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[0].ResidentModels = []models.ResidentModel{{Name: "keyed-gguf", Runtime: "llama.cpp", Port: 8082}}
	keyed, ok := choiceByModel(t, collectModelChoices(rt), "keyed-gguf")
	if !ok || !keyed.Disabled || keyed.DisabledReason != "requires an API key" {
		t.Fatalf("keyed = %+v, want disabled 'requires an API key'", keyed)
	}
}

// The same model served on two ports of one node is two choices; their IDs
// must differ or selecting one picks the other.
func TestCollectModelChoicesGivesSameModelOnTwoPortsDistinctIDs(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[1].ResidentModels = append(rt.Snapshot.Nodes[1].ResidentModels,
		models.ResidentModel{Name: "twin.gguf", Runtime: "llama.cpp", Port: 8080},
		models.ResidentModel{Name: "twin.gguf", Runtime: "llama.cpp", Port: 8081},
	)
	seen := map[string]bool{}
	twins := 0
	for _, c := range collectModelChoices(rt) {
		if seen[c.ID] {
			t.Fatalf("duplicate choice ID %q", c.ID)
		}
		seen[c.ID] = true
		if c.Model == "twin.gguf" {
			twins++
		}
	}
	if twins != 2 {
		t.Fatalf("twins = %d, want both ports listed", twins)
	}
	// The first keeps the pre-catalog ID; only the collision gains a port.
	if !seen["worker:llama.cpp:twin.gguf"] || !seen["worker:llama.cpp:twin.gguf:8081"] {
		t.Fatalf("ids = %v, want worker:llama.cpp:twin.gguf and ...:8081", seen)
	}
}

func TestCollectModelChoicesCarriesListedNotLoadedForMLX(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[1].ResidentModels = append(rt.Snapshot.Nodes[1].ResidentModels,
		models.ResidentModel{Name: "mlx-model", Runtime: "mlx", Port: 8090})
	mlx, ok := choiceByModel(t, collectModelChoices(rt), "mlx-model")
	if !ok || mlx.Loaded || !mlx.Listed {
		t.Fatalf("mlx = %+v, want listed and not loaded", mlx)
	}
}

func TestCollectModelChoicesLoadingDownAndApple(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[1].ResidentModels = append(rt.Snapshot.Nodes[1].ResidentModels,
		models.ResidentModel{Name: "warming", Runtime: "llama.cpp", Port: 8090, State: models.ModelCatalogLoading},
		models.ResidentModel{Name: "gone", Runtime: "llama.cpp", Port: 8091, State: models.ModelCatalogDown},
	)
	rt.Snapshot.Nodes[1].AppleFM = &models.AppleFoundationModelsInfo{Available: true, Verified: true, State: models.AppleFMReady, Model: "AFM 3 Core"}
	choices := collectModelChoices(rt)

	warming, _ := choiceByModel(t, choices, "warming")
	if !warming.Loading || warming.Loaded || warming.Disabled {
		t.Fatalf("warming = %+v, want loading, selectable", warming)
	}
	if got := modelChoiceDetail(warming); !strings.Contains(got, "loading") {
		t.Fatalf("detail %q, want loading", got)
	}
	gone, _ := choiceByModel(t, choices, "gone")
	if !gone.Disabled || gone.DisabledReason != "server not answering" {
		t.Fatalf("gone = %+v", gone)
	}
	afm, ok := choiceByModel(t, choices, "AFM 3 Core")
	if !ok || !afm.Disabled || afm.DisabledReason != "runs in-process; no HTTP endpoint" {
		t.Fatalf("afm = %+v", afm)
	}
}

// IDs keep the pre-catalog format so saved defaults and /model <id> still match.
func TestCollectModelChoicesKeepsChoiceIDFormat(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	choices := collectModelChoices(catalogChoicesRuntime(t))
	coder, _ := choiceByModel(t, choices, "coder:7b")
	if coder.ID != "worker:ollama:coder:7b" {
		t.Fatalf("ID = %q, want worker:ollama:coder:7b", coder.ID)
	}
}

// A local llama.cpp server that is loading answers /health 503 and usually
// fails /v1/models. The collector already proved it is alive, so the picker
// keeps it selectable as loading, the same as a remote loading row.
func TestCollectModelChoicesKeepsLocalLoadingSelectable(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	prevOK, prevStatus := probeEndpointFn, probeStatusFn
	t.Cleanup(func() { probeEndpointFn, probeStatusFn = prevOK, prevStatus })
	probeEndpointFn = func(string) bool { return false }
	probeStatusFn = func(string) int { return http.StatusServiceUnavailable }

	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[0].ResidentModels = []models.ResidentModel{
		{Name: "warming-local", Runtime: "llama.cpp", Port: 8092, State: models.ModelCatalogLoading},
		{Name: "silent-local", Runtime: "llama.cpp", Port: 8093},
	}
	choices := collectModelChoices(rt)
	warming, ok := choiceByModel(t, choices, "warming-local")
	if !ok || !warming.Loading || warming.Disabled {
		t.Fatalf("local loading = %+v, want loading and selectable", warming)
	}
	silent, _ := choiceByModel(t, choices, "silent-local")
	if !silent.Disabled || silent.DisabledReason != "unreachable" {
		t.Fatalf("silent local = %+v, want disabled unreachable", silent)
	}
}

// Loopback endpoints are selectable only on their own node; a second Ollama
// keeps its own port.
func TestCollectModelChoicesLocalEndpoints(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	vllm := models.LocalEndpoint{Port: 8000, Bind: "loopback", Dialect: "openai", Engine: "vllm", Models: []models.LocalEndpointModel{{Name: "served-a"}}}
	rt.Snapshot.Nodes[0].LocalEndpoints = &models.LocalEndpoints{Confirmed: []models.LocalEndpoint{vllm}}
	vllm.Models = []models.LocalEndpointModel{{Name: "served-b"}}
	rt.Snapshot.Nodes[1].LocalEndpoints = &models.LocalEndpoints{Confirmed: []models.LocalEndpoint{vllm,
		{Port: 11500, Bind: "any", Dialect: "ollama", Engine: "ollama", Models: []models.LocalEndpointModel{{Name: "second:1b"}}}}}
	choices := collectModelChoices(rt)

	here, _ := choiceByModel(t, choices, "served-a")
	if here.Disabled || !here.Listed || here.Port != 8000 {
		t.Fatalf("local loopback endpoint = %+v, want selectable and listed", here)
	}
	remote, _ := choiceByModel(t, choices, "served-b")
	if !remote.Disabled || remote.DisabledReason != "bound to loopback on its node" {
		t.Fatalf("remote loopback endpoint = %+v", remote)
	}
	second, _ := choiceByModel(t, choices, "second:1b")
	if second.Disabled || second.Port != 11500 || !strings.HasSuffix(second.Endpoint, ":11500") {
		t.Fatalf("second ollama = %+v, want its own port", second)
	}
}

// Only on-node entries get the local security class; a generic endpoint may
// forward requests off the cluster.
func TestCollectModelChoicesUnknownLocalityIsNotLocal(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[0].LocalEndpoints = &models.LocalEndpoints{Confirmed: []models.LocalEndpoint{
		{Port: 4000, Bind: "loopback", Dialect: "openai", Engine: "openai-compatible", Models: []models.LocalEndpointModel{{Name: "router/auto"}}},
		{Port: 8000, Bind: "loopback", Dialect: "openai", Engine: "vllm", Process: "vllm", Models: []models.LocalEndpointModel{{Name: "served-a"}}},
	}}
	choices := collectModelChoices(rt)
	proxy, _ := choiceByModel(t, choices, "router/auto")
	if proxy.SecurityClass == agent.BackendLocal || !proxy.UnknownLocality || !strings.Contains(modelChoiceDetail(proxy), "may proxy off the cluster") {
		t.Fatalf("generic endpoint = %+v, detail %q", proxy, modelChoiceDetail(proxy))
	}
	vllm, _ := choiceByModel(t, choices, "served-a")
	if vllm.SecurityClass != agent.BackendLocal {
		t.Fatalf("vllm on this node = %+v, want local", vllm)
	}
}

// Private Cloud Compute is listed for visibility but never selectable: it
// runs in-process and leaves the cluster.
func TestCollectModelChoicesPrivateCloudComputeDisabled(t *testing.T) {
	stubNoAIConfigAndRecordProbes(t)
	rt := catalogChoicesRuntime(t)
	rt.Snapshot.Nodes[0].AppleFM = &models.AppleFoundationModelsInfo{State: models.AppleFMReady, PCC: &models.ApplePCCInfo{State: models.AppleFMReady}}
	pcc, ok := choiceByModel(t, collectModelChoices(rt), "apple-private-cloud-compute")
	if !ok || !pcc.Disabled || !pcc.CloudProxy || pcc.SecurityClass == agent.BackendLocal {
		t.Fatalf("pcc = %+v", pcc)
	}
}
func catalogModelChoices(snap *models.ClusterSnapshot) []ModelChoice {
	return pickerCatalog(snap, nil, nil, time.Now())
}

func modelChoicesFromAIConfig(nodeCfg *config.Config) []ModelChoice {
	cfg, err := inferenceAILoadFn(inferenceAIPathFn())
	if err != nil {
		return nil
	}
	return roleChoices(cfg, nodeCfg, nil)
}
