package execution

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func (p *PreparedExecution) needsRuntime() bool {
	r := p.Requirements
	// Wrapper flags and environment come from detected runtime capabilities.
	// A large CPU-only RAM request does not by itself require a runtime.
	needsRuntime := len(r.RequiredTools) > 0 || len(r.PreferredBackends) > 0 ||
		r.PrefersTurboQuant || r.ContextWindowTokens > 0 || len(p.ExtraEnv) > 0
	switch r.Workload.Class {
	case models.ClassLocalLLMInference, models.ClassLongContextInference, models.ClassLlamaServer, models.ClassAppleIntelligence:
		needsRuntime = true
	}
	return needsRuntime
}

func (p *PreparedExecution) checkEvidence(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	node := &p.TargetNode
	now := time.Now()
	if issue := node.CoreIssue(now); issue != "" {
		return fmt.Errorf("cannot dispatch to %q: %s", node.Name, issue)
	}
	if node.Name == "" || node.Name != p.Result.Node || !node.CapacityEligible() || node.ObservedStableID() != node.ReservationTargetID {
		return fmt.Errorf("cannot dispatch to %q: incomplete or conflicting evidence", node.Name)
	}
	if p.needsRuntime() && !node.RuntimeEvidence.Current(now) {
		return fmt.Errorf("cannot dispatch to %q: current runtime evidence required", node.Name)
	}
	return nil
}

// Bound only the wait for admission. Once launched, the command keeps its
// original caller context and its reservation heartbeat until it exits.
func (p *PreparedExecution) reserve(ctx context.Context, execID string) error {
	if err := p.checkEvidence(ctx); err != nil {
		return err
	}
	node := &p.TargetNode
	until := node.CollectedAt.Add(models.CoreMaxAge)
	if runtimeUntil := node.RuntimeEvidence.ObservedAt.Add(models.RuntimeMaxAge); p.needsRuntime() && runtimeUntil.Before(until) {
		until = runtimeUntil
	}
	wait, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	_, err := p.Ledger.ReserveContext(wait, reservation.Entry{
		ID: execID, Node: node.Name, TargetStableID: node.ReservationTargetID,
		OwnerExecID: execID, OwnerSurface: p.Owner.Surface, OwnerPID: os.Getpid(),
		OwnerOrigin: p.Owner.Origin, RAMMB: p.ReservationMB, Description: p.Request.Description,
		ExpiresAt: time.Now().UTC().Add(5 * time.Minute),
	})
	return err
}
