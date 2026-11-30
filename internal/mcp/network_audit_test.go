package axismcp

import (
	"context"
	"errors"
	"testing"
	"time"

	mcpproto "github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/execution"
)

func TestNetworkAuditReadOnlyBounded(t *testing.T) {
	old := collectNetworkAudit
	t.Cleanup(func() { collectNetworkAudit = old })
	collectNetworkAudit = func(ctx context.Context) (execution.NetworkAudit, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 30*time.Second {
			t.Fatal("missing audit deadline")
		}
		return execution.NetworkAudit{Platform: "linux", Unknowns: []string{"remote reachability not observed"}}, nil
	}
	result, err := networkAuditTool(context.Background(), mcpproto.CallToolRequest{})
	if err != nil || result.IsError {
		t.Fatalf("%v %v", result, err)
	}
	s := NewServer(false, "", nil)
	tool := s.GetTool("axis_network_audit")
	if tool == nil {
		t.Fatal("audit not registered")
	}
	if tool.Tool.Annotations.ReadOnlyHint == nil || !*tool.Tool.Annotations.ReadOnlyHint {
		t.Fatal("audit must be read-only")
	}
	for _, name := range []string{"axis_network_apply", "axis_network_keep", "axis_network_rollback"} {
		if s.GetTool(name) != nil {
			t.Fatalf("mutation tool registered: %s", name)
		}
	}
	collectNetworkAudit = func(context.Context) (execution.NetworkAudit, error) {
		return execution.NetworkAudit{}, errors.New("audit unavailable")
	}
	result, err = networkAuditTool(context.Background(), mcpproto.CallToolRequest{})
	if err != nil || !result.IsError {
		t.Fatalf("%v %v", result, err)
	}
}
