package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/state"
)

// peerRoot is a root agent for peer-loop tests: discarded output, a confirm
// that answers yes, an empty cluster view, and the given autonomy mode.
func peerRoot(t *testing.T, be ChatBackend, mode AutonomyMode) *Agent {
	t.Helper()
	a := New(Config{
		Backend:     be,
		MaxTurns:    4,
		MaxTokens:   100000,
		Output:      io.Discard,
		Confirm:     func(_, _ string, _ int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	a.SetAutonomy(mode)
	t.Cleanup(func() { a.Close() })
	return a
}

// D1: the delegate and remote-read sets are deferred at observe, edit and
// exec and hidden at cluster; the never set stays hidden everywhere.
func TestPeerLoopToolVisibilityByScope(t *testing.T) {
	deferred := []string{"spawn_subagent", "check_task", "list_background_tasks", "remote_read_file", "remote_grep", "remote_list"}
	for _, scope := range []ToolScope{ScopeCluster, ScopeObserve, ScopeEdit, ScopeExec} {
		r := NewToolRegistry(NewToolContext(&RuntimeView{}, nil))
		r.SetScope(scope)
		eager := defNames(r)
		for _, name := range deferred {
			want := scope != ScopeCluster
			if got := r.Visible(name); got != want {
				t.Errorf("%s: Visible(%s) = %v, want %v", scope, name, got, want)
			}
			if want && !r.IsDeferred(name) {
				t.Errorf("%s: %s is not deferred", scope, name)
			}
			if containsName(eager, name) {
				t.Errorf("%s: %s advertised eagerly", scope, name)
			}
		}
		for _, never := range []string{"fleet_exec", "run_on_node", "remote_write_file", "remote_tail_logs"} {
			if r.Visible(never) || containsName(eager, never) {
				t.Errorf("%s: never tool %s visible", scope, never)
			}
		}
	}
}

// D1: a child is capped at its spawn scope and follows the root down. A
// child spawned under edit can write; under observe it cannot. When the
// operator lowers the root, the child's next call to a write tool is refused
// with the reason; raising the root again restores the child only up to its
// spawn scope.
func TestChildScopeFollowsRoot(t *testing.T) {
	t.Run("observe parent", func(t *testing.T) {
		a := peerRoot(t, &hookBackend{}, AutonomyDefault)
		child := a.buildChildAgent(childSpec{MaxTurns: 1})
		if child.tools.Visible("write_file") {
			t.Fatal("observe parent's child can see write_file")
		}
		_, err := child.dispatchToolCall(context.Background(), toolCall("c1", "write_file", `{"path":"x","content":"y"}`))
		if err == nil || !strings.Contains(err.Error(), "not available in this mode") {
			t.Fatalf("observe child write: err=%v", err)
		}
	})
	t.Run("edit parent, lowered, raised", func(t *testing.T) {
		a := peerRoot(t, &hookBackend{}, AutonomyEdit)
		child := a.buildChildAgent(childSpec{MaxTurns: 1})
		if child.spawnScope != ScopeEdit || !child.tools.Visible("write_file") {
			t.Fatalf("edit child: spawn scope %s, write_file visible %v", child.spawnScope, child.tools.Visible("write_file"))
		}
		t.Chdir(t.TempDir())
		args := mustJSON(t, map[string]any{"path": "out.txt", "content": "hello\n"})
		if _, err := child.dispatchToolCall(context.Background(), toolCall("c1", "write_file", args)); err != nil {
			t.Fatalf("edit child write: %v", err)
		}

		a.SetAutonomy(AutonomyDefault)
		_, err := child.dispatchToolCall(context.Background(), toolCall("c2", "write_file", args))
		if err == nil || !strings.Contains(err.Error(), "the operator lowered the session to observe") {
			t.Fatalf("lowered child write: err=%v", err)
		}
		child.syncChildScope()
		if child.tools.Visible("write_file") {
			t.Fatal("lowered child still advertises write_file after its next round")
		}

		a.SetAutonomy(AutonomyFull)
		if got := child.effectiveScope(); got != ScopeEdit {
			t.Fatalf("raised root: child effective scope %s, want edit", got)
		}
		child.syncChildScope()
		if !child.tools.Visible("write_file") || child.tools.Visible("run_shell") {
			t.Fatalf("raised root: write_file %v run_shell %v, want true false",
				child.tools.Visible("write_file"), child.tools.Visible("run_shell"))
		}
	})
}

// D3: a child's system prompt lists exactly the tools its registry offers.
// A depth-1 child may delegate once more; a depth-2 child neither sees
// spawn_subagent nor is told it can delegate.
func TestChildPromptListsOwnTools(t *testing.T) {
	a := peerRoot(t, &hookBackend{}, AutonomyFull)
	child := a.buildChildAgent(childSpec{MaxTurns: 1})
	grand := child.buildChildAgent(childSpec{MaxTurns: 1})
	for _, tc := range []struct {
		name     string
		ag       *Agent
		delegate bool
	}{{"depth 1", child, true}, {"depth 2", grand, false}} {
		msgs := tc.ag.conv.Messages()
		if len(msgs) < 2 {
			t.Fatalf("%s: %d messages", tc.name, len(msgs))
		}
		if msgs[1].Content != visibleToolsMessage(tc.ag.tools) {
			t.Errorf("%s: tools message differs from the child's registry:\n%s", tc.name, msgs[1].Content)
		}
		if got := strings.Contains(msgs[0].Content, "delegate one level further"); got != tc.delegate {
			t.Errorf("%s: delegate line present %v, want %v", tc.name, got, tc.delegate)
		}
		if got := tc.ag.tools.Visible("spawn_subagent"); got != tc.delegate {
			t.Errorf("%s: spawn_subagent visible %v, want %v", tc.name, got, tc.delegate)
		}
		if strings.Contains(msgs[0].Content, "read_file") {
			t.Errorf("%s: system prompt names a tool", tc.name)
		}
	}
	if _, err := grand.dispatchToolCall(context.Background(), toolCall("c1", "spawn_subagent", mustJSON(t, briefArgs(map[string]any{"prompt": "x"})))); err == nil {
		t.Fatal("depth-2 child spawned a sub-agent")
	}
}

// targetNodes is the config for the D4 table. "worker" and "worker-1" are
// separate nodes so a name match must be whole-token.
func targetNodes() []config.NodeConfig {
	return []config.NodeConfig{{Name: "worker"}, {Name: "worker-1"}, {Name: "builder"}}
}

func buildFacts(name string) models.NodeFacts {
	return models.NodeFacts{
		Name:   name,
		Status: models.StatusComplete,
		Resources: &models.Resources{
			CPUCores: 8, RAMTotalMB: 8192, RAMFreeMB: 6000, Pressure: "low",
		},
		Tools: []models.ToolInfo{
			{Name: "go", Path: "/usr/bin/go", Class: models.ToolClassBuild},
			{Name: "git", Path: "/usr/bin/git", Class: models.ToolClassBuild},
		},
		CollectedAt: time.Now().UTC(),
	}
}

func viewWith(nodes []config.NodeConfig, facts ...models.NodeFacts) *RuntimeView {
	return &RuntimeView{
		Config:   &config.Config{Nodes: nodes},
		Snapshot: &models.ClusterSnapshot{Nodes: facts},
		State:    &state.ClusterState{Observations: map[string]models.ExecutionObservation{}},
	}
}

// D4: the child's node is picked by the first rule that applies, and the
// receipt names the rule.
func TestSubAgentTargetRules(t *testing.T) {
	loaded := viewWith(targetNodes())
	reloadTo := func(v *RuntimeView) func(context.Context) (*RuntimeView, error) {
		return func(context.Context) (*RuntimeView, error) { return v, nil }
	}
	failing := func(context.Context) (*RuntimeView, error) { return nil, errors.New("collector down") }
	for _, tc := range []struct {
		name    string
		view    *RuntimeView
		reload  func(context.Context) (*RuntimeView, error)
		scope   ToolScope
		args    map[string]any
		node    string
		reason  string
		wantErr string
	}{
		{name: "set by parent", view: loaded, args: map[string]any{"target_node": "worker"}, node: "worker", reason: "set by parent"},
		{name: "set by parent, no config", view: &RuntimeView{}, args: map[string]any{"target_node": "anything"}, node: "anything", reason: "set by parent, cluster config not loaded"},
		{name: "unknown name refused", view: loaded, args: map[string]any{"target_node": "nope"}, wantErr: `node "nope" not found in cluster config (available: worker, worker-1, builder)`},
		{name: "no node-scoped tools", view: loaded, scope: ScopeCluster, args: map[string]any{"prompt": "read logs on worker"}, reason: "none (no node-scoped tools at cluster)"},
		{name: "named in brief, whole token", view: loaded, args: map[string]any{"prompt": "read the logs on worker-1."}, node: "worker-1", reason: "named in brief"},
		{name: "two names", view: loaded, args: map[string]any{"prompt": "compare worker and builder"}, reason: "none (not set by parent)"},
		{name: "name only in boundary", view: loaded, args: map[string]any{"prompt": "summarize the notes", "boundary": "never touch worker"}, reason: "none (not set by parent)"},
		{name: "placement ranks", view: loaded, reload: reloadTo(viewWith(targetNodes(), buildFacts("builder"))), args: map[string]any{"prompt": "run go build ./... and report"}, node: "builder", reason: "placement suggests for "},
		{name: "named node beats placement", view: loaded, reload: reloadTo(viewWith(targetNodes(), buildFacts("builder"))), args: map[string]any{"prompt": "run go build ./... on worker and report"}, node: "worker", reason: "named in brief"},
		{name: "snapshot node missing from config", view: loaded, reload: reloadTo(viewWith(targetNodes(), buildFacts("stray"))), args: map[string]any{"prompt": "run go build ./... and report"}, reason: "placement: no eligible node (0 excluded)"},
		{name: "no reload", view: loaded, args: map[string]any{"prompt": "run go build ./... and report"}, reason: "none (cluster view unavailable)"},
		{name: "failing reload", view: loaded, reload: failing, args: map[string]any{"prompt": "run go build ./... and report"}, reason: "none (cluster view unavailable)"},
		{name: "otherwise none", view: loaded, args: map[string]any{"prompt": "summarize the notes"}, reason: "none (not set by parent)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := New(Config{
				Backend: &hookBackend{}, MaxTurns: 1, MaxTokens: 100000, Output: io.Discard,
				ToolContext: NewToolContext(tc.view, tc.reload),
			})
			defer a.Close()
			scope := tc.scope
			if scope == "" {
				scope = ScopeObserve
			}
			var sa subAgentArgs
			args := briefArgs(map[string]any{"prompt": "summarize"})
			for k, v := range tc.args {
				args[k] = v
			}
			if err := json.Unmarshal([]byte(mustJSON(t, args)), &sa); err != nil {
				t.Fatal(err)
			}
			got, err := a.resolveSubAgentTarget(context.Background(), sa, a.newChildRegistry(scope))
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Node != tc.node || !strings.HasPrefix(got.Reason, tc.reason) {
				t.Fatalf("target = %+v, want node %q reason %q", got, tc.node, tc.reason)
			}
		})
	}
}

