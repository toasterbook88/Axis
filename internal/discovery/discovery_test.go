package discovery

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/snapshot"
)

func TestOrderedNodesSortsDeterministically(t *testing.T) {
	discovered := map[string]config.NodeConfig{
		"zeta": {
			Name:     "zeta",
			Hostname: "10.0.0.9",
			SSHPort:  22,
		},
		"alpha": {
			Name:     "alpha",
			Hostname: "10.0.0.2",
			SSHPort:  2222,
		},
		"beta": {
			Name:     "beta",
			Hostname: "10.0.0.3",
			SSHPort:  22,
		},
	}

	nodes := orderedNodes(discovered)

	if len(nodes) != 3 {
		t.Fatalf("expected 3 nodes, got %d", len(nodes))
	}

	if nodes[0].Name != "alpha" || nodes[1].Name != "beta" || nodes[2].Name != "zeta" {
		t.Fatalf("unexpected node order: %#v", nodes)
	}
}

func TestOrderedNodesBreaksTiesByHostnameThenPort(t *testing.T) {
	discovered := map[string]config.NodeConfig{
		"same-a": {
			Name:     "same",
			Hostname: "10.0.0.9",
			SSHPort:  2200,
		},
		"same-b": {
			Name:     "same",
			Hostname: "10.0.0.8",
			SSHPort:  2300,
		},
		"same-c": {
			Name:     "same",
			Hostname: "10.0.0.8",
			SSHPort:  2200,
		},
	}

	nodes := orderedNodes(discovered)

	if len(nodes) != 3 {
		t.Fatalf("expected 3 nodes, got %d", len(nodes))
	}

	if nodes[0].Hostname != "10.0.0.8" || nodes[0].EffectiveSSHPort() != 2200 {
		t.Fatalf("expected first node to have lowest hostname/port tie-break, got %#v", nodes[0])
	}
	if nodes[1].Hostname != "10.0.0.8" || nodes[1].EffectiveSSHPort() != 2300 {
		t.Fatalf("expected second node to retain hostname tie-break with higher port, got %#v", nodes[1])
	}
	if nodes[2].Hostname != "10.0.0.9" {
		t.Fatalf("expected final node to have highest hostname, got %#v", nodes[2])
	}
}

func TestWaitForBeaconWindowReturnsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	if completed := waitForBeaconWindow(ctx, 5*time.Second); completed {
		t.Fatal("expected canceled wait window")
	}

	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expected immediate return on canceled context, got %s", elapsed)
	}
}

func TestWaitForBeaconWindowHonorsDuration(t *testing.T) {
	start := time.Now()
	if completed := waitForBeaconWindow(context.Background(), 20*time.Millisecond); !completed {
		t.Fatal("expected wait window to complete")
	}

	if elapsed := time.Since(start); elapsed < 15*time.Millisecond {
		t.Fatalf("expected wait to honor duration, got %s", elapsed)
	}
}

func TestBeaconWaitDurationDefaultsAndCaps(t *testing.T) {
	tests := []struct {
		name string
		cfg  *config.Config
		want time.Duration
	}{
		{
			name: "nil config uses default interval",
			cfg:  nil,
			want: 3250 * time.Millisecond,
		},
		{
			name: "missing discovery uses default interval",
			cfg:  &config.Config{},
			want: 3250 * time.Millisecond,
		},
		{
			name: "configured interval adjusts wait",
			cfg: &config.Config{
				Discovery: &config.DiscoveryConfig{BeaconInterval: 2},
			},
			want: 2250 * time.Millisecond,
		},
		{
			name: "long interval is capped",
			cfg: &config.Config{
				Discovery: &config.DiscoveryConfig{BeaconInterval: 60},
			},
			want: 8 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := beaconWaitDuration(tt.cfg); got != tt.want {
				t.Fatalf("beaconWaitDuration() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestUniqueCapacityAlternateRoutesAndMissingIdentity(t *testing.T) {
	defer stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })()
	for _, tc := range []struct {
		pin, observed, hint string
		want                int64
	}{
		{"one", " ONE ", "", 8192}, {"one", "", "", 0}, {"one", "other", "", 0}, {"", "", "one", 0}, {"", "", "", 8192},
	} {
		cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "alpha", Hostname: "primary.example.invalid", StableID: tc.pin, Endpoints: []config.NodeEndpoint{{Hostname: "alternate.example.invalid"}}}}}
		restore := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
			return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
				return &models.NodeFacts{Name: nc.Name, CollectedAt: time.Now(), Status: models.StatusComplete, Identity: models.NewNodeIdentity(tc.observed, "fixture"), Resources: &models.Resources{RAMTotalMB: 8192}}, nil
			})
		})
		s := snapshot.Build(DiscoverSeeded(t.Context(), cfg, []config.NodeConfig{{Name: "alpha", StableID: tc.hint}}))
		restore()
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var cached models.ClusterSnapshot
		if err = json.Unmarshal(data, &cached); err != nil {
			t.Fatal(err)
		}
		cached.RecheckCapacity()
		if len(cached.Nodes) != 1 || cached.Summary.TotalRAMMB != tc.want || cached.Nodes[0].CapacityEligible() != (tc.want != 0) {
			t.Fatalf("case %+v: %+v", tc, cached.Summary)
		}
	}
}

