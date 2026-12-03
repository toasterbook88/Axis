package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/toasterbook88/axis/internal/mcpclient"
)

// maxRunningSubAgents caps the sub-agents running at once in one session,
// counted on the root across every depth, sync and async. It equals
// maxParallelTools so one round can still fan out fully.
const maxRunningSubAgents = maxParallelTools

// subAgentLimitText is the refusal for a spawn at the running cap while the
// caller's own store holds a running background sub-agent, which its
// check_task can watch. Every refusal tells the model not to retry, so a loop
// does not spin on the cap.
const subAgentLimitText = "sub-agent limit reached (6 running); wait for a running background one to end, using check_task, before spawning again; do not retry this spawn now"

// subAgentSyncLimitText is the refusal at the cap when every running
// sub-agent is sync: they belong to the current round and return with it,
// so check_task has nothing to watch.
const subAgentSyncLimitText = "sub-agent limit reached (6 running, all waiting in this round); they return with it, so finish this round before spawning again; do not retry this spawn now"

// subAgentOthersLimitText is the refusal at the cap when background
// sub-agents run but none is in the caller's own store, so check_task
// cannot see them.
const subAgentOthersLimitText = "sub-agent limit reached (6 running, none of them background sub-agents you started); they end on their own, so continue without spawning for now; do not retry this spawn now"

// closeWait bounds how long Close and a child's fold of its own async tasks
// wait for task goroutines after cancelling them. It matches the console's
// own shutdown wait. Tests shorten it.
var closeWait = 3 * time.Second

// registryConfig is the registry setup New and a sub-agent share, so a child
// is configured by the same code as its parent.
type registryConfig struct {
	Scope           ToolScope
	EagerTools      []string
	DisableDeferral bool
	ResultCap       int
	MCP             *mcpclient.Registry
	// Checkpoints, when set, replaces the registry's own checkpointer, so a
	// child's write is the session's latest mutation for the root's
	// undo_last and review_changes. The todo store stays per registry.
	Checkpoints *checkpointer
	// Child marks a sub-agent's registry; Withheld names tools it never offers.
	Child    bool
	Withheld []string
}

// configureRegistry applies cfg to r.
func configureRegistry(r *ToolRegistry, cfg registryConfig) {
	if r == nil {
		return
	}
	r.SetScope(cfg.Scope)
	r.SetEagerTools(cfg.EagerTools)
	r.SetDisableDeferral(cfg.DisableDeferral)
	r.SetResultCapBytes(cfg.ResultCap)
	if cfg.Checkpoints != nil {
		r.checkpoints = cfg.Checkpoints
	}
	r.child = cfg.Child
	for _, name := range cfg.Withheld {
		if r.withheld == nil {
			r.withheld = make(map[string]bool)
		}
		r.withheld[name] = true
	}
	if cfg.MCP != nil {
		r.RegisterMCPTools(cfg.MCP)
	}
}

// childRegistryConfig reads r's setup for a sub-agent spawned now.
func (r *ToolRegistry) childRegistryConfig(scope ToolScope, mcp *mcpclient.Registry) registryConfig {
	eager := make([]string, 0, len(r.eagerAllowlist))
	for name := range r.eagerAllowlist {
		eager = append(eager, name)
	}
	sort.Strings(eager)
	return registryConfig{
		Scope:           scope,
		EagerTools:      eager,
		DisableDeferral: r.disableDeferral,
		ResultCap:       r.resultCapBytes,
		MCP:             mcp,
		Checkpoints:     r.checkpoints,
		Child:           true,
	}
}

// scopeRank orders scopes from narrowest to widest.
func scopeRank(s ToolScope) int {
	switch s {
	case ScopeCluster:
		return 0
	case ScopeEdit:
		return 2
	case ScopeExec:
		return 3
	default:
		return 1
	}
}

