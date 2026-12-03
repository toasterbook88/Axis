package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/toasterbook88/axis/internal/chat"
)

func TestRunOutcomeStateAndReason(t *testing.T) {
	for _, tc := range []struct {
		stop   RunStop
		state  RunState
		reason string
	}{
		{RunStopAnswered, RunStateCompleted, ""},
		{RunStopTurnCeiling, RunStateFailed, "turn_ceiling"},
		{RunStopFailed, RunStateFailed, ""},
		{RunStopCancelled, RunStateCancelled, ""},
		{RunStopNone, "", ""},
	} {
		o := RunOutcome{Stop: tc.stop}
		if got := o.State(); got != tc.state {
			t.Errorf("State(%q) = %q, want %q", tc.stop, got, tc.state)
		}
		if got := o.Reason(); got != tc.reason {
			t.Errorf("Reason(%q) = %q, want %q", tc.stop, got, tc.reason)
		}
	}
}

// roundBackend answers each model round with a scripted step. A step sees
// the round number (1-based) and may cancel the run's context before it
// returns, which is how a cancel or deadline lands "during" a round.
type roundBackend struct {
	mu    sync.Mutex
	round int
	step  func(ctx context.Context, round int) (chat.Message, error)
}

func (b *roundBackend) ChatStream(ctx context.Context, _ []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	b.mu.Lock()
	b.round++
	n := b.round
	b.mu.Unlock()
	return b.step(ctx, n)
}

func toolRound() chat.Message {
	return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("c1", "cluster_status", `{}`)}}
}

// stopWhen calls stop (a cancel func) at round `at`, then keeps calling
// tools. A round that starts with the context already done returns its
// error, as a real stream does.
func stopWhen(at int, stop func()) func(context.Context, int) (chat.Message, error) {
	return func(ctx context.Context, round int) (chat.Message, error) {
		if err := ctx.Err(); err != nil {
			return chat.Message{}, err
		}
		if round == at {
			stop()
		}
		return toolRound(), nil
	}
}

type outcomeRun struct {
	err     error
	outcome RunOutcome
	out     string
}

func runOutcomeAgent(t *testing.T, ctx context.Context, maxTurns int, step func(context.Context, int) (chat.Message, error)) outcomeRun {
	t.Helper()
	var out bytes.Buffer
	a := New(Config{Backend: &roundBackend{step: step}, MaxTurns: maxTurns, MaxTokens: 100000, Output: &out, DryRun: true})
	err := a.Run(ctx, "check the cluster")
	return outcomeRun{err: err, outcome: a.LastRunOutcome(), out: out.String()}
}

const ceilingNotice = "reached maximum turns"

// A cancel of the run's own context is cancelled wherever it lands, even
// when the last round's tools absorb it and Run returns nil.
func TestRunStopCancelledWhereverTheCancelLands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		at      int // 0: cancelled before the run starts
		wantErr bool
	}{
		{"before the first round", 0, true},
		{"during a middle round", 1, true},
		{"during the last round's tools", 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.at == 0 {
				cancel()
			}
			r := runOutcomeAgent(t, ctx, 3, stopWhen(tc.at, cancel))
			if (r.err != nil) != tc.wantErr {
				t.Fatalf("Run error = %v, want error %v", r.err, tc.wantErr)
			}
			if r.outcome.Stop != RunStopCancelled || r.outcome.State() != RunStateCancelled {
				t.Fatalf("outcome = %+v state %q, want cancelled", r.outcome, r.outcome.State())
			}
			if strings.Contains(r.out, ceilingNotice) {
				t.Fatalf("a cancelled run printed the ceiling notice: %q", r.out)
			}
		})
	}
}

// A deadline on the run's own context is a failure, not the ceiling.
func TestRunStopDeadlineIsFailed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		at      int
		wantErr bool
	}{
		{"during a middle round", 1, true},
		{"during the last round's tools", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			dctx := &deadlineCtx{Context: ctx}
			r := runOutcomeAgent(t, dctx, 2, stopWhen(tc.at, dctx.expire))
			if (r.err != nil) != tc.wantErr {
				t.Fatalf("Run error = %v, want error %v", r.err, tc.wantErr)
			}
			if r.outcome.Stop != RunStopFailed || r.outcome.Reason() != "" {
				t.Fatalf("outcome = %+v, want failed with no reason", r.outcome)
			}
			if strings.Contains(r.out, ceilingNotice) {
				t.Fatalf("a timed-out run printed the ceiling notice: %q", r.out)
			}
		})
	}
}

// deadlineCtx reports context.DeadlineExceeded once expire is called, so a
// test can make the deadline land in a chosen round without timing.
type deadlineCtx struct {
	context.Context
	mu      sync.Mutex
	expired bool
	done    chan struct{}
}

func (c *deadlineCtx) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.expired {
		c.expired = true
		if c.done != nil {
			close(c.done)
		}
	}
}