func TestDiscoverCollectsLocalAndRemoteNodesInStableOrder(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(nc config.NodeConfig) bool {
		return nc.Hostname == "localhost"
	})
	defer restoreMatch()
	restoreLocal := stubLocalDiscoveryCollector(t, func(name, role string, labels map[string]string) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: name, Role: role, Status: models.StatusComplete}, nil
		})
	})
	defer restoreLocal()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Role: nc.Role, Hostname: nc.Hostname, Status: models.StatusComplete}, nil
		})
	})
	defer restoreRemote()
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	nodes := Discover(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "remote-b", Hostname: "10.0.0.2", Role: "gpu", SSHUser: "axis"},
			{Name: "local-a", Hostname: "localhost", Role: "laptop", SSHUser: "axis"},
		},
	})

	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	if nodes[0].Name != "local-a" || nodes[1].Name != "remote-b" {
		t.Fatalf("expected stable ordered results, got %#v", nodes)
	}
}

func TestDiscoverWrapsCollectorFailuresAsErrorNodes(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(nc config.NodeConfig) bool {
		return nc.Hostname == "localhost"
	})
	defer restoreMatch()
	restoreLocal := stubLocalDiscoveryCollector(t, func(name, role string, labels map[string]string) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return nil, errors.New("local boom")
		})
	})
	defer restoreLocal()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return nil, errors.New("remote boom")
		})
	})
	defer restoreRemote()
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	nodes := Discover(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "local-a", Hostname: "localhost", Role: "laptop", SSHUser: "axis"},
			{Name: "remote-b", Hostname: "10.0.0.2", Role: "gpu", SSHUser: "axis"},
		},
	})

	if len(nodes) != 2 {
		t.Fatalf("expected 2 nodes, got %d", len(nodes))
	}
	for _, node := range nodes {
		if node.Status != models.StatusError {
			t.Fatalf("expected wrapped error status, got %#v", nodes)
		}
		if node.Error == "" {
			t.Fatalf("expected error message on wrapped node, got %#v", node)
		}
	}
}

func TestDiscoverPreservesHealthyNodesWhenOneTimesOut(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(nc config.NodeConfig) bool {
		return nc.Name == "local-healthy"
	})
	defer restoreMatch()

	restoreLocal := stubLocalDiscoveryCollector(t, func(name, role string, labels map[string]string) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{
				Name:        name,
				Role:        role,
				Hostname:    "healthy-host",
				Status:      models.StatusComplete,
				CollectedAt: time.Now().UTC(),
				Resources:   &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 8192},
			}, nil
		})
	})
	defer restoreLocal()

	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(ctx context.Context) (*models.NodeFacts, error) {
			if nc.Name == "remote-hung" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &models.NodeFacts{
				Name:        nc.Name,
				Role:        nc.Role,
				Hostname:    nc.Hostname,
				Status:      models.StatusComplete,
				CollectedAt: time.Now().UTC(),
			}, nil
		})
	})
	defer restoreRemote()

	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	cfg := &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "local-healthy", Hostname: "localhost", Role: "primary"},
			{Name: "remote-hung", Hostname: "10.0.0.99", Role: "worker", CollectTimeoutSec: 1}, // 1s for fast test
		},
	}

	res := DiscoverResult(context.Background(), cfg)
	if len(res.Nodes) != 2 {
		t.Fatalf("expected 2 nodes returned, got %d", len(res.Nodes))
	}

	var healthy, hung *models.NodeFacts
	for i := range res.Nodes {
		if res.Nodes[i].Name == "local-healthy" {
			healthy = &res.Nodes[i]
		}
		if res.Nodes[i].Name == "remote-hung" {
			hung = &res.Nodes[i]
		}
	}

	if healthy == nil || hung == nil {
		t.Fatalf("expected both healthy and hung nodes present in results, got %#v", res.Nodes)
	}

	if healthy.Status != models.StatusComplete {
		t.Errorf("expected healthy node StatusComplete, got %s", healthy.Status)
	}
	if healthy.Resources == nil || healthy.Resources.RAMTotalMB != 16384 {
		t.Errorf("expected healthy node resources preserved, got %#v", healthy.Resources)
	}
	if healthy.Epistemic == nil || healthy.Epistemic.Degraded {
		t.Errorf("expected healthy node not degraded, got %#v", healthy.Epistemic)
	}

	if hung.Status == models.StatusComplete {
		t.Errorf("expected hung node not complete, got %s", hung.Status)
	}
	if hung.Epistemic == nil || !hung.Epistemic.Degraded {
		t.Errorf("expected hung node degraded=true, got %#v", hung.Epistemic)
	}
}

func TestDiscoveryHandshakeBudgets(t *testing.T) {
	for _, tc := range []struct {
		node config.NodeConfig
		want int
	}{
		{config.NodeConfig{}, 5},
		{config.NodeConfig{TimeoutSec: 2}, 2},
		{config.NodeConfig{TimeoutSec: 25}, 5},
		{config.NodeConfig{TimeoutSec: 2, DialTimeoutSec: 15}, 15},
	} {
		if got := DialTimeoutSec(tc.node); got != tc.want {
			t.Errorf("dial budget = %ds, want %ds", got, tc.want)
		}
	}
}

