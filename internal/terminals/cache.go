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

func cacheKey(node, requestedSession string) string {
	return strings.TrimSpace(node) + "|" + strings.TrimSpace(requestedSession)
}

func evictNodeAllSessions(disk *cacheDiskFormat, node string) bool {
	prefix := strings.TrimSpace(node) + "|"
	removed := false
	for k := range disk.Entries {
		if strings.HasPrefix(k, prefix) {
			delete(disk.Entries, k)
			removed = true
		}
	}
	return removed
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
	reqSess := strings.TrimSpace(session)
	reqKey := cacheKey(nodeCfg.Name, reqSess)

	switch {
	case live.HostStatus == HostStatusLive:
		stored := live
		stored.Stale = false
		stored.ErrorCode = ""
		stored.Error = ""
		// If the node identity changed (re-enrolled node name), purge stale entries for this node.
		prefix := strings.TrimSpace(nodeCfg.Name) + "|"
		for k, existing := range disk.Entries {
			if strings.HasPrefix(k, prefix) && existing.NodeIdentity != wantID {
				delete(disk.Entries, k)
			}
		}
		disk.Entries[reqKey] = stored
		if reqSess == "" && stored.Session != "" {
			disk.Entries[cacheKey(nodeCfg.Name, stored.Session)] = stored
		} else if reqSess != "" {
			defKey := cacheKey(nodeCfg.Name, "")
			if defEntry, ok := disk.Entries[defKey]; ok && defEntry.Session == stored.Session {
				disk.Entries[defKey] = stored
			}
		}
		_ = c.writeLocked(disk)
		return live

	case live.HostStatus == HostStatusDisabled || live.ErrorCode == ErrCodePolicyError:
		// Host-wide opt-out or invalid terminals.yaml applies to every session on this host.
		evictNodeAllSessions(disk, nodeCfg.Name)
		_ = c.writeLocked(disk)
		return live

	case live.HostStatus == HostStatusHerdrUnavailable:
		if prev, ok := disk.Entries[reqKey]; ok && prev.Session != "" {
			delete(disk.Entries, cacheKey(nodeCfg.Name, prev.Session))
		}
		delete(disk.Entries, reqKey)
		if live.Session != "" {
			delete(disk.Entries, cacheKey(nodeCfg.Name, live.Session))
		}
		if reqSess != "" {
			defKey := cacheKey(nodeCfg.Name, "")
			if defEntry, ok := disk.Entries[defKey]; ok && defEntry.Session == reqSess {
				delete(disk.Entries, defKey)
			}
		}
		_ = c.writeLocked(disk)
		return live

	case live.HostStatus == HostStatusUnreachable:
		prev, ok := disk.Entries[reqKey]
		if !ok && reqSess == "" {
			prev, ok = disk.Entries[cacheKey(nodeCfg.Name, DefaultSessionName)]
		}
		if ok {
			if prev.NodeIdentity == wantID {
				merged := prev
				merged.HostStatus = HostStatusUnreachable
				merged.Stale = true
				merged.ErrorCode = live.ErrorCode
				merged.Error = live.Error
				return merged
			}
			// Identity changed while unreachable: drop all mismatched cache entries for this node.
			evictNodeAllSessions(disk, nodeCfg.Name)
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
func (c *Cache) ListCached(nodes []config.NodeConfig, session string, now time.Time) (ListResponse, error) {
	reqSess := strings.TrimSpace(session)
	displaySess := reqSess
	if displaySess == "" {
		displaySess = DefaultSessionName
	}
	unlock, err := persist.LockFile(c.Path + ".lock")
	if err != nil {
		return ListResponse{}, errors.New("terminal inventory cache unavailable")
	}
	defer unlock()

	disk, err := c.readLocked()
	if err != nil {
		return ListResponse{}, errors.New("terminal inventory cache unavailable")
	}

	dirty := false
	hosts := make([]HostInventory, 0, len(nodes))
	for _, n := range nodes {
		wantID := ComputeNodeIdentity(n)
		key := cacheKey(n.Name, reqSess)
		entry, ok := disk.Entries[key]
		if !ok && reqSess == "" {
			entry, ok = disk.Entries[cacheKey(n.Name, DefaultSessionName)]
		}
		if !ok {
			hosts = append(hosts, HostInventory{
				Node:         n.Name,
				NodeIdentity: wantID,
				Session:      displaySess,
				HostStatus:   HostStatusCached,
				ObservedAt:   time.Time{},
				Stale:        true,
				Panes:        []PaneSummary{},
			})
			continue
		}
		if entry.NodeIdentity != wantID {
			if evictNodeAllSessions(disk, n.Name) {
				dirty = true
			}
			hosts = append(hosts, HostInventory{
				Node:         n.Name,
				NodeIdentity: wantID,
				Session:      displaySess,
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
	}, nil
}
