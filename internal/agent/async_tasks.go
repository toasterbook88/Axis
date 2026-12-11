package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/ui"
)

// backgroundTask tracks one asynchronously-running command started by the
// run_background tool. Output is captured incrementally so check_task can
// report partial progress while the command is still running.
type backgroundTask struct {
	id        string
	command   string
	node      string // empty = local
	startedAt time.Time
	mu        sync.Mutex
	output    bytes.Buffer
	state     bgTaskState    // guarded by mu; changed only via finish
	outcome   *SubAgentError // guarded by mu; set by finish for a sub-agent that did not answer
	cancel    context.CancelFunc
	// done is closed when the task's goroutine returns. Close and a
	// sub-agent's fold wait on it.
	done chan struct{}
	// dropped is set, under mu, when a wait gave up on the task: its late
	// result changes nothing.
	dropped bool
	// agent is the sub-agent the task runs, nil for a shell task.
	agent *Agent
}

// bgTaskState is the explicit lifecycle of a background task. It replaces the
// former done/failed bool pair, which could represent the illegal combination
// failed-but-not-done.
//
//	running --(runner returns nil)--> succeeded
//	running --(runner returns err)--> failed
//	running --(task context ended)--> cancelled
//
// succeeded, failed and cancelled are terminal.
type bgTaskState int

const (
	bgTaskRunning bgTaskState = iota
	bgTaskSucceeded
	bgTaskFailed
	bgTaskCancelled
)

// bgTaskTransitions is the single source of truth for legal state changes.
// A state with no entry is terminal.
var bgTaskTransitions = map[bgTaskState][]bgTaskState{
	bgTaskRunning: {bgTaskSucceeded, bgTaskFailed, bgTaskCancelled},
}

// canTransition reports whether from -> to is a legal lifecycle change.
func (s bgTaskState) canTransition(to bgTaskState) bool {
	for _, next := range bgTaskTransitions[s] {
		if next == to {
			return true
		}
	}
	return false
}

// checkLabel is the state word check_task reports. The wording is an
// agent-facing compat surface: it differs from listLabel ("completed" vs
// "done") and both are kept as they were.
func (s bgTaskState) checkLabel() string {
	switch s {
	case bgTaskSucceeded:
		return "completed"
	case bgTaskFailed:
		return "failed"
	case bgTaskCancelled:
		return "cancelled"
	default:
		return "running"
	}
}

// listLabel is the state word list_background_tasks reports.
func (s bgTaskState) listLabel() string {
	switch s {
	case bgTaskSucceeded:
		return "done"
	case bgTaskFailed:
		return "failed"
	case bgTaskCancelled:
		return "cancelled"
	default:
		return "running"
	}
}

// statusSnapshot returns the state, output and sub-agent outcome under one lock.
func (t *backgroundTask) statusSnapshot() (bgTaskState, string, *SubAgentError) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state, t.output.String(), t.outcome
}

// currentState returns the task's current state.
func (t *backgroundTask) currentState() bgTaskState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// finish moves a running task to its terminal state from the runner's error,
// and records a sub-agent's outcome (nil for a shell task or an answer). It
// reports false, leaving the task unchanged, when the task has already
// finished: the first outcome wins.
func (t *backgroundTask) finish(runErr error, outcome *SubAgentError) bool {
	to := bgTaskSucceeded
	if runErr != nil {
		to = bgTaskFailed
	}
	return t.settle(to, nil, outcome)
}

// settle appends output and moves a running task to its terminal state in
// one step. It reports false, changing nothing, when the task already
// finished or a wait dropped it.
func (t *backgroundTask) settle(to bgTaskState, output []byte, outcome *SubAgentError) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dropped || !t.state.canTransition(to) {
		return false
	}
	t.output.Write(output)
	t.state = to
	t.outcome = outcome
	// A finished task keeps its result, not its sub-agent's conversation
	// and registry.
	t.agent = nil
	return true
}

// dropIfRunning marks a task that is still running as dropped and reports
// whether it did. A dropped task's goroutine may still be running; its late
// result is ignored, and so are the records and events of its sub-agent.
func (t *backgroundTask) dropIfRunning() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state != bgTaskRunning {
		return false
	}
	t.dropped = true
	if t.agent != nil {
		t.agent.discarded.Store(true)
	}
	return true
}

// appendOutput appends command output under the lock. A dropped task takes
// no more output.
func (t *backgroundTask) appendOutput(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dropped {
		return
	}
	t.output.Write(p)
}

