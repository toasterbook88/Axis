package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/chat"
)

// lastRoundStop keeps calling tools. At round `last` it either cancels the
// caller's context (cancel set) or waits for the run's own deadline, then
// returns the tool call anyway, so the last round's tools absorb the stop
// and Run returns nil.
type lastRoundStop struct {
	mu     sync.Mutex
	round  int
	last   int
	cancel context.CancelFunc
}

func (s *lastRoundStop) ChatStream(ctx context.Context, _ []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	s.mu.Lock()
	s.round++
	n := s.round
	s.mu.Unlock()
	if n == s.last {
		if s.cancel != nil {
			s.cancel()
		} else {
			<-ctx.Done()
		}
	}
	return toolCall("c1", "cluster_status", `{}`), nil
}

func newOneShotAgent(be agent.ChatBackend, maxTurns int, out, errW io.Writer, rec *pipedApprovals) *agent.Agent {
	return agent.New(agent.Config{
		Backend: be, MaxTurns: maxTurns, MaxTokens: 100000, DryRun: true,
		ToolContext: &agent.ToolContext{}, Output: out,
		Observer: observerForPipedMode(true, errW, false),
		Confirm:  confirmForPipedMode(true, errW, rec),
	})
}

// runPipedStop drives runOneShotPiped through a last-round cancel or a
// last-round deadline.
func runPipedStop(t *testing.T, cancelled bool, format string) pipedRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	be := &lastRoundStop{last: 2}
	timeout := 5 * time.Second
	if cancelled {
		be.cancel = cancel
	} else {
		timeout = 50 * time.Millisecond
	}
	var stdout, stderr bytes.Buffer
	rec := &pipedApprovals{}
	agentOut := io.Writer(&stdout)
	if format == "json" {
		agentOut = &stderr
	}
	a := newOneShotAgent(be, 2, agentOut, &stderr, rec)
	err := runOneShotPiped(ctx, a, "check the cluster", pipedRunOptions{
		Out: &stdout, ErrW: &stderr, Timeout: timeout, Format: format, Approvals: rec,
	})
	return pipedRun{err: err, stdout: stdout.String(), stderr: stderr.String()}
}

// A last-round cancel or deadline takes the existing failed path in both
// formats: exit 4, the failure line, no token summary, no ceiling notice.
func TestPipedRunLastRoundStopIsFailed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancelled bool
		state     string
		cause     error
	}{
		{"cancel", true, "cancelled", context.Canceled},
		{"deadline", false, "failed", context.DeadlineExceeded},
	} {
		for _, format := range []string{"text", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				r := runPipedStop(t, tc.cancelled, format)
				if got := ExitCode(r.err); got != ExitErrCommandFail {
					t.Fatalf("exit code = %d (%v), want %d\nstderr:\n%s", got, r.err, ExitErrCommandFail, r.stderr)
				}
				if !errors.Is(r.err, tc.cause) && !strings.Contains(r.err.Error(), tc.cause.Error()) {
					t.Fatalf("error = %v, want %v", r.err, tc.cause)
				}
				if !strings.Contains(r.stderr, "error: Agent failed: "+tc.cause.Error()) {
					t.Fatalf("failure line missing:\n%s", r.stderr)
				}
				for _, banned := range []string{"tokens", "ceiling", "maximum turns"} {
					if strings.Contains(r.stderr, banned) {
						t.Fatalf("stderr mentions %q:\n%s", banned, r.stderr)
					}
				}
				if format != "json" {
					return
				}
				doc := decodeAgentDoc(t, r.stdout)
				d := doc.Data
				if doc.OK || doc.Status != "failed" || d.Outcome != "failed" || d.ExitCode != 4 {
					t.Fatalf("doc = %+v", doc)
				}
				if d.Error == "" || d.FinalText != "" {
					t.Fatalf("error=%q final_text=%q", d.Error, d.FinalText)
				}
				if d.State != tc.state || d.Reason != "" {
					t.Fatalf("state=%q reason=%q, want %q and none", d.State, d.Reason, tc.state)
				}
			})
		}
	}
}

