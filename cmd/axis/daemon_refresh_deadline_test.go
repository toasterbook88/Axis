package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestRefreshDeadlineIsBoundedAndSpecific(t *testing.T) {
	t.Setenv("AXIS_HOME", t.TempDir())
	for _, tc := range []struct {
		path string
		want time.Duration
	}{{"/refresh", 65 * time.Second}, {"/invalidate", 5 * time.Second}} {
		_, c, err := newDaemonRequest(t.Context(), "http://127.0.0.1", http.MethodPost, tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if c.Timeout != tc.want {
			t.Errorf("%s timeout %s, want %s", tc.path, c.Timeout, tc.want)
		}
	}
}
func TestRefreshRespectsShorterCallerDeadline(t *testing.T) {
	t.Setenv("AXIS_HOME", t.TempDir())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := refreshDaemonCache(ctx, srv.URL); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected caller deadline, got %v", err)
	}
}

func TestBackgroundRefreshRequestBudget(t *testing.T) {
	budget := make(chan time.Duration, 1)
	scheduleBestEffortDaemonRefresh("test", "state-change", func(ctx context.Context, _ string) error {
		deadline, _ := ctx.Deadline()
		budget <- time.Until(deadline)
		return nil
	})
	select {
	case got := <-budget:
		if got < 62*time.Second || got > 65*time.Second {
			t.Errorf("background refresh request budget = %s, want 65s", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("refresh signal did not start")
	}
}
