package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/console"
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
	target := ModelChoice{Model: "hub-model", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, ProviderName: "ai-backend:fixture", Endpoint: hub.URL + "/v1"}
	cfg := &config.AIConfig{Backends: []config.AIBackendConfig{{Name: "fixture", Kind: config.AIBackendOpenAICompatible, BaseURL: target.Endpoint}}}
	prev := inferenceAILoadFn
	t.Cleanup(func() { inferenceAILoadFn = prev })
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return cfg, nil }
	a := agent.New(agent.Config{MaxTokens: defaultAgentMaxTokens, FollowModelWindow: true, ToolContext: agent.NewToolContext(&agent.RuntimeView{}, nil), Output: io.Discard})
	sess := &agentREPLSession{Agent: a, ErrOut: io.Discard}
	bind := func(wantRaw int) {
		t.Helper()
		if err := switchAgentToModelChoice(sess, target); err != nil {
			t.Fatal(err)
		}
		if got, want := a.MaxTokens(), wantRaw-min(4096, wantRaw/8); got != want {
			t.Fatalf("usable=%d want %d, raw=%d", got, want, wantRaw)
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
					ActiveTarget: ModelChoice{Model: "fixture", ContextWindow: 131072, Endpoint: server.URL, Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal},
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
	result.ActiveTarget = ModelChoice{Model: "fixture", Protocol: agent.ProtocolOpenAI, SecurityClass: agent.BackendLocal, Endpoint: srv.URL}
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