func TestDiscoveryCollectTimeoutHonorsExplicitOverrides(t *testing.T) {
	// Explicit CollectTimeoutSec should be honored without being clamped to DefaultDiscoveryCollectTimeout (12s).
	ncCustom := config.NodeConfig{CollectTimeoutSec: 25}
	if got := CollectTimeout(ncCustom); got != 25*time.Second {
		t.Fatalf("expected explicit CollectTimeoutSec 25s, got %v", got)
	}

	// Explicit shorter CollectTimeoutSec should also be honored.
	ncShort := config.NodeConfig{CollectTimeoutSec: 3}
	if got := CollectTimeout(ncShort); got != 3*time.Second {
		t.Fatalf("expected explicit CollectTimeoutSec 3s, got %v", got)
	}

	// Unconfigured node should fall back to DefaultDiscoveryCollectTimeout (12s),
	// bounding the legacy EffectiveCollectTimeout() default of 45s.
	ncDefault := config.NodeConfig{}
	if got := CollectTimeout(ncDefault); got != DefaultDiscoveryCollectTimeout {
		t.Fatalf("expected unconfigured node to fall back to %v, got %v", DefaultDiscoveryCollectTimeout, got)
	}
}

func TestNewRemoteDiscoveryCollectorHonorsExplicitDialTimeout(t *testing.T) {
	nc := config.NodeConfig{
		Name:           "custom-dial",
		Hostname:       "10.0.0.5",
		DialTimeoutSec: 15,
	}
	collector := newRemoteDiscoveryCollector(nc)
	rc, ok := collector.(*facts.RemoteCollector)
	if !ok {
		t.Fatalf("expected *facts.RemoteCollector, got %T", collector)
	}
	if rc.Hostname != "10.0.0.5" || rc.NodeName != "custom-dial" {
		t.Fatalf("unexpected collector fields: %#v", rc)
	}
}

func TestDiscoverUsesStableIdentityAwareLocalMatcher(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(nc config.NodeConfig) bool {
		return nc.StableID == "abc-123"
	})
	defer restoreMatch()
	restoreLocal := stubLocalDiscoveryCollector(t, func(name, role string, labels map[string]string) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: name, Hostname: "local-collected", Status: models.StatusComplete}, nil
		})
	})
	defer restoreLocal()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Hostname: "remote-collected", Status: models.StatusComplete}, nil
		})
	})
	defer restoreRemote()
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	nodes := Discover(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "local-a", Hostname: "198.51.100.7", StableID: "abc-123", Role: "laptop", SSHUser: "axis"},
		},
	})

	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(nodes))
	}
	if nodes[0].Hostname != "local-collected" {
		t.Fatalf("expected stable identity match to use local collector, got %#v", nodes[0])
	}
}

func TestDiscoverUsesAdaptiveBeaconWindowFromConfig(t *testing.T) {
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()

	var waited time.Duration
	restoreWait := stubDiscoveryBeaconWait(t, func(_ context.Context, d time.Duration) bool {
		waited = d
		return true
	})
	defer restoreWait()

	Discover(context.Background(), &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			BeaconInterval: 2,
		},
	})

	if waited != 2250*time.Millisecond {
		t.Fatalf("Discover() waited %s, want 2250ms", waited)
	}
}

func TestDiscoverWithWarningsReportsEarlyBeaconWindowTermination(t *testing.T) {
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return false })
	defer restoreWait()

	nodes, warnings := DiscoverWithWarnings(context.Background(), &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			BeaconInterval: 2,
		},
	})

	if len(nodes) != 0 {
		t.Fatalf("expected no discovered nodes, got %#v", nodes)
	}
	if len(warnings) != 1 {
		t.Fatalf("expected single discovery warning, got %#v", warnings)
	}
	if warnings[0].Kind != "discovery" {
		t.Fatalf("unexpected warning kind: %#v", warnings[0])
	}
	if !strings.Contains(warnings[0].Message, "observed only") || !strings.Contains(warnings[0].Message, "2.25s") {
		t.Fatalf("unexpected warning message: %q", warnings[0].Message)
	}
}

func TestDiscoverResultIncludesFreshnessForCompletedWindow(t *testing.T) {
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	result := DiscoverResult(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{{Name: "alpha", Hostname: "alpha.internal", SSHUser: "axis"}},
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			BeaconInterval: 2,
		},
	})

	if result.Freshness == nil {
		t.Fatal("expected freshness metadata")
	}
	if result.Freshness.Source != "udp-window" {
		t.Fatalf("freshness source = %q, want udp-window", result.Freshness.Source)
	}
	if !result.Freshness.CompletedWindow {
		t.Fatalf("expected completed window, got %#v", result.Freshness)
	}
	if result.Freshness.ExpectedWindowMS != 2250 || result.Freshness.ObservedWindowMS != 2250 {
		t.Fatalf("unexpected freshness window: %#v", result.Freshness)
	}
	if result.Freshness.SeededNodeCount != 1 {
		t.Fatalf("seeded node count = %d, want 1", result.Freshness.SeededNodeCount)
	}
}

