package axismcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

// registerReservationReadTools adds read-only ledger list/inspect tools.
// Kept out of triangle.go so hack/verify-doc-facts.sh continues to treat
// every s.AddTool in triangle.go as an advisory lease mutator.
func registerReservationReadTools(s *mcpserver.MCPServer, cache *SessionCache) {
	s.AddTool(
		mcpproto.NewTool(
			"list_reservations",
			mcpproto.WithDescription("List local reservation ledger entries (read-only; does not reclaim stale leases). Filter and global summary follow the verified charge owner when available. Entries retain their recorded node. Advisory observation of ledger state — not cluster capacity truth."),
			mcpproto.WithReadOnlyHintAnnotation(true),
			mcpproto.WithString(
				"node",
				mcpproto.Description("Exact charge owner name, falling back to the recorded name without current evidence"),
			),
		),
		func(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
			return listReservationsTool(ctx, req, cache)
		},
	)

	s.AddTool(
		mcpproto.NewTool(
			"inspect_reservation",
			mcpproto.WithDescription("Inspect one local reservation ledger entry by id (read-only; does not reclaim stale leases). Returns the on-disk entry even when stale or expired."),
			mcpproto.WithReadOnlyHintAnnotation(true),
			mcpproto.WithString(
				"id",
				mcpproto.Required(),
				mcpproto.Description("Reservation id"),
			),
		),
		inspectReservationTool,
	)
}

func openLedgerReadOnly(ctx context.Context) (*reservation.Ledger, error) {
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if err := ledger.LockFile(ctx); err != nil {
		return nil, fmt.Errorf("failed to acquire ledger lock: %w", err)
	}
	if err := ledger.LoadReadOnly(); err != nil {
		ledger.UnlockFile()
		return nil, fmt.Errorf("failed to load ledger: %w", err)
	}
	return ledger, nil
}

// A normal session miss would run discovery and load a writable ledger.
// Only use observations already available to this reader.
func (c *SessionCache) reservationSnapshot(ctx context.Context) *models.ClusterSnapshot {
	if c.useCache {
		fetchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		snap, _, err := fetchCachedSnapshot(fetchCtx, c.cacheAddr)
		if err != nil || fetchCtx.Err() != nil {
			return nil
		}
		return snap
	}
	id := GetSessionID(ctx)
	c.mu.Lock()
	entry := c.entries[id]
	c.mu.Unlock()
	if entry != nil && entry.snapshot != nil && models.EvidenceCurrent(entry.cachedAt, c.now(), c.ttl) {
		return entry.snapshot // immutable session record
	}
	path := daemon.DefaultSnapshotPath()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	data, err := os.ReadFile(path)
	var snap models.ClusterSnapshot
	if err != nil || json.Unmarshal(data, &snap) != nil {
		return nil
	}
	return &snap
}

func listingIdentities(snap *models.ClusterSnapshot, now time.Time) []models.NodeFacts {
	if snap == nil || !models.EvidenceCurrent(snap.Timestamp, now, models.CoreMaxAge) ||
		(snap.Publication != nil && snap.Publication.Ledger.Isolated) {
		return nil
	}
	// Keep every row for SetNodeLimits to classify conflicts, including
	// expired duplicates. A list needs identity evidence alone, so never
	// import capacity or allow an expired row to establish ownership.
	rows := slices.Clone(snap.Nodes)
	for i := range rows {
		rows[i].Resources = nil
		if !models.EvidenceCurrent(rows[i].CollectedAt, now, models.CoreMaxAge) {
			rows[i].Status = models.StatusPartial
		}
	}
	return rows
}

func listReservationsTool(ctx context.Context, req mcpproto.CallToolRequest, cache *SessionCache) (*mcpproto.CallToolResult, error) {
	node := strings.TrimSpace(req.GetString("node", ""))

	snap := cache.reservationSnapshot(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ledger, err := openLedgerReadOnly(ctx)
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	defer ledger.UnlockFile()

	ledger.SetNodeLimits(listingIdentities(snap, cache.now()))
	var entries []reservation.Entry
	if node != "" {
		entries = ledger.EntriesForNode(node)
	} else {
		entries = ledger.Entries()
	}

	return mcpproto.NewToolResultJSON(map[string]any{
		"entries": entries,
		"summary": ledger.Summary(),
		"node":    node,
	})
}

func inspectReservationTool(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return mcpproto.NewToolResultError("id is required"), nil
	}

	ledger, err := openLedgerReadOnly(ctx)
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	defer ledger.UnlockFile()

	for _, e := range ledger.Entries() {
		if e.ID == id {
			return mcpproto.NewToolResultJSON(e)
		}
	}
	return mcpproto.NewToolResultError(fmt.Sprintf("reservation %q not found", id)), nil
}
