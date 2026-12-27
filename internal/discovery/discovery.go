// Package discovery is STABLE — configured-node fan-out and optional UDP beacon discovery.
// It is part of the stable operator path.
package discovery

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/multipath"
	"github.com/toasterbook88/axis/internal/transport"
)

const (
	defaultBeaconInterval = 3 * time.Second
	beaconWaitSlack       = 250 * time.Millisecond
	minBeaconWait         = 1 * time.Second
	maxBeaconWait         = 8 * time.Second

	// DefaultDiscoveryCollectTimeout leaves room for multiple waves of
	// maxParallel probes within the overall discovery deadline.
	DefaultDiscoveryCollectTimeout = 12 * time.Second

	// DefaultDiscoveryDialTimeoutSec caps the SSH handshake budget per dial attempt during discovery.
	DefaultDiscoveryDialTimeoutSec = 5
)

var discoveryStartUDP = startUDP
var discoveryBeaconWait = waitForBeaconWindow
var discoveryIsLocalConfig = func(nc config.NodeConfig) bool {
	return nc.IsLocal()
}
var newLocalDiscoveryCollector = func(name, role string, labels map[string]string) facts.Collector {
	return facts.NewLocalCollector(name, role, labels)
}
var newRemoteDiscoveryCollector = func(nc config.NodeConfig) facts.Collector {
	spec := defaultLastGoodCache.DialSpec(nc)
	// SSHDialSpec.Host is PrimaryHostname() (endpoints first, else Hostname),
	// optionally promoted to the last verified configured endpoint in memory.
	exec := transport.NewSSHExecutorFromDial(spec.Host, spec.Port, spec.User, DialTimeoutSec(nc), spec.Fallbacks)
	rc := facts.NewRemoteCollector(nc.Name, nc.Role, spec.Host, exec)
	rc.Labels = nc.Labels
	return rc
}

// DialTimeoutSec is the discovery handshake budget per SSH attempt.
// An explicit dial timeout overrides the cap on legacy and default values.
func DialTimeoutSec(nc config.NodeConfig) int {
	if nc.DialTimeoutSec > 0 {
		return nc.DialTimeoutSec
	}
	return min(nc.EffectiveDialTimeout(), DefaultDiscoveryDialTimeoutSec)
}

// CollectTimeout is the per-node discovery budget, subject to the
// remaining deadline of the overall refresh.
func CollectTimeout(nc config.NodeConfig) time.Duration {
	if nc.CollectTimeoutSec > 0 {
		return time.Duration(nc.CollectTimeoutSec) * time.Second
	}
	sec := nc.EffectiveCollectTimeout()
	if sec > 0 && time.Duration(sec)*time.Second < DefaultDiscoveryCollectTimeout {
		return time.Duration(sec) * time.Second
	}
	return DefaultDiscoveryCollectTimeout
}

// Discover probes all configured nodes concurrently and returns their facts.
// Local node is detected by observed stable identity or hostname/address match
// and uses LocalCollector.
// Remote nodes use SSH-based RemoteCollector.
// Never fails hard — unreachable nodes return StatusUnreachable.
// maxParallel is the maximum number of concurrent SSH probes.
// It prevents goroutine storms when the cluster has many nodes.
const maxParallel = 10

type Result struct {
	Nodes     []models.NodeFacts
	Warnings  []models.Warning
	Freshness *models.DiscoveryFreshness
}

func Discover(ctx context.Context, cfg *config.Config) []models.NodeFacts {
	return DiscoverResult(ctx, cfg).Nodes
}

// DiscoverWithWarnings probes all configured nodes and returns any discovery
// warnings that should be surfaced to operators.
func DiscoverWithWarnings(ctx context.Context, cfg *config.Config) ([]models.NodeFacts, []models.Warning) {
	result := DiscoverResult(ctx, cfg)
	return result.Nodes, result.Warnings
}

// DiscoverResult probes configured nodes and returns the additive structured
// discovery metadata alongside the observed node set.
func DiscoverResult(ctx context.Context, cfg *config.Config) Result {
	return discover(ctx, cfg, nil, true)
}

// DiscoverSeeded probes configured nodes plus long-lived beacon-discovered
// nodes supplied by the caller. Unlike Discover, it does not reopen the UDP
// listener or wait for a fresh beacon accumulation window.
func DiscoverSeeded(ctx context.Context, cfg *config.Config, seeded []config.NodeConfig) []models.NodeFacts {
	return DiscoverSeededResult(ctx, cfg, seeded).Nodes
}

