package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestManualRefreshStopsWithDaemon(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	deadline, end := context.WithTimeout(t.Context(), 4*time.Second)
	defer end()
	lifetime, stop := context.WithCancel(deadline)
	defer stop()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls, drained atomic.Int32
	d := New(time.Hour, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-deadline.Done():
				return nil, deadline.Err()
			}
			select {
			case <-release:
			case <-deadline.Done():
			}
		}
		// A late result still must not be published.
		return &models.ClusterSnapshot{Timestamp: time.Now()}, nil
	})
	d.SetSnapshotPath("")
	d.onDrained = func(context.Context) error { drained.Add(1); return nil }
	// Claim a manual refresh before Start, so the startup trigger joins it.
	done := make(chan error, 1)
	go func() { done <- d.Refresh(deadline) }()
	select {
	case <-started:
	case <-deadline.Done():
		t.Fatal("manual collector did not start")
	}
	d.Start(lifetime)
	d.scheduleRefresh(deadline, RefreshTriggerStateChange)
	stop()
	if err := d.Refresh(deadline); !errors.Is(err, context.Canceled) {
		t.Errorf("accepted work after stop: %v", err)
	}
	select {
	case <-canceled:
	case <-deadline.Done():
		t.Fatal("shutdown did not cancel manual collector")
	}
	expired, cancel := context.WithCancel(deadline)
	cancel()
	d.WaitStopped(expired)
	if drained.Load() != 0 {
		t.Fatal("drain callback ran before collector finished")
	}
	close(release)
	d.WaitStopped(deadline)
	if deadline.Err() != nil || drained.Load() != 1 {
		t.Fatalf("failed to drain: %v, callbacks=%d", deadline.Err(), drained.Load())
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("manual refresh: %v", err)
	}
	if _, ok := d.Snapshot(); ok || calls.Load() != 1 {
		t.Fatalf("stale refresh accepted: snapshot=%v calls=%d", ok, calls.Load())
	}
}

func TestInvalidationCancelsCollectorAndDropsObsoleteQueue(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	d := New(time.Hour, func(run context.Context) (*models.ClusterSnapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-run.Done()
			close(canceled)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return &models.ClusterSnapshot{Timestamp: time.Now()}, nil
	})
	d.SetSnapshotPath("")
	d.scheduleRefresh(ctx, RefreshTriggerManual)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for range 64 {
		d.scheduleRefresh(ctx, RefreshTriggerSkillsChange)
		d.Invalidate()
	}
	select {
	case <-canceled:
	case <-ctx.Done():
		t.Fatal("old collector did not observe invalidation")
	}
	d.scheduleRefresh(ctx, RefreshTriggerConfigChange)
	stale, withdraw := context.WithCancel(ctx)
	if err := d.Refresh(stale); err != nil {
		t.Fatal(err)
	}
	withdraw()
	close(release)
	d.WaitStopped(ctx)
	if ctx.Err() != nil || calls.Load() != 2 || d.Meta().LastRefreshTrigger != RefreshTriggerConfigChange || !d.Meta().Ready {
		t.Fatalf("queue after churn: calls=%d meta=%+v", calls.Load(), d.Meta())
	}
}

func TestSameTriggerRetainsIndependentOwners(t *testing.T) {
	for _, withdrawLatest := range []bool{true, false} {
		t.Run(map[bool]string{true: "latest", false: "first"}[withdrawLatest], func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			started, resume := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			d := New(time.Hour, func(run context.Context) (*models.ClusterSnapshot, error) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-resume:
					case <-run.Done():
						return nil, run.Err()
					}
				}
				return &models.ClusterSnapshot{Timestamp: time.Now()}, nil
			})
			d.SetSnapshotPath("")
			d.scheduleRefresh(ctx, RefreshTriggerManual)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			other, withdraw := context.WithCancel(ctx)
			first, second := ctx, other
			if !withdrawLatest {
				first, second = second, first
			}
			d.scheduleRefresh(first, RefreshTriggerConfigChange)
			d.scheduleRefresh(second, RefreshTriggerConfigChange)
			withdraw()
			close(resume)
			d.WaitStopped(ctx)
			if ctx.Err() != nil || calls.Load() != 2 || d.Meta().LastRefreshTrigger != RefreshTriggerConfigChange {
				t.Fatalf("surviving request lost: calls=%d trigger=%s", calls.Load(), d.Meta().LastRefreshTrigger)
			}
		})
	}
}
