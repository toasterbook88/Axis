package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/console"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

func windowServer(t *testing.T, window *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/props" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":%d}}`, window.Load())
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestModelWindowLimitRefreshesBoundRoute(t *testing.T) {
	var large, small atomic.Int64
	large.Store(131072)
	small.Store(8192)
	bigServer, smallServer := windowServer(t, &large), windowServer(t, &small)
	var deployments atomic.Value
	deployments.Store([]string{bigServer.URL, smallServer.URL})
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/model/info" {
			http.NotFound(w, r)
			return
		}
		var rows []map[string]any
		for _, base := range deployments.Load().([]string) {
			rows = append(rows, map[string]any{"model_name": "hub-model", "litellm_params": map[string]string{"model": "openai/example", "api_base": base}})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
	t.Cleanup(hub.Close)
	target := ModelChoice{Model: "hub-model", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, ProviderName: "ai-backend:fixture", ConfiguredBackendKind: config.AIBackendOpenAICompatible, Endpoint: hub.URL + "/v1"}
	cfg := &config.AIConfig{Backends: []config.AIBackendConfig{{Name: "fixture", Kind: config.AIBackendOpenAICompatible, BaseURL: target.Endpoint}}}
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return cfg, nil }
	a := agent.New(agent.Config{MaxTokens: defaultAgentMaxTokens, FollowModelWindow: true, ToolContext: agent.NewToolContext(&agent.RuntimeView{}, nil), Output: io.Discard})
	var status bytes.Buffer
	sess := &agentREPLSession{Agent: a, ErrOut: &status}
	bind := func(wantRaw int) {
		t.Helper()
		if err := switchAgentToModelChoice(sess, target); err != nil {
			t.Fatal(err)
		}
		if got, want := a.MaxTokens(), wantRaw-min(4096, wantRaw/8); got != want {
			t.Fatalf("usable=%d want %d, raw=%d", got, want, wantRaw)
		}
		status.Reset()
		_, _, err := slashContext(sess, nil)
		if err != nil || !strings.Contains(status.String(), fmt.Sprintf("/ %d budget", a.MaxTokens())) {
			t.Fatalf("unexpected context display %q: %v", status.String(), err)
		}

	}
	bind(8192)
	deployments.Store([]string{smallServer.URL, bigServer.URL})
	bind(8192)
	deployments.Store([]string{bigServer.URL})
	bind(131072)
	large.Store(65536)
	bind(65536)
	deployments.Store([]string{bigServer.URL, ""})
	bind(32768)
	deployments.Store([]string{smallServer.URL, ""})
	bind(8192)
	deployments.Store([]string{""})
	bind(32768)
	target.ContextWindow = 4096
	bind(4096)
	target.ContextWindow = 131072
	cfg.Backends[0].BaseURL = bigServer.URL
	bind(32768)
	cfg.Backends[0].Kind = config.AIBackendLlamaCPP
	cfg.Backends[0].BaseURL = target.Endpoint
	bind(32768)
	cfg = nil
	bind(32768)
}

func TestModelWindowLimitExplicitDirectAndPartial(t *testing.T) {
	var unknown, large atomic.Int64
	large.Store(131072)
	direct := windowServer(t, &unknown)
	up := windowServer(t, &large)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"model_name":"fixture","litellm_params":{"model":"openai/example","api_base":%q}},{"model_name":"fixture","litellm_params":{"model":"openai/unknown"}}]}`, up.URL)
	}))
	t.Cleanup(hub.Close)
	target := ModelChoice{Model: "fixture", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, ProviderName: "ai-backend:service", ContextWindow: 131072}
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) {
		return &config.AIConfig{Backends: []config.AIBackendConfig{{Name: "service", Kind: config.AIBackendOpenAICompatible, BaseURL: target.Endpoint}}}, nil
	}
	for _, tc := range []struct {
		base string
		raw  int
	}{{direct.URL, 65536}, {hub.URL, 32768}} {
		target.Endpoint = tc.base
		if got := modelWindowLimit(context.Background(), target, nil, 65536); got != tc.raw {
			t.Errorf("%s raw=%d want %d", tc.base, got, tc.raw)
		}
	}
}

