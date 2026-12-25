package daemon

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/models"
)

func TestBackgroundRefreshBudget(t *testing.T) {
	t.Setenv("AXIS_HOME", t.TempDir())
	// The process-wide event worker must outlive the simulated clock.
	events.EmitToBuffer(events.NoopEmitter{}, events.EventDaemonRefreshPre, nil)
	synctest.Test(t, func(t *testing.T) {
		var calls int
		d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
			calls++
			start := time.Now()
			select {
			case <-time.After(35 * time.Second):
				if calls <= 2 {
					return &models.ClusterSnapshot{Timestamp: time.Now()}, nil
				}
				<-ctx.Done()
			case <-ctx.Done():
			}
			if calls != 3 || !errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Since(start) != time.Minute {
				t.Errorf("attempt %d canceled after %s: %v", calls, time.Since(start), ctx.Err())
			}
			return nil, ctx.Err()
		})
		d.SetSnapshotPath("")
		d.scheduleRefresh(t.Context(), RefreshTriggerBeaconChange)
		synctest.Wait()
		// Queue another full sweep while the first is still collecting.
		d.scheduleRefresh(t.Context(), RefreshTriggerInterval)
		time.Sleep(71 * time.Second)
		synctest.Wait()
		if m := d.Meta(); calls != 2 || m.RefreshCount != 2 || !m.Ready || m.LastRefreshTrigger != RefreshTriggerInterval {
			t.Fatalf("expected both full sweeps to publish: calls=%d meta=%+v", calls, m)
		}
		previous := d.Meta()
		d.scheduleRefresh(t.Context(), RefreshTriggerConfigChange)
		time.Sleep(61 * time.Second)
		synctest.Wait()
		if m := d.Meta(); calls != 3 || m.RefreshCount != 3 || m.PublicationID != previous.PublicationID || m.CollectedAt != previous.CollectedAt || m.LastError != context.DeadlineExceeded.Error() {
			t.Fatalf("over-budget refresh should fail without publishing: calls=%d meta=%+v", calls, m)
		}
	})
}