// backgroundTaskStore holds all background tasks started in a session. Safe
// for concurrent use (tasks are checked from the agent loop while running).
type backgroundTaskStore struct {
	mu    sync.Mutex
	tasks map[string]*backgroundTask
	seq   int
	// closed is set by closeRunning in the same locked step that takes the
	// running list, so a task is either in that list or refused by add.
	closed bool
}

func newBackgroundTaskStore() *backgroundTaskStore {
	return &backgroundTaskStore{tasks: make(map[string]*backgroundTask)}
}

func (s *backgroundTaskStore) nextID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	return fmt.Sprintf("bg-%d", s.seq)
}

// add stores t and reports true, or reports false and stores nothing once
// the store is closed. A caller that gets false must cancel t's context and
// return errSessionClosed.
func (s *backgroundTaskStore) add(t *backgroundTask) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.tasks[t.id] = t
	return true
}

func (s *backgroundTaskStore) get(id string) (*backgroundTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	return t, ok
}

// snapshot returns the tasks in creation order for list_background_tasks.
func (s *backgroundTaskStore) snapshot() []*backgroundTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sortedLocked()
}

// closeRunning closes the store and returns its running tasks in creation
// order, in one locked step, so every task is either in the list or refused
// by add.
func (s *backgroundTaskStore) closeRunning() []*backgroundTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	var running []*backgroundTask
	for _, t := range s.sortedLocked() {
		if t.currentState() == bgTaskRunning {
			running = append(running, t)
		}
	}
	return running
}

// runningSubAgents counts the store's running sub-agent tasks.
func (s *backgroundTaskStore) runningSubAgents() int {
	n := 0
	for _, t := range s.snapshot() {
		t.mu.Lock()
		if t.state == bgTaskRunning && t.agent != nil {
			n++
		}
		t.mu.Unlock()
	}
	return n
}

func (s *backgroundTaskStore) sortedLocked() []*backgroundTask {
	out := make([]*backgroundTask, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].startedAt.Before(out[j].startedAt) })
	return out
}

// --- run_background / check_task / list_background_tasks args ---

type runBackgroundArgs struct {
	Command string `json:"command"`
	Node    string `json:"node,omitempty"`
}

type checkTaskArgs struct {
	ID      string `json:"id"`
	WaitFor string `json:"wait_for,omitempty"`
}

// runBackgroundTask launches the command in a goroutine and returns its task
// ID immediately. Local commands use RunShell (guarded). Remote commands use
// RunOnNode (guarded with RequestedNode pin) — never raw SSH bypass.
//
// Runners are snapshotted before the goroutine starts so a concurrent /model
// SetRunShell/SetRunOnNode cannot change provenance mid-flight for this job.
//
// The task's context comes from the session, not from the dispatching tool
// call: a background command keeps running after the turn that started it
// returns. It ends when it finishes, or when Close (or, for a sub-agent, the
// end of that sub-agent's run) cancels the session.
func (a *Agent) runBackgroundTask(_ context.Context, args runBackgroundArgs) (string, error) {
	if strings.TrimSpace(args.Command) == "" {
		return "", fmt.Errorf("run_background requires a non-empty \"command\" argument")
	}
	if a.backgroundTasks == nil {
		return "", fmt.Errorf("background task store not configured")
	}
	node := strings.TrimSpace(args.Node)
	// Snapshot runners under lock before launch (stable for this task's lifetime).
	runLocal := a.shellRunner()
	runNode := a.nodeRunner()
	if node != "" && runNode == nil {
		return "", fmt.Errorf("runOnNode runner unavailable; Layer 4 contract violation for remote background")
	}
	if node == "" && runLocal == nil {
		return "", fmt.Errorf("runShell runner unavailable for local background")
	}
	taskCtx, cancel := context.WithCancel(a.sessionContext())
	task := &backgroundTask{
		command:   args.Command,
		node:      node,
		startedAt: time.Now(),
		cancel:    cancel,
		done:      make(chan struct{}),
	}
	task.id = a.backgroundTasks.nextID()
	if !a.backgroundTasks.add(task) {
		cancel()
		return "", errSessionClosed
	}

	go func() {
		defer close(task.done)
		defer cancel()
		var out string
		var runErr error
		if node != "" {
			out, runErr = runNode(taskCtx, node, args.Command)
		} else {
			out, runErr = runLocal(taskCtx, args.Command)
		}
		if out != "" {
			task.appendOutput([]byte(out))
		}
		if runErr != nil {
			task.appendOutput(fmt.Appendf(nil, "\n[error: %s]\n", runErr.Error()))
		}
		if taskCtx.Err() != nil {
			// Only Close or the end of the session cancels taskCtx.
			task.settle(bgTaskCancelled, nil, nil)
			return
		}
		task.finish(runErr, nil)
	}()

	// Use trimmed node for display so whitespace-only "node" reports local
	// execution (matches the actual runner choice above).
	loc := "locally"
	if node != "" {
		loc = "on " + node
	}
	if a.verbose {
		fmt.Fprintf(a.output, "%s Started background task %s (%s)\n", ui.Cyan("⤴"), task.id, loc)
	}
	return fmt.Sprintf("Background task %s started: running %s. Command: %s\nUse check_task with id %q to poll for results.", task.id, loc, truncateRunes(args.Command, 120), task.id), nil
}