// D8: the receipt line names the target rule. A node-less reason already
// starting "none" is not wrapped twice.
func TestSubAgentReceiptLine(t *testing.T) {
	o := &RunOutcome{Stop: RunStopAnswered, Turns: 2, MaxTurns: 6}
	for _, tc := range []struct {
		got, want string
	}{
		{subAgentReceipt("sa-4", "bg-3", true, subAgentTarget{Node: "worker", Reason: "set by parent"}, ScopeEdit, 1, 6, o),
			"sub-agent sa-4 bg-3 async | node: worker (set by parent) | scope: edit | depth: 1 | max_turns: 6 | outcome: answered 2/6"},
		{subAgentReceipt("sa-5", "", false, subAgentTarget{Reason: "none (not set by parent)"}, ScopeObserve, 2, 4, nil),
			"sub-agent sa-5 sync | node: none (not set by parent) | scope: observe | depth: 2 | max_turns: 4"},
		{subAgentReceipt("sa-1", "", false, subAgentTarget{Reason: "placement: no eligible node (2 excluded)"}, ScopeObserve, 1, 4, nil),
			"sub-agent sa-1 sync | node: none (placement: no eligible node (2 excluded)) | scope: observe | depth: 1 | max_turns: 4"},
	} {
		if tc.got != tc.want {
			t.Errorf("receipt\n got %q\nwant %q", tc.got, tc.want)
		}
	}
}

