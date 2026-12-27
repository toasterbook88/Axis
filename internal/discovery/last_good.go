package discovery

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
)

const defaultLastGoodEndpointTTL = 10 * time.Minute

var (
	defaultLastGoodCache = newLastGoodCache()
	lastGoodEndpointTTL  = defaultLastGoodEndpointTTL
	lastGoodNow          = time.Now
)

type lastGoodEntry struct {
	target   string
	stableID string
	storedAt time.Time
}

// lastGoodCache keeps an in-memory map of node name -> last working configured
// dial endpoint so subsequent sweeps try the working address first without
// burning the dial timeout on a stale primary address. Entries are only stored
// after a complete collect whose observed stable_id matches the configured pin,
// are dropped on any failure or mismatch, and expire periodically so the
// configured primary order is retried.
type lastGoodCache struct {
	mu      sync.RWMutex
	entries map[string]lastGoodEntry
}

func newLastGoodCache() *lastGoodCache {
	return &lastGoodCache{
		entries: make(map[string]lastGoodEntry),
	}
}

func (c *lastGoodCache) DialSpec(nc config.NodeConfig) config.SSHDialSpec {
	spec := nc.SSHDialSpec()
	pinned := strings.TrimSpace(nc.StableID)
	if c == nil || pinned == "" || len(spec.Fallbacks) == 0 {
		return spec
	}

	c.mu.RLock()
	entry, ok := c.entries[nc.Name]
	c.mu.RUnlock()
	if !ok {
		return spec
	}

	if !strings.EqualFold(entry.stableID, pinned) || lastGoodNow().Sub(entry.storedAt) >= lastGoodEndpointTTL {
		c.Forget(nc.Name)
		return spec
	}

	if entry.target == spec.Host {
		return spec
	}

	idx := slices.Index(spec.Fallbacks, entry.target)
	if idx < 0 {
		c.Forget(nc.Name)
		return spec
	}

	reordered := make([]string, 0, len(spec.Fallbacks))
	reordered = append(reordered, spec.Host)
	for i, fb := range spec.Fallbacks {
		if i == idx {
			continue
		}
		reordered = append(reordered, fb)
	}
	spec.Host = entry.target
	spec.Fallbacks = reordered
	return spec
}

func (c *lastGoodCache) Record(nc config.NodeConfig, nf *models.NodeFacts, connectedTarget string) {
	if c == nil {
		return
	}
	pinned := strings.TrimSpace(nc.StableID)
	if pinned == "" || nf == nil || nf.Status != models.StatusComplete || nf.Identity == nil {
		c.Forget(nc.Name)
		return
	}
	if !strings.EqualFold(strings.TrimSpace(nf.Identity.StableID), pinned) {
		c.Forget(nc.Name)
		return
	}

	target := strings.TrimSpace(connectedTarget)
	if target == "" {
		c.Forget(nc.Name)
		return
	}

	spec := nc.SSHDialSpec()
	if target != spec.Host && !slices.Contains(spec.Fallbacks, target) {
		c.Forget(nc.Name)
		return
	}

	c.mu.Lock()
	c.entries[nc.Name] = lastGoodEntry{
		target:   target,
		stableID: pinned,
		storedAt: lastGoodNow(),
	}
	c.mu.Unlock()
}

func (c *lastGoodCache) Forget(name string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	delete(c.entries, name)
	c.mu.Unlock()
}
