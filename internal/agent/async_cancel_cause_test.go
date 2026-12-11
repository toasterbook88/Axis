package agent

import (
	"context"
	"errors"
	"testing"
)

// Close cancels the root session, and Go cancels that context's children one
// at a time. A sub-agent can see its own session closed while its sibling task
// context is not cancelled yet; the task was still cancelled by Close.
func TestAsyncCancelCauseSeesASessionCancelBeforeTheTaskContext(t *testing.T) {
	session, cancelSession := context.WithCancel(context.Background())
	task, cancelTask := context.WithCancel(context.Background()) // not yet reached by the cancel
	defer cancelTask()
	if err := asyncCancelCause(task, session); err != nil {
		t.Fatalf("open session and task: cause = %v, want nil", err)
	}
	cancelSession()
	if err := asyncCancelCause(task, session); !errors.Is(err, context.Canceled) {
		t.Fatalf("closed session, live task context: cause = %v, want context.Canceled", err)
	}
	cancelTask()
	if err := asyncCancelCause(task, context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled task: cause = %v, want context.Canceled", err)
	}
}