// A 40k-token fixed prompt fits in the served 128k window. The explicit
// default value and an unobserved window both keep the lower 32k ceiling.
func TestPipedAgentFollowsWindowOnlyWhenMaxTokensOmitted(t *testing.T) {
	prevSetup, prevLoad := agentStartupBackendFn, loadAgentShellRuntime
	t.Cleanup(func() { agentStartupBackendFn, loadAgentShellRuntime = prevSetup, prevLoad })
	var observed atomic.Int64
	server := windowServer(t, &observed)

	t.Setenv("AXIS_HOME", t.TempDir())
	loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) { return readyRuntime(), nil }
	for _, tc := range []struct {
		name        string
		window      int
		flag        string
		wantWarning bool
	}{
		{"omitted", 131072, "", false},
		{"explicit_default", 131072, "32768", true},
		{"zero", 131072, "0", true}, {"negative", 131072, "-9", true},
		{"failed_lookup", 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observed.Store(int64(tc.window))
			backend := &scriptedBackend{steps: []chat.Message{answer("done")}}
			agentStartupBackendFn = func(agentStartupBackendParams) (agentStartupBackendResult, error) {
				return agentStartupBackendResult{
					ActiveTarget: ModelChoice{Model: "fixture", ContextWindow: 131072, ProviderName: "llama.cpp", Endpoint: server.URL, Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal},
					Backend:      backend,
				}, nil
			}
			cmd := agentCmd()
			var stderr bytes.Buffer
			cmd.SetOut(io.Discard)
			cmd.SetErr(&stderr)
			args := []string{"--plain", "-p", "--verbose"}
			if tc.flag != "" {
				args = append(args, "--max-tokens="+tc.flag)
			}
			cmd.SetArgs(append(args, strings.Repeat("abcd", 40000)))
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if backend.calls != 1 {
				t.Fatalf("backend calls = %d, want 1", backend.calls)
			}
			gotWarning := strings.Contains(stderr.String(), "over the usable budget of 28672")
			if gotWarning != tc.wantWarning {
				t.Fatalf("32k ceiling warning = %t, want %t; stderr: %.1000s", gotWarning, tc.wantWarning, stderr.String())
			}
		})
	}
}

func TestDeferredConsoleBindsWindowAfterResume(t *testing.T) {
	h := newConsoleStartupHarness(t, nil)
	conv := chat.NewConversation(defaultAgentMaxTokens)
	conv.Append(chat.Message{Role: chat.RoleUser, Content: "resumed fixture"})
	if err := conv.SaveToFile(chat.PersistPath("agent")); err != nil {
		t.Fatal(err)
	}
	var window atomic.Int64
	window.Store(131072)
	srv := windowServer(t, &window)
	result := readyResult("fixture", &stubBackend{name: "fixture"})
	result.ActiveTarget = ModelChoice{Model: "fixture", ProviderName: "llama.cpp", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, Endpoint: srv.URL}
	res := newBlockingResolver(result, nil)
	consoleSetupBackendFn = res.fn
	in := defaultStartupInputs()
	in.resume = true
	in.followModelWindow = true
	done := h.launch(t, in)
	res.awaitCalled(t)
	h.prog.waitMsg(t, "resumed before bind", persistContains(console.StatusInfo, "Resumed 1 messages"))
	close(res.release)
	h.prog.waitMsg(t, "bound model", modelStateIs(console.ModelReady))
	h.prog.exit()
	out := awaitOutcome(t, done, 5*time.Second)
	if out.err != nil || out.agent == nil {
		t.Fatalf("resume failed: %v", out.err)
	}
	if got := out.agent.MaxTokens(); got != 131072-4096 {
		t.Fatalf("usable %d after bind", got)
	}
	for _, m := range out.agent.Conversation().Messages() {
		if m.Role == chat.RoleUser && m.Content == "resumed fixture" {
			return
		}
	}
	t.Fatal("resumed conversation missing after bind")
}