// checkBackgroundTask returns the status and captured output of a task. If
// wait_for is set and the task is still running, it blocks up to that duration
// for completion before reporting (useful for "run, then wait a bit").
func (a *Agent) checkBackgroundTask(ctx context.Context, args checkTaskArgs) (string, error) {
	if args.ID == "" {
		return "", fmt.Errorf("check_task requires a non-empty \"id\" argument")
	}
	task, ok := a.backgroundTasks.get(args.ID)
	if !ok {
		return "", fmt.Errorf("no background task with id %q", args.ID)
	}

	// wait_for arrives as a string (e.g. "30s") since encoding/json cannot
	// unmarshal a JSON string into time.Duration directly.
	var waitFor time.Duration
	if strings.TrimSpace(args.WaitFor) != "" {
		parsed, err := time.ParseDuration(args.WaitFor)
		if err != nil {
			return "", fmt.Errorf("invalid wait_for duration %q: %w", args.WaitFor, err)
		}
		waitFor = parsed
	}

	if task.currentState() == bgTaskRunning && waitFor > 0 {
		deadline := time.Now().Add(waitFor)
		// Use a ticker instead of time.After to avoid accumulating leaked
		// timers across loop iterations.
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return formatTaskStatus(task), nil
			case <-ticker.C:
			}
			if task.currentState() != bgTaskRunning {
				break
			}
		}
	}
	return formatTaskStatus(task), nil
}