// minScope returns the narrower of two scopes.
func minScope(a, b ToolScope) ToolScope {
	if scopeRank(b) < scopeRank(a) {
		return b
	}
	return a
}

// top returns the session's root agent: a itself unless a is a sub-agent.
// Approval state, the confirm func and its gate, the running cap and Close
// all live on the root.
func (a *Agent) top() *Agent {
	if a.root != nil {
		return a.root
	}
	return a
}

// registryScope reads a's registry scope under the root's dispatchMu, the
// lock SetAutonomy writes it under.
func (a *Agent) registryScope() ToolScope {
	root := a.top()
	root.dispatchMu.Lock()
	defer root.dispatchMu.Unlock()
	if a.tools == nil {
		return ScopeObserve
	}
	return a.tools.scope
}

// effectiveScope is the scope a sub-agent may use now: the lower of its spawn
// scope and the root's current scope. Lowering the root's mode narrows every
// running child; raising it again restores a child up to its spawn scope and
// never past it. For the root it is its own scope.
func (a *Agent) effectiveScope() ToolScope {
	if a.root == nil {
		return a.registryScope()
	}
	return minScope(a.spawnScope, a.root.registryScope())
}

// syncChildScope sets a sub-agent's registry to its effective scope at the
// start of a round and refreshes its tool list, so it advertises only what it
// can call.
func (a *Agent) syncChildScope() {
	if a.root == nil || a.tools == nil {
		return
	}
	eff := a.effectiveScope()
	root := a.top()
	root.dispatchMu.Lock()
	changed := a.tools.scope != eff
	if changed {
		a.tools.SetScope(eff)
	}
	root.dispatchMu.Unlock()
	if changed {
		a.refreshVisibleTools()
	}
}

// loweredScopeError refuses a sub-agent's call to a tool its effective scope
// no longer shows: the operator lowered the session after the round began.
func (a *Agent) loweredScopeError(name string) error {
	if a.root == nil || a.tools == nil || isBridgeTool(name) {
		return nil
	}
	eff := a.effectiveScope()
	if a.tools.callableNonBridgeInScope(name, eff) {
		return nil
	}
	a.noteScopeRefused(name)
	return fmt.Errorf("tool %q is not available in this mode: the operator lowered the session to %s", name, eff)
}

// acquireSubAgent counts one more running sub-agent on the root, or refuses
// at the cap with the text that fits what is running.
func (a *Agent) acquireSubAgent(async bool) error {
	// check_task reads only the caller's own store, so the refusal names it
	// only when that store holds a running background sub-agent.
	own := 0
	if a.backgroundTasks != nil {
		own = a.backgroundTasks.runningSubAgents()
	}
	root := a.top()
	root.subMu.Lock()
	defer root.subMu.Unlock()
	if root.runningSubAgents >= maxRunningSubAgents {
		switch {
		case own > 0:
			return fmt.Errorf("%s", subAgentLimitText)
		case root.runningAsyncSubAgents == 0:
			return fmt.Errorf("%s", subAgentSyncLimitText)
		default:
			return fmt.Errorf("%s", subAgentOthersLimitText)
		}
	}
	root.runningSubAgents++
	if async {
		root.runningAsyncSubAgents++
	}
	return nil
}

// nextSpawnID returns a session-unique sub-agent id from the root's counter.
func (a *Agent) nextSpawnID() string {
	root := a.top()
	root.subMu.Lock()
	defer root.subMu.Unlock()
	root.spawnSeq++
	return fmt.Sprintf("sa-%d", root.spawnSeq)
}

func (a *Agent) releaseSubAgent(async bool) {
	root := a.top()
	root.subMu.Lock()
	defer root.subMu.Unlock()
	if root.runningSubAgents > 0 {
		root.runningSubAgents--
	}
	if async && root.runningAsyncSubAgents > 0 {
		root.runningAsyncSubAgents--
	}
}

