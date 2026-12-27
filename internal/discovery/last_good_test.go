package discovery

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
)

type stubDiscoveryCollector struct {
	fn func(context.Context) (*models.NodeFacts, error)
}

func (s stubDiscoveryCollector) Collect(ctx context.Context) (*models.NodeFacts, error) {
	return s.fn(ctx)
}

func testPinnedNode() config.NodeConfig {
	return config.NodeConfig{
		Name:     "edge-1",
		Hostname: "192.0.2.10",
		SSHUser:  "tester",
		StableID: "pin-edge-1",
		Endpoints: []config.NodeEndpoint{
			{Name: "lan", Hostname: "192.0.2.10"},
			{Name: "tailscale", Hostname: "198.51.100.10"},
		},
	}
}

func TestLastGoodCachePromotesVerifiedFallbackAndRetriesAfterTTL(t *testing.T) {
	c := newLastGoodCache()
	now := time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)
	prevNow := lastGoodNow
	prevTTL := lastGoodEndpointTTL
	lastGoodNow = func() time.Time { return now }
	lastGoodEndpointTTL = 10 * time.Minute
	t.Cleanup(func() {
		lastGoodNow = prevNow
		lastGoodEndpointTTL = prevTTL
	})

	nc := testPinnedNode()
	nf := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusComplete,
		ResolvedDialTarget: "198.51.100.10",
		Identity:           &models.NodeIdentity{StableID: "PIN-EDGE-1"},
	}

	c.Record(nc, nf, nf.ResolvedDialTarget)

	got := c.DialSpec(nc)
	if got.Host != "198.51.100.10" {
		t.Fatalf("promoted host = %q, want 198.51.100.10", got.Host)
	}
	if !slices.Equal(got.Fallbacks, []string{"192.0.2.10"}) {
		t.Fatalf("fallbacks = %v, want [192.0.2.10]", got.Fallbacks)
	}

	// After TTL expires, configured order is retried.
	now = now.Add(10 * time.Minute)
	expired := c.DialSpec(nc)
	if expired.Host != "192.0.2.10" {
		t.Fatalf("after TTL host = %q, want configured primary 192.0.2.10", expired.Host)
	}
	if !slices.Equal(expired.Fallbacks, []string{"198.51.100.10"}) {
		t.Fatalf("after TTL fallbacks = %v, want [198.51.100.10]", expired.Fallbacks)
	}
}

func TestLastGoodCacheNeverStoresUnpinnedNode(t *testing.T) {
	c := newLastGoodCache()
	nc := testPinnedNode()
	nc.StableID = ""

	nf := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusComplete,
		ResolvedDialTarget: "198.51.100.10",
		Identity:           &models.NodeIdentity{StableID: "some-id"},
	}
	c.Record(nc, nf, nf.ResolvedDialTarget)

	got := c.DialSpec(nc)
	if got.Host != "192.0.2.10" {
		t.Fatalf("unpinned node must keep configured primary 192.0.2.10, got %q", got.Host)
	}
}

func TestLastGoodCacheRejectsWrongIdentityAndClearsPreviousEntry(t *testing.T) {
	c := newLastGoodCache()
	nc := testPinnedNode()

	// Seed a valid cached fallback first.
	good := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusComplete,
		ResolvedDialTarget: "198.51.100.10",
		Identity:           &models.NodeIdentity{StableID: "pin-edge-1"},
	}
	c.Record(nc, good, good.ResolvedDialTarget)
	if got := c.DialSpec(nc); got.Host != "198.51.100.10" {
		t.Fatalf("expected seeded fallback, got %q", got.Host)
	}

	// Wrong-identity host must not be stored and must clear the prior entry.
	wrong := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusComplete,
		ResolvedDialTarget: "198.51.100.10",
		Identity:           &models.NodeIdentity{StableID: "wrong-host-id"},
	}
	c.Record(nc, wrong, wrong.ResolvedDialTarget)

	got := c.DialSpec(nc)
	if got.Host != "192.0.2.10" {
		t.Fatalf("wrong-identity host must clear cached target, got %q", got.Host)
	}
}

func TestLastGoodCacheDropsOnNonCompleteCollectAndRejectsUnconfiguredTarget(t *testing.T) {
	c := newLastGoodCache()
	nc := testPinnedNode()

	good := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusComplete,
		ResolvedDialTarget: "198.51.100.10",
		Identity:           &models.NodeIdentity{StableID: "pin-edge-1"},
	}
	c.Record(nc, good, good.ResolvedDialTarget)

	// Unreachable or partial collect clears cache.
	failed := &models.NodeFacts{
		Name:               nc.Name,
		Status:             models.StatusUnreachable,
		Error:              "auth rejected (198.51.100.10:22): ...",
		ResolvedDialTarget: "198.51.100.10",
	}
	c.Record(nc, failed, failed.ResolvedDialTarget)
	if got := c.DialSpec(nc); got.Host != "192.0.2.10" {
		t.Fatalf("unreachable collect must clear cached target, got %q", got.Host)
	}

	// Unconfigured IP (not in Endpoints/Hostname) must never be stored.
	c.Record(nc, good, "203.0.113.99")
	if got := c.DialSpec(nc); got.Host != "192.0.2.10" {
		t.Fatalf("unconfigured target must not be stored, got %q", got.Host)
	}
}

func TestDiscoverReusesVerifiedLastGoodEndpointAcrossSweeps(t *testing.T) {
	prevCache := defaultLastGoodCache
	defaultLastGoodCache = newLastGoodCache()
	t.Cleanup(func() { defaultLastGoodCache = prevCache })

	prevLocal := discoveryIsLocalConfig
	prevRemote := newRemoteDiscoveryCollector
	t.Cleanup(func() {
		discoveryIsLocalConfig = prevLocal
		newRemoteDiscoveryCollector = prevRemote
	})

	discoveryIsLocalConfig = func(config.NodeConfig) bool { return false }

	var observedPrimary []string
	newRemoteDiscoveryCollector = func(nc config.NodeConfig) facts.Collector {
		spec := defaultLastGoodCache.DialSpec(nc)
		observedPrimary = append(observedPrimary, spec.Host)
		return stubDiscoveryCollector{
			fn: func(context.Context) (*models.NodeFacts, error) {
				return &models.NodeFacts{
					Name:               nc.Name,
					Role:               nc.Role,
					Status:             models.StatusComplete,
					ResolvedDialTarget: "198.51.100.10",
					Identity:           &models.NodeIdentity{StableID: nc.StableID},
				}, nil
			},
		}
	}

	cfg := &config.Config{Nodes: []config.NodeConfig{testPinnedNode()}}

	// Sweep 1: tries configured primary first, succeeds on fallback 198.51.100.10.
	DiscoverResult(context.Background(), cfg)
	// Sweep 2: promotes verified fallback 198.51.100.10 to primary.
	DiscoverResult(context.Background(), cfg)

	want := []string{"192.0.2.10", "198.51.100.10"}
	if !slices.Equal(observedPrimary, want) {
		t.Fatalf("observed primary dial order = %v, want %v", observedPrimary, want)
	}
}