func TestDiscoverWithWarningsOmitsWarningWhenBeaconWindowCompletes(t *testing.T) {
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	_, warnings := DiscoverWithWarnings(context.Background(), &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled: true,
		},
	})
	if len(warnings) != 0 {
		t.Fatalf("expected no discovery warnings, got %#v", warnings)
	}
}

func TestDiscoverSeededSkipsUDPWindowAndIncludesSeededNodes(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })
	defer restoreMatch()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Hostname: nc.Hostname, Status: models.StatusComplete}, nil
		})
	})
	defer restoreRemote()

	var udpCalls, waitCalls int
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {
		udpCalls++
	})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool {
		waitCalls++
		return true
	})
	defer restoreWait()

	nodes := DiscoverSeeded(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "static-node", Hostname: "10.0.0.1", SSHUser: "axis"},
		},
		Discovery: &config.DiscoveryConfig{Enabled: true, BeaconInterval: 2},
	}, []config.NodeConfig{
		{Name: "beacon-node", Hostname: "10.0.0.9", SSHUser: "axis"},
	})

	if udpCalls != 0 || waitCalls != 0 {
		t.Fatalf("expected seeded discovery to skip UDP accumulation, got udp=%d wait=%d", udpCalls, waitCalls)
	}
	if len(nodes) != 2 {
		t.Fatalf("expected 2 discovered nodes, got %d", len(nodes))
	}
	if nodes[0].Name != "beacon-node" || nodes[1].Name != "static-node" {
		t.Fatalf("expected seeded node merge in stable order, got %#v", nodes)
	}
}

func TestDiscoverSeededResultUsesBeaconRegistrySourceWhenExtraNodesPresent(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })
	defer restoreMatch()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Status: models.StatusComplete}, nil
		})
	})
	defer restoreRemote()

	result := DiscoverSeededResult(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "static-node", Hostname: "10.0.0.1", SSHUser: "axis"},
		},
	}, []config.NodeConfig{
		{Name: "beacon-node", Hostname: "10.0.0.9", SSHUser: "axis"},
	})

	if result.Freshness == nil {
		t.Fatal("expected freshness metadata")
	}
	if result.Freshness.Source != "beacon-registry" {
		t.Fatalf("freshness source = %q, want beacon-registry when extra seeded nodes are present", result.Freshness.Source)
	}
	if !result.Freshness.CompletedWindow {
		t.Fatal("expected completed window for seeded discovery")
	}
}

func TestDiscoverResultUsesStaticConfigSourceWithoutUDP(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })
	defer restoreMatch()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Status: models.StatusComplete}, nil
		})
	})
	defer restoreRemote()

	// DiscoverResult with no discovery block — falls through to the static-config path.
	result := DiscoverResult(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{
			{Name: "node-a", Hostname: "10.0.0.1", SSHUser: "axis"},
		},
	})

	if result.Freshness == nil {
		t.Fatal("expected freshness metadata")
	}
	if result.Freshness.Source != "static-config" {
		t.Fatalf("freshness source = %q, want static-config when no UDP discovery", result.Freshness.Source)
	}
	if !result.Freshness.CompletedWindow {
		t.Fatal("expected completed window for static discovery")
	}
}

func TestStartUDPAddsBeaconDiscoveredNode(t *testing.T) {
	port := freeUDPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discovered := map[string]config.NodeConfig{}
	var mu sync.Mutex

	startUDP(ctx, &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			UDPPort:        port,
			BeaconInterval: 60,
			Secret:         "shared",
		},
	}, discovered, &mu)

	b := Beacon{
		Type:      "axis",
		Name:      "beacon-node",
		StableID:  "ABC-123",
		IP:        "10.0.0.9",
		SSHPort:   2200,
		Role:      "worker",
		Timestamp: time.Now().UTC(),
	}
	b.Sig = signBeacon(b, "shared")
	sendBeacon(t, port, b)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		node, ok := discovered["beacon-node"]
		mu.Unlock()
		if ok {
			if node.Hostname != "10.0.0.9" || node.SSHPort != 2200 || node.SSHUser != "axis" || node.StableID != "abc-123" {
				t.Fatalf("unexpected discovered node: %#v", node)
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}

	t.Fatal("expected beacon node to be discovered")
}

func TestStartUDPIgnoresSecretMismatchAndStaleBeacons(t *testing.T) {
	port := freeUDPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discovered := map[string]config.NodeConfig{}
	var mu sync.Mutex

	startUDP(ctx, &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			UDPPort:        port,
			BeaconInterval: 60,
			Secret:         "shared",
		},
	}, discovered, &mu)

	wrongSig := Beacon{
		Type:      "axis",
		Name:      "wrong-secret",
		IP:        "10.0.0.9",
		Timestamp: time.Now().UTC(),
	}
	wrongSig.Sig = signBeacon(wrongSig, "nope") // wrong secret → bad HMAC
	sendBeacon(t, port, wrongSig)

	stale := Beacon{
		Type:      "axis",
		Name:      "stale-node",
		IP:        "10.0.0.10",
		Timestamp: time.Now().UTC().Add(-31 * time.Second),
	}
	stale.Sig = signBeacon(stale, "shared")
	sendBeacon(t, port, stale)

	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(discovered) != 0 {
		t.Fatalf("expected invalid beacons to be ignored, got %#v", discovered)
	}
}

