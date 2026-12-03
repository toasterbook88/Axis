package axismcp

import (
	"context"
	mcpproto "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/toasterbook88/axis/internal/execution"
	"time"
)

var collectNetworkAudit = execution.AuditNetwork

func registerNetworkAuditTool(s *mcpserver.MCPServer) {
	s.AddTool(mcpproto.NewTool("axis_network_audit",
		mcpproto.WithDescription("Observe local TCP listener bindings with bounded ss. Wildcard binding does not prove remote reachability or authentication; unknowns remain explicit. No mutation authority."),
		mcpproto.WithReadOnlyHintAnnotation(true),
	), networkAuditTool)
}

func networkAuditTool(ctx context.Context, _ mcpproto.CallToolRequest) (*mcpproto.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	audit, err := collectNetworkAudit(ctx)
	if err != nil {
		return mcpproto.NewToolResultError(err.Error()), nil
	}
	return mcpproto.NewToolResultJSON(audit)
}