func TestConfiguredHubWithLocalNodeAndDNSAlias(t *testing.T) {
	var window atomic.Int64
	window.Store(8192)
	up := windowServer(t, &window)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"model_name":"fixture","litellm_params":{"model":"openai/example","api_base":%q}}]}`, up.URL)
	}))
	t.Cleanup(hub.Close)
	b := config.AIBackendConfig{Name: "gateway", Node: "local-node", Kind: config.AIBackendOpenAICompatible, BaseURL: "http://gateway.example.test/v1"}
	rt := &runtimectx.Context{Config: &config.Config{Nodes: []config.NodeConfig{{Name: b.Node, Hostname: "localhost"}}}}
	previous := http.DefaultTransport
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasPrefix(addr, "gateway.example.test:") {
			addr = hub.Listener.Addr().String()
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous; transport.CloseIdleConnections() })
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) {
		return &config.AIConfig{Backends: []config.AIBackendConfig{b}}, nil
	}
	target := ModelChoice{Model: "fixture", ProviderName: "ai-backend:gateway", Endpoint: b.BaseURL, Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendRemote}
	if got := modelWindowLimit(t.Context(), target, rt, 32768); got != 8192 {
		t.Fatalf("bound DNS alias limit=%d", got)
	}
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return nil, nil }
	if got := modelWindowLimit(t.Context(), target, rt, 65536); got != 32768 {
		t.Fatalf("missing config on DNS hub gives limit=%d", got)
	}

}

func TestAdvertisedDirectPeerRetainsExplicitLimit(t *testing.T) {
	var requests atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(origin.Close)
	b := config.AIBackendConfig{Name: "peer", Node: "peer.example", BaseURL: origin.URL, AdvertiseURL: "http://peer.example/v1", Kind: config.AIBackendLlamaCPP}
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) {
		return &config.AIConfig{Backends: []config.AIBackendConfig{b}}, nil
	}
	target := ModelChoice{Model: "fixture", ProviderName: "ai-backend:peer", ConfiguredBackendKind: config.AIBackendLlamaCPP, Endpoint: chooseAICatalogEndpoint(b, nil), Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, ContextWindow: 131072}
	if got := modelWindowLimit(t.Context(), target, nil, 65536); got != 65536 || requests.Load() != 0 {
		t.Fatalf("bound limit=%d; private endpoint receives %d requests", got, requests.Load())
	}
}

func TestWindowConfigReadHonorsCancellation(t *testing.T) {
	entered, release, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) {
		close(entered)
		defer close(exited)
		<-release
		return nil, nil
	}
	target := ModelChoice{Model: "fixture", ProviderName: "ai-backend:gateway", Endpoint: "http://fixture.example", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- modelWindowLimit(ctx, target, nil, 65536) }()
	<-entered
	cancel()
	select {
	case got := <-done:
		if got != 32768 {
			t.Errorf("canceled binding limit=%d", got)
		}
	case <-time.After(time.Second):
		t.Error("metadata config read blocked cancellation")
	}
	close(release)
	<-exited
}

func TestNamedModelCommandProbesBeforeLauncherCommit(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"new"}]}`)
			return
		case "/props":
		default:
			http.NotFound(w, r)
			return
		}

		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":8192}}`)
	}))
	defer srv.Close()
	a := agent.New(agent.Config{Model: "old", Backend: resumeTestBackend{}, Output: io.Discard})
	l := newStartupConsoleLauncher(time.Second, consoleClock)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	rt := &runtimectx.Context{Snapshot: &models.ClusterSnapshot{Nodes: []models.NodeFacts{{Name: "localhost", Hostname: "localhost", Status: models.StatusComplete, ResidentModels: []models.ResidentModel{{Name: "new", Runtime: "llama.cpp", Port: port, State: models.ModelCatalogLoaded, LoadSignal: "health-ok"}}}}}}
	markPickerCurrent(rt.Snapshot)
	l.loader = func(context.Context) (*runtimectx.Context, error) { return rt, nil }
	l.bind(a, nil, ModelChoice{})
	done := make(chan error, 1)
	go func() { _, err := l.slash("/model new"); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("slash command returned before probe entered: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("slash selection did not reach properties probe")
	}

	checked := make(chan bool, 1)
	go l.finishStartupModel(0, func(current bool) { checked <- current })
	select {
	case current := <-checked:
		if !current {
			t.Error("operator advanced generation before probe returned")
		}
	case <-time.After(time.Second):
		t.Error("metadata probe held the launcher model-selection lock")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if l.currentModelGen() != 1 || a.Model() != "new" || a.MaxTokens() != 7168 {
		t.Fatalf("operator commit generation=%d model=%q usable=%d", l.currentModelGen(), a.Model(), a.MaxTokens())
	}
}

func TestCloudModelSelectionLoadsRuntimeOnceBeforeCommit(t *testing.T) {
	l := newStartupConsoleLauncher(time.Second, consoleClock)
	a := agent.New(agent.Config{Backend: resumeTestBackend{}, Output: io.Discard})
	calls := 0
	loader := func(context.Context) (*runtimectx.Context, error) {
		calls++
		if !l.modelMu.TryLock() {
			t.Fatal("runtime lookup under commit lock")
		}
		l.modelMu.Unlock()
		return readyRuntime(), nil
	}
	sess := &agentREPLSession{Agent: a, Runtime: loader, commitModel: l.commitOperatorModel, ErrOut: io.Discard}
	if err := switchAgentToModelChoice(sess, ModelChoice{Model: "fixture", Protocol: agent.ProtocolCloud, ProviderName: "unconfigured"}); err == nil {
		t.Fatal("expected unconfigured provider error")
	}
	if calls != 1 || l.currentModelGen() != 0 {
		t.Fatalf("loader calls=%d gen=%d", calls, l.currentModelGen())
	}
}

func TestDirectCatalogVLLMUsesCatalogOnly(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"default_generation_settings":{"n_ctx":131072}}`)
	}))
	defer srv.Close()
	target := ModelChoice{Model: "fixture", Protocol: agent.ProtocolOpenAI, ProviderName: "vllm", SecurityClass: agent.BackendLocal, Endpoint: srv.URL, ContextWindow: 131072}
	if n := modelWindowLimit(t.Context(), target, nil, 32768); n != 32768 || requests.Load() != 0 {
		t.Fatalf("vLLM window=%d properties requests=%d", n, requests.Load())
	}
}

func TestMaxTokensHelpExplainsPartialGroup(t *testing.T) {
	usage := agentCmd().Flags().Lookup("max-tokens").Usage
	if !strings.Contains(usage, "incomplete model group") || !strings.Contains(usage, "explicit limit at 32768") {
		t.Fatalf("missing incomplete-group flag behavior: %s", usage)
	}
}

func TestRoleBindingAcceptsEquivalentAdvertisedEndpoint(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	root := "http://" + hostname + ":18471/service"
	var metadata []string
	oldPath, oldTransport := inferenceAIPathFn, http.DefaultTransport
	defer func() { inferenceAIPathFn, http.DefaultTransport = oldPath, oldTransport }()
	path := filepath.Join(t.TempDir(), "ai.yaml")
	if err := os.WriteFile(path, []byte(fmt.Sprintf("backends:\n  - name: service\n    kind: openai-compatible\n    base_url: %s/v1\n    advertise_url: %s\nroles:\n  default:\n    prefer: [service]\n    model: fixture\n", root, root)), 0600); err != nil {
		t.Fatal(err)
	}
	inferenceAIPathFn = func() string { return path }
	http.DefaultTransport = explicitModelTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.URL.Path {
		case "/service/v1/models":
			body = `{"data":[{"id":"fixture"}]}`
		case "/service/model/info":
			metadata = append(metadata, req.URL.Path)
			body = `{"data":[{"model_name":"fixture","litellm_params":{"model":"openai/fixture","api_base":"http://up.example/v1"}}]}`
		case "/props":
			metadata = append(metadata, req.URL.Path)
			body = `{"default_generation_settings":{"n_ctx":8192}}`
		default:
			return nil, fmt.Errorf("unexpected fixture path %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	rows := modelChoicesFromAIConfig(nil)
	if len(rows) != 1 || rows[0].Disabled || rows[0].Endpoint != root {
		t.Fatalf("unable to select advertised endpoint, rows=%d", len(rows))
	}
	a := agent.New(agent.Config{MaxTokens: 65536, Output: io.Discard})
	sess := &agentREPLSession{Agent: a, ErrOut: io.Discard}
	if err := switchAgentToModelChoice(sess, rows[0]); err != nil {
		t.Fatal(err)
	}
	t.Logf("selected advertised URL=true metadata=%v usable=%d", metadata, a.MaxTokens())
	if a.MaxTokens() != 7168 {
		t.Fatalf("usable=%d want=7168", a.MaxTokens())
	}
}
