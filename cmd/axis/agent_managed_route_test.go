package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/console"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

type policyFixture struct {
	cfg                                *config.AIConfig
	rt                                 *runtimectx.Context
	session                            *agentREPLSession
	calls, opened, closed, priorClosed int
	status                             int
	listed, expectedURL                string
	failure                            error
	deny                               bool
}

func pickerPolicy(t *testing.T, loop bool) *policyFixture {
	t.Helper()
	now := time.Now()
	f := &policyFixture{rt: routeTestRuntime(), status: 200, listed: "served", expectedURL: "https://gateway.example.org/team/v1/models"}
	f.rt.Snapshot.Timestamp = now
	n := &f.rt.Snapshot.Nodes[0]
	n.CollectedAt = now
	n.Resources = &models.Resources{RAMTotalMB: 1024}
	n.RecordDirectRuntime(nil)
	n.ResidentModels = []models.ResidentModel{{Runtime: "llama.cpp", Name: "weights", Port: 23080, State: models.ModelCatalogLoaded, ContextWindow: 8192}}
	b := config.AIBackendConfig{Name: "front", Kind: config.AIBackendOpenAICompatible, Node: "worker", BaseURL: "http://127.0.0.1:27531/team", AdvertiseURL: "https://gateway.example.org/team/v1", APIKeyEnv: "AXIS_TEST_FRONT"}
	m := config.ModelBinding{ID: "chat", Node: n.Name, Engine: "llama.cpp", RuntimeModel: "weights", Backend: b.Name, WireModel: "served", Transport: config.TransportGateway}
	if loop {
		b.AdvertiseURL = ""
		m.Transport = config.TransportLoopback
		f.expectedURL = "http://127.0.0.1:47001/team/v1/models"
	}
	f.cfg = &config.AIConfig{PolicyRevision: "v1", Backends: []config.AIBackendConfig{b}, Bindings: []config.ModelBinding{m}, Roles: map[string]config.AIRoleConfig{"default": {Model: "served", Prefer: []string{"front"}}}}
	t.Setenv(b.APIKeyEnv, "allowed")
	load, probe, dial, transport, ollama := inferenceAILoadFn, routeProbeFn, openModelTunnelFn, http.DefaultTransport, ollamaHasModelFn
	t.Cleanup(func() {
		installModelTunnel(nil)
		inferenceAILoadFn, routeProbeFn, openModelTunnelFn, http.DefaultTransport, ollamaHasModelFn = load, probe, dial, transport, ollama
	})
	inferenceAILoadFn = func(string) (*config.AIConfig, error) { return f.cfg, nil }
	routeProbeFn = func(url string) bool { t.Fatalf("unexpected direct probe %s", url); return false }
	ollamaHasModelFn = func(string) bool { t.Fatal("alternate provider lookup"); return false }
	openModelTunnelFn = func(_ context.Context, node config.NodeConfig, port int) (int, func(), error) {
		f.opened++
		if node.Name != "worker" || port != 27531 || !loop {
			t.Fatalf("unexpected destination %s:%d", node.Name, port)
		}
		if f.deny {
			return 0, nil, errors.New("forward denied")
		}
		return 47001, func() { f.closed++ }, nil
	}
	http.DefaultTransport = explicitModelTransport(func(req *http.Request) (*http.Response, error) {
		f.calls++
		if req.URL.String() != f.expectedURL || req.Method != "GET" || req.Header.Get("Authorization") != "Bearer allowed" {
			t.Fatalf("wrong route or credential: %s %s", req.Method, req.URL)
		}
		if f.failure != nil {
			return nil, f.failure
		}
		return &http.Response{StatusCode: f.status, Header: http.Header{"Location": {"https://other.example.org/"}}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"data":[{"id":%q}]}`, f.listed)))}, nil
	})
	prior, err := agent.NewOpenAICompatibleBackend("https://prior.example.org", "prior", "")
	if err != nil {
		t.Fatal(err)
	}
	f.session = &agentREPLSession{Agent: agent.New(agent.Config{Model: "prior", Backend: prior}), ActiveTarget: ModelChoice{Model: "prior"}, ErrOut: io.Discard, Runtime: func(context.Context) (*runtimectx.Context, error) { return f.rt, nil }}
	installModelTunnel(func() { f.priorClosed++ })
	return f
}

func (f *policyFixture) choice(t *testing.T) ModelChoice {
	t.Helper()
	cs := collectModelChoices(f.rt)
	if len(cs) != 1 || cs[0].Disabled || cs[0].Managed == nil {
		t.Fatalf("expected one managed choice, got %+v", cs)
	}
	return cs[0]
}

func (f *policyFixture) intact(t *testing.T) {
	t.Helper()
	if f.priorClosed != 0 || f.session.ActiveTarget.Model != "prior" || f.session.Agent.Model() != "prior" {
		t.Fatalf("previous selection changed: %s, closures %d", f.session.Agent.Model(), f.priorClosed)
	}
}

func TestManagedT1Routes(t *testing.T) {
	f := pickerPolicy(t, false)
	c := f.choice(t)
	if !c.Loaded || c.Port != 23080 || f.calls != 0 {
		t.Fatalf("inventory %+v, calls %d", c, f.calls)
	}
	for _, ref := range []string{"weights", "served", "managed:chat", "worker:llama.cpp:weights"} {
		result, err := findModelTargetByRef([]ModelChoice{c}, ref)
		if err != nil || result.ID != c.ID {
			t.Fatalf("ref %s: %v", ref, err)
		}
	}
	if err := switchAgentToModelChoice(f.session, c); err != nil {
		t.Fatal(err)
	}
	if f.opened != 0 || f.calls != 1 || f.priorClosed != 1 || f.session.Agent.Model() != "served" {
		t.Fatal("route was not committed exactly once")
	}
	f.cfg.Bindings = nil
	f.cfg.PolicyRevision = ""
	f.cfg.Roles = nil
	routeProbeFn = func(s string) bool { return s == "http://worker-host:23080/v1/models" }
	got, _, err := resolveModelRoute(t.Context(), f.rt, collectModelChoices(f.rt)[0])
	if err != nil || got.Endpoint != "http://worker-host:23080" {
		t.Fatalf("legacy route %+v %v", got, err)
	}
}

func TestManagedT1InvalidPolicy(t *testing.T) {
	for _, kind := range []string{"port", "zero", "missing port", "transport", "authority", "node", "malformed", "collision"} {
		t.Run(kind, func(t *testing.T) {
			f := pickerPolicy(t, true)
			b := &f.cfg.Backends[0]
			switch kind {
			case "port":
				b.BaseURL = "http://127.0.0.1:65536"
			case "zero":
				b.BaseURL = "http://127.0.0.1:0"
			case "missing port":
				b.BaseURL = "http://127.0.0.1"
			case "transport":
				f.cfg.Bindings[0].Transport = ""
			case "authority":
				b.AdvertiseURL = "https://other.example.org"
			case "node":
				b.Node = ""
			case "malformed":
				inferenceAILoadFn = func(string) (*config.AIConfig, error) { return nil, errors.New("invalid policy") }
			case "collision":
				other := f.cfg.Bindings[0]
				other.ID = "second"
				other.ReplicaID = "two"
				f.cfg.Bindings = append(f.cfg.Bindings, other)
			}
			cs := collectModelChoices(f.rt)
			if len(cs) != 1 || !cs[0].Disabled || cs[0].DisabledReason == "" || kind == "collision" && !strings.Contains(cs[0].DisabledReason, "ambiguous") {
				t.Fatalf("%+v", cs)
			}
			_, err := setupAgentStartupBackend(agentStartupBackendParams{Ctx: t.Context(), RT: f.rt, ExplicitModel: true, Model: "weights", StartupRequestedModel: "weights", Provider: "local"})
			if err == nil || f.calls != 0 || f.opened != 0 {
				t.Fatalf("invalid route was attempted: %v", err)
			}
		})
	}
}

func TestManagedT2Tunnel(t *testing.T) {
	for _, kind := range []string{"success", "no ssh", "denied", "cancel", "revision", "authority"} {
		t.Run(kind, func(t *testing.T) {
			f := pickerPolicy(t, true)
			if kind == "no ssh" {
				f.rt.Config.Nodes = nil
				cs := collectModelChoices(f.rt)
				if len(cs) != 1 || !cs[0].Disabled || !strings.Contains(cs[0].DisabledReason, "SSH") || f.opened+f.calls != 0 {
					t.Fatalf("missing SSH: %+v", cs)
				}
				return
			}
			c := f.choice(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.deny = kind == "denied"
			f.session.commitModel = func(apply func() error) error {
				switch kind {
				case "cancel":
					cancel()
				case "revision":
					f.cfg.PolicyRevision = "v2"
				case "authority":
					f.cfg.Backends[0].BaseURL = "http://127.0.0.1:29999/team"
				}
				return apply()
			}
			err := switchAgentModelContext(ctx, f.session, c)
			if f.opened != 1 {
				t.Fatalf("opens %d", f.opened)
			}
			if kind == "success" {
				if err != nil || f.calls != 1 || f.closed != 0 || f.priorClosed != 1 || f.session.ActiveTarget.SecurityClass != agent.BackendRemote {
					t.Fatalf("success: %+v %v", f, err)
				}
				return
			}
			f.intact(t)
			if err == nil || f.deny && (f.calls != 0 || f.closed != 0) || !f.deny && f.closed != 1 {
				t.Fatalf("failure: %+v %v", f, err)
			}
		})
	}
}

func TestManagedT3Freshness(t *testing.T) {
	for _, kind := range []string{"missing", "unreachable", "expired", "stale node", "unknown node"} {
		t.Run(kind, func(t *testing.T) {
			f := pickerPolicy(t, false)
			now := time.Unix(1800000000, 0)
			s := f.rt.Snapshot
			s.Timestamp = now
			n := &s.Nodes[0]
			n.CollectedAt = now
			n.Resources = &models.Resources{RAMTotalMB: 1024}
			n.RecordDirectRuntime(nil)
			n.ResidentModels = append(n.ResidentModels, models.ResidentModel{Runtime: "mlx", Name: "legacy", Port: 23451})
			switch kind {
			case "missing":
				f.rt.Snapshot = nil
			case "unreachable":
				n.Status = models.StatusUnreachable
			case "expired":
				s.Timestamp = now.Add(-time.Hour)
			case "stale node":
				n.CollectedAt = now.Add(-time.Hour)
			case "unknown node":
				n.CollectedAt = time.Time{}
			}
			cs := pickerCatalog(f.rt.Snapshot, f.rt.Config, f.cfg, now)
			if len(cs) == 0 || cs[0].Managed == nil || cs[0].Loaded || cs[0].Disabled || cs[0].Port != 0 || !strings.Contains(modelChoiceDetail(cs[0]), "load unknown") {
				t.Fatalf("%+v", cs)
			}
			for _, c := range cs[1:] {
				if !c.Disabled || !strings.Contains(c.DisabledReason, "stale") {
					t.Fatalf("unmanaged stale row %+v", c)
				}
			}
			if err := switchAgentToModelChoice(f.session, cs[0]); err != nil || f.calls != 1 {
				t.Fatalf("gateway %v calls %d", err, f.calls)
			}
		})
	}
}

func TestManagedT3Replicas(t *testing.T) {
	f := pickerPolicy(t, false)
	f.cfg.Bindings[0].ReplicaID = "one"
	f.cfg.Bindings[0].Quantization = "q4"
	other := f.cfg.Bindings[0]
	other.ReplicaID, other.Quantization, other.ID, other.Node, other.WireModel = "two", "q6", "other", "worker-b", "served-b"
	f.cfg.Bindings = append(f.cfg.Bindings, other)
	f.cfg.Roles["pool"] = config.AIRoleConfig{Model: "pool", Prefer: []string{"front"}}
	probe, list := inferenceProbeFn, inferenceListModelsFn
	t.Cleanup(func() { inferenceProbeFn, inferenceListModelsFn = probe, list })
	inferenceProbeFn = func(string) bool { return true }
	inferenceListModelsFn = func(context.Context, config.AIBackendConfig, *config.Config) ([]string, bool) {
		return []string{"pool"}, true
	}
	cs := collectModelChoices(f.rt)
	if len(cs) != 3 {
		t.Fatalf("lost pooled alias or replica %+v", cs)
	}
	for _, id := range []string{"managed:chat", "managed:other", "pool"} {
		c, err := findModelTargetByRef(cs, id)
		if err != nil || c.Model == "" {
			t.Fatal(id, err)
		}
	}
	if _, err := findModelTargetByRef(cs, "weights"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal(err)
	}
	n := &f.rt.Snapshot.Nodes[0]
	n.ResidentModels = append(n.ResidentModels, models.ResidentModel{Name: "aaa", Runtime: "llama.cpp", Port: 23555})
	if got, err := findModelTargetByRef(collectModelChoices(f.rt), "managed:chat"); err != nil || !got.Loaded || got.Port != 23080 {
		t.Fatalf("lost resident after slice growth: %+v %v", got, err)
	}
	f.rt.Snapshot.Nodes[0].ResidentModels = append(f.rt.Snapshot.Nodes[0].ResidentModels, models.ResidentModel{Name: "weights", Runtime: "llama.cpp", Port: 23901})
	if _, err := findModelTargetByRef(collectModelChoices(f.rt), "managed:chat"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatal(err)
	}
}

func TestManagedT3Startup(t *testing.T) {
	for _, ref := range []string{"served", "managed:chat", "worker:llama.cpp:weights", "weights", "ai-role:default", "ai-model:front:served", "worker:llama.cpp:weights:23080"} {
		t.Run(ref, func(t *testing.T) {
			f := pickerPolicy(t, true)
			p := agentStartupBackendParams{Ctx: t.Context(), RT: f.rt, StartupRequestedModel: ref, Provider: "auto"}
			if ref == "weights" {
				p.Model = ref
				p.ExplicitModel = true
			}
			f.listed = "served:other"
			if _, err := setupAgentStartupBackend(p); err == nil {
				t.Fatal("wrong wire ID accepted")
			}
			f.intact(t)
			f.listed = "served"
			got, err := setupAgentStartupBackend(p)
			if err != nil || got.ActiveTarget.Managed == nil || f.calls != 2 || f.opened != 2 || f.closed != 1 || f.priorClosed != 1 {
				t.Fatalf("%+v %v", f, err)
			}
		})
	}
}

func TestManagedT6Recovery(t *testing.T) {
	for _, kind := range []string{"dns", "connect", "timeout", "401", "403", "502", "503", "redirect", "wrong id"} {
		t.Run(kind, func(t *testing.T) {
			f := pickerPolicy(t, true)
			switch kind {
			case "dns":
				f.failure = &net.DNSError{Err: "lookup failed"}
			case "connect":
				f.failure = errors.New("connection refused")
			case "timeout":
				f.failure = context.DeadlineExceeded
			case "redirect":
				f.status = 307
			case "wrong id":
				f.listed = "served:other"
			default:
				fmt.Sscan(kind, &f.status)
			}
			c := f.choice(t)
			if err := switchAgentToModelChoice(f.session, c); err == nil || f.closed != 1 || f.calls != 1 {
				t.Fatalf("failure: %+v %v", f, err)
			}
			f.intact(t)
			f.status, f.failure, f.listed = 200, nil, "served"
			if err := switchAgentToModelChoice(f.session, c); err != nil || f.closed != 1 || f.calls != 2 || f.priorClosed != 1 {
				t.Fatalf("retry: %+v %v", f, err)
			}
		})
	}
}

func TestManagedT7SecondEngine(t *testing.T) {
	f := pickerPolicy(t, false)
	f.cfg.Bindings[0].Engine = "mlx"
	f.cfg.Backends[0].Kind = config.AIBackendMLX
	f.cfg.Backends[0].AdvertiseURL = "https://other.example.org:26321/second"
	f.expectedURL = "https://other.example.org:26321/second/v1/models"
	f.rt.Snapshot.Nodes[0].ResidentModels[0].Runtime = "mlx"
	c := f.choice(t)
	f.status = 503
	if err := switchAgentToModelChoice(f.session, c); err == nil {
		t.Fatal("503 accepted")
	}
	f.intact(t)
	f.status = 200
	if err := switchAgentToModelChoice(f.session, c); err != nil || f.calls != 2 || c.ContextWindow != 8192 || c.Protocol != agent.ProtocolOpenAI || c.SecurityClass != agent.BackendRemote {
		t.Fatalf("mlx: %+v %v", c, err)
	}
}

func TestManagedT1AuthorityConflicts(t *testing.T) {
	for _, addr := range []string{"127.0.0.2", "[::1]", "localhost"} {
		f := pickerPolicy(t, true)
		f.cfg.Backends[0].BaseURL = "http://" + addr + ":25670"
		if err := f.cfg.Validate(); err == nil {
			t.Errorf("accepted unsupported SSH destination %s", addr)
		}
	}
	f := pickerPolicy(t, false)
	b := f.cfg.Backends[0]
	b.Name, b.BaseURL, b.AdvertiseURL = "another", "https://gateway.example.org:443/team", ""
	f.cfg.Backends = append(f.cfg.Backends, b)
	m := f.cfg.Bindings[0]
	m.Node, m.ID, m.Backend = "another", "second", b.Name
	f.cfg.Bindings = append(f.cfg.Bindings, m)
	if err := f.cfg.Validate(); err == nil || !strings.Contains(err.Error(), "ambiguous serving") {
		t.Fatal(err)
	}
}

func TestManagedT2BackgroundRevision(t *testing.T) {
	h := newConsoleStartupHarness(t, nil)
	f := pickerPolicy(t, false)
	c := f.choice(t)
	consoleSetupBackendFn = func(p agentStartupBackendParams) (agentStartupBackendResult, error) {
		startupTunnelInstaller(p.Ctx)(func() { f.closed++ })
		r := readyResult("served", &stubBackend{name: "staged"})
		r.ActiveTarget = c
		f.cfg.PolicyRevision = "revoked"
		return r, nil
	}
	done := h.launch(t, defaultStartupInputs())
	h.prog.waitMsg(t, "revoked route", modelStateIs(console.ModelNone))
	if f.closed != 1 || f.priorClosed != 0 {
		t.Errorf("staged=%d prior=%d", f.closed, f.priorClosed)
	}
	h.prog.exit()
	awaitOutcome(t, done, 5*time.Second)
}

func TestManagedT3OfflineRoles(t *testing.T) {
	f := pickerPolicy(t, true)
	disabled := false
	f.cfg.Backends = append(f.cfg.Backends, config.AIBackendConfig{Name: "off", Kind: config.AIBackendMLX, BaseURL: "https://off.example.org", Enabled: &disabled})
	f.cfg.Roles["default"] = config.AIRoleConfig{Model: "served", Prefer: []string{"off", "front"}}
	f.cfg.Roles["pool"] = config.AIRoleConfig{Model: "different", Prefer: []string{"front"}}
	probe := inferenceProbeFn
	t.Cleanup(func() { inferenceProbeFn = probe })
	inferenceProbeFn = func(url string) bool { t.Fatalf("unapproved probe %s", url); return false }
	cs := collectModelChoices(f.rt)
	if c, err := findModelTargetByRef(cs, "ai-role:default"); err != nil || c.Managed == nil || len(cs) != 1 {
		t.Fatalf("%+v %v", cs, err)
	}
	ollamaHasModelFn = func(string) bool { return false }
	if got := appendExplicitAIModelChoice(t.Context(), "unrelated", f.rt, cs); len(got) != 1 || f.calls != 0 {
		t.Fatalf("unrelated explicit probe: %+v", got)
	}
	_, _, _, err := resolveReadyStartupModelTarget(t.Context(), "typo", "auto", "", nil, f.rt, cs, true, io.Discard)
	if err == nil || f.opened+f.calls != 0 {
		t.Fatalf("substitution: %v", err)
	}
}

func TestManagedT3NoRuntime(t *testing.T) {
	f := pickerPolicy(t, false)
	cs := collectModelChoices(nil)
	if len(cs) != 1 || cs[0].Managed == nil || cs[0].Loaded || cs[0].Disabled {
		t.Fatalf("no runtime %+v", cs)
	}
	p := agentStartupBackendParams{Ctx: t.Context(), Provider: "local", StartupRequestedModel: "weights", Model: "weights", ExplicitModel: true}
	if r, err := setupAgentStartupBackend(p); err != nil || r.ActiveTarget.Managed == nil || f.calls != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	f.cfg.PolicyRevision = ""
	if _, err := setupAgentStartupBackend(p); err == nil || f.calls != 1 {
		t.Fatalf("invalid policy fallback %v", err)
	}
}

func TestManagedT1NewPolicyBlocksOldRow(t *testing.T) {
	f := pickerPolicy(t, false)
	old := pickerCatalog(f.rt.Snapshot, f.rt.Config, nil, time.Now())[0]
	if err := switchAgentToModelChoice(f.session, old); !errors.Is(err, errRoutePolicy) || f.calls+f.opened != 0 {
		t.Fatalf("stale row: %v", err)
	}
	f.intact(t)
	f.cfg.PolicyRevision, f.cfg.Bindings = "", nil
	for _, port := range []int{0, -1, 65536} {
		old.Port = port
		if _, _, err := resolveModelRoute(t.Context(), f.rt, old); err == nil || !strings.Contains(err.Error(), "port") {
			t.Errorf("port %d: %v", port, err)
		}
	}
}

func TestManagedT1CredentialScope(t *testing.T) {
	f := pickerPolicy(t, true)
	f.cfg.Backends[0].BaseURL = "http://127.0.0.1:27531/v1"
	if got := apiKeyForAIBackend("", "http://localhost:27531"); got != "" {
		t.Fatal("peer key exposed by anonymous URL lookup")
	}
	if got := apiKeyForAIBackend("ai-backend:unknown", f.cfg.Backends[0].BaseURL); got != "" {
		t.Fatal("unknown backend got peer key")
	}
	http.DefaultTransport = explicitModelTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("peer key on unrelated local probe")
		}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	if !probeEndpointFn("http://localhost:27531/v1/models") {
		t.Fatal("probe failed")
	}
}

func TestManagedT3LocalPooledRole(t *testing.T) {
	f := pickerPolicy(t, true)
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	f.rt.Config.Nodes[0].Hostname = host
	f.rt.Snapshot = nil
	f.cfg.Roles["pool"] = config.AIRoleConfig{Model: "pool", Prefer: []string{"front"}}
	f.expectedURL = "http://127.0.0.1:27531/team/v1/models"
	f.listed = "pool"
	cs := collectModelChoices(f.rt)
	c, err := findModelTargetByRef(cs, "ai-role:pool")
	if err != nil || c.Managed != nil || c.Disabled || f.calls != 1 {
		t.Fatalf("pool %+v %v calls=%d", cs, err, f.calls)
	}
	if _, _, err := resolveModelRoute(t.Context(), f.rt, c); err != nil || f.opened != 0 {
		t.Fatalf("local role %v", err)
	}
}

func TestManagedEvidenceClocks(t *testing.T) {
	f := pickerPolicy(t, false)
	now := time.Unix(1800000000, 0)
	s := f.rt.Snapshot
	n := &s.Nodes[0]
	n.ResidentModels = append(n.ResidentModels, models.ResidentModel{Name: "second", Runtime: "mlx", State: models.ModelCatalogLoading, Port: 23081, ContextWindow: 4096})
	reset := func() {
		s.Timestamp, n.CollectedAt = now, now
		n.RecordDirectRuntime(nil)
	}
	check := func(t *testing.T, current bool) {
		t.Helper()
		cs := pickerCatalog(s, f.rt.Config, f.cfg, now)
		if len(cs) != 2 || cs[0].Disabled || cs[0].Managed == nil || cs[1].Disabled == current {
			t.Fatalf("choices %+v", cs)
		}
		if current {
			if !cs[0].Loaded || !cs[1].Loading || cs[0].Port != 23080 || cs[1].ContextWindow != 4096 {
				t.Fatalf("lost fresh evidence %+v", cs)
			}
			return
		}
		for _, c := range cs {
			if c.Loaded || c.Loading || c.Listed || c.Port != 0 || c.ContextWindow != 0 || len(c.Capabilities) != 0 || c.Managed == nil && c.Endpoint != "" {
				t.Fatalf("stale metadata %+v", c)
			}
		}
	}
	for _, clock := range []struct {
		name  string
		at    *time.Time
		limit time.Duration
	}{
		{"snapshot", &s.Timestamp, models.CoreMaxAge}, {"core", &n.CollectedAt, models.CoreMaxAge}, {"runtime", &n.RuntimeEvidence.ObservedAt, models.RuntimeMaxAge},
	} {
		t.Run(clock.name, func(t *testing.T) {
			reset()
			for _, age := range []time.Duration{clock.limit - time.Nanosecond, clock.limit, clock.limit + time.Nanosecond, -time.Nanosecond} {
				*clock.at = now.Add(-age)
				check(t, age >= 0 && age < clock.limit)
			}
			*clock.at = time.Time{}
			check(t, false)
		})
	}
	reset()
	n.RuntimeEvidence.Coverage = models.RuntimeUnavailable
	check(t, false)
	reset()
	n.Status = models.StatusPartial
	check(t, false)
	n.Status = models.StatusComplete
	n.Resources = nil
	check(t, false)
}

func TestManagedStartupPolicyLoss(t *testing.T) {
	f := pickerPolicy(t, false)
	f.cfg = nil
	n := &f.rt.Snapshot.Nodes[0]
	n.Hostname, _ = os.Hostname()
	previous := probeEndpointFn
	t.Cleanup(func() { probeEndpointFn = previous })
	probes := 0
	probeEndpointFn = func(string) bool { probes++; return true }
	for _, explicit := range []bool{false, true} {
		p := agentStartupBackendParams{Ctx: t.Context(), RT: f.rt, Provider: "auto", StartupRequestedModel: "managed:chat", ExplicitModel: explicit}
		if explicit {
			p.Model = p.StartupRequestedModel
		}
		if _, err := setupAgentStartupBackend(p); err == nil || !strings.Contains(err.Error(), "managed binding") || probes+f.calls+f.opened != 0 {
			t.Fatalf("policy loss: %v probes %d", err, probes)
		}
	}
	if _, _, err := slashModels(f.session, []string{"/model", "managed:chat"}); err == nil || probes+f.calls+f.opened != 0 {
		t.Fatalf("slash selection after policy loss: %v probes %d", err, probes)
	}
	resolve := consultModelResolver(f.session.Runtime)
	if _, _, _, err := resolve(t.Context(), " managed:chat "); err == nil || probes+f.calls+f.opened != 0 {
		t.Fatalf("consult after policy loss: %v probes %d", err, probes)
	}
	f.intact(t)
	got, err := findModelTargetByRef(collectModelChoices(f.rt), "weights")
	if err != nil || got.Managed != nil || !got.Loaded || probes != 1 {
		t.Fatalf("unmanaged control %+v %v probes %d", got, err, probes)
	}
}

func TestManagedStaleStartup(t *testing.T) {
	f := pickerPolicy(t, false)
	n := &f.rt.Snapshot.Nodes[0]
	n.RuntimeEvidence.ObservedAt = time.Now().Add(-models.RuntimeMaxAge)
	prev := modelFromAIRoleFn
	modelFromAIRoleFn = func(string) string { return "" }
	t.Cleanup(func() { modelFromAIRoleFn = prev })
	if got := effectiveStartupRequestedModel("", f.rt); got != "" {
		t.Fatalf("stale warm preference %q", got)
	}
	p := agentStartupBackendParams{Ctx: t.Context(), RT: f.rt, Provider: "auto", StartupRequestedModel: "managed:chat"}
	got, err := setupAgentStartupBackend(p)
	if err != nil || got.ActiveTarget.Managed == nil || got.ActiveTarget.Loaded || got.ActiveTarget.Port != 0 || f.calls != 1 {
		t.Fatalf("configured choice %+v %v", got.ActiveTarget, err)
	}
}

func TestManagedRejoinBeforeActivation(t *testing.T) {
	for _, engine := range []string{"ollama", "llama.cpp"} {
		t.Run(engine, func(t *testing.T) {
			f := pickerPolicy(t, false)
			f.cfg.Bindings[0].Engine = engine
			n := &f.rt.Snapshot.Nodes[0]
			n.ResidentModels[0].Runtime = engine
			selected := f.choice(t)
			other := n.ResidentModels[0]
			other.Port++
			other.ContextWindow = 4096
			other.State = models.ModelCatalogLoading
			n.ResidentModels = append(n.ResidentModels, other)
			row := collectModelChoices(f.rt)[0]
			if !row.Disabled || row.Port != 0 || row.Loaded || row.Loading || row.ContextWindow != 0 {
				t.Fatalf("ambiguous %+v", row)
			}
			if err := switchAgentToModelChoice(f.session, selected); err == nil || f.calls != 0 {
				t.Fatalf("ambiguous switch %v, calls %d", err, f.calls)
			}
			f.intact(t)
			n.RuntimeEvidence.ObservedAt = time.Now().Add(-models.RuntimeMaxAge)
			if err := switchAgentToModelChoice(f.session, selected); err != nil {
				t.Fatal(err)
			}
			got := f.session.ActiveTarget
			if got.Loaded || got.Loading || got.Port != 0 || got.ContextWindow != 0 || f.calls != 1 {
				t.Fatalf("expired %+v calls %d", got, f.calls)
			}
		})
	}
}

func TestManagedConsultWithdrawnDuringBuild(t *testing.T) {
	for _, cancelled := range []bool{true, false} {
		t.Run(fmt.Sprintf("cancelled=%v", cancelled), func(t *testing.T) {
			f := pickerPolicy(t, true)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resolve := consultResolver(func(context.Context) []ModelChoice { return []ModelChoice{f.choice(t)} }, f.session.Runtime, func(target agent.ModelTarget, opts agent.CloudBackendOptions) (agent.ChatBackend, error) {
				backend, err := agent.BuildBackend(target, opts)
				if err != nil {
					t.Fatal(err)
				}
				if cancelled {
					cancel()
				} else {
					f.cfg = nil
				}
				return backend, nil
			})
			backend, id, stop, err := resolve(ctx, "managed:chat")
			if err == nil || backend != nil || id != "" || stop != nil || f.opened != 1 || f.closed != 1 || cancelled && !errors.Is(err, context.Canceled) {
				t.Fatalf("withdrawn route: %q err=%v opened=%d closed=%d", id, err, f.opened, f.closed)
			}
			f.intact(t)
		})
	}
}