// quiet reports whether a's records and events must be dropped: the session
// was closed, or a or one of its parents was dropped by a fold that gave up
// waiting for it.
func (a *Agent) quiet() bool {
	if a.top().closed.Load() {
		return true
	}
	for ag := a; ag != nil; ag = ag.parent {
		if ag.discarded.Load() {
			return true
		}
	}
	return false
}

// unattendedRefusalKey marks a tool call of an async sub-agent whose confirm
// was refused because nobody can answer it.
type unattendedRefusalKey struct{}

func markUnattendedRefusal(ctx context.Context) {
	if flag, ok := ctx.Value(unattendedRefusalKey{}).(*atomic.Bool); ok {
		flag.Store(true)
	}
}

// refuseUnattended is the surface confirm of an async sub-agent. It runs under
// the root's autonomy policy, so the mode's own approvals still apply; any
// call that would reach the operator is refused instead.
func refuseUnattended(string, string, int) ConfirmResult { return ConfirmNo }

// unattendedRefusalHint is added to the error of a refused call so the child
// reports the need in its answer instead of retrying.
const unattendedRefusalHint = "a background sub-agent cannot ask the operator; say in your final answer what needs approval"

// CloseReport lists the sub-agent tasks Close dealt with. Cancelled tasks
// reached the cancelled state inside the wait, so their goroutine returned.
// Stopping tasks had not returned when the wait ended: their cancel was
// requested but not confirmed, and their late results are dropped.
type CloseReport struct {
	Cancelled []string
	Stopping  []string
}

// Lines returns the report as the lines a surface prints on its error
// writer, one per non-empty list.
func (r CloseReport) Lines() []string {
	var out []string
	if n := len(r.Cancelled); n > 0 {
		out = append(out, fmt.Sprintf("cancelled %d open sub-agent task(s): %s", n, strings.Join(r.Cancelled, ", ")))
	}
	if n := len(r.Stopping); n > 0 {
		out = append(out, fmt.Sprintf("%d sub-agent task(s) still stopping after %s, may still be running, results dropped: %s",
			n, closeWait, strings.Join(r.Stopping, ", ")))
	}
	return out
}

// Close ends the session's sub-agents. It marks the session closed, closes
// the task store so no task can be added, cancels the session context and
// every task that was running, and waits up to closeWait for task
// goroutines to return. A task that returns after Close changes nothing: no
// state, no result, no session-log event. A second call returns an empty
// report. Close on a sub-agent closes nothing.
func (a *Agent) Close() CloseReport {
	if a == nil || a.root != nil {
		return CloseReport{}
	}
	if !a.closed.CompareAndSwap(false, true) {
		return CloseReport{}
	}
	// Take the running list before the session cancel, so a task that ends
	// because of that cancel is still reported.
	var running []*backgroundTask
	if a.backgroundTasks != nil {
		running = a.backgroundTasks.closeRunning()
	}
	if a.sessionCancel != nil {
		a.sessionCancel()
	}
	cancelled, stopping := cancelAndWaitTasks(running, closeWait)
	return CloseReport{Cancelled: cancelled, Stopping: stopping}
}

// cancelAndWait closes s, so add refuses any later task, and cancels and
// waits for the tasks that were running, as cancelAndWaitTasks does.
func (s *backgroundTaskStore) cancelAndWait(wait time.Duration) (cancelled, stopping []string) {
	return cancelAndWaitTasks(s.closeRunning(), wait)
}