// depthBackend answers by the depth of the agent calling it, read from the
// system prompt: the root has no sub-agent prompt, a depth-1 child may
// delegate once more and a depth-2 child may not. Rounds count per depth.
type depthBackend struct {
	mu     sync.Mutex
	rounds [3]int
	calls  atomic.Int64
	step   [3]func(ctx context.Context, round int) (chat.Message, error)
}

func agentDepth(msgs []chat.Message) int {
	if len(msgs) == 0 || !strings.Contains(msgs[0].Content, "You are an AXIS sub-agent") {
		return 0
	}
	if strings.Contains(msgs[0].Content, "delegate one level further") {
		return 1
	}
	return 2
}

func (b *depthBackend) ChatStream(ctx context.Context, msgs []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	b.calls.Add(1)
	d := agentDepth(msgs)
	b.mu.Lock()
	b.rounds[d]++
	n := b.rounds[d]
	b.mu.Unlock()
	if b.step[d] == nil {
		return chat.Message{Role: chat.RoleAssistant, Content: "done at depth"}, nil
	}
	return b.step[d](ctx, n)
}

func answer(text string) chat.Message {
	return chat.Message{Role: chat.RoleAssistant, Content: text}
}

func spawnCall(t *testing.T, id string, async bool, prompt string) chat.Message {
	t.Helper()
	args := mustJSON(t, briefArgs(map[string]any{"prompt": prompt, "max_turns": 3, "async": async}))
	return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall(id, "spawn_subagent", args)}}
}

// blockUntilDone returns a step that signals started once and then waits
// for its context.
func blockUntilDone(started chan<- struct{}) func(context.Context, int) (chat.Message, error) {
	var once sync.Once
	return func(ctx context.Context, _ int) (chat.Message, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
}

func shortCloseWait(t *testing.T, d time.Duration) {
	t.Helper()
	old := closeWait
	closeWait = d
	t.Cleanup(func() { closeWait = old })
}

// D2: children ask through the root's single gate, so two children never
// have a prompt open at once, and only the root's confirm is called.
func TestChildPromptsNeverOverlap(t *testing.T) {
	var open, peak, asked atomic.Int64
	a := New(Config{
		Backend: &hookBackend{}, MaxTurns: 1, MaxTokens: 100000, Output: io.Discard,
		Confirm: func(string, string, int) ConfirmResult {
			n := open.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			asked.Add(1)
			time.Sleep(5 * time.Millisecond)
			open.Add(-1)
			return ConfirmYes
		},
		ToolContext: &ToolContext{},
		RunShell:    func(context.Context, string) (string, error) { return "ran", nil },
	})
	defer a.Close()
	a.tools.SetScope(ScopeExec)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		child := a.buildChildAgent(childSpec{MaxTurns: 1})
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := child.timedDispatch(context.Background(), toolCall("c1", "run_shell", `{"command":"echo hi"}`)); err != nil {
				t.Errorf("child run_shell: %v", err)
			}
		}()
	}
	wg.Wait()
	if asked.Load() != 4 || peak.Load() != 1 {
		t.Fatalf("asked %d, peak open prompts %d; want 4 and 1", asked.Load(), peak.Load())
	}
}

