package axismcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

const maxLeaseSeconds = int64(reservation.MaxLeaseTTL / time.Second)

func registerTriangleTools(s *mcpserver.MCPServer, useCache bool, cacheAddr string) {
	s.AddTool(
		mcpproto.NewTool(
			"triangle_request_lease",
			mcpproto.WithDescription("Request a resource lease on a specific node. Policy is advisory, but the write is real local ledger state (not an execution bypass)."),
			mcpproto.WithDestructiveHintAnnotation(true),
			mcpproto.WithString(
				"node",
				mcpproto.Required(),
				mcpproto.Description("Target node name for the reservation"),
			),
			mcpproto.WithString(
				"owner_exec_id",
				mcpproto.Required(),
				mcpproto.Description("Unique crew/execution session ID"),
			),
			mcpproto.WithString(
				"owner_surface",
				mcpproto.Required(),
				mcpproto.Description("Name of the agent or surface requesting the lease (e.g., 'Grok', 'Hermes')"),
			),
			mcpproto.WithInteger(
				"ram_mb",
				mcpproto.Required(),
				mcpproto.Description("Amount of RAM in MB to reserve"),
			),
			mcpproto.WithString(
				"id",
				mcpproto.Description("Single-use reservation ID. If omitted, identical requests share one intent. Supply a fresh ID for new work."),
			),
			mcpproto.WithInteger(
				"vram_mb",
				mcpproto.Description("Ordinary leases are RAM-only. Omit this field or pass zero."),
			),
			mcpproto.WithInteger(
				"duration_seconds",
				mcpproto.Min(0),
				mcpproto.Max(maxLeaseSeconds),
				mcpproto.Description(fmt.Sprintf("Optional lease duration in seconds, 0–%d (%d h). 0 or omitted gives the 120 s default. Heartbeats do not extend it; request a new lease with a fresh id for longer work.", maxLeaseSeconds, reservation.MaxLeaseTTL/time.Hour)),
			),
			mcpproto.WithString(
				"description",
				mcpproto.Description("Optional descriptive purpose for the lease"),
			),
		),
		func(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
			return triangleRequestLeaseTool(ctx, req, useCache, cacheAddr)
		},
	)

	s.AddTool(
		mcpproto.NewTool(
			"triangle_release_lease",
			mcpproto.WithDescription("Release an active resource lease. Policy is advisory, but the write removes real local ledger state."),
			mcpproto.WithDestructiveHintAnnotation(true),
			mcpproto.WithString(
				"id",
				mcpproto.Required(),
				mcpproto.Description("The reservation ID to release"),
			),
		),
		func(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
			return triangleReleaseLeaseTool(ctx, req)
		},
	)

	s.AddTool(
		mcpproto.NewTool(
			"triangle_heartbeat_lease",
			mcpproto.WithDescription("Refresh liveness for an active lease. Does not extend its expiry. Loads the ledger without reclaiming stale or expired siblings."),
			mcpproto.WithDestructiveHintAnnotation(false),
			mcpproto.WithString(
				"id",
				mcpproto.Required(),
				mcpproto.Description("The reservation ID to heartbeat"),
			),
		),
		func(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
			return triangleHeartbeatLeaseTool(ctx, req)
		},
	)
}

// Zero must have a zero significand, regardless of its exponent. Converting
// to float64 first would accept nonzero values that underflow (e.g. 1e-400).
var zeroVRAM = regexp.MustCompile(`^-?0(\.0+)?([eE][+-]?[0-9]+)?$`)

func triangleRequestLeaseTool(ctx context.Context, req mcpproto.CallToolRequest, useCache bool, cacheAddr string) (*mcpproto.CallToolResult, error) {
	node, err := req.RequireString("node")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	ownerExecID, err := req.RequireString("owner_exec_id")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	ownerSurface, err := req.RequireString("owner_surface")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	var args map[string]json.RawMessage
	if err := req.BindArguments(&args); err != nil {
		return mcpproto.NewToolResultError("invalid lease arguments"), nil
	}
	if v, ok := args["vram_mb"]; ok && !zeroVRAM.Match(v) {
		return mcpproto.NewToolResultError("ordinary leases require zero VRAM"), nil
	}
	// Lossy getters can turn malformed fields into a different anonymous
	// intent. Decode the values exactly before applying any defaults.
	var ramMB, durationSeconds int64
	var id, description string
	for name, dst := range map[string]any{"id": &id, "description": &description, "ram_mb": &ramMB, "duration_seconds": &durationSeconds} {
		if v, ok := args[name]; ok && (string(v) == "null" || json.Unmarshal(v, dst) != nil) {
			return mcpproto.NewToolResultError("invalid lease field: " + name), nil
		}
	}
	if ramMB <= 0 {
		return mcpproto.NewToolResultError("ram_mb must be a positive integer"), nil
	}
	if durationSeconds < 0 || durationSeconds > maxLeaseSeconds {
		return mcpproto.NewToolResultError(fmt.Sprintf("duration_seconds must be between 0 and %d", maxLeaseSeconds)), nil
	}
	if durationSeconds == 0 {
		durationSeconds = 120 // Default to 2 minutes
	}

	// Observe before asking for the writer lock. The general live runtime
	// also loads a ledger and can reclaim leases, so use discovery alone.
	var snap *models.ClusterSnapshot
	if useCache {
		snap, err = currentSnapshot(ctx, true, cacheAddr)
	} else {
		observeCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		snap, err = runtimectx.ObserveCapacity(observeCtx)
		if err == nil {
			err = observeCtx.Err()
		}
		cancel()
	}
	if err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to get cluster snapshot: %v", err)), nil
	}

	threshold := 30 * time.Second
	if val := os.Getenv("AXIS_LEASE_STALENESS_THRESHOLD"); val != "" {
		if d, err := time.ParseDuration(val); err == nil {
			threshold = d
		}
	}

	entry := reservation.Entry{
		ID:           id,
		Node:         node,
		OwnerExecID:  ownerExecID,
		OwnerSurface: ownerSurface,
		RAMMB:        ramMB,
		Description:  description,
	}

	reserved, err := reservation.ReserveFromSnapshot(ctx, entry, snap, threshold, time.Duration(durationSeconds)*time.Second)
	if err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("reservation failed: %v", err)), nil
	}

	return mcpproto.NewToolResultJSON(reserved)
}

func triangleReleaseLeaseTool(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}

	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)

	// Lock Transaction
	if err := ledger.LockFile(ctx); err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to acquire ledger lock: %v", err)), nil
	}
	defer ledger.UnlockFile()

	// Release reloads under this lock. A preflight Load would sweep
	// unrelated entries even when this ID is already absent.
	if err := ledger.Release(id); err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to release lease: %v", err)), nil
	}

	return mcpproto.NewToolResultJSON(map[string]any{
		"success": true,
		"id":      id,
	})
}

func triangleHeartbeatLeaseTool(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}

	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)

	// Lock Transaction
	if err := ledger.LockFile(ctx); err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to acquire ledger lock: %v", err)), nil
	}
	defer ledger.UnlockFile()

	// LoadReadOnly: do not reclaim unrelated stale/expired entries before the
	// heartbeat write. Matches destructiveHint=false (liveness refresh only).
	if err := ledger.LoadReadOnly(); err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to load ledger: %v", err)), nil
	}

	if err := ledger.Heartbeat(id); err != nil {
		return mcpproto.NewToolResultError(fmt.Sprintf("failed to heartbeat lease: %v", err)), nil
	}

	return mcpproto.NewToolResultJSON(map[string]any{
		"success": true,
		"id":      id,
	})
}