func TestStartUDPDoesNotClobberStaticNode(t *testing.T) {
	port := freeUDPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discovered := map[string]config.NodeConfig{
		"static-node": {Name: "static-node", Hostname: "192.168.1.10", SSHUser: "me", SSHPort: 2222},
	}
	var mu sync.Mutex

	startUDP(ctx, &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			UDPPort:        port,
			BeaconInterval: 60,
		},
	}, discovered, &mu)

	sendBeacon(t, port, Beacon{
		Type:      "axis",
		Name:      "static-node",
		IP:        "10.0.0.99",
		SSHPort:   22,
		Timestamp: time.Now().UTC(),
	})

	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	node := discovered["static-node"]
	mu.Unlock()
	if node.Hostname != "192.168.1.10" || node.SSHUser != "me" || node.SSHPort != 2222 {
		t.Fatalf("expected static node to remain untouched, got %#v", node)
	}
}

func TestStartUDPDoesNotDuplicateStableIDBoundNode(t *testing.T) {
	port := freeUDPPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	discovered := map[string]config.NodeConfig{
		"static-node": {
			Name:     "static-node",
			Hostname: "192.168.1.10",
			StableID: "abc-123",
			SSHUser:  "me",
			SSHPort:  2222,
		},
	}
	var mu sync.Mutex

	startUDP(ctx, &config.Config{
		Discovery: &config.DiscoveryConfig{
			Enabled:        true,
			UDPPort:        port,
			BeaconInterval: 60,
		},
	}, discovered, &mu)

	sendBeacon(t, port, Beacon{
		Type:      "axis",
		Name:      "renamed-node",
		StableID:  "ABC-123",
		IP:        "10.0.0.99",
		SSHPort:   22,
		Timestamp: time.Now().UTC(),
	})

	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(discovered) != 1 {
		t.Fatalf("expected stable-id match to avoid duplicates, got %#v", discovered)
	}
	if _, ok := discovered["renamed-node"]; ok {
		t.Fatalf("expected renamed beacon to merge into existing node, got %#v", discovered)
	}
	node := discovered["static-node"]
	if node.Hostname != "192.168.1.10" || node.SSHUser != "me" || node.SSHPort != 2222 || node.StableID != "abc-123" {
		t.Fatalf("expected static node to remain authoritative, got %#v", node)
	}
}

func TestBeaconRegistryTracksChangesAndPrunesExpired(t *testing.T) {
	registry := NewBeaconRegistry()

	changed := registry.UpdateFromBeacon(Beacon{
		Name:      "beacon-node",
		StableID:  "ABC-123",
		IP:        "10.0.0.9",
		SSHPort:   2200,
		Role:      "worker",
		Timestamp: time.Now().UTC(),
	})
	if !changed {
		t.Fatal("expected first beacon to change registry")
	}

	changed = registry.UpdateFromBeacon(Beacon{
		Name:      "beacon-node",
		StableID:  "abc-123",
		IP:        "10.0.0.9",
		SSHPort:   2200,
		Role:      "worker",
		Timestamp: time.Now().UTC(),
	})
	if changed {
		t.Fatal("expected identical beacon payload to be ignored")
	}

	changed = registry.UpdateFromBeacon(Beacon{
		Name:      "renamed-node",
		StableID:  "abc-123",
		IP:        "10.0.0.11",
		SSHPort:   2200,
		Role:      "worker",
		Timestamp: time.Now().UTC(),
	})
	if !changed {
		t.Fatal("expected changed beacon payload to update registry")
	}

	nodes := registry.Snapshot()
	if len(nodes) != 1 {
		t.Fatalf("expected 1 registry node, got %#v", nodes)
	}
	if nodes[0].Name != "renamed-node" || nodes[0].Hostname != "10.0.0.11" || nodes[0].StableID != "abc-123" {
		t.Fatalf("unexpected registry snapshot: %#v", nodes[0])
	}

	if !registry.PruneExpired(time.Now().UTC().Add(beaconTTL + time.Second)) {
		t.Fatal("expected expired beacon entry to prune")
	}
	if got := registry.Snapshot(); len(got) != 0 {
		t.Fatalf("expected empty registry after prune, got %#v", got)
	}
}

func TestLocalIPFallsBackWhenInterfaceLookupFails(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return nil })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return nil, errors.New("boom")
	})
	defer restore()

	if got := localIP(); got != "127.0.0.1" {
		t.Fatalf("localIP() = %q, want 127.0.0.1", got)
	}
}

func TestLocalIPUsesRouteSourceWhenInterfaceLookupFails(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return net.ParseIP("192.0.2.10") })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return nil, errors.New("boom")
	})
	defer restore()

	if got := localIP(); got != "192.0.2.10" {
		t.Fatalf("localIP() = %q, want 192.0.2.10", got)
	}
}