// D2: an async child cannot reach the operator. A call that would prompt is
// refused with a hint to report the need; a call the root's mode approves
// on its own still runs.
func TestAsyncChildCannotAsk(t *testing.T) {
	var asked atomic.Int64
	newRoot := func(mode AutonomyMode) *Agent {
		a := New(Config{
			Backend: &hookBackend{}, MaxTurns: 1, MaxTokens: 100000, Output: io.Discard,
			Confirm:     func(string, string, int) ConfirmResult { asked.Add(1); return ConfirmYes },
			ToolContext: &ToolContext{},
			RunShell:    func(context.Context, string) (string, error) { return "ran", nil },
		})
		a.SetAutonomy(mode)
		t.Cleanup(func() { a.Close() })
		return a
	}
	t.Run("prompting call refused", func(t *testing.T) {
		a := newRoot(AutonomyDefault)
		a.tools.SetScope(ScopeExec)
		child := a.buildChildAgent(childSpec{MaxTurns: 1, Async: true, TaskID: "bg-1"})
		_, _, err := child.timedDispatch(context.Background(), toolCall("c1", "run_shell", `{"command":"echo hi"}`))
		if err == nil || !strings.Contains(err.Error(), unattendedRefusalHint) {
			t.Fatalf("err = %v, want the unattended hint", err)
		}
		if asked.Load() != 0 {
			t.Fatal("an async child reached the operator")
		}
	})
	t.Run("mode approval still applies", func(t *testing.T) {
		a := newRoot(AutonomyEdit)
		t.Chdir(t.TempDir())
		child := a.buildChildAgent(childSpec{MaxTurns: 1, Async: true, TaskID: "bg-1"})
		if _, _, err := child.timedDispatch(context.Background(), toolCall("c1", "write_file", `{"path":"out.txt","content":"x"}`)); err != nil {
			t.Fatalf("edit-mode write in an async child: %v", err)
		}
		if asked.Load() != 0 {
			t.Fatal("an async child reached the operator")
		}
	})
	t.Run("sync child of an async child cannot ask", func(t *testing.T) {
		a := newRoot(AutonomyDefault)
		a.tools.SetScope(ScopeExec)
		child := a.buildChildAgent(childSpec{MaxTurns: 1, Async: true, TaskID: "bg-1"})
		grand := child.buildChildAgent(childSpec{MaxTurns: 1})
		_, _, err := grand.timedDispatch(context.Background(), toolCall("c1", "run_shell", `{"command":"echo hi"}`))
		if err == nil || !strings.Contains(err.Error(), unattendedRefusalHint) {
			t.Fatalf("err = %v, want the unattended hint", err)
		}
		if asked.Load() != 0 {
			t.Fatal("a sync grandchild of an async child reached the operator")
		}
	})
	t.Run("sync child of an async child keeps mode approval", func(t *testing.T) {
		a := newRoot(AutonomyEdit)
		t.Chdir(t.TempDir())
		child := a.buildChildAgent(childSpec{MaxTurns: 1, Async: true, TaskID: "bg-1"})
		grand := child.buildChildAgent(childSpec{MaxTurns: 1})
		if _, _, err := grand.timedDispatch(context.Background(), toolCall("c1", "write_file", `{"path":"out.txt","content":"x"}`)); err != nil {
			t.Fatalf("edit-mode write in a sync grandchild of an async child: %v", err)
		}
		if asked.Load() != 0 {
			t.Fatal("a sync grandchild of an async child reached the operator")
		}
	})
}

