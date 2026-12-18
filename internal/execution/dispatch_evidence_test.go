package execution

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func dispatchNode() models.NodeFacts {
	return models.NodeFacts{
		Name: "worker", Hostname: "localhost", Status: models.StatusComplete,
		Identity:  models.NewNodeIdentity("one", "fixture"),
		Resources: &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 12288},
		Tools:     []models.ToolInfo{{Name: "go"}, {Name: "git"}},
	}
}

func TestExecutionRejectsUnprovenCore(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for name, mutate := range map[string]func(*models.NodeFacts){
		"missing":    func(n *models.NodeFacts) { n.CollectedAt = time.Time{}; n.RuntimeEvidence = models.RuntimeEvidence{} },
		"expired":    func(n *models.NodeFacts) { n.CollectedAt = time.Now().Add(-models.CoreMaxAge) },
		"future":     func(n *models.NodeFacts) { n.CollectedAt = time.Now().Add(time.Minute) },
		"incomplete": func(n *models.NodeFacts) { n.Resources.RAMTotalMB = 0 },
		"unbound":    func(n *models.NodeFacts) { n.ReservationTargetID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
			mutate(&rt.Snapshot.Nodes[0])
			rt.Snapshot.Timestamp = time.Now()
			for _, pin := range []string{"", "worker"} {
				_, err := PrepareGuardedExecution(t.Context(), rt, GuardedExecutionRequest{
					Description: "echo ok", Mode: ModeExec, Confirm: ConfirmWord, RequestedNode: pin,
				})
				if err == nil {
					t.Fatalf("prepared with invalid evidence (pin %q)", pin)
				}
			}
		})
	}
}

func TestExecutionDoesNotReviveRuntime(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
	n := &rt.Snapshot.Nodes[0]
	n.RuntimeEvidence.ObservedAt = time.Now().Add(-models.RuntimeMaxAge)
	req := GuardedExecutionRequest{Description: "go build ./...", RequestedNode: "worker", Mode: ModeExec, Confirm: ConfirmWord}
	if _, err := PrepareGuardedExecution(t.Context(), rt, req); err == nil {
		t.Fatal("accepted expired tools")
	}
	req.Description = "echo ok"
	prepared, err := PrepareGuardedExecution(t.Context(), rt, req)
	if err != nil || len(prepared.TargetNode.Tools) != 0 || len(n.Tools) != 2 {
		t.Fatalf("CPU-only projection changed the source or reused tools: error %v projected %v raw %v", err, prepared.TargetNode.Tools, n.Tools)
	}
}

func TestExecutionChecksEvidenceAfterReservation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var ran bool
	oldShell, oldStream := RunLocalShell, StreamLocalShell
	RunLocalShell = func(context.Context, string, []string) ([]byte, int64, error) { ran = true; return nil, 0, nil }
	StreamLocalShell = func(context.Context, string, []string, io.Writer, io.Writer) (int64, error) {
		ran = true
		return 0, nil
	}
	t.Cleanup(func() { RunLocalShell, StreamLocalShell = oldShell, oldStream })
	synctest.Test(t, func(t *testing.T) {
		rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
		rt.Snapshot.Nodes[0].RuntimeEvidence.ObservedAt = time.Now().Add(-models.RuntimeMaxAge + time.Second)
		reserved := false
		result, err := RunGuarded(t.Context(), rt, GuardedExecutionRequest{
			Description: "go build ./...", Mode: ModeExec, Confirm: ConfirmWord,
			OnStateChange: func(_ context.Context, trigger string, _ GuardedExecutionResult) {
				if trigger == StateChangeExecutionReserved {
					reserved = true
					time.Sleep(time.Second) // Advance the synthetic clock to the exact runtime deadline.
				}
			},
		})
		if !reserved || err == nil || !strings.Contains(result.Error, "runtime") || ran || len(rt.Ledger.Entries()) != 0 {
			t.Fatalf("reserved=%t ran=%t entries=%v error=%v result=%+v", reserved, ran, rt.Ledger.Entries(), err, result)
		}
	})
}

func TestExecutionEvidenceBoundsReservationWait(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
		// The tool deadline is earlier than both the core deadline and the
		// normal lock timeout. Contention must respect this earlier deadline.
		rt.Snapshot.Nodes[0].RuntimeEvidence.ObservedAt = time.Now().Add(-models.RuntimeMaxAge + 50*time.Millisecond)
		prepared, err := PrepareGuardedExecution(t.Context(), rt, GuardedExecutionRequest{
			Description: "go build ./...", Mode: ModeExec, Confirm: ConfirmWord,
		})
		if err != nil {
			t.Fatal(err)
		}
		other := reservation.NewLedger(reservation.DefaultLimits(), nil)
		if err := other.LockFile(t.Context()); err != nil {
			t.Fatal(err)
		}
		defer other.UnlockFile()
		_, err = RunPreparedExecution(t.Context(), prepared)
		if !errors.Is(err, context.DeadlineExceeded) || len(rt.Ledger.Entries()) != 0 {
			t.Fatalf("expired wait: %v; entries: %v", err, rt.Ledger.Entries())
		}
	})
}

func TestExecutionRejectsReboundTarget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
	prepared, err := PrepareGuardedExecution(t.Context(), rt, GuardedExecutionRequest{
		Description: "echo ok", RequestedNode: "worker", Mode: ModeExec, Confirm: ConfirmWord,
	})
	if err != nil {
		t.Fatal(err)
	}
	replacement := rt.Snapshot.Nodes[0]
	replacement.Identity = models.NewNodeIdentity("other", "fixture")
	replacement.ReservationTargetID = "other"
	rt.Ledger.SetNodeLimits([]models.NodeFacts{replacement})
	_, err = RunPreparedExecution(t.Context(), prepared)
	if err == nil || !strings.Contains(err.Error(), "target identity") || len(rt.Ledger.Entries()) != 0 {
		t.Fatalf("rebound grant: %v; entries %v", err, rt.Ledger.Entries())
	}
}

func TestRemoteDispatchExpiresDuringSetup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		node := dispatchNode()
		node.Hostname = "remote.example"
		rt := testGuardedRuntime(t, []models.NodeFacts{node})
		calls := 0
		restore := stubExecutionRemoteFactory(t, func(config.NodeConfig) RemoteExecutor {
			return &stubRemoteExecutor{runFunc: func(_ context.Context, cmd string) (string, error) {
				calls++
				if calls == 1 && strings.Contains(cmd, "base64 -d") {
					time.Sleep(models.CoreMaxAge)
				}
				return "", nil
			}}
		})
		defer restore()
		result, err := RunGuarded(t.Context(), rt, GuardedExecutionRequest{
			Description: "echo ok", Mode: ModeExec, Confirm: ConfirmWord,
		})
		if calls != 1 || err == nil || !strings.Contains(result.Error, "expired core") || len(rt.Ledger.Entries()) != 0 {
			t.Fatalf("remote calls=%d, entries=%v, error=%v", calls, rt.Ledger.Entries(), err)
		}
	})
}