// DiscoverSeededResult probes configured nodes plus long-lived beacon-derived
// nodes supplied by the caller without opening a new UDP accumulation window.
func DiscoverSeededResult(ctx context.Context, cfg *config.Config, seeded []config.NodeConfig) Result {
	return discover(ctx, cfg, seeded, false)
}

// BuildFreshness applies the shared discovery freshness policy used by both
// live UDP discovery windows and long-lived daemon beacon watchers.
func BuildFreshness(source string, expected, observed time.Duration, seededCount, beaconCount int, completed bool) *models.DiscoveryFreshness {
	if expected < 0 {
		expected = 0
	}
	if observed < 0 {
		observed = 0
	}
	if completed && expected > 0 && observed < expected {
		observed = expected
	}
	if expected > 0 && observed > expected {
		observed = expected
	}

	freshness := &models.DiscoveryFreshness{
		Source:           source,
		ExpectedWindowMS: expected.Milliseconds(),
		ObservedWindowMS: observed.Milliseconds(),
		SeededNodeCount:  seededCount,
		BeaconNodeCount:  beaconCount,
		CompletedWindow:  completed,
	}
	if freshness.Warning == "" && expected > 0 && !completed {
		freshness.Warning = fmt.Sprintf("discovery source %s observed only %s of expected %s; results may miss peer nodes",
			source,
			observed.Round(time.Millisecond),
			expected.Round(time.Millisecond),
		)
	}
	return freshness
}

func discover(ctx context.Context, cfg *config.Config, seeded []config.NodeConfig, includeUDP bool) Result {
	discovered := make(map[string]config.NodeConfig)
	var mu sync.Mutex
	result := Result{}
	seededCount := 0
	if cfg != nil {
		seededCount = len(cfg.Nodes)
	}

	// Record the origin before adding any hints. An advertised role or
	// identity does not make a beacon part of the configured roster.
	configured := make(map[string]bool, seededCount)
	for _, n := range cfg.Nodes {
		discovered[n.Name] = n
		configured[n.Name] = true
	}
	for _, n := range seeded {
		mergeDiscoveredNode(discovered, n)
	}

	if includeUDP && cfg.Discovery != nil && cfg.Discovery.Enabled {
		wait := beaconWaitDuration(cfg)
		windowStart := time.Now().UTC()
		window, cancel := context.WithCancel(ctx)
		var join func()
		if window.Err() == nil {
			join = discoveryStartUDP(window, cfg, discovered, &mu)
		}
		completed := discoveryBeaconWait(ctx, wait)
		cancel()
		if join != nil {
			join()
		}
		observed := time.Since(windowStart)
		result.Freshness = BuildFreshness("udp-window", wait, observed, seededCount, 0, completed)
		if !completed && result.Freshness != nil && result.Freshness.Warning != "" {
			result.Warnings = append(result.Warnings, models.Warning{
				Kind:    "discovery",
				Message: result.Freshness.Warning,
			})
		}
	} else {
		// Use a distinct source when the caller supplied beacon-registry nodes
		// so the freshness contract accurately reflects that the node set
		// includes daemon-tracked beacon nodes and not just nodes.yaml contents.
		// seeded is nil for plain DiscoverResult calls without a UDP window.
		source := "static-config"
		if len(seeded) > 0 {
			source = "beacon-registry"
		}
		result.Freshness = BuildFreshness(source, 0, 0, seededCount, 0, true)
	}

	mu.Lock()
	finalNodes := orderedNodes(discovered)
	mu.Unlock()
	if result.Freshness != nil {
		additive := max(len(finalNodes)-seededCount, 0)
		result.Freshness.BeaconNodeCount = additive
	}

	results := make([]models.NodeFacts, len(finalNodes))

	sem := make(chan struct{}, maxParallel)
	var wg sync.WaitGroup
	for i, node := range finalNodes {
		verifiedBy := models.VerifiedByMesh
		if configured[node.Name] {
			verifiedBy = models.VerifiedByConfig
		}
		// A free slot and cancellation can both be ready. Never interpret a
		// successful semaphore send as authority to start another probe.
		if err := ctx.Err(); err != nil {
			results[i] = unprobedNode(node, verifiedBy, err)
			continue
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			results[i] = unprobedNode(node, verifiedBy, ctx.Err())
			continue
		}
		wg.Add(1)
		go func(idx int, nc config.NodeConfig) {
			defer wg.Done()
			defer func() { <-sem }() // release slot

			// Collect budget covers full remote fact gather (bundle or multi-probe).
			// Dial timeout is applied inside the SSH executor handshake.
			nodeCtx, cancel := context.WithTimeout(ctx, CollectTimeout(nc))
			defer cancel()
			if err := nodeCtx.Err(); err != nil {
				results[idx] = unprobedNode(nc, verifiedBy, err)
				return
			}

			var collector facts.Collector
			if discoveryIsLocalConfig(nc) {
				collector = newLocalDiscoveryCollector(nc.Name, nc.Role, nc.Labels)
			} else {
				collector = newRemoteDiscoveryCollector(nc)
			}

			if err := nodeCtx.Err(); err != nil {
				results[idx] = unprobedNode(nc, verifiedBy, err)
				return
			}
			nf, err := collector.Collect(nodeCtx)
			if nf == nil && err == nil {
				err = fmt.Errorf("collector returned no observation")
			}
			if err != nil {
				// Collector itself failed (should not happen, but guard)
				nf = &models.NodeFacts{
					Name:        nc.Name,
					Role:        nc.Role,
					Status:      models.StatusError,
					Error:       err.Error(),
					CollectedAt: time.Now().UTC(),
				}
			}

			if nodeCtx.Err() != nil && nf != nil && nf.Status == models.StatusComplete {
				nf.Status = models.StatusPartial
				if nf.Error == "" {
					nf.Error = nodeCtx.Err().Error()
				}
			}

			if !discoveryIsLocalConfig(nc) {
				connectedTarget := ""
				if nf != nil {
					connectedTarget = nf.ResolvedDialTarget
				}
				defaultLastGoodCache.Record(nc, nf, connectedTarget)
			}

			if nf != nil && nf.Status != models.StatusUnreachable && len(nf.Addresses) > 0 && !models.IsLocalNode(*nf) && nodeCtx.Err() == nil {
				decision := multipath.Probe(nodeCtx, nc.EffectiveSSHPort(), nf.Addresses, nf.SSHTarget, nf.ResolvedDialTarget)
				if decision.SelectedTarget != "" {
					nf.ResolvedDialTarget = decision.SelectedTarget
				}
			}

			// Assign Epistemic identity
			if nf.Epistemic == nil {
				nf.Epistemic = &models.EpistemicState{
					Source:     models.SourceLiveProbe,
					VerifiedBy: verifiedBy,
					Degraded:   nf.Status != models.StatusComplete,
				}
			}

			// Propagate config-driven per-node system reserve into observed facts.
			nf.SystemReserveMB = nc.SystemReserveMB
			nf.ReservationNameClaims = mergeReservationClaims(nc)
			nf.PopulateMemoryMetrics()

			results[idx] = *nf
		}(i, node)
	}

	wg.Wait()
	result.Nodes = results
	return result
}