// D5: at most six sub-agents run at once in a session; the seventh spawn is
// refused with text that says not to retry, and a slot frees when one ends.
func TestSubAgentRunningCap(t *testing.T) {
	started := make(chan struct{}, maxRunningSubAgents)
	be := &depthBackend{}
	be.step[1] = func(ctx context.Context, _ int) (chat.Message, error) {
		started <- struct{}{}
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
	a := peerRoot(t, be, AutonomyDefault)
	args := json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "wait", "async": true})))
	for i := 0; i < maxRunningSubAgents; i++ {
		if _, err := a.dispatchSubagent(context.Background(), args); err != nil {
			t.Fatalf("spawn %d: %v", i+1, err)
		}
	}
	for i := 0; i < maxRunningSubAgents; i++ {
		<-started
	}
	if _, err := a.dispatchSubagent(context.Background(), args); err == nil || err.Error() != subAgentLimitText {
		t.Fatalf("seventh spawn: err = %v", err)
	}
	task, _ := a.backgroundTasks.get("bg-1")
	task.cancel()
	waitTask(t, a, "bg-1")
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := a.dispatchSubagent(context.Background(), args); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("slot never freed: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The cap refusal points at check_task only when a background sub-agent is
// running. When every running sub-agent is sync, they return with the
// current round, so the refusal says to finish the round instead.
func TestSubAgentRunningCapAllSync(t *testing.T) {
	started := make(chan struct{}, maxRunningSubAgents)
	release := make(chan struct{})
	be := &depthBackend{}
	be.step[1] = func(ctx context.Context, _ int) (chat.Message, error) {
		started <- struct{}{}
		select {
		case <-release:
			return answer("done"), nil
		case <-ctx.Done():
			return chat.Message{}, ctx.Err()
		}
	}
	a := peerRoot(t, be, AutonomyDefault)
	syncArgs := json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "wait"})))
	var wg sync.WaitGroup
	errs := make(chan error, maxRunningSubAgents)
	for i := 0; i < maxRunningSubAgents; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.dispatchSubagent(context.Background(), syncArgs); err != nil {
				errs <- err
			}
		}()
	}
	for i := 0; i < maxRunningSubAgents; i++ {
		<-started
	}
	_, err := a.dispatchSubagent(context.Background(), syncArgs)
	if err == nil || err.Error() != subAgentSyncLimitText {
		t.Fatalf("seventh spawn with six sync running: err = %v", err)
	}
	if strings.Contains(subAgentSyncLimitText, "check_task") {
		t.Fatalf("sync refusal names check_task: %q", subAgentSyncLimitText)
	}
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("sync spawn: %v", err)
	}
	root := a.top()
	root.subMu.Lock()
	running, async := root.runningSubAgents, root.runningAsyncSubAgents
	root.subMu.Unlock()
	if running != 0 || async != 0 {
		t.Fatalf("after the round: running=%d async=%d", running, async)
	}
}

// siblingBackend answers by depth: the root spawns two sync children in one
// round, each child spawns one sync grandchild, and each grandchild lists a
// directory. Every agent uses the same backend call id "c1", the way a
// backend that numbers calls per conversation would.
type siblingBackend struct{}

func (siblingBackend) ChatStream(_ context.Context, msgs []chat.Message, _ []chat.ToolDef, _ io.Writer) (chat.Message, error) {
	if last := msgs[len(msgs)-1]; last.Role == chat.RoleTool {
		return answer("done"), nil
	}
	spawn := func(id string) chat.ToolCall {
		b, _ := json.Marshal(briefArgs(map[string]any{"prompt": "look"}))
		return chat.ToolCall{ID: id, Type: "function", Function: chat.ToolCallFunction{Name: "spawn_subagent", Arguments: b}}
	}
	switch agentDepth(msgs) {
	case 0:
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{spawn("c1"), spawn("c2")}}, nil
	case 1:
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{spawn("c1")}}, nil
	default:
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("c1", "list_directory", `{"path":"."}`)}}, nil
	}
}

// D2, D7: concurrent sync siblings and their sync children reuse one backend
// call id, yet every sub-agent's events and records carry a distinct id, so
// the console, which resolves pending calls by id alone, keeps them apart.
func TestSyncSiblingCallIDsStayDistinct(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenDailySessionLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	// readLogBytes reads the 2026-12-03 file, so the log must use that day.
	log.now = func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC) }
	obs := &recordingObserver{}
	a := New(Config{
		Backend: siblingBackend{}, MaxTurns: 4, MaxTokens: 100000, Output: io.Discard,
		Confirm:     func(string, string, int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
		SessionLog:  log,
		Observer:    obs,
	})
	defer a.Close()
	if err := a.Run(context.Background(), "fan out"); err != nil {
		t.Fatal(err)
	}
	called := map[string]int{}
	for _, ev := range obs.all() {
		rest, ok := strings.CutPrefix(ev, "called ")
		if !ok {
			continue
		}
		head, _, _ := strings.Cut(rest, " ")
		if i := strings.LastIndex(head, "/"); i > 0 {
			called[head[:i]]++
		}
	}
	var child, grand []string
	for id, n := range called {
		if n != 1 {
			t.Errorf("call id %q reached the observer %d times", id, n)
		}
		switch SubAgentCallDepth(id) {
		case 1:
			child = append(child, id)
		case 2:
			grand = append(grand, id)
		}
	}
	if len(child) != 2 || len(grand) != 2 {
		t.Fatalf("children %q grandchildren %q; events %q", child, grand, obs.all())
	}
	raw, err := readLogBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	tasks := map[string]bool{}
	for _, rec := range allSessionRecords(t, raw) {
		if rec.Tool == nil || rec.Tool.Depth == 0 || rec.Tool.Event == "approval" {
			continue
		}
		tasks[rec.Tool.Task] = true
		if !strings.HasPrefix(rec.Tool.ID, "sa-") || !strings.HasSuffix(rec.Tool.ID, "/c1") {
			t.Errorf("record id %q", rec.Tool.ID)
		}
	}
	if len(tasks) != 4 {
		t.Fatalf("session-log task fields %v, want four distinct spawn ids\n%s", tasks, raw)
	}
}

