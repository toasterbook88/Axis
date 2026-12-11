package agent

import (
	"context"
	"slices"
	"testing"
	"time"
)

// blockingShell returns a RunShell that blocks until release closes or its
// context ends, and reports which happened.
func blockingShell(release <-chan struct{}) func(context.Context, string) (string, error) {
	return func(ctx context.Context, _ string) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-release:
			return "finished", nil
		}
	}
}

func waitBackgroundDone(t *testing.T, a *Agent, id string) *backgroundTask {
	t.Helper()
	for _, task := range a.backgroundTasks.snapshot() {
		if task.id != id {
			continue
		}
		select {
		case <-task.done:
			return task
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still %v after 5s", id, task.currentState())
		}
	}
	t.Fatalf("no background task %s", id)
	return nil
}

// A run_background command keeps running after the call that started it
// returns: the turn's context ends with the turn, the session's does not.
func TestRunBackgroundOutlivesDispatchingCall(t *testing.T) {
	a := peerRoot(t, &depthBackend{}, AutonomyDefault)
	defer a.Close()
	release := make(chan struct{})
	a.SetRunShell(blockingShell(release))

	turnCtx, endTurn := context.WithCancel(context.Background())
	if _, err := a.runBackgroundTask(turnCtx, runBackgroundArgs{Command: "true"}); err != nil {
		t.Fatalf("runBackgroundTask: %v", err)
	}
	endTurn()
	time.Sleep(20 * time.Millisecond)
	if tasks := a.backgroundTasks.snapshot(); len(tasks) != 1 || tasks[0].currentState() != bgTaskRunning {
		t.Fatalf("after the turn ended: %d task(s), want bg-1 still running", len(tasks))
	}

	close(release)
	if got := waitBackgroundDone(t, a, "bg-1").currentState(); got != bgTaskSucceeded {
		t.Fatalf("bg-1 state = %v, want succeeded", got)
	}
}

// Close cancels a run_background task whose turn has already ended, settles
// it as cancelled, and names it in the report.
func TestCloseCancelsRunBackgroundAfterItsTurn(t *testing.T) {
	a := peerRoot(t, &depthBackend{}, AutonomyDefault)
	release := make(chan struct{})
	defer close(release)
	a.SetRunShell(blockingShell(release))

	turnCtx, endTurn := context.WithCancel(context.Background())
	if _, err := a.runBackgroundTask(turnCtx, runBackgroundArgs{Command: "true"}); err != nil {
		t.Fatalf("runBackgroundTask: %v", err)
	}
	endTurn()

	rep := a.Close()
	if !slices.Contains(rep.Cancelled, "bg-1") {
		t.Fatalf("Close report = %+v, want bg-1 cancelled", rep)
	}
	if got := waitBackgroundDone(t, a, "bg-1").currentState(); got != bgTaskCancelled {
		t.Fatalf("bg-1 state = %v, want cancelled", got)
	}
}