func TestLocalIPReturnsFirstNonLoopbackIPv4(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return nil })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("10.1.2.3"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "10.1.2.3" {
		t.Fatalf("localIP() = %q, want 10.1.2.3", got)
	}
}

func TestLocalIPSkipsLinkLocalAndPointToPoint(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return nil })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP("169.254.1.1"), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.ParseIP("10.0.0.1"), Mask: net.CIDRMask(30, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "192.0.2.10" {
		t.Fatalf("localIP() = %q, want 192.0.2.10", got)
	}
}

func TestLocalIPPrefersDefaultRouteSource(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return net.ParseIP("192.0.2.20") })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.20"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "192.0.2.20" {
		t.Fatalf("localIP() = %q, want 192.0.2.20", got)
	}
}

func TestLocalIPSkipsNarrowRouteWhenWiderAddressExists(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return net.ParseIP("10.0.0.1") })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("10.0.0.1"), Mask: net.CIDRMask(30, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "192.0.2.10" {
		t.Fatalf("localIP() = %q, want 192.0.2.10", got)
	}
}

func TestLocalIPIgnoresLinkLocalRouteSource(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return net.ParseIP("169.254.1.1") })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("169.254.1.1"), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "192.0.2.10" {
		t.Fatalf("localIP() = %q, want 192.0.2.10", got)
	}
}

func TestKernelRouteSourceIsUsableWhenPresent(t *testing.T) {
	ip := kernelRouteSourceIP()
	if ip == nil {
		t.Skip("no IPv4 default route")
	}
	if !beaconIPv4Usable(ip) {
		t.Fatal("kernel route source is not a beacon candidate")
	}
}

func TestLocalIPKeepsSoleHostRoute(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return nil })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("100.64.0.8"), Mask: net.CIDRMask(32, 32)},
		}, nil
	})
	defer restore()

	if got := localIP(); got != "100.64.0.8" {
		t.Fatalf("localIP() = %q, want 100.64.0.8", got)
	}
}

func TestRefreshBeaconAddressFollowsRouteChange(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return net.ParseIP("192.0.2.20") })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("192.0.2.10"), Mask: net.CIDRMask(24, 32)},
			&net.IPNet{IP: net.ParseIP("192.0.2.20"), Mask: net.CIDRMask(24, 32)},
		}, nil
	})
	defer restore()

	beacon := Beacon{IP: "192.0.2.10"}
	refreshBeaconAddress(&beacon)
	if beacon.IP != "192.0.2.20" {
		t.Fatalf("beacon.IP = %q, want 192.0.2.20", beacon.IP)
	}
}

func TestRefreshBeaconAddressKeepsLastUsableAddress(t *testing.T) {
	defer stubRouteSourceIP(t, func() net.IP { return nil })()
	restore := stubInterfaceAddrs(t, func() ([]net.Addr, error) {
		return nil, errors.New("boom")
	})
	defer restore()

	beacon := Beacon{IP: "192.0.2.10"}
	refreshBeaconAddress(&beacon)
	if beacon.IP != "192.0.2.10" {
		t.Fatalf("beacon.IP = %q, want 192.0.2.10", beacon.IP)
	}
	refreshBeaconAddress(nil)
}

type collectorFunc func(context.Context) (*models.NodeFacts, error)

func (f collectorFunc) Collect(ctx context.Context) (*models.NodeFacts, error) {
	return f(ctx)
}

func stubDiscoveryStartUDP(t *testing.T, fn func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex)) func() {
	t.Helper()
	prev := discoveryStartUDP
	discoveryStartUDP = func(ctx context.Context, cfg *config.Config, nodes map[string]config.NodeConfig, mu *sync.Mutex) func() {
		fn(ctx, cfg, nodes, mu)
		return func() {}
	}
	return func() {
		discoveryStartUDP = prev
	}
}

func stubDiscoveryBeaconWait(t *testing.T, fn func(context.Context, time.Duration) bool) func() {
	t.Helper()
	prev := discoveryBeaconWait
	discoveryBeaconWait = fn
	return func() {
		discoveryBeaconWait = prev
	}
}

func stubDiscoveryIsLocalConfig(t *testing.T, fn func(config.NodeConfig) bool) func() {
	t.Helper()
	prev := discoveryIsLocalConfig
	discoveryIsLocalConfig = fn
	return func() {
		discoveryIsLocalConfig = prev
	}
}

func stubLocalDiscoveryCollector(t *testing.T, fn func(string, string, map[string]string) facts.Collector) func() {
	t.Helper()
	prev := newLocalDiscoveryCollector
	newLocalDiscoveryCollector = fn
	return func() {
		newLocalDiscoveryCollector = prev
	}
}

func stubRemoteDiscoveryCollector(t *testing.T, fn func(config.NodeConfig) facts.Collector) func() {
	t.Helper()
	prev := newRemoteDiscoveryCollector
	newRemoteDiscoveryCollector = fn
	return func() {
		newRemoteDiscoveryCollector = prev
	}
}