// D6: Close cancels every running sub-agent, nested ones included, reports
// them once, and a second Close reports nothing.
func TestCloseCancelsSubAgents(t *testing.T) {
	grandStarted := make(chan struct{})
	be := &depthBackend{}
	be.step[1] = func(ctx context.Context, round int) (chat.Message, error) {
		if round == 1 {
			return spawnCall(t, "g1", true, "grandchild waits"), nil
		}
		<-ctx.Done()
		return chat.Message{}, ctx.Err()
	}
	be.step[2] = blockUntilDone(grandStarted)
	a := peerRoot(t, be, AutonomyDefault)
	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
		t.Fatal(err)
	}
	<-grandStarted
	task, _ := a.backgroundTasks.get("bg-1")
	child := task.agent

	rep := a.Close()
	if strings.Join(rep.Cancelled, ",") != "bg-1" || len(rep.Stopping) != 0 {
		t.Fatalf("report = %+v", rep)
	}
	if got := rep.Lines(); len(got) != 1 || got[0] != "cancelled 1 open sub-agent task(s): bg-1" {
		t.Fatalf("lines = %q", got)
	}
	if st := task.currentState(); st != bgTaskCancelled {
		t.Fatalf("child task state %v", st)
	}
	grand, ok := child.backgroundTasks.get("bg-1")
	if !ok || grand.currentState() != bgTaskCancelled {
		t.Fatalf("grandchild task: ok=%v state=%v", ok, grand.currentState())
	}
	_, output, _ := task.statusSnapshot()
	if !strings.Contains(output, "nested sa-1/bg-1: cancelled") {
		t.Fatalf("child output lost the folded grandchild:\n%s", output)
	}
	if rep := a.Close(); len(rep.Cancelled)+len(rep.Stopping) != 0 {
		t.Fatalf("second Close = %+v", rep)
	}
	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, true)); err == nil {
		t.Fatal("spawn after Close succeeded")
	}
}

// D6: a child that ignores its context is reported as still stopping when
// the wait ends. When it finally returns it changes nothing: no state, no
// output, no further backend request, no session-log record.
func TestCloseStoppingTaskWritesNothingLate(t *testing.T) {
	shortCloseWait(t, 30*time.Millisecond)
	dir := t.TempDir()
	log, err := OpenDailySessionLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	log.now = func() time.Time { return day }

	release := make(chan struct{})
	started := make(chan struct{})
	var once sync.Once
	be := &depthBackend{}
	be.step[1] = func(context.Context, int) (chat.Message, error) {
		once.Do(func() { close(started) })
		<-release // ignores its context
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("c1", "read_file", `{"path":"go.mod"}`)}}, nil
	}
	a := New(Config{
		Backend: be, MaxTurns: 4, MaxTokens: 100000, Output: io.Discard,
		Confirm:     func(string, string, int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
		SessionLog:  log,
	})
	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
		t.Fatal(err)
	}
	<-started
	rep := a.Close()
	if len(rep.Cancelled) != 0 || strings.Join(rep.Stopping, ",") != "bg-1" {
		t.Fatalf("report = %+v", rep)
	}
	if got := rep.Lines(); len(got) != 1 || !strings.HasPrefix(got[0], "1 sub-agent task(s) still stopping after 30ms") {
		t.Fatalf("lines = %q", got)
	}
	before, _ := readLogBytes(dir)
	calls := be.calls.Load()
	close(release)
	task, _ := a.backgroundTasks.get("bg-1")
	select {
	case <-task.done:
	case <-time.After(2 * time.Second):
		t.Fatal("task goroutine never returned")
	}
	st, output, outcome := task.statusSnapshot()
	if st != bgTaskRunning || output != "" || outcome != nil {
		t.Fatalf("dropped task changed: state %v output %q outcome %v", st, output, outcome)
	}
	if got := be.calls.Load(); got != calls {
		t.Fatalf("backend requests after Close: %d, want %d", got, calls)
	}
	after, _ := readLogBytes(dir)
	if string(after) != string(before) {
		t.Fatalf("session log grew after Close:\n%s", strings.TrimPrefix(string(after), string(before)))
	}
}

func readLogBytes(dir string) ([]byte, error) {
	return os.ReadFile(filepath.Join(dir, "agent-2026-12-03.jsonl"))
}

// D6: a child's own async tasks are finished before its result returns and
// fold into it under "nested <parent-id>/<id>".
func TestNestedTaskFoldsIntoAnswer(t *testing.T) {
	be := &depthBackend{}
	be.step[1] = func(_ context.Context, round int) (chat.Message, error) {
		if round == 1 {
			return spawnCall(t, "g1", true, "grandchild reports"), nil
		}
		return answer("child done"), nil
	}
	be.step[2] = func(context.Context, int) (chat.Message, error) { return answer("grand done"), nil }
	a := peerRoot(t, be, AutonomyDefault)
	out, err := a.dispatchSubagent(context.Background(), spawnArgs(t, false))
	if err != nil {
		t.Fatal(err)
	}
	receipt, rest, _ := strings.Cut(out, "\n")
	if !strings.HasPrefix(receipt, "sub-agent sa-1 sync | node: none (not set by parent) | scope: observe | depth: 1 | max_turns: 2 | outcome: answered ") {
		t.Fatalf("receipt = %q", receipt)
	}
	if !strings.HasPrefix(rest, "child done\nnested sa-1/bg-1: completed\nsub-agent sa-2 bg-1 async | ") || !strings.HasSuffix(rest, "\ngrand done\n") {
		t.Fatalf("folded answer:\n%s", rest)
	}
}

