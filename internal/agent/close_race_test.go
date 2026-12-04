package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
)

// closeRaceRuns is how many times each Close race test starts a task and
// closes the session at the same moment.
const closeRaceRuns = 300

// checkClosedStore fails when a task in a is missing from rep, or when a
// task changes state after Close returned. It then waits for every task's
// goroutine and checks the sub-agent counters went back to zero.
func checkClosedStore(a *Agent, rep CloseReport, startErr error) error {
	listed := map[string]bool{}
	for _, id := range append(append([]string{}, rep.Cancelled...), rep.Stopping...) {
		listed[id] = true
	}
	tasks := a.backgroundTasks.snapshot()
	if startErr != nil {
		if !errors.Is(startErr, errSessionClosed) {
			return fmt.Errorf("start refused with %v, want %v", startErr, errSessionClosed)
		}
		if len(tasks) != 0 {
			return fmt.Errorf("start refused but the store holds %d task(s)", len(tasks))
		}
	} else if len(tasks) != 1 {
		return fmt.Errorf("start succeeded but the store holds %d task(s)", len(tasks))
	}
	before := map[string]bgTaskState{}
	var problems []string
	for _, t := range tasks {
		before[t.id] = t.currentState()
		if !listed[t.id] {
			problems = append(problems, fmt.Sprintf("%s (%v) missing from the Close report", t.id, before[t.id]))
		}
	}
	for _, t := range tasks {
		select {
		case <-t.done:
		case <-time.After(5 * time.Second):
			problems = append(problems, t.id+" goroutine never returned")
			continue
		}
		if st := t.currentState(); st != before[t.id] {
			problems = append(problems, fmt.Sprintf("%s changed from %v to %v after Close", t.id, before[t.id], st))
		}
	}
	root := a.top()
	root.subMu.Lock()
	running, async := root.runningSubAgents, root.runningAsyncSubAgents
	root.subMu.Unlock()
	if running != 0 || async != 0 {
		problems = append(problems, fmt.Sprintf("sub-agent counters running=%d async=%d", running, async))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// raceClose starts start and Close at the same moment and returns Close's
// report and start's error.
func raceClose(a *Agent, start func() error) (CloseReport, error) {
	gate := make(chan struct{})
	var wg sync.WaitGroup
	var rep CloseReport
	var startErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-gate
		startErr = start()
	}()
	go func() {
		defer wg.Done()
		<-gate
		rep = a.Close()
	}()
	close(gate)
	wg.Wait()
	return rep, startErr
}

// D6: an async spawn racing Close either is refused with "session closed"
// or ends up in Close's report, and its task changes nothing after Close
// returns. Before the store refused adds after Close, a spawn that passed
// the session check could add its task after Close's snapshot.
func TestCloseRacingAsyncSpawn(t *testing.T) {
	be := &depthBackend{}
	be.step[1] = func(ctx context.Context, _ int) (chat.Message, error) {
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
	args := spawnArgs(t, true)
	var failures []string
	for i := 0; i < closeRaceRuns; i++ {
		a := peerRoot(t, be, AutonomyDefault)
		rep, err := raceClose(a, func() error {
			_, err := a.dispatchSubagent(context.Background(), args)
			return err
		})
		if problem := checkClosedStore(a, rep, err); problem != nil {
			failures = append(failures, fmt.Sprintf("run %d: %v", i+1, problem))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d of %d runs failed:\n%s", len(failures), closeRaceRuns, strings.Join(failures, "\n"))
	}
}

// D6: the same for run_background. Close's session cancel still stops a late
// task, but a task Close did not list is missing from its report and is not
// waited for.
func TestCloseRacingRunBackground(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	var failures []string
	for i := 0; i < closeRaceRuns; i++ {
		a := peerRoot(t, &depthBackend{}, AutonomyDefault)
		a.SetRunShell(func(ctx context.Context, _ string) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-release:
				return "", nil
			}
		})
		rep, err := raceClose(a, func() error {
			_, err := a.runBackgroundTask(context.Background(), runBackgroundArgs{Command: "true"})
			return err
		})
		if err == nil {
			// A task Close missed would block until release; give it a
			// moment to show as running before the check.
			if tasks := a.backgroundTasks.snapshot(); len(tasks) == 1 && !inReport(rep, tasks[0].id) {
				failures = append(failures, fmt.Sprintf("run %d: %s (%v) missing from the Close report",
					i+1, tasks[0].id, tasks[0].currentState()))
				continue
			}
		}
		if problem := checkClosedStore(a, rep, err); problem != nil {
			failures = append(failures, fmt.Sprintf("run %d: %v", i+1, problem))
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%d of %d runs failed:\n%s", len(failures), closeRaceRuns, strings.Join(failures, "\n"))
	}
}

func inReport(rep CloseReport, id string) bool {
	for _, x := range append(append([]string{}, rep.Cancelled...), rep.Stopping...) {
		if x == id {
			return true
		}
	}
	return false
}

// After the store is closed, both add sites refuse with "session closed",
// release the sub-agent slot, and leave nothing in the store.
func TestClosedStoreRefusesNewTasks(t *testing.T) {
	be := &depthBackend{}
	a := peerRoot(t, be, AutonomyDefault)
	a.SetRunShell(func(context.Context, string) (string, error) { return "", nil })
	a.backgroundTasks.cancelAndWait(time.Millisecond)

	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, true)); !errors.Is(err, errSessionClosed) {
		t.Fatalf("async spawn into a closed store: err = %v", err)
	}
	if _, err := a.runBackgroundTask(context.Background(), runBackgroundArgs{Command: "true"}); !errors.Is(err, errSessionClosed) {
		t.Fatalf("run_background into a closed store: err = %v", err)
	}
	if n := len(a.backgroundTasks.snapshot()); n != 0 {
		t.Fatalf("closed store holds %d task(s)", n)
	}
	if n := be.calls.Load(); n != 0 {
		t.Fatalf("refused spawn reached the backend %d time(s)", n)
	}
	root := a.top()
	root.subMu.Lock()
	running, async := root.runningSubAgents, root.runningAsyncSubAgents
	root.subMu.Unlock()
	if running != 0 || async != 0 {
		t.Fatalf("refused spawn kept its slot: running=%d async=%d", running, async)
	}
	// The sync path never uses the store and still runs.
	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, false)); err != nil {
		t.Fatalf("sync spawn: %v", err)
	}
}

