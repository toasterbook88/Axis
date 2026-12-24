package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

// Without a daemon the cached snapshot expires after models.CoreMaxAge and
// admission refuses the node. The runner must observe live, as axis task run
// and the daemon's /run do, and only then.
func TestGuardedAgentShellRunnerObservesWhenCacheExpired(t *testing.T) {
	prevLoad, prevLive, prevRun := loadAgentShellRuntime, loadAgentLiveRuntime, runGuardedAgentShell
	prevDaemonRun, prevMeta, prevSignal := runDaemonGuardedAgentShell, fetchAgentDaemonMeta, signalAgentDaemonRefresh
	t.Cleanup(func() {
		loadAgentShellRuntime, loadAgentLiveRuntime, runGuardedAgentShell = prevLoad, prevLive, prevRun
		runDaemonGuardedAgentShell, fetchAgentDaemonMeta, signalAgentDaemonRefresh = prevDaemonRun, prevMeta, prevSignal
	})
	signalAgentDaemonRefresh = func(context.Context, string) error { return nil }
	observed := func(age time.Duration) *runtimectx.Context {
		return &runtimectx.Context{Snapshot: &models.ClusterSnapshot{Nodes: []models.NodeFacts{{
			Name: "studio", Hostname: "localhost", Status: models.StatusComplete, CollectedAt: time.Now().Add(-age),
			Resources: &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 8192},
		}}}}
	}

	for _, tc := range []struct {
		name            string
		cacheAge        time.Duration
		daemonUp        bool
		liveErr         error
		wantLiveCalls   int
		wantLiveRuntime bool
	}{
		{name: "expired cache, no daemon", cacheAge: 2 * models.CoreMaxAge, wantLiveCalls: 1, wantLiveRuntime: true},
		{name: "current cache", cacheAge: time.Second},
		{name: "daemon observes by itself", cacheAge: 2 * models.CoreMaxAge, daemonUp: true},
		{name: "live observation fails", cacheAge: 2 * models.CoreMaxAge, liveErr: errors.New("no route"), wantLiveCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cached, live := observed(tc.cacheAge), observed(0)
			liveCalls := 0
			var got *runtimectx.Context
			loadAgentShellRuntime = func(context.Context) (*runtimectx.Context, error) { return cached, nil }
			loadAgentLiveRuntime = func(context.Context) (*runtimectx.Context, error) {
				liveCalls++
				if tc.liveErr != nil {
					return nil, tc.liveErr
				}
				return live, nil
			}
			fetchAgentDaemonMeta = func(context.Context, string) (daemon.Metadata, error) {
				if tc.daemonUp {
					return daemon.Metadata{Ready: true}, nil
				}
				return daemon.Metadata{}, errors.New("daemon unavailable")
			}
			runDaemonGuardedAgentShell = func(context.Context, string, execution.GuardedExecutionRequest, models.ExecutionOrigin) (execution.GuardedExecutionResult, error) {
				return execution.GuardedExecutionResult{OK: true}, nil
			}
			runGuardedAgentShell = func(_ context.Context, rt *runtimectx.Context, _ execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
				got = rt
				return execution.GuardedExecutionResult{OK: true}, nil
			}

			if _, err := guardedAgentShellRunner("m")(t.Context(), "true"); err != nil {
				t.Fatal(err)
			}
			want := cached
			if tc.wantLiveRuntime {
				want = live
			}
			if tc.daemonUp {
				want = nil
			}
			if got != want || liveCalls != tc.wantLiveCalls {
				t.Fatalf("live observations = %d, want %d; ran on the expected runtime: %v", liveCalls, tc.wantLiveCalls, got == want)
			}
		})
	}
}