// D6: when the parent's turn ends while a child waits on its own async task,
// the fold cancels the task instead of hanging, and reports it.
func TestNestedFoldEndsWithTurn(t *testing.T) {
	grandStarted := make(chan struct{})
	childAnswered := make(chan struct{})
	be := &depthBackend{}
	be.step[1] = func(_ context.Context, round int) (chat.Message, error) {
		if round == 1 {
			return spawnCall(t, "g1", true, "grandchild waits"), nil
		}
		<-grandStarted
		close(childAnswered)
		return answer("child done"), nil
	}
	be.step[2] = blockUntilDone(grandStarted)
	a := peerRoot(t, be, AutonomyDefault)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-childAnswered
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()
	done := make(chan string, 1)
	go func() {
		out, err := a.dispatchSubagent(ctx, spawnArgs(t, false))
		if err != nil {
			out = err.Error()
		}
		done <- out
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "\nnested sa-1/bg-1: cancelled") {
			t.Fatalf("result:\n%s", out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the fold did not end with the turn")
	}
}

// D7: one turn.started and one turn.finished per root turn; a child's tool
// records carry its depth and task, and its call ids stay apart from the
// root's even when the backend reuses them. A sync child's events reach the
// root observer under "sa-1/", and nothing it streams reaches the root writer.
func TestChildRecordsAndEvents(t *testing.T) {
	dir := t.TempDir()
	log, err := OpenDailySessionLog(dir)
	if err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	log.now = func() time.Time { return day }
	be := &depthBackend{}
	be.step[0] = func(_ context.Context, round int) (chat.Message, error) {
		if round == 1 {
			return spawnCall(t, "c1", false, "look around"), nil
		}
		return answer("root done"), nil
	}
	be.step[1] = func(_ context.Context, round int) (chat.Message, error) {
		if round == 1 {
			return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{toolCall("c1", "list_directory", `{"path":"."}`)}}, nil
		}
		return answer("child-only text"), nil
	}
	obs := &recordingObserver{}
	var out strings.Builder
	a := New(Config{
		Backend: be, MaxTurns: 4, MaxTokens: 100000, Output: &out,
		Confirm:     func(string, string, int) ConfirmResult { return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
		SessionLog:  log,
		Observer:    obs,
	})
	defer a.Close()
	if err := a.Run(context.Background(), "delegate"); err != nil {
		t.Fatal(err)
	}
	raw, err := readLogBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	var started, finished int
	var rootSpawn, childList bool
	for _, rec := range allSessionRecords(t, raw) {
		switch rec.Kind {
		case "turn.started":
			started++
		case "turn.finished":
			finished++
		}
		if rec.Tool == nil || rec.Tool.Event == "approval" {
			continue
		}
		switch {
		case rec.Tool.Name == "spawn_subagent" && rec.Tool.ID == "c1" && rec.Tool.Depth == 0 && rec.Tool.Task == "":
			rootSpawn = true
		case rec.Tool.Name == "list_directory" && rec.Tool.ID == "sa-1/c1" && rec.Tool.Depth == 1 && rec.Tool.Task == "sa-1":
			childList = true
		case rec.Tool.Depth > 0 && rec.Tool.ID == "c1":
			t.Errorf("child record kept the root's call id: %+v", rec.Tool)
		}
	}
	if started != 1 || finished != 1 || !rootSpawn || !childList {
		t.Fatalf("started %d finished %d root spawn %v child list %v\n%s", started, finished, rootSpawn, childList, raw)
	}
	var sawChild bool
	turns := 0
	for _, ev := range obs.all() {
		if strings.HasPrefix(ev, "called sa-1/c1/list_directory") {
			sawChild = true
		}
		// The child runs with max_turns 3, the root with 4.
		if strings.HasPrefix(ev, "turn ") && strings.HasSuffix(ev, "/3") {
			turns++
		}
	}
	if turns != 0 {
		t.Errorf("child turn events reached the root observer: %q", obs.all())
	}
	if !sawChild {
		t.Fatalf("observer events: %q", obs.all())
	}
	if SubAgentCallDepth("sa-1/c1") != 1 || SubAgentCallDepth("sa-1/sa-2/c1") != 2 || SubAgentCallDepth("sync/c1") != 0 || SubAgentCallDepth("c1") != 0 {
		t.Fatal("SubAgentCallDepth misreads the prefix")
	}
	if strings.Contains(out.String(), "child-only text") {
		t.Fatalf("child output reached the root writer:\n%s", out.String())
	}
}

// Changing the root's mode while async children run tools is race-free.
func TestAutonomyChangeDuringAsyncChildren(t *testing.T) {
	be := &depthBackend{}
	be.step[1] = func(_ context.Context, round int) (chat.Message, error) {
		if round > 9 {
			return answer("child done"), nil
		}
		return chat.Message{Role: chat.RoleAssistant, ToolCalls: []chat.ToolCall{
			toolCall("c1", "list_directory", `{"path":"."}`),
			toolCall("c2", "write_file", `{"path":"out.txt","content":"x"}`),
		}}, nil
	}
	t.Chdir(t.TempDir())
	a := peerRoot(t, be, AutonomyEdit)
	args := json.RawMessage(mustJSON(t, briefArgs(map[string]any{"prompt": "work", "async": true, "max_turns": 6})))
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		modes := []AutonomyMode{AutonomyDefault, AutonomyEdit, AutonomyFull}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			a.SetAutonomy(modes[i%len(modes)])
			_ = a.Autonomy()
		}
	}()
	for i := 0; i < 3; i++ {
		if _, err := a.dispatchSubagent(context.Background(), args); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"bg-1", "bg-2", "bg-3"} {
		waitTask(t, a, id)
	}
	close(stop)
	wg.Wait()
}