func stubInterfaceAddrs(t *testing.T, fn func() ([]net.Addr, error)) func() {
	t.Helper()
	prev := interfaceAddrs
	interfaceAddrs = fn
	return func() {
		interfaceAddrs = prev
	}
}

func stubRouteSourceIP(t *testing.T, fn func() net.IP) func() {
	t.Helper()
	prev := routeSourceIP
	routeSourceIP = fn
	return func() {
		routeSourceIP = prev
	}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func sendBeacon(t *testing.T, port int, beacon Beacon) {
	t.Helper()
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()

	data, err := json.Marshal(beacon)
	if err != nil {
		t.Fatalf("Marshal beacon: %v", err)
	}
	if _, err := conn.Write(data); err != nil {
		t.Fatalf("Write beacon: %v", err)
	}
}

// system_reserve_mb in nodes.yaml is how an operator holds a resident memory
// service's cap out of placement (docs/runbooks/resident-memory-services.md),
// so it must reach the collected facts and their reservable RAM.
func TestDiscoverCopiesSystemReserveIntoFacts(t *testing.T) {
	restoreMatch := stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })
	defer restoreMatch()
	restoreRemote := stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{
				Name:      nc.Name,
				Status:    models.StatusComplete,
				Resources: &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 14000},
			}, nil
		})
	})
	defer restoreRemote()
	restoreUDP := stubDiscoveryStartUDP(t, func(context.Context, *config.Config, map[string]config.NodeConfig, *sync.Mutex) {})
	defer restoreUDP()
	restoreWait := stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })
	defer restoreWait()

	nodes := Discover(context.Background(), &config.Config{
		Nodes: []config.NodeConfig{{Name: "worker", Hostname: "10.0.0.2", SSHUser: "axis", SystemReserveMB: 4096}},
	})

	if len(nodes) != 1 {
		t.Fatalf("expected 1 node, got %d", len(nodes))
	}
	n := nodes[0]
	if n.SystemReserveMB != 4096 || n.Resources.RAMSystemReservedMB != 4096 {
		t.Fatalf("system reserve not copied: facts=%d resources=%d, want 4096", n.SystemReserveMB, n.Resources.RAMSystemReservedMB)
	}
	if got := n.ReservableRAM(); got != 16384-4096 {
		t.Fatalf("ReservableRAM() = %d, want total - system_reserve_mb = %d", got, 16384-4096)
	}
}

// The broadcaster must not pin the source address chosen when its socket was
// opened: after DHCP renewal or an interface change that address can vanish
// and every later beacon would be dropped. An unconnected wildcard socket lets
// the kernel choose the current source on each send.
func TestBeaconSenderIsUnconnectedAndWildcardBound(t *testing.T) {
	conn, err := openBeaconSender()
	if err != nil {
		t.Fatalf("open beacon sender: %v", err)
	}
	defer conn.Close()
	if remote := conn.RemoteAddr(); remote != nil {
		t.Fatalf("beacon sender is connected to %v; each send must choose its own source", remote)
	}
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || !local.IP.IsUnspecified() {
		t.Fatalf("beacon sender is bound to a specific address; want the wildcard")
	}
}

func TestBeaconSenderDeliversEverySend(t *testing.T) {
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	conn, err := openBeaconSender()
	if err != nil {
		t.Fatalf("open beacon sender: %v", err)
	}
	defer conn.Close()
	to := listener.LocalAddr().(*net.UDPAddr)
	for i, payload := range []string{"first", "second"} {
		if err := sendBeaconPacket(conn, []byte(payload), to); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
		_ = listener.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 64)
		n, _, err := listener.ReadFromUDP(buf)
		if err != nil || string(buf[:n]) != payload {
			t.Fatalf("receive %d: got %q, %v; want %q", i, buf[:n], err, payload)
		}
	}
}

func TestDiscoveryKeepsConfiguredIdentitySeparateFromBeacons(t *testing.T) {
	cfg := &config.Config{
		Nodes:     []config.NodeConfig{{Name: "approved", Hostname: "approved.example", SSHUser: "operator"}},
		Discovery: &config.DiscoveryConfig{Enabled: true},
	}
	candidates := []Beacon{
		{Name: "approved", StableID: "claimed-local", Role: "worker", IP: "other.example"},
		{Name: "extra", StableID: "extra-id", Role: "worker", IP: "extra.example"},
	}
	defer stubDiscoveryIsLocalConfig(t, func(nc config.NodeConfig) bool {
		return nc.StableID == "claimed-local"
	})()
	defer stubLocalDiscoveryCollector(t, func(name, _ string, _ map[string]string) facts.Collector {
		t.Errorf("beacon redirected %s to local collection", name)
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) { return &models.NodeFacts{Name: name}, nil })
	})()
	defer stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		if nc.Name == "approved" && (nc.StableID != "" || nc.Hostname != "approved.example" || nc.SSHUser != "operator" || nc.Role != "") {
			t.Errorf("beacon changed configured collector input: %+v", nc)
		}
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{Name: nc.Name, Status: models.StatusComplete}, nil
		})
	})()
	assertOrigin := func(nodes []models.NodeFacts) {
		t.Helper()
		if len(nodes) != 2 || nodes[0].Name != "approved" || nodes[0].Epistemic.VerifiedBy != models.VerifiedByConfig ||
			nodes[1].Name != "extra" || nodes[1].Epistemic.VerifiedBy != models.VerifiedByMesh {
			t.Errorf("beacon role changed configuration attribution: %+v", nodes)
		}
	}
	assertOrigin(DiscoverSeeded(t.Context(), cfg, []config.NodeConfig{beaconNodeConfig(candidates[0]), beaconNodeConfig(candidates[1])}))
	defer stubDiscoveryStartUDP(t, func(_ context.Context, _ *config.Config, nodes map[string]config.NodeConfig, mu *sync.Mutex) {
		mu.Lock()
		defer mu.Unlock()
		for _, b := range candidates {
			mergeBeaconNode(nodes, b)
		}
	})()
	defer stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })()
	assertOrigin(Discover(t.Context(), cfg))
}

