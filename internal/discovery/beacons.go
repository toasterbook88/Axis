package discovery

import (
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

const beaconTTL = 30 * time.Second

type beaconEntry struct {
	node      config.NodeConfig
	expiresAt time.Time
}

type beaconNameClaim struct {
	name     string
	stableID string
}

// BeaconRegistry tracks UDP-discovered nodes from live beacons so a long-lived
// daemon can merge them into later refreshes without reopening the beacon
// listener on every snapshot build.
type BeaconRegistry struct {
	mu        sync.RWMutex
	nodes     map[string]beaconEntry
	claims    map[beaconNameClaim]time.Time
	startedAt time.Time
}

func NewBeaconRegistry() *BeaconRegistry {
	return &BeaconRegistry{
		nodes:  make(map[string]beaconEntry),
		claims: make(map[beaconNameClaim]time.Time),
	}
}

func (r *BeaconRegistry) Snapshot() []config.NodeConfig {
	if r == nil {
		return nil
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	discovered := make(map[string]config.NodeConfig, len(r.nodes))
	for key, entry := range r.nodes {
		discovered[key] = entry.node
	}
	nodes := orderedNodes(discovered)
	if len(nodes) > 0 {
		claims := make(map[string]string)
		now := time.Now().UTC()
		for claim, expiry := range r.claims {
			if now.Before(expiry) {
				models.MergeReservationNameClaim(claims, claim.name, claim.stableID)
			}
		}
		nodes[0].ReservationNameClaims = claims
	}
	return nodes
}

func (r *BeaconRegistry) Reset() bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.startedAt = time.Now().UTC()

	changed := len(r.nodes) > 0 || len(r.claims) > 0
	r.nodes = make(map[string]beaconEntry)
	r.claims = make(map[beaconNameClaim]time.Time)
	return changed
}

func (r *BeaconRegistry) UpdateFromBeacon(b Beacon) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.startedAt.IsZero() {
		r.startedAt = time.Now().UTC()
	}

	projected := beaconNodeConfig(b)
	key := beaconRegistryKey(r.nodes, projected.Name, projected.StableID)
	entry, exists := r.nodes[key]
	now := time.Now().UTC()
	expiry := now.Add(beaconTTL)
	changed := !exists || !sameNodeConfig(entry.node, projected)
	if projected.Name != "" && projected.StableID != "" {
		claim := beaconNameClaim{strings.ToLower(projected.Name), projected.StableID}
		changed = changed || !now.Before(r.claims[claim])
		if r.claims == nil {
			r.claims = make(map[beaconNameClaim]time.Time)
		}
		r.claims[claim] = expiry
	}
	r.nodes[key] = beaconEntry{node: projected, expiresAt: expiry}
	return changed
}

func (r *BeaconRegistry) Freshness(cfg *config.Config, seededCount int) *models.DiscoveryFreshness {
	if r == nil {
		return BuildFreshness("beacon-registry", 0, 0, seededCount, 0, true)
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	expected := beaconWaitDuration(cfg)
	if expected <= 0 {
		return BuildFreshness("beacon-registry", 0, 0, seededCount, len(r.nodes), true)
	}

	startedAt := r.startedAt
	if startedAt.IsZero() {
		return BuildFreshness("beacon-registry", expected, 0, seededCount, len(r.nodes), false)
	}

	observed := time.Since(startedAt)
	completed := observed >= expected
	return BuildFreshness("beacon-registry", expected, observed, seededCount, len(r.nodes), completed)
}

func (r *BeaconRegistry) PruneExpired(now time.Time) bool {
	if r == nil {
		return false
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	pruned := false
	for key, entry := range r.nodes {
		if now.After(entry.expiresAt) {
			delete(r.nodes, key)
			pruned = true
		}
	}
	for claim, expiry := range r.claims {
		if now.After(expiry) {
			delete(r.claims, claim)
			pruned = true
		}
	}
	return pruned
}

func beaconNodeConfig(b Beacon) config.NodeConfig {
	return config.NodeConfig{
		Name:       strings.TrimSpace(b.Name),
		Hostname:   strings.TrimSpace(b.IP),
		StableID:   models.NormalizeStableID(b.StableID),
		SSHUser:    "axis",
		Role:       strings.TrimSpace(b.Role),
		SSHPort:    b.SSHPort,
		TimeoutSec: 10,
	}
}

func beaconRegistryKey(nodes map[string]beaconEntry, name, stableID string) string {
	normalizedStableID := models.NormalizeStableID(stableID)
	if normalizedStableID != "" {
		for key, entry := range nodes {
			if models.NormalizeStableID(entry.node.StableID) == normalizedStableID {
				return key
			}
		}
	}

	trimmedName := strings.TrimSpace(name)
	if trimmedName != "" {
		for key, entry := range nodes {
			if strings.EqualFold(entry.node.Name, trimmedName) {
				return key
			}
		}
	}

	if normalizedStableID != "" {
		return "id:" + normalizedStableID
	}
	return "name:" + strings.ToLower(trimmedName)
}

func sameNodeConfig(a, b config.NodeConfig) bool {
	return a.Name == b.Name &&
		a.Hostname == b.Hostname &&
		a.StableID == b.StableID &&
		a.SSHUser == b.SSHUser &&
		a.Role == b.Role &&
		a.SSHPort == b.SSHPort &&
		a.TimeoutSec == b.TimeoutSec
}