// state and reason carry the shared words for every outcome. reason is
// absent, not empty, when there is none.
func TestPipedRunJSONStateAndReason(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     func(t *testing.T) pipedRun
		outcome string
		state   string
		reason  string
	}{
		{"answered", func(t *testing.T) pipedRun {
			return runPiped(t, &scriptedBackend{steps: []chat.Message{answer("ok")}}, 3, false, "json")
		}, "answered", "completed", ""},
		{"turn ceiling", func(t *testing.T) pipedRun {
			return runPiped(t, &scriptedBackend{steps: []chat.Message{toolCall("c1", "cluster_status", `{}`)}}, 2, true, "json")
		}, "turn_ceiling", "failed", "turn_ceiling"},
		{"needs input", func(t *testing.T) pipedRun {
			be := &scriptedBackend{steps: []chat.Message{
				toolCall("c1", "run_shell", `{"command":"git push origin main"}`), answer("needs approval"),
			}}
			return runPipedMode(t, be, 5, false, "json", agent.AutonomyFull)
		}, "needs_input", "failed", "needs_input"},
		{"failed", func(t *testing.T) pipedRun {
			return runPiped(t, &scriptedBackend{err: errors.New("backend down")}, 3, false, "json")
		}, "failed", "failed", ""},
		{"cancelled", func(t *testing.T) pipedRun {
			return runPipedStop(t, true, "json")
		}, "failed", "cancelled", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.run(t)
			doc := decodeAgentDoc(t, r.stdout)
			d := doc.Data
			if d.Outcome != tc.outcome || doc.Status != tc.outcome {
				t.Fatalf("outcome=%q status=%q, want %q", d.Outcome, doc.Status, tc.outcome)
			}
			if d.State != tc.state || d.Reason != tc.reason {
				t.Fatalf("state=%q reason=%q, want %q %q", d.State, d.Reason, tc.state, tc.reason)
			}
			var raw struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
				t.Fatal(err)
			}
			if _, ok := raw.Data["reason"]; ok != (tc.reason != "") {
				t.Fatalf("reason present = %v, want %v: %s", ok, tc.reason != "", r.stdout)
			}
		})
	}
}

func TestClassifyPipedRunCancelledStop(t *testing.T) {
	// A last-round cancel returns nil from Run; the stop alone must fail it.
	if outcome, code := classifyPipedRun(nil, agent.RunStopCancelled, 0); outcome != pipedOutcomeFailed || code != ExitErrCommandFail {
		t.Fatalf("got (%s, %d), want (failed, 4)", outcome, code)
	}
}

// A startup failure document carries the failed state too.
func TestPipedStartupFailureState(t *testing.T) {
	var out bytes.Buffer
	writePipedStartupFailure(&out, errors.New("no backend"), 5)
	if d := decodeAgentDoc(t, out.String()).Data; d.State != "failed" || d.Reason != "" {
		t.Fatalf("data = %+v", d)
	}
}

// The positional one-shot exits 0 only for an answer: 8 at the ceiling, 4
// on a last-round cancel or deadline.
func TestLegacyOneShotExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		be      func(cancel context.CancelFunc) agent.ChatBackend
		timeout time.Duration
		code    int
		stderr  string
	}{
		{"answered", func(context.CancelFunc) agent.ChatBackend {
			return &scriptedBackend{steps: []chat.Message{answer("all healthy")}}
		}, 5 * time.Second, ExitOK, ""},
		{"ceiling", func(context.CancelFunc) agent.ChatBackend {
			return &scriptedBackend{steps: []chat.Message{toolCall("c1", "cluster_status", `{}`)}}
		}, 5 * time.Second, ExitErrAgentTurnCeiling, ""},
		{"last-round cancel", func(cancel context.CancelFunc) agent.ChatBackend {
			return &lastRoundStop{last: 2, cancel: cancel}
		}, 5 * time.Second, ExitErrCommandFail, "error: Agent failed: context canceled"},
		{"last-round deadline", func(context.CancelFunc) agent.ChatBackend {
			return &lastRoundStop{last: 2}
		}, 50 * time.Millisecond, ExitErrCommandFail, "error: Agent failed: context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var stdout, stderr bytes.Buffer
			a := agent.New(agent.Config{
				Backend: tc.be(cancel), MaxTurns: 2, MaxTokens: 100000, DryRun: true,
				ToolContext: &agent.ToolContext{}, Output: &stdout,
			})
			err := runOneShotLegacy(ctx, a, "check the cluster", &stdout, &stderr, tc.timeout)
			if got := ExitCode(err); got != tc.code {
				t.Fatalf("exit code = %d (%v), want %d\nstderr:\n%s", got, err, tc.code, stderr.String())
			}
			if tc.stderr != "" && !strings.Contains(stderr.String(), tc.stderr) {
				t.Fatalf("stderr missing %q:\n%s", tc.stderr, stderr.String())
			}
			if tc.code == ExitErrAgentTurnCeiling && err.Error() != "agent stopped at the 2-turn ceiling without a final answer" {
				t.Fatalf("ceiling message = %q", err.Error())
			}
			if tc.code == ExitOK && stderr.Len() != 0 {
				t.Fatalf("answered run wrote to stderr: %q", stderr.String())
			}
		})
	}
}
