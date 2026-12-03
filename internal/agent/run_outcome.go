package agent

import (
	"context"
	"errors"
)

// RunStop says why the most recent Run (or RunWithSinks) returned.
type RunStop string

const (
	// RunStopNone means no run has finished on this agent yet.
	RunStopNone RunStop = ""
	// RunStopAnswered means the model ended a round with no tool calls,
	// which the loop treats as its final answer.
	RunStopAnswered RunStop = "answered"
	// RunStopTurnCeiling means the loop used every turn (--max-turns)
	// without a final answer. Run returns nil in this case.
	RunStopTurnCeiling RunStop = "turn_ceiling"
	// RunStopFailed means Run returned an error, or the run's context
	// reached its deadline before an answer. Run may return nil when the
	// deadline lands while the last round's tools run.
	RunStopFailed RunStop = "failed"
	// RunStopCancelled means the run's own context was cancelled before an
	// answer. Run may return nil when the cancel lands while the last
	// round's tools run.
	RunStopCancelled RunStop = "cancelled"
)

// RunState is the A2A and MCP terminal task-state word for a finished run.
// It uses MCP's spelling; a surface that writes A2A's pre-1.0 strings maps
// cancelled to canceled at its edge.
type RunState string

const (
	RunStateCompleted RunState = "completed"
	RunStateFailed    RunState = "failed"
	RunStateCancelled RunState = "cancelled"
)

// reasonTurnCeiling is the Reason a run that used every turn reports with
// RunStateFailed. Nothing a machine reads can resume such a run, so it is
// terminal, not input_required.
const reasonTurnCeiling = "turn_ceiling"

// RunOutcome describes how the most recent run ended.
type RunOutcome struct {
	Stop     RunStop
	Turns    int // model rounds that returned a response in that run
	MaxTurns int // the turn ceiling that applied to that run
	// ScopeRefused lists, once each, the tools the model called that the
	// current autonomy mode hides but --autonomy full would expose. The
	// call failed and the model saw the error; nothing ran.
	ScopeRefused []string
}

// State maps the stop to the shared terminal state word. It is empty until
// a run finishes.
func (o RunOutcome) State() RunState {
	switch o.Stop {
	case RunStopAnswered:
		return RunStateCompleted
	case RunStopTurnCeiling, RunStopFailed:
		return RunStateFailed
	case RunStopCancelled:
		return RunStateCancelled
	default:
		return ""
	}
}

// Reason returns the stop when State alone loses it: turn_ceiling for a run
// that used every turn. It is empty otherwise.
func (o RunOutcome) Reason() string {
	if o.Stop == RunStopTurnCeiling {
		return reasonTurnCeiling
	}
	return ""
}

// decideStop decides how a run ended, once, from one read of the run's own
// context. The context decides a cancel or deadline, not the returned error,
// because a backend can wrap a cancel of its own (the cloud stream's idle
// guard reports context.DeadlineExceeded) and the last round's tools can
// absorb the caller's cancel while Run returns nil.
func decideStop(ctxErr error, stop RunStop, err error) RunStop {
	switch {
	case stop == RunStopAnswered:
		return RunStopAnswered
	case errors.Is(ctxErr, context.Canceled):
		return RunStopCancelled
	case ctxErr != nil:
		return RunStopFailed
	case err != nil:
		return RunStopFailed
	default:
		return RunStopTurnCeiling
	}
}

// LastRunOutcome returns how the most recent run ended. It is the zero value
// until a run finishes.
func (a *Agent) LastRunOutcome() RunOutcome {
	a.outcomeMu.Lock()
	defer a.outcomeMu.Unlock()
	outcome := a.lastOutcome
	outcome.ScopeRefused = append([]string(nil), outcome.ScopeRefused...)
	return outcome
}

func (a *Agent) setRunOutcome(o RunOutcome) {
	a.outcomeMu.Lock()
	o.ScopeRefused = a.scopeRefused
	a.scopeRefused = nil
	a.lastOutcome = o
	a.outcomeMu.Unlock()
}

// resetScopeRefused clears the per-run list at the start of a run.
func (a *Agent) resetScopeRefused() {
	a.outcomeMu.Lock()
	a.scopeRefused = nil
	a.outcomeMu.Unlock()
}

// noteScopeRefused records a call the mode hid, when a wider mode would
// have exposed the tool. Tools no mode exposes are not recorded.
func (a *Agent) noteScopeRefused(name string) {
	if !a.tools.visibleUnderFull(name) {
		return
	}
	a.outcomeMu.Lock()
	defer a.outcomeMu.Unlock()
	for _, n := range a.scopeRefused {
		if n == name {
			return
		}
	}
	a.scopeRefused = append(a.scopeRefused, name)
}
