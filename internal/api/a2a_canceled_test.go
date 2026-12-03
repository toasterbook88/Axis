package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/a2a"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

// approveWithRun queues one exec-shaped task, approves it through
// approveA2ATask with a runner that returns res (after cancelling the
// request context when cancel is set), and returns the stored task.
func approveWithRun(t *testing.T, res execution.GuardedExecutionResult, runErr error, cancel bool) *a2a.Task {
	t.Helper()
	const principal = "principal-hash"
	h := &a2a.Handler{Store: a2a.NewStore(time.Hour), Queue: a2a.NewApprovalQueue()}
	task := &a2a.Task{
		ID:            a2a.NewID(),
		SkillID:       "guarded-exec",
		PrincipalHash: principal,
		History:       []a2a.Message{{Role: "user", Parts: []a2a.Part{{Type: "text", Text: "echo hello"}}}},
	}
	h.Store.Put(h.Queue.Enqueue(task))

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	prevRun, prevLoad := runLiveGuarded, loadLiveRuntime
	t.Cleanup(func() { runLiveGuarded, loadLiveRuntime = prevRun, prevLoad })
	loadLiveRuntime = func(context.Context) (*runtimectx.Context, error) { return &runtimectx.Context{}, nil }
	runLiveGuarded = func(context.Context, *runtimectx.Context, execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, error) {
		if cancel {
			stop()
		}
		return res, runErr
	}

	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/a2a/v1/tasks/"+task.ID+"/approve",
		strings.NewReader(`{"confirm":"YES","mode":"exec"}`))
	r.SetPathValue("id", task.ID)
	approveA2ATask(httptest.NewRecorder(), r, h, nil)

	got, ok := h.Store.Get(task.ID, principal)
	if !ok {
		t.Fatal("approved task not stored")
	}
	return got
}

func TestApproveA2ATaskStoresCanceled(t *testing.T) {
	for _, tc := range []struct {
		name   string
		res    execution.GuardedExecutionResult
		runErr error
		cancel bool
		want   a2a.TaskState
		msg    string
	}{
		{"request ended while the run failed", execution.GuardedExecutionResult{}, context.Canceled, true,
			a2a.TaskStateCanceled, "request ended before the run finished"},
		{"request ended after an OK result", execution.GuardedExecutionResult{OK: true}, nil, true,
			a2a.TaskStateCompleted, ""},
		{"a normal failure", execution.GuardedExecutionResult{}, errors.New("exit status 2"), false,
			a2a.TaskStateFailed, "exit status 2"},
		// The guard blocked the run on its own; the disconnect did not end it.
		{"request ended after a guard block", execution.GuardedExecutionResult{
			Blocked: true, BlockReason: "denied by rule", Error: "denied by rule",
		}, nil, true, a2a.TaskStateFailed, "denied by rule"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := approveWithRun(t, tc.res, tc.runErr, tc.cancel)
			if got.Status.State != tc.want {
				t.Fatalf("state = %q, want %q", got.Status.State, tc.want)
			}
			text := ""
			if got.Status.Message != nil {
				text = a2a.TextFromMessage(*got.Status.Message)
			}
			if !strings.Contains(text, tc.msg) {
				t.Fatalf("status message = %q, want it to contain %q", text, tc.msg)
			}
		})
	}
}
