package axismcp

import (
	"context"
	"fmt"
	"strings"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/toasterbook88/axis/internal/reservation"
)

// registerReservationReadTools adds read-only ledger list/inspect tools.
// Kept out of triangle.go so hack/verify-doc-facts.sh continues to treat
// every s.AddTool in triangle.go as an advisory lease mutator.
func registerReservationReadTools(s *mcpserver.MCPServer) {
	s.AddTool(
		mcpproto.NewTool(
			"list_reservations",
			mcpproto.WithDescription("List local reservation ledger entries (read-only; does not reclaim stale leases). Optional node filter. Advisory observation of ledger state — not cluster capacity truth."),
			mcpproto.WithReadOnlyHintAnnotation(true),
			mcpproto.WithString(
				"node",
				mcpproto.Description("Optional node name; when set, only reservations on that node are returned"),
			),
		),
		listReservationsTool,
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

func listReservationsTool(ctx context.Context, req mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
	node := strings.TrimSpace(req.GetString("node", ""))

	ledger, err := openLedgerReadOnly(ctx)
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	defer ledger.UnlockFile()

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