func unprobedNode(node config.NodeConfig, origin models.VerificationMethod, err error) models.NodeFacts {
	return models.NodeFacts{
		Name:                  node.Name,
		ReservationNameClaims: mergeReservationClaims(node),
		Role:                  node.Role,
		Status:                models.StatusError,
		Error:                 "not probed: " + err.Error(),
		Epistemic:             &models.EpistemicState{VerifiedBy: origin, Degraded: true},
	}
}

func beaconWaitDuration(cfg *config.Config) time.Duration {
	interval := defaultBeaconInterval
	if cfg != nil && cfg.Discovery != nil && cfg.Discovery.BeaconInterval > 0 {
		interval = time.Duration(cfg.Discovery.BeaconInterval) * time.Second
	}

	wait := interval + beaconWaitSlack
	if wait < minBeaconWait {
		return minBeaconWait
	}
	if wait > maxBeaconWait {
		return maxBeaconWait
	}
	return wait
}

func waitForBeaconWindow(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func orderedNodes(discovered map[string]config.NodeConfig) []config.NodeConfig {
	finalNodes := make([]config.NodeConfig, 0, len(discovered))
	for _, nc := range discovered {
		finalNodes = append(finalNodes, nc)
	}

	sort.Slice(finalNodes, func(i, j int) bool {
		if finalNodes[i].Name != finalNodes[j].Name {
			return finalNodes[i].Name < finalNodes[j].Name
		}
		if finalNodes[i].Hostname != finalNodes[j].Hostname {
			return finalNodes[i].Hostname < finalNodes[j].Hostname
		}
		if finalNodes[i].EffectiveSSHPort() != finalNodes[j].EffectiveSSHPort() {
			return finalNodes[i].EffectiveSSHPort() < finalNodes[j].EffectiveSSHPort()
		}
		return finalNodes[i].StableID < finalNodes[j].StableID
	})

	return finalNodes
}