func formatTaskStatus(t *backgroundTask) string {
	st, output, outcome := t.statusSnapshot()
	state := st.checkLabel()
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s: %s\n", t.id, state)
	if outcome != nil {
		detail := fmt.Sprintf("%d/%d turns", outcome.Outcome.Turns, outcome.Outcome.MaxTurns)
		if outcome.Reason != "" {
			detail = outcome.Reason + ", " + detail
		}
		fmt.Fprintf(&b, "Outcome: %s (%s)\n", outcome.State, detail)
	}
	if t.node != "" {
		fmt.Fprintf(&b, "Node: %s\n", t.node)
	}
	fmt.Fprintf(&b, "Command: %s\n", truncateRunes(t.command, 200))
	fmt.Fprintf(&b, "Started: %s ago\n", time.Since(t.startedAt).Round(time.Second))
	fmt.Fprintf(&b, "Output (%d chars):\n", len(output))
	if output == "" {
		b.WriteString("(no output yet)\n")
	} else {
		b.WriteString(output)
		if !strings.HasSuffix(output, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// listBackgroundTasks returns a one-line summary of every background task in
// the session.
func (a *Agent) listBackgroundTasks() string {
	tasks := a.backgroundTasks.snapshot()
	if len(tasks) == 0 {
		return "No background tasks in this session."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Background tasks (%d):\n", len(tasks))
	for _, t := range tasks {
		state := t.currentState().listLabel()
		where := "local"
		if t.node != "" {
			where = t.node
		}
		fmt.Fprintf(&b, "  %s  [%s]  %s  (%s)  %s\n", t.id, state, where, time.Since(t.startedAt).Round(time.Second), truncateRunes(t.command, 60))
	}
	return b.String()
}

// dispatchRunBackground is the confirmation-gated entry point for the
// run_background tool. run_background is mutating (it runs a command), so it
// confirms like run_shell before launching the async task. Remote (node set)
// requires a configured RunOnNode runner (Layer 4); there is no raw-SSH path.
func (a *Agent) dispatchRunBackground(ctx context.Context, args json.RawMessage) (string, error) {
	var a0 runBackgroundArgs
	if err := json.Unmarshal(args, &a0); err != nil {
		return "", fmt.Errorf("invalid arguments for run_background: %w", err)
	}
	if strings.TrimSpace(a0.Command) == "" {
		return "", fmt.Errorf("run_background requires a non-empty \"command\" argument")
	}
	if strings.TrimSpace(a0.Node) != "" && a.nodeRunner() == nil {
		return "", fmt.Errorf("runOnNode runner unavailable; Layer 4 contract violation for remote background")
	}
	// Session-level block.
	a.top().dispatchMu.Lock()
	if a.top().blockAll {
		a.top().dispatchMu.Unlock()
		return "", fmt.Errorf("operator has blocked all tool execution for this session")
	}
	a.top().dispatchMu.Unlock()
	// Safety gate + confirmation (mirrors run_shell's gating).
	allowed, reason, score := a.safety(a0.Command)
	forceConfirm := false
	if !allowed {
		forceConfirm = true
		if score < 80 {
			score = 80
		}
	}
	a.top().dispatchMu.Lock()
	needsConfirm := !a.top().sessionApproved["run_background"] || forceConfirm
	a.top().dispatchMu.Unlock()
	if needsConfirm {
		desc := a0.Command
		if a0.Node != "" {
			desc = fmt.Sprintf("[on %s] %s", a0.Node, a0.Command)
		}
		if forceConfirm {
			desc = fmt.Sprintf("[OVERRIDE SAFETY - BLOCKED REASON: %s] %s", reason, desc)
		}
		decision := a.askConfirm(ctx, "run_background", desc, score)
		a.top().dispatchMu.Lock()
		switch decision {
		case ConfirmNo:
			a.top().dispatchMu.Unlock()
			return "", fmt.Errorf("operator declined to run background: %s", a0.Command)
		case ConfirmAlways:
			if !forceConfirm {
				a.top().approveForSession("run_background")
			}
			a.top().dispatchMu.Unlock()
		case ConfirmNever:
			a.top().blockAll = true
			a.top().dispatchMu.Unlock()
			return "", fmt.Errorf("operator has blocked all tool execution for this session")
		case ConfirmYes:
			a.top().dispatchMu.Unlock()
		}
	}
	return a.runBackgroundTask(ctx, a0)
}

// dispatchCheckTask is the read-only entry point for check_task.
func (a *Agent) dispatchCheckTask(ctx context.Context, args json.RawMessage) (string, error) {
	var a0 checkTaskArgs
	if err := json.Unmarshal(args, &a0); err != nil {
		return "", fmt.Errorf("invalid arguments for check_task: %w", err)
	}
	return a.checkBackgroundTask(ctx, a0)
}

// registerBackgroundTools registers run_background, check_task, and
// list_background_tasks. Execution is dispatched through Agent methods
// (special-cased in dispatchToolCall) because they need access to the agent's
// shell runner and the session's background task store.
func (r *ToolRegistry) registerBackgroundTools() {
	r.add("run_background",
		"Start a shell command running in the background (locally or on a named cluster node via SSH) and return a task id immediately without blocking. Poll the result with check_task. Use for long-running work (builds, tests, training) so the agent can continue other work meanwhile. Requires confirmation (it runs a command).",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"command":{"type":"string","description":"Shell command to run in the background"},
				"node":{"type":"string","description":"Optional cluster node to run on via SSH (omit for local)"}
			},
			"required":["command"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			return "", fmt.Errorf("run_background must be dispatched through the agent safety gate")
		},
	)
	r.add("check_task",
		"Check the status and captured output of a background task, such as an async sub-agent started by spawn_subagent with async=true. Returns running/completed/failed/cancelled plus the output so far. Optional wait_for (e.g. \"30s\") blocks up to that duration for completion before reporting. Read-only.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"id":{"type":"string","description":"Background task id (e.g. bg-1)"},
				"wait_for":{"type":"string","description":"Optional duration to wait for completion (e.g. 30s)"}
			},
			"required":["id"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			return "", fmt.Errorf("check_task must be dispatched through the agent")
		},
	)
	r.add("list_background_tasks",
		"List all background tasks in this session, including async sub-agents, with their status (running/done/failed/cancelled), node, elapsed time, and command. Use it to recover a task id. Read-only.",
		json.RawMessage(`{"type":"object","properties":{}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			return "", fmt.Errorf("list_background_tasks must be dispatched through the agent")
		},
	)
}
