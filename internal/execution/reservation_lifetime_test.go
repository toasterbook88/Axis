package execution

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

// A heartbeating task keeps its RAM charge for as long as it runs. Both paths
// below sweep inactive entries, so a charge with a hard expiry would vanish
// and let a second process claim the same RAM.
func TestRunningTaskKeepsReservation(t *testing.T) {
	grants := map[string]func(context.Context, *models.ClusterSnapshot, reservation.Entry) error{
		"ledger load": func(ctx context.Context, snap *models.ClusterSnapshot, req reservation.Entry) error {
			l := reservation.NewLedger(reservation.DefaultLimits(), nil)
			l.SetNodeLimits(snap.Nodes)
			if err := l.Load(); err != nil {
				return err
			}
			_, err := l.ReserveContext(ctx, req)
			return err
		},
		"snapshot grant": func(ctx context.Context, snap *models.ClusterSnapshot, req reservation.Entry) error {
			_, err := reservation.ReserveFromSnapshot(ctx, req, snap, time.Minute)
			return err
		},
	}
	for name, grant := range grants {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				rt := testGuardedRuntime(t, []models.NodeFacts{dispatchNode()})
				ran := false
				body := func() {
					ran = true
					entries := rt.Ledger.Entries()
					if len(entries) != 1 {
						t.Errorf("entries at start = %v, want the task's own", entries)
						return
					}
					time.Sleep(time.Hour)

					node := rt.Snapshot.Nodes[0]
					node.CollectedAt = time.Now()
					snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{node}}
					req := reservation.Entry{ID: "second", Node: node.Name, TargetStableID: node.ReservationTargetID}
					free := node.Resources.RAMTotalMB - 1024 - entries[0].RAMMB // less the system reserve
					req.RAMMB = free + 1
					if err := grant(t.Context(), snap, req); err == nil {
						t.Error("granted RAM still charged to the running task")
					}
					// The refusal above must be about the charge alone.
					req.ID, req.RAMMB = "third", free
					if err := grant(t.Context(), snap, req); err != nil {
						t.Errorf("refused RAM that was free: %v", err)
					}
				}
				oldShell, oldStream := RunLocalShell, StreamLocalShell
				RunLocalShell = func(context.Context, string, []string) ([]byte, int64, error) { body(); return nil, 0, nil }
				StreamLocalShell = func(context.Context, string, []string, io.Writer, io.Writer) (int64, error) {
					body()
					return 0, nil
				}
				defer func() { RunLocalShell, StreamLocalShell = oldShell, oldStream }()

				if _, err := RunGuarded(t.Context(), rt, GuardedExecutionRequest{
					Description: "echo ok", Mode: ModeExec, Confirm: ConfirmWord,
				}); err != nil || !ran {
					t.Fatalf("ran=%t error=%v", ran, err)
				}
			})
		})
	}
}
