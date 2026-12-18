package reservation

import (
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

func TestOrdinaryIDCannotCrossGrantPaths(t *testing.T) {
	for _, first := range []string{"execution", "snapshot"} {
		t.Run(first, func(t *testing.T) {
			t.Setenv(persist.AxisHomeEnv, t.TempDir())
			l := NewLedger(DefaultLimits(), nil)
			l.SetNodeCapacity("alpha", 8192)
			ctx := t.Context()
			req := Entry{ID: "original", Node: "alpha", RAMMB: 512, OwnerExecID: "task"}
			snapshot := func(r Entry) error {
				now := time.Now()
				_, err := ReserveFromSnapshot(ctx, r, &models.ClusterSnapshot{Timestamp: now, Nodes: []models.NodeFacts{{Name: "alpha", Status: models.StatusComplete, CollectedAt: now, Resources: &models.Resources{RAMTotalMB: 8192}}}}, time.Minute)
				return err
			}
			successor := NewLedger(DefaultLimits(), nil)
			successor.SetNodeCapacity("alpha", 8192)
			if first == "execution" {
				expired := req
				expired.ExpiresAt = time.Now().Add(-time.Second)
				if _, err := l.ReserveContext(ctx, expired); err != nil {
					t.Fatal(err)
				}
				if err := snapshot(req); !errors.Is(err, ErrDuplicateID) {
					t.Fatalf("snapshot reuse: %v", err)
				}
			} else {
				if err := snapshot(req); err != nil {
					t.Fatal(err)
				}
				if err := l.Release(req.ID); err != nil {
					t.Fatal(err)
				}
				if _, err := successor.ReserveContext(ctx, req); !errors.Is(err, ErrDuplicateID) {
					t.Fatalf("execution reuse: %v", err)
				}
			}
			fresh := req
			fresh.ID = "fresh"
			if err := snapshot(fresh); err != nil {
				t.Fatal(err)
			}
			if first == "execution" {
				if err := snapshot(req); !errors.Is(err, ErrDuplicateID) {
					t.Fatalf("reissue after sweep: %v", err)
				}
			}
			_ = l.Release(req.ID)
			if err := successor.LoadReadOnly(); err != nil {
				t.Fatal(err)
			}
			if got := successor.Entries(); len(got) != 1 || got[0].ID != fresh.ID || got[0].RAMMB != 512 {
				t.Fatalf("surviving entries: %+v", got)
			}
		})
	}
}