// cancelAndWaitTasks cancels each task in running, waits up to wait for
// their goroutines to return and drops the ones that did not. It returns the
// ids that ended cancelled and the ids still stopping, in the order given.
func cancelAndWaitTasks(running []*backgroundTask, wait time.Duration) (cancelled, stopping []string) {
	for _, t := range running {
		if t.cancel != nil {
			t.cancel()
		}
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	expired := false
	for _, t := range running {
		if !expired && t.done != nil {
			select {
			case <-t.done:
			case <-deadline.C:
				expired = true
			}
		}
		if t.dropIfRunning() {
			stopping = append(stopping, t.id)
			continue
		}
		if t.currentState() == bgTaskCancelled {
			cancelled = append(cancelled, t.id)
		}
	}
	return cancelled, stopping
}

// waitTasks waits for every running task in s to return or for ctx to end.
// It reports whether every task returned.
func (s *backgroundTaskStore) waitTasks(ctx context.Context) bool {
	for _, t := range s.snapshot() {
		if t.done == nil {
			continue
		}
		select {
		case <-t.done:
		case <-ctx.Done():
			return false
		}
	}
	return true
}

// foldNestedTasks finishes a sub-agent's own async tasks before its result
// goes back to its parent, so no grandchild is left in a store nobody reads.
// It waits for them on ctx, the context the child was dispatched under. When
// ctx ends first, the child's session is cancelled and the fold waits up to
// closeWait more; a task that has not returned by then is dropped. Each task's
// result follows the child's answer under "nested <spawn-id>/<id>: <outcome>",
// where spawn-id is the child's own.
func (a *Agent) foldNestedTasks(ctx context.Context, child *Agent, spawnID string) string {
	store := child.backgroundTasks
	if store == nil || len(store.snapshot()) == 0 {
		return ""
	}
	stopping := map[string]bool{}
	if !store.waitTasks(ctx) {
		if child.sessionCancel != nil {
			child.sessionCancel()
		}
		_, ids := store.cancelAndWait(closeWait)
		for _, id := range ids {
			stopping[id] = true
		}
	}
	var b strings.Builder
	for _, t := range store.snapshot() {
		fmt.Fprintf(&b, "\nnested %s/%s: ", spawnID, t.id)
		if stopping[t.id] {
			b.WriteString("stopping, may still be running, results dropped\n")
			continue
		}
		st, output, outcome := t.statusSnapshot()
		b.WriteString(st.checkLabel())
		if outcome != nil {
			fmt.Fprintf(&b, " (%s %d/%d)", outcomeReason(outcome), outcome.Outcome.Turns, outcome.Outcome.MaxTurns)
		}
		b.WriteByte('\n')
		if strings.TrimSpace(output) != "" {
			b.WriteString(strings.TrimRight(output, "\n"))
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func outcomeReason(e *SubAgentError) string {
	if e.Reason != "" {
		return e.Reason
	}
	return string(e.State)
}

// childCallPrefix matches the spawn-id segments a sub-agent's events carry
// in front of a backend call id: "sa-N/", one per depth.
var childCallPrefix = regexp.MustCompile(`^sa-[0-9]+/`)

// SubAgentCallDepth reports how many sub-agent levels below the root a tool
// call id comes from. A root call is depth 0. A surface uses it to indent or
// tag a child's tool badges.
func SubAgentCallDepth(id string) int {
	depth := 0
	for {
		loc := childCallPrefix.FindStringIndex(id)
		if loc == nil {
			return depth
		}
		depth++
		id = id[loc[1]:]
	}
}

// errSessionClosed is returned by a run or tool call that starts after its
// session ended.
var errSessionClosed = errors.New("session closed")

// sessionErr reports errSessionClosed once the agent's session context has
// ended.
func (a *Agent) sessionErr() error {
	if a.sessionCtx != nil && a.sessionCtx.Err() != nil {
		return errSessionClosed
	}
	return nil
}

// runSessionErr is sessionErr for a run under the caller's context outer.
// When the session ended because outer was cancelled (a sub-agent's turn or
// task), the run reports outer's own error, so the outcome names the
// cancel's cause whichever check sees it first.
func (a *Agent) runSessionErr(outer context.Context) error {
	if a.sessionErr() == nil {
		return nil
	}
	if err := outer.Err(); err != nil {
		return err
	}
	return errSessionClosed
}
