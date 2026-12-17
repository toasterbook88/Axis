package axismcp

import (
	"context"
	"errors"
	"sync"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

type mcpCacheEntry struct {
	snapshot *models.ClusterSnapshot
	state    *state.ClusterState
	hasState bool
	cachedAt time.Time
}

type SessionCache struct {
	mu        sync.Mutex
	entries   map[string]*mcpCacheEntry
	ttl       time.Duration
	useCache  bool
	cacheAddr string
	now       func() time.Time
}

func NewSessionCache(ttl time.Duration, useCache bool, cacheAddr string) *SessionCache {
	return &SessionCache{
		entries:   make(map[string]*mcpCacheEntry),
		ttl:       ttl,
		now:       time.Now,
		useCache:  useCache,
		cacheAddr: cacheAddr,
	}
}

func (c *SessionCache) GetSnapshot(ctx context.Context, sessionID string) (*models.ClusterSnapshot, error) {
	snap, _, err := c.get(ctx, sessionID, false)
	return snap, err
}

func (c *SessionCache) GetPlacementInputs(ctx context.Context, sessionID string) (*models.ClusterSnapshot, *state.ClusterState, error) {
	return c.get(ctx, sessionID, true)
}

func (c *SessionCache) get(ctx context.Context, sessionID string, placement bool) (*models.ClusterSnapshot, *state.ClusterState, error) {
	c.mu.Lock()
	entry := c.entries[sessionID]
	if entry == nil {
		// The pointer identifies this session even on its first miss. Removing
		// it fences outstanding loads, including reuse of the same session ID.
		entry = &mcpCacheEntry{}
		c.entries[sessionID] = entry
	}
	c.mu.Unlock()

	// Entries are immutable once installed. State is shared read-only.
	if entry.snapshot != nil && (!placement || entry.hasState) && c.now().Sub(entry.cachedAt) < c.ttl {
		return c.sessionView(entry.snapshot), entry.state, nil
	}

	var snap *models.ClusterSnapshot
	var st *state.ClusterState
	var err error
	if placement {
		snap, st, err = currentPlacementInputs(ctx, c.useCache, c.cacheAddr)
	} else {
		snap, err = currentSnapshot(ctx, c.useCache, c.cacheAddr)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		c.mu.Lock()
		if entry.snapshot == nil && c.entries[sessionID] == entry {
			delete(c.entries, sessionID)
		}
		c.mu.Unlock()
		return nil, nil, err
	}

	next := &mcpCacheEntry{
		snapshot: daemon.CloneSnapshot(snap),
		state:    st, hasState: placement, cachedAt: c.now(),
	}
	c.mu.Lock()
	if c.entries[sessionID] != entry {
		c.mu.Unlock()
		return nil, nil, errors.New("snapshot superseded during cache load")
	}
	c.entries[sessionID] = next
	c.mu.Unlock()
	return c.sessionView(next.snapshot), next.state, nil
}

func (c *SessionCache) sessionView(snap *models.ClusterSnapshot) *models.ClusterSnapshot {
	view := daemon.CloneSnapshot(snap)
	view.ProjectEvidence(c.now())
	return view
}

func (c *SessionCache) InvalidateAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*mcpCacheEntry)
}

func (c *SessionCache) Invalidate(sessionID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, sessionID)
}

func GetSessionID(ctx context.Context) string {
	session := mcpserver.ClientSessionFromContext(ctx)
	if session != nil {
		return session.SessionID()
	}
	return "global"
}