// D6: a finished child's session ends with it, so a long session does not
// keep one live session context per spawn until Close.
func TestFinishedChildSessionEnds(t *testing.T) {
	release := make(chan struct{})
	be := &depthBackend{}
	be.step[1] = func(context.Context, int) (chat.Message, error) {
		<-release
		return answer("child done"), nil
	}
	a := peerRoot(t, be, AutonomyDefault)
	if _, err := a.dispatchSubagent(context.Background(), spawnArgs(t, true)); err != nil {
		t.Fatal(err)
	}
	task, ok := a.backgroundTasks.get("bg-1")
	if !ok {
		t.Fatal("no task bg-1")
	}
	task.mu.Lock()
	child := task.agent
	task.mu.Unlock()
	close(release)
	<-task.done
	if st := task.currentState(); st != bgTaskSucceeded {
		t.Fatalf("state %v", st)
	}
	if child.sessionCtx.Err() == nil {
		t.Fatal("finished async child's session context is still live")
	}
	task.mu.Lock()
	kept := task.agent
	task.mu.Unlock()
	if kept != nil {
		t.Fatal("finished task still holds its sub-agent")
	}
	if a.sessionCtx.Err() != nil {
		t.Fatal("root session ended with the child")
	}
}

// D2: an edit child's writes share the root's checkpoints, so the root's
// undo_last restores them; a child's todo list is its own.
func TestChildSharesCheckpointsNotTodo(t *testing.T) {
	t.Chdir(t.TempDir())
	a := peerRoot(t, &hookBackend{}, AutonomyEdit)
	ctx := context.Background()
	if _, _, err := a.timedDispatch(ctx, toolCall("r1", "todo", `{"op":"init","items":[{"content":"root step"}]}`)); err != nil {
		t.Fatal(err)
	}
	child := a.buildChildAgent(childSpec{MaxTurns: 1})
	if _, _, err := child.timedDispatch(ctx, toolCall("c1", "write_file", `{"path":"out.txt","content":"child"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := child.timedDispatch(ctx, toolCall("c2", "todo", `{"op":"init","items":[{"content":"child step"}]}`)); err != nil {
		t.Fatal(err)
	}
	out, _, err := a.timedDispatch(ctx, toolCall("r2", "undo_last", `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat("out.txt"); !os.IsNotExist(statErr) {
		t.Fatalf("root undo_last left the child's file (%v): %s", statErr, out)
	}
	view, _, err := a.timedDispatch(ctx, toolCall("r3", "todo", `{"op":"view"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(view, "root step") || strings.Contains(view, "child step") {
		t.Fatalf("root todo list changed:\n%s", view)
	}
}

// D2: an external MCP tool outside auto_approve_tools prompts once from a
// sync child and is refused with no prompt from an async child.
func TestChildMCPToolPromptsOnlyWhenAttended(t *testing.T) {
	var asked atomic.Int64
	client := &recordingMCPClient{}
	a := New(Config{
		Backend: &hookBackend{}, MaxTurns: 1, MaxTokens: 100000, Output: io.Discard,
		MCPRegistry: fakeApprovalRegistry(client),
		Confirm:     func(string, string, int) ConfirmResult { asked.Add(1); return ConfirmYes },
		ToolContext: NewToolContext(&RuntimeView{}, nil),
	})
	a.SetAutonomy(AutonomyDefault)
	t.Cleanup(func() { a.Close() })
	call := toolCall("c1", "mcp_gadget_forget_memory", `{}`)

	syncChild := a.buildChildAgent(childSpec{MaxTurns: 1})
	if _, _, err := syncChild.timedDispatch(context.Background(), call); err != nil {
		t.Fatalf("sync child: %v", err)
	}
	if asked.Load() != 1 || len(client.called) != 1 {
		t.Fatalf("sync child: prompts %d, server calls %v", asked.Load(), client.called)
	}

	asyncChild := a.buildChildAgent(childSpec{MaxTurns: 1, Async: true, TaskID: "bg-1"})
	_, _, err := asyncChild.timedDispatch(context.Background(), call)
	if err == nil || !strings.Contains(err.Error(), unattendedRefusalHint) {
		t.Fatalf("async child err = %v, want the unattended hint", err)
	}
	if asked.Load() != 1 || len(client.called) != 1 {
		t.Fatalf("async child reached the operator or server: prompts %d, server calls %v", asked.Load(), client.called)
	}
}