func TestDiscoveryPreservesConflictingNameClaimsForAdmission(t *testing.T) {
	defer stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })()
	defer stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{
				Name: nc.Name, Identity: models.NewNodeIdentity("target-a", "fixture"),
				Status: models.StatusComplete,
			}, nil
		})
	})()
	cfg := &config.Config{Nodes: []config.NodeConfig{{Name: "shared", StableID: "target-a", Hostname: "node.example.invalid"}}}
	seed := []config.NodeConfig{{Name: "shared", StableID: "target-b", Hostname: "other.example.invalid"}}
	nodes := DiscoverSeeded(t.Context(), cfg, seed)
	if len(nodes) != 1 || nodes[0].Identity.StableID != "target-a" {
		t.Fatalf("discovery lost the configured target: %+v", nodes)
	}
	if claim, exists := nodes[0].ReservationNameClaims["shared"]; !exists || claim != "" {
		t.Fatalf("discovery discarded the competing name claim: %+v", nodes)
	}
}

func TestBeaconRegistryRetainsUnexpiredConflict(t *testing.T) {
	registry := NewBeaconRegistry()
	registry.UpdateFromBeacon(Beacon{Name: "shared", StableID: "target-a"})
	registry.UpdateFromBeacon(Beacon{Name: "shared", StableID: "target-b"})
	nodes := registry.Snapshot()
	if len(nodes) != 1 {
		t.Fatalf("unexpected registry routes: %+v", nodes)
	}
	if claim, exists := nodes[0].ReservationNameClaims["shared"]; !exists || claim != "" {
		t.Fatalf("beacon registry dropped the unexpired conflicting claim: %+v", nodes)
	}
	for claim := range registry.claims {
		if claim.stableID == "target-a" {
			registry.claims[claim] = time.Now().Add(-time.Second)
		}
	}
	nodes = registry.Snapshot()
	if len(nodes) != 1 || nodes[0].ReservationNameClaims["shared"] != "target-b" {
		t.Fatalf("expired claim still blocks the current owner: %+v", nodes)
	}
}

func TestDiscoverKeepsAlternateAliasClaimsAcrossStableIdentityMerge(t *testing.T) {
	cfg := &config.Config{
		Nodes:     []config.NodeConfig{{Name: "primary", StableID: "target-a", Role: "worker", Hostname: "one.example.invalid"}},
		Discovery: &config.DiscoveryConfig{Enabled: true},
	}
	first := config.NodeConfig{Name: "shared", StableID: "target-a", Hostname: "one.example.invalid"}
	second := config.NodeConfig{Name: "shared", StableID: "target-b", Hostname: "two.example.invalid"}
	defer stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })()
	defer stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
		return collectorFunc(func(context.Context) (*models.NodeFacts, error) {
			return &models.NodeFacts{
				Name: nc.Name, Role: nc.Role, Status: models.StatusComplete,
				Identity: models.NewNodeIdentity(nc.StableID, "fixture"),
			}, nil
		})
	})()
	assertConflict := func(nodes []models.NodeFacts) {
		t.Helper()
		built := snapshot.Build(nodes)
		target, exists := built.ReservationTargets["shared"]
		if len(nodes) != 2 || !exists || target != "" || built.ReservationTargets["primary"] != "target-a" {
			t.Fatalf("suppressed alias claim escaped admission: %+v; nodes=%+v", built.ReservationTargets, nodes)
		}
	}

	assertConflict(DiscoverSeeded(t.Context(), cfg, []config.NodeConfig{first, second}))
	defer stubDiscoveryStartUDP(t, func(_ context.Context, _ *config.Config, discovered map[string]config.NodeConfig, lock *sync.Mutex) {
		lock.Lock()
		defer lock.Unlock()
		for _, candidate := range []config.NodeConfig{first, second} {
			mergeBeaconNode(discovered, Beacon{Name: candidate.Name, StableID: candidate.StableID, IP: candidate.Hostname})
		}
	})()
	defer stubDiscoveryBeaconWait(t, func(context.Context, time.Duration) bool { return true })()
	assertConflict(Discover(t.Context(), cfg))
}
