package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/models"
)

type observedRefreshCache struct {
	*daemon.Daemon
	owner chan context.Context
}

func (c observedRefreshCache) RefreshWithTrigger(ctx context.Context, trigger string) error {
	err := c.Daemon.RefreshWithTrigger(ctx, trigger)
	c.owner <- ctx
	return err
}

func TestQueuedRefreshSurvivesHandlerCleanup(t *testing.T) {
	for _, mode := range []string{"execution", "http"} {
		t.Run(mode, func(t *testing.T) {
			isolateLedgerHome(t)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			started, release := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			d := daemon.New(time.Hour, func(run context.Context) (*models.ClusterSnapshot, error) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-run.Done():
						return nil, run.Err()
					}
				} else if _, bounded := run.Deadline(); !bounded {
					t.Error("queued attempt has no deadline")
				}
				return &models.ClusterSnapshot{Timestamp: time.Now()}, nil
			})
			d.SetSnapshotPath("")
			go d.Refresh(ctx)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			cache := observedRefreshCache{d, make(chan context.Context, 1)}
			trigger := execution.StateChangeExecutionFinished
			if mode == "http" {
				trigger = daemon.RefreshTriggerConfigChange
				mux := http.NewServeMux()
				registerRoutes(mux, cache, "test-token")
				reqCtx, end := context.WithCancel(ctx)
				req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/refresh?trigger="+trigger, nil)
				req.Header.Set("Authorization", "Bearer test-token")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				end()
				if rec.Code != http.StatusNoContent {
					t.Fatalf("refresh response %d: %s", rec.Code, rec.Body)
				}
			} else {
				scheduleCacheRefresh(cache, trigger)
			}
			select {
			case owner := <-cache.owner:
				select {
				case <-owner.Done():
				case <-ctx.Done():
					t.Fatal("handler context still active")
				}
			case <-ctx.Done():
				t.Fatal("refresh hint was not enqueued")
			}
			close(release)
			d.WaitStopped(ctx)
			if ctx.Err() != nil || calls.Load() != 2 || d.Meta().LastRefreshTrigger != trigger {
				t.Fatalf("lost %s refresh: calls=%d last=%s", trigger, calls.Load(), d.Meta().LastRefreshTrigger)
			}
		})
	}
}

func TestAsyncRefreshBudget(t *testing.T) {
	isolateLedgerHome(t)
	budget := make(chan time.Duration, 1)
	d := daemon.New(time.Hour, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		deadline, _ := ctx.Deadline()
		budget <- time.Until(deadline)
		return nil, context.Canceled
	})
	d.SetSnapshotPath("")
	scheduleCacheRefresh(d, daemon.RefreshTriggerStateChange)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	select {
	case got := <-budget:
		if got < 57*time.Second || got > time.Minute {
			t.Errorf("async refresh budget = %s, want one minute", got)
		}
	case <-ctx.Done():
		t.Fatal("collector did not start")
	}
	d.WaitStopped(ctx)
}