func (c *deadlineCtx) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done == nil {
		c.done = make(chan struct{})
		if c.expired {
			close(c.done)
		}
	}
	return c.done
}

func (c *deadlineCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.expired {
		return context.DeadlineExceeded
	}
	return nil
}

// An answer that lands as the context is cancelled stays answered.
func TestRunStopAnswerSurvivesLateCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := runOutcomeAgent(t, ctx, 3, func(_ context.Context, _ int) (chat.Message, error) {
		cancel()
		return chat.Message{Role: chat.RoleAssistant, Content: "done"}, nil
	})
	if r.err != nil || r.outcome.Stop != RunStopAnswered {
		t.Fatalf("err=%v outcome=%+v, want answered", r.err, r.outcome)
	}
}

// The stop is read from the run's own context, not the returned error: a
// backend that wraps its own cancel or deadline while the caller's context
// is live is a failure.
func TestRunStopReadsTheContextNotTheError(t *testing.T) {
	for _, wrapped := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(wrapped.Error(), func(t *testing.T) {
			r := runOutcomeAgent(t, context.Background(), 3, func(context.Context, int) (chat.Message, error) {
				return chat.Message{}, fmt.Errorf("stream idle: %w", wrapped)
			})
			if !errors.Is(r.err, wrapped) {
				t.Fatalf("Run error = %v", r.err)
			}
			if r.outcome.Stop != RunStopFailed {
				t.Fatalf("outcome = %+v, want failed", r.outcome)
			}
		})
	}
}

// The session log and LastRunOutcome come from the same decision.
func TestSessionLogStopMatchesRunOutcome(t *testing.T) {
	wantLog := map[RunStop]string{
		RunStopAnswered:    "answer",
		RunStopTurnCeiling: "max_turns",
		RunStopCancelled:   "canceled",
	}
	for _, tc := range []struct {
		name     string
		run      func(t *testing.T, log *DailySessionLog) *Agent
		wantStop RunStop
		wantLog  string
	}{
		{"last-round cancel", func(t *testing.T, log *DailySessionLog) *Agent {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			return runLogged(t, log, ctx, stopWhen(2, cancel))
		}, RunStopCancelled, "canceled"},
		{"last-round deadline", func(t *testing.T, log *DailySessionLog) *Agent {
			dctx := &deadlineCtx{Context: context.Background()}
			return runLogged(t, log, dctx, stopWhen(2, dctx.expire))
		}, RunStopFailed, "timeout"},
		{"backend-wrapped cancel", func(t *testing.T, log *DailySessionLog) *Agent {
			return runLogged(t, log, context.Background(), func(context.Context, int) (chat.Message, error) {
				return chat.Message{}, fmt.Errorf("backend: %w", context.Canceled)
			})
		}, RunStopFailed, "error"},
		{"backend-wrapped deadline", func(t *testing.T, log *DailySessionLog) *Agent {
			return runLogged(t, log, context.Background(), func(context.Context, int) (chat.Message, error) {
				return chat.Message{}, fmt.Errorf("idle guard: %w", context.DeadlineExceeded)
			})
		}, RunStopFailed, "timeout"},
		{"ceiling", func(t *testing.T, log *DailySessionLog) *Agent {
			return runLogged(t, log, context.Background(), stopWhen(-1, func() {}))
		}, RunStopTurnCeiling, "max_turns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			log, err := OpenDailySessionLog(dir)
			if err != nil {
				t.Fatal(err)
			}
			a := tc.run(t, log)
			got := a.LastRunOutcome().Stop
			if got != tc.wantStop {
				t.Fatalf("LastRunOutcome = %q, want %q", got, tc.wantStop)
			}
			finished := finishedRecords(t, readOnlySessionLog(t, dir))
			if len(finished) != 1 || finished[0].Stop != tc.wantLog {
				t.Fatalf("log stop = %+v, want %q", finished, tc.wantLog)
			}
			if w, ok := wantLog[got]; ok && w != finished[0].Stop {
				t.Fatalf("log %q and outcome %q disagree", finished[0].Stop, got)
			}
			if finished[0].Stop != "answer" && finished[0].Stop != "max_turns" && finished[0].Error == "" {
				t.Fatalf("a %q record carries no error text", finished[0].Stop)
			}
		})
	}
}

func runLogged(t *testing.T, log *DailySessionLog, ctx context.Context, step func(context.Context, int) (chat.Message, error)) *Agent {
	t.Helper()
	a := newSessionLogAgent(t, log, nil, &roundBackend{step: step})
	a.maxTurns = 2
	a.dryRun = true
	_ = a.Run(ctx, "check the cluster")
	return a
}

func readOnlySessionLog(t *testing.T, dir string) []byte {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "agent-*.jsonl"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("session log files = %v (%v)", matches, err)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