// D2: at the cap, the refusal names check_task only to an agent whose own
// store holds a running background sub-agent, because check_task reads only
// the caller's store.
func TestSubAgentCapTextFollowsCallersStore(t *testing.T) {
	started := make(chan struct{}, maxRunningSubAgents)
	wait := func(ctx context.Context, _ int) (chat.Message, error) {
		started <- struct{}{}
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
	be := &depthBackend{}
	be.step[1] = wait
	be.step[2] = wait
	a := peerRoot(t, be, AutonomyDefault)
	asyncArgs := json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "wait", "async": true})))
	syncArgs := json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "wait"})))
	for i := 0; i < maxRunningSubAgents-1; i++ {
		if _, err := a.dispatchSubagent(context.Background(), asyncArgs); err != nil {
			t.Fatalf("root spawn %d: %v", i+1, err)
		}
	}
	for i := 0; i < maxRunningSubAgents-1; i++ {
		<-started
	}
	childOf := func(id string) *Agent {
		task, ok := a.backgroundTasks.get(id)
		if !ok {
			t.Fatalf("no task %s", id)
		}
		task.mu.Lock()
		defer task.mu.Unlock()
		return task.agent
	}
	withOwn, withoutOwn := childOf("bg-1"), childOf("bg-2")
	if _, err := withOwn.dispatchSubagent(context.Background(), asyncArgs); err != nil {
		t.Fatalf("child's async spawn: %v", err)
	}
	<-started

	for _, tc := range []struct {
		name   string
		caller *Agent
		want   string
	}{
		{"root with its own background sub-agents", a, subAgentLimitText},
		{"child with its own background sub-agent", withOwn, subAgentLimitText},
		{"child with none of its own", withoutOwn, subAgentOthersLimitText},
	} {
		_, err := tc.caller.dispatchSubagent(context.Background(), syncArgs)
		if err == nil || err.Error() != tc.want {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if strings.Contains(subAgentOthersLimitText, "check_task") {
		t.Fatalf("refusal for a caller with no background sub-agent names check_task: %q", subAgentOthersLimitText)
	}
}
