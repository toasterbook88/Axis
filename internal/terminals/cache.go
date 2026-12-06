package terminals

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/persist"
)

// CacheFileName is the independent metadata-only terminal freshness cache under ~/.axis/.
const CacheFileName = "terminals-cache.json"

type cacheDiskFormat struct {
	Version int                      `json:"version"`
	Entries map[string]HostInventory `json:"entries"`
}

// Cache manages ~/.axis/terminals-cache.json (metadata only; never terminal content).
type Cache struct {
	Path string
}

// DefaultCachePath returns ~/.axis/terminals-cache.json.
func DefaultCachePath() string {
	return persist.AxisPath(CacheFileName)
}

// NewCache creates a Cache at path (defaulting to ~/.axis/terminals-cache.json).
func NewCache(path string) *Cache {
	if strings.TrimSpace(path) == "" {
		path = DefaultCachePath()
	}
	return &Cache{Path: path}
}

func cacheKey(node, session string) string {
	if strings.TrimSpace(session) == "" {
		session = DefaultSessionName
	}
	return strings.TrimSpace(node) + "|" + strings.TrimSpace(session)
}

func (c *Cache) readLocked() (*cacheDiskFormat, error) {
	data, err := os.ReadFile(c.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &cacheDiskFormat{Version: 1, Entries: map[string]HostInventory{}}, nil
		}
		return nil, fmt.Errorf("read terminals cache: %w", err)
	}
	if len(data) == 0 {
		return &cacheDiskFormat{Version: 1, Entries: map[string]HostInventory{}}, nil
	}
	var disk cacheDiskFormat
	if err := json.Unmarshal(data, &disk); err != nil {
		return nil, fmt.Errorf("decode terminals cache: %w", err)
	}
	if disk.Entries == nil {
		disk.Entries = map[string]HostInventory{}
	}
	return &disk, nil
}

func (c *Cache) writeLocked(disk *cacheDiskFormat) error {
	disk.Version = 1
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal terminals cache: %w", err)
	}
	data = append(data, '\n')
	return persist.WritePrivateFileAtomic(c.Path, data)
}

// Lookup returns the cached HostInventory for (node, session) ONLY if its
// stored NodeIdentity matches ComputeNodeIdentity(nodeCfg). If a node name was
// reassigned to a different host (identity mismatch), it returns (zero, false).
func (c *Cache) Lookup(nodeCfg config.NodeConfig, session string) (HostInventory, bool) {
	unlock, err := persist.LockFile(c.Path + ".lock")
	if err != nil {
		return HostInventory{}, false
	}
	defer unlock()

	disk, err := c.readLocked()
	if err != nil {
		return HostInventory{}, false
	}
	key := cacheKey(nodeCfg.Name, session)
	entry, ok := disk.Entries[key]
	if !ok {
		return HostInventory{}, false
	}
	wantID := ComputeNodeIdentity(nodeCfg)
	if entry.NodeIdentity != wantID {
		// Node re-enrolled / reassigned: purge stale mismatched entry immediately.
		delete(disk.Entries, key)
		_ = c.writeLocked(disk)
		return HostInventory{}, false
	}
	entry.HostStatus = HostStatusCached
	entry.Stale = true
	return entry, true
}

// ReconcileLive updates the cache from a live probe result for nodeCfg and
// returns the effective HostInventory to present to the caller:
//   - live: replaces cached entry.
//   - disabled, herdr_unavailable, or policy_error: clears any previously cached entry.
//   - unreachable: preserves last-known cached panes (when NodeIdentity matches)
//     marked HostStatus="unreachable", Stale=true, keeping the prior ObservedAt.
func (c *Cache) ReconcileLive(nodeCfg config.NodeConfig, session string, live HostInventory) HostInventory {
	wantID := ComputeNodeIdentity(nodeCfg)
	live.Node = nodeCfg.Name
	live.NodeIdentity = wantID
	if live.Session == "" {
		if strings.TrimSpace(session) != "" {
			live.Session = strings.TrimSpace(session)
		} else {
			live.Session = DefaultSessionName
		}
	}

	unlock, err := persist.LockFile(c.Path + ".lock")
	if err != nil {
		return live
	}
	defer unlock()

	disk, err := c.readLocked()
	if err != nil {
		disk = &cacheDiskFormat{Version: 1, Entries: map[string]HostInventory{}}
	}
	key := cacheKey(nodeCfg.Name, live.Session)

	switch {
	case live.HostStatus == HostStatusLive:
		stored := live
		stored.Stale = false
		stored.ErrorCode = ""
		stored.Error = ""
		disk.Entries[key] = stored
		_ = c.writeLocked(disk)
		return live

	case live.HostStatus == HostStatusDisabled || live.HostStatus == HostStatusHerdrUnavailable || live.ErrorCode == ErrCodePolicyError:
		delete(disk.Entries, key)
		_ = c.writeLocked(disk)
		return live

	case live.HostStatus == HostStatusUnreachable:
		if prev, ok := disk.Entries[key]; ok {
			if prev.NodeIdentity == wantID {
				merged := prev
				merged.HostStatus = HostStatusUnreachable
				merged.Stale = true
				merged.ErrorCode = live.ErrorCode
				merged.Error = live.Error
				return merged
			}
			// Identity changed while unreachable: drop mismatched cache.
			delete(disk.Entries, key)
			_ = c.writeLocked(disk)
		}
		live.Stale = true
		return live

	default:
		return live
	}
}

// ListCached returns cached inventories for the given enrolled nodes, skipping
// any entry whose NodeIdentity no longer matches the current NodeConfig.
func (c *Cache) ListCached(nodes []config.NodeConfig, session string, now time.Time) ListResponse {
	if strings.TrimSpace(session) == "" {
		session = DefaultSessionName
	}
	unlock, err := persist.LockFile(c.Path + ".lock")
	if err != nil {
		return ListResponse{ObservedAt: now.UTC(), Hosts: []HostInventory{}}
	}
	defer unlock()

	disk, err := c.readLocked()
	if err != nil {
		return ListResponse{ObservedAt: now.UTC(), Hosts: []HostInventory{}}
	}

	dirty := false
	hosts := make([]HostInventory, 0, len(nodes))
	for _, n := range nodes {
		key := cacheKey(n.Name, session)
		entry, ok := disk.Entries[key]
		if !ok {
			hosts = append(hosts, HostInventory{
				Node:         n.Name,
				NodeIdentity: ComputeNodeIdentity(n),
				Session:      session,
				HostStatus:   HostStatusCached,
				ObservedAt:   time.Time{},
				Stale:        true,
				Panes:        []PaneSummary{},
			})
			continue
		}
		if entry.NodeIdentity != ComputeNodeIdentity(n) {
			delete(disk.Entries, key)
			dirty = true
			hosts = append(hosts, HostInventory{
				Node:         n.Name,
				NodeIdentity: ComputeNodeIdentity(n),
				Session:      session,
				HostStatus:   HostStatusCached,
				ObservedAt:   time.Time{},
				Stale:        true,
				Panes:        []PaneSummary{},
			})
			continue
		}
		entry.HostStatus = HostStatusCached
		entry.Stale = true
		hosts = append(hosts, entry)
	}
	if dirty {
		_ = c.writeLocked(disk)
	}

	sort.Slice(hosts, func(i, j int) bool { return hosts[i].Node < hosts[j].Node })
	return ListResponse{
		ObservedAt: now.UTC(),
		Hosts:      hosts,
	}
}
