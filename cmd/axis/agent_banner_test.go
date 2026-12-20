package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/toasterbook88/axis/internal/mcpclient"
)

// The session banner must name cluster mode instead of falling through to
// the strict or auto-approve wording, with or without --auto-approve.
func TestPrintAgentSessionDetailsNamesClusterMode(t *testing.T) {
	for _, autoApprove := range []bool{false, true} {
		var buf bytes.Buffer
		printAgentSessionDetails(&buf, ModelChoice{Model: "m"}, autoApprove, "cluster", 0, 10)
		got := buf.String()
		if !strings.Contains(got, "Autonomy: cluster") {
			t.Fatalf("auto-approve=%v: banner does not name cluster mode: %q", autoApprove, got)
		}
		if strings.Contains(got, "Strict Operator Approval") || strings.Contains(got, "Auto-Approve safe") {
			t.Fatalf("auto-approve=%v: banner fell through to non-cluster wording: %q", autoApprove, got)
		}
	}
}

func TestAgentIntroCountsSuccessfulHandshakes(t *testing.T) {
	reg := mcpclient.NewRegistry()
	check := func(want string) {
		t.Helper()
		var b bytes.Buffer
		writeAgentREPLIntro(agentREPLConfig{ErrOut: &b, MCPRegistry: reg})
		if !strings.Contains(b.String(), want) {
			t.Fatalf("want %q in %q", want, b.String())
		}
	}
	check("None connected")
	reg.Add(&mcpclient.ServerConnection{Name: "failed", Err: errors.New("refused")})
	check("None connected")
	reg.Add(&mcpclient.ServerConnection{Name: "ready", InitResult: &mcp.InitializeResult{}})
	check("1 connected")
}
