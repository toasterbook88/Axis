//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/toasterbook88/axis/internal/manageddeploy"
)

func TestModelApplyPrintsPartialReceiptAndReturnsFailure(t *testing.T) {
	var output bytes.Buffer
	cmd := modelApplyCmd(func(_ context.Context, plan, decision, signature string) (manageddeploy.ApplyReceipt, error) {
		if plan != "plan" || decision != "decision" || signature != "signature" {
			t.Fatalf("wrong submitted files: %q %q %q", plan, decision, signature)
		}
		return manageddeploy.ApplyReceipt{Stage: manageddeploy.ApplyStartPending,
			Prepared: &manageddeploy.Prepared{OperationID: "example-operation"}, ReservationID: "example-hold"}, manageddeploy.ErrLaunchPending
	})
	cmd.SetOut(&output)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs([]string{"--plan", "plan", "--decision", "decision", "--signature", "signature"})
	if err := cmd.ExecuteContext(t.Context()); !errors.Is(err, manageddeploy.ErrLaunchPending) {
		t.Fatalf("CLI suppressed partial-apply failure: %v", err)
	}
	var receipt manageddeploy.ApplyReceipt
	if err := json.Unmarshal(output.Bytes(), &receipt); err != nil || receipt.Stage != manageddeploy.ApplyStartPending || receipt.ReservationID != "example-hold" {
		t.Fatalf("could not read partial receipt: %s, %v", output.String(), err)
	}
}
