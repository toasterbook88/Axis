package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
)

// maxSubAgentDepth caps nested spawn_subagent calls to prevent runaway
// recursion. The root agent is depth 0; a depth-2 agent cannot spawn further
// children.
const maxSubAgentDepth = 2

// defaultSubAgentMaxTurns is the per-sub-agent turn budget. Sub-agents are
// scoped to a single delegated sub-task, so a tighter budget than the root.
const defaultSubAgentMaxTurns = 6

// subAgentArgs is the argument shape for the spawn_subagent tool.
type subAgentArgs struct {
	Prompt       string `json:"prompt"`
	Objective    string `json:"objective"`
	OutputFormat string `json:"output_format"`
	Sources      string `json:"sources"`
	Boundary     string `json:"boundary"`
	TargetNode   string `json:"target_node,omitempty"`
	MaxTurns     int    `json:"max_turns,omitempty"`
	Async        bool   `json:"async,omitempty"`
}

// registerSubAgent registers the spawn_subagent tool definition. Execution is
// dispatched through Agent.dispatchSubagent (special-cased in dispatchToolCall)
// because it needs access to the active backend and tool context.
func (r *ToolRegistry) registerSubAgent() {
	r.add("spawn_subagent",
		"Delegate a focused sub-task to a child agent that runs its own tool-calling loop. "+
			"The caller must pass a brief: objective, output_format, sources, and boundary. A missing field is refused. "+
			"The child inherits this session's scope and approvals and never gets more: it sees the tools you see, "+
			"and a lower /autonomy mode narrows it while it runs. The child does the task and returns its own final text "+
			"after a receipt line (node, scope, depth, outcome); the parent must not invent that answer. "+
			"Target node: target_node when set, else a node named in objective or prompt, else a placement suggestion "+
			"when the brief matches a workload profile, else none. "+
			"Set async=true to run in the background and receive a task id immediately for check_task; "+
			"an async child cannot ask the operator, and an open async child is cancelled when the session ends "+
			"(in -p, right after the answer). At most 6 sub-agents run at once per session. "+
			"Nesting is capped at depth 2.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"prompt":{"type":"string","description":"The delegated sub-task instruction for the child agent"},
				"objective":{"type":"string","description":"What the child must accomplish"},
				"output_format":{"type":"string","description":"The shape of the child's final answer"},
				"sources":{"type":"string","description":"Tools or sources the child may use"},
				"boundary":{"type":"string","description":"What the child must not do; a node named here is never chosen as the target"},
				"target_node":{"type":"string","description":"Cluster node from nodes.yaml for the child to work on (optional). When omitted: a node named in objective or prompt, else a placement suggestion for a workload-shaped brief, else none"},
				"max_turns":{"type":"integer","description":"Max tool-calling turns for the sub-agent (default 6)","default":6},
				"async":{"type":"boolean","description":"Run subagent in background and return task id immediately (default false)","default":false}
			},
			"required":["prompt","objective","output_format","sources","boundary"]
		}`),
		// Placeholder executor — real dispatch happens in Agent.dispatchSubagent.
		func(ctx context.Context, args json.RawMessage) (string, error) {
			return "", fmt.Errorf("spawn_subagent must be dispatched through the agent safety gate")
		},
	)
}

// dispatchSubagent builds and runs a scoped child agent for a spawn_subagent
// tool call. The child shares the parent's backend (LLM) and the root's
// approval state, starts at the parent's scope, and gets a fresh, focused
// conversation. It runs to completion (or its turn budget), finishes its own
// async tasks, and returns a receipt line followed by its final answer.
func (a *Agent) dispatchSubagent(ctx context.Context, args json.RawMessage) (string, error) {
	if err := a.sessionErr(); err != nil {
		return "", err
	}
	// After "never", a child must not run either. The block lives on the root.
	root := a.top()
	root.dispatchMu.Lock()
	blocked := root.blockAll
	root.dispatchMu.Unlock()
	if blocked {
		return "", fmt.Errorf("operator has blocked all tool execution for this session")
	}
	var sa subAgentArgs
	if err := json.Unmarshal(args, &sa); err != nil {
		return "", fmt.Errorf("invalid arguments for spawn_subagent: %w", err)
	}
	if strings.TrimSpace(sa.Prompt) == "" {
		return "", fmt.Errorf("spawn_subagent requires a non-empty \"prompt\" argument")
	}
	if err := subAgentBriefError(sa); err != nil {
		return "", err
	}
	if a.subAgentDepth >= maxSubAgentDepth {
		return "", fmt.Errorf("spawn_subagent recursion limit reached (depth %d >= %d); the sub-agent cannot spawn further children", a.subAgentDepth, maxSubAgentDepth)
	}
	if sa.Async && a.backgroundTasks == nil {
		return "", fmt.Errorf("background task store not configured")
	}

	maxTurns := sa.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultSubAgentMaxTurns
	}
	scope := a.effectiveScope()
	childTools := a.newChildRegistry(scope)
	target, err := a.resolveSubAgentTarget(ctx, sa, childTools)
	if err != nil {
		return "", err
	}
	if err := a.acquireSubAgent(sa.Async); err != nil {
		return "", err
	}

	sysExtra := fmt.Sprintf("You are a focused sub-agent (depth %d) delegated a single sub-task. "+
		"Investigate, run what's needed, then return a concise final answer to the parent agent. "+
		"Objective: %s. Output format: %s. Sources and tools: %s. Boundary: %s.",
		a.subAgentDepth+1,
		strings.TrimSpace(sa.Objective), strings.TrimSpace(sa.OutputFormat),
		strings.TrimSpace(sa.Sources), strings.TrimSpace(sa.Boundary))
	spec := childSpec{
		MaxTurns: maxTurns,
		Target:   target.Node,
		SysExtra: sysExtra,
		Scope:    scope,
		Tools:    childTools,
		Async:    sa.Async,
	}

	if sa.Async {
		taskCtx, cancel := context.WithCancel(a.sessionContext())
		task := &backgroundTask{
			command:   fmt.Sprintf("[subagent on %s] %s", firstNonEmpty(target.Node, "auto"), truncateRunes(sa.Prompt, 100)),
			node:      target.Node,
			startedAt: time.Now(),
			cancel:    cancel,
			done:      make(chan struct{}),
		}
		task.id = a.backgroundTasks.nextID()
		spec.TaskID = task.id
		child := a.buildChildAgent(spec)
		task.agent = child
		if !a.backgroundTasks.add(task) {
			// Close took the store's running list after this spawn's
			// session check; the task never starts.
			cancel()
			child.sessionCancel()
			a.releaseSubAgent(true)
			return "", errSessionClosed
		}
		receipt := subAgentReceipt(child.spawnID, task.id, true, target, scope, child.subAgentDepth, maxTurns, nil)

		go func() {
			defer close(task.done)
			defer a.releaseSubAgent(true)
			defer cancel()
			// The child's session ends with its task.
			stop := context.AfterFunc(taskCtx, child.sessionCancel)
			defer stop()
			defer child.sessionCancel()
			runErr := child.Run(taskCtx, sa.Prompt)
			answer, outcome := subAgentResult(taskCtx, child, runErr)
			nested := a.foldNestedTasks(taskCtx, child, child.spawnID)
			o := child.LastRunOutcome()
			to := bgTaskSucceeded
			if cause := asyncCancelCause(taskCtx, a.sessionContext()); cause != nil {
				// A cancel absorbed by the last round can still end as
				// answered or at the ceiling; the task was cancelled.
				to = bgTaskCancelled
				if outcome == nil || outcome.State != RunStateCancelled {
					outcome = &SubAgentError{Outcome: o, State: RunStateCancelled, Err: cause}
				}
			} else if outcome != nil {
				to = bgTaskFailed
			}
			var out strings.Builder
			out.WriteString(subAgentReceipt(child.spawnID, task.id, true, target, scope, child.subAgentDepth, maxTurns, &o))
			out.WriteByte('\n')
			if outcome != nil {
				if strings.TrimSpace(answer) != "" && to != bgTaskCancelled {
					out.WriteString(answer)
					out.WriteByte('\n')
				}
				fmt.Fprintf(&out, "[subagent error: %s]\n", outcome.Error())
			} else {
				out.WriteString(answer)
			}
			out.WriteString(nested)
			task.settle(to, []byte(out.String()), outcome)
		}()

		if a.verbose {
			a.emitNote(receipt)
		}
		return receipt + "\n" + fmt.Sprintf("Sub-agent task %s started in background on %s (prompt: %s). Use `check_task` with id %q to monitor output.",
			task.id, firstNonEmpty(target.Node, "auto"), truncateRunes(sa.Prompt, 80), task.id), nil
	}

	defer a.releaseSubAgent(false)
	child := a.buildChildAgent(spec)
	if a.verbose {
		a.emitNote(subAgentReceipt(child.spawnID, "", false, target, scope, child.subAgentDepth, maxTurns, nil))
	}
	// The child's session ends with the turn that runs it.
	stop := context.AfterFunc(ctx, child.sessionCancel)
	defer stop()
	defer child.sessionCancel()
	runErr := child.Run(ctx, sa.Prompt)
	answer, outcome := subAgentResult(ctx, child, runErr)
	nested := a.foldNestedTasks(ctx, child, child.spawnID)
	o := child.LastRunOutcome()
	// A synchronous child's scope refusals are part of the parent's turn.
	for _, tool := range o.ScopeRefused {
		a.noteScopeRefused(tool)
	}
	receipt := subAgentReceipt(child.spawnID, "", false, target, scope, child.subAgentDepth, maxTurns, &o)
	if outcome != nil {
		return "", &receiptError{receipt: receipt, nested: nested, err: outcome}
	}
	return receipt + "\n" + answer + nested, nil
}

// asyncCancelCause reports why an async sub-agent task was cancelled, or nil.
// session is the context taskCtx and the child's session both derive from.
// Its error is set before Go cancels its children one at a time, so a child
// that already saw its own session closed while taskCtx is not yet cancelled
// is still reported as cancelled, not failed.
func asyncCancelCause(taskCtx, session context.Context) error {
	if err := taskCtx.Err(); err != nil {
		return err
	}
	return session.Err()
}

// sessionContext is the context a's sub-agents derive from.
func (a *Agent) sessionContext() context.Context {
	if a.sessionCtx != nil {
		return a.sessionCtx
	}
	return context.Background()
}

// receiptError is a sync sub-agent's failure: the receipt line, then the
// error, then any folded nested results. It unwraps to the *SubAgentError, so
// callers still read the child's state with errors.As.
type receiptError struct {
	receipt string
	nested  string
	err     *SubAgentError
}

func (e *receiptError) Error() string { return e.receipt + "\n" + e.err.Error() + e.nested }
func (e *receiptError) Unwrap() error { return e.err }

// subAgentTarget is the node a child works on and why. Node is empty when
// no rule picked one.
type subAgentTarget struct {
	Node   string
	Reason string
}

// subAgentReceipt is the one line every spawn returns first: the spawn id,
// then the bg-N task id and "async", or "sync". outcome is nil for a receipt
// written before the child ran.
func subAgentReceipt(spawnID, taskID string, async bool, t subAgentTarget, scope ToolScope, depth, maxTurns int, outcome *RunOutcome) string {
	var b strings.Builder
	fmt.Fprintf(&b, "sub-agent %s ", spawnID)
	if async {
		fmt.Fprintf(&b, "%s async", taskID)
	} else {
		b.WriteString("sync")
	}
	b.WriteString(" | node: ")
	switch {
	case t.Node != "":
		fmt.Fprintf(&b, "%s (%s)", t.Node, t.Reason)
	case strings.HasPrefix(t.Reason, "none"):
		b.WriteString(t.Reason)
	default:
		fmt.Fprintf(&b, "none (%s)", t.Reason)
	}
	fmt.Fprintf(&b, " | scope: %s | depth: %d | max_turns: %d", scope, depth, maxTurns)
	if outcome != nil {
		fmt.Fprintf(&b, " | outcome: %s %d/%d", outcome.Stop, outcome.Turns, outcome.MaxTurns)
	}
	return b.String()
}

// resolveSubAgentTarget picks the child's node by the first rule that
// applies: set by the parent, no node-scoped tools, named in the brief,
// ranked by placement for a workload-shaped brief, otherwise none.
func (a *Agent) resolveSubAgentTarget(ctx context.Context, sa subAgentArgs, childTools *ToolRegistry) (subAgentTarget, error) {
	tc := a.toolContext
	var nodes []config.NodeConfig
	configLoaded := false
	if view := tc.Current(); view != nil && view.Config != nil {
		nodes = view.Config.Nodes
		configLoaded = true
	}

	// 1. Set by parent.
	if name := strings.TrimSpace(sa.TargetNode); name != "" {
		if !configLoaded {
			return subAgentTarget{Node: name, Reason: "set by parent, cluster config not loaded"}, nil
		}
		if findNode(nodes, name) == nil {
			return subAgentTarget{}, fmt.Errorf("node %q not found in cluster config (available: %s)", name, nodeNames(nodes))
		}
		return subAgentTarget{Node: name, Reason: "set by parent"}, nil
	}

	// 2. No node-scoped tools.
	if !childTools.Visible("remote_read_file") && !childTools.Visible("remote_grep") && !childTools.Visible("remote_list") {
		return subAgentTarget{Reason: fmt.Sprintf("none (no node-scoped tools at %s)", childTools.scope)}, nil
	}

	// 3. Named in the brief (objective and prompt only).
	if configLoaded {
		if name, ok := nodeNamedInBrief(nodes, sa.Objective+"\n"+sa.Prompt); ok {
			return subAgentTarget{Node: name, Reason: "named in brief"}, nil
		}
	}

	// 4. Ranked, only when the brief matches a workload profile.
	reqs := placement.InferRequirements(sa.Objective + "\n" + sa.Prompt)
	if reqs.Workload.Class != models.ClassUnknown {
		view, ok := a.reloadClusterView(ctx)
		if !ok {
			return subAgentTarget{Reason: "none (cluster view unavailable)"}, nil
		}
		inConfig := make(map[string]bool, len(view.Config.Nodes))
		for _, n := range view.Config.Nodes {
			inConfig[n.Name] = true
		}
		candidates := make([]models.NodeFacts, 0, len(view.Snapshot.Nodes))
		for _, n := range models.CapacityView(view.Snapshot.Nodes) {
			if inConfig[n.Name] {
				candidates = append(candidates, n)
			}
		}
		exp := placement.ExplainPlacement(reqs, candidates, view.State)
		dec := exp.Decision
		if !dec.OK || dec.Node == "" {
			return subAgentTarget{Reason: fmt.Sprintf("placement: no eligible node (%d excluded)", len(exp.Excluded))}, nil
		}
		reason := fmt.Sprintf("placement suggests for %s", reqs.Workload.Class)
		if dec.Ranking != nil {
			reason += fmt.Sprintf(": %s, %s = %s", dec.Ranking.DecisiveBy, dec.Ranking.Metric.Name, placement.FormatRankingMetricValue(dec.Ranking.Metric))
		}
		return subAgentTarget{Node: dec.Node, Reason: reason}, nil
	}

	// 5. Otherwise none.
	return subAgentTarget{Reason: "none (not set by parent)"}, nil
}

// reloadClusterView refreshes the runtime view the way cluster tools do,
// under the root's dispatchMu, and returns it. It reports false when there is
// no reload or it failed.
func (a *Agent) reloadClusterView(ctx context.Context) (*RuntimeView, bool) {
	tc := a.toolContext
	if tc == nil || tc.Reload == nil {
		return nil, false
	}
	root := a.top()
	root.dispatchMu.Lock()
	err := tc.ReloadCurrent(ctx)
	root.dispatchMu.Unlock()
	if err != nil {
		return nil, false
	}
	view := tc.Current()
	if view == nil || view.Config == nil || view.Snapshot == nil {
		return nil, false
	}
	return view, true
}

// nodeNamedInBrief returns the one config node whose name equals a token of
// text. Tokens split on whitespace and on punctuation other than '-', '_' and
// '.', and lose a trailing '.'. Matching is case-sensitive, as findNode is.
// Zero or several matches report false.
func nodeNamedInBrief(nodes []config.NodeConfig, text string) (string, bool) {
	tokens := map[string]bool{}
	for _, tok := range strings.FieldsFunc(text, func(r rune) bool {
		if r == '-' || r == '_' || r == '.' {
			return false
		}
		return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r)
	}) {
		tok = strings.TrimRight(tok, ".")
		if tok != "" {
			tokens[tok] = true
		}
	}
	match := ""
	for _, n := range nodes {
		if n.Name == "" || !tokens[n.Name] || n.Name == match {
			continue
		}
		if match != "" {
			return "", false
		}
		match = n.Name
	}
	return match, match != ""
}

// reasonEmptyAnswer marks a child that answered with no text.
const reasonEmptyAnswer = "empty_answer"

// SubAgentError reports a child run that ended without an answer. The parent
// reads State and Reason; it must not replace the error with an answer of its
// own.
type SubAgentError struct {
	Outcome RunOutcome
	State   RunState // what the parent should report; failed for an empty answer
	Reason  string
	Err     error // the child's Run error, or its context's error when Run returned nil
}

func (e *SubAgentError) Error() string {
	switch {
	case e.Reason == reasonEmptyAnswer:
		return "sub-agent returned no final answer; the parent must not invent one"
	case e.Reason == reasonTurnCeiling:
		return fmt.Sprintf("failed: turn_ceiling: sub-agent stopped at its %d-turn ceiling without a final answer; the parent must not invent one", e.Outcome.MaxTurns)
	case e.State == RunStateCancelled:
		return fmt.Sprintf("cancelled: sub-agent was cancelled after %d turns", e.Outcome.Turns)
	case e.Err == nil:
		return "sub-agent failed"
	default:
		return "sub-agent failed: " + e.Err.Error()
	}
}

func (e *SubAgentError) Unwrap() error { return e.Err }

// subAgentResult reads how the child's run ended. It returns the child's
// final text and, for every end but an answer with text, a *SubAgentError.
// The stop comes from the child's own outcome, which reads its context, so a
// cancel absorbed by the last round's tools is still cancelled.
func subAgentResult(ctx context.Context, child *Agent, runErr error) (string, *SubAgentError) {
	answer := finalAssistantText(child.conv)
	o := child.LastRunOutcome()
	cause := runErr
	if cause == nil {
		cause = ctx.Err()
	}
	switch {
	case o.Stop == RunStopCancelled:
		return answer, &SubAgentError{Outcome: o, State: RunStateCancelled, Err: cause}
	case runErr != nil || o.Stop == RunStopFailed:
		return answer, &SubAgentError{Outcome: o, State: RunStateFailed, Err: cause}
	case o.Stop == RunStopTurnCeiling:
		return answer, &SubAgentError{Outcome: o, State: RunStateFailed, Reason: reasonTurnCeiling}
	case strings.TrimSpace(answer) == "":
		// Empty text is not completion: the parent must not invent an answer
		// the child did not give.
		return answer, &SubAgentError{Outcome: o, State: RunStateFailed, Reason: reasonEmptyAnswer}
	}
	return answer, nil
}

// subAgentBriefError refuses a delegation that does not say what the child
// must do, how to answer, which sources it may use, and where it must stop.
func subAgentBriefError(sa subAgentArgs) error {
	var missing []string
	for _, field := range []struct{ name, value string }{
		{"objective", sa.Objective},
		{"output_format", sa.OutputFormat},
		{"sources", sa.Sources},
		{"boundary", sa.Boundary},
	} {
		if strings.TrimSpace(field.value) == "" {
			missing = append(missing, field.name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("spawn_subagent brief is incomplete (missing %s); the parent must not do the delegated work itself", strings.Join(missing, ", "))
}

// childSpec is what buildChildAgent needs to construct one sub-agent.
type childSpec struct {
	MaxTurns int
	Target   string
	SysExtra string
	// Scope is the child's spawn scope: the parent's effective scope now.
	Scope ToolScope
	// Tools is the child's registry from newChildRegistry; nil builds one.
	Tools *ToolRegistry
	// Async marks a child that runs after the spawning turn: it cannot
	// prompt and has no display observer.
	Async bool
	// TaskID is an async child's bg-N id in its parent's store; empty for a
	// sync child.
	TaskID string
	// SpawnID is the child's session-unique id; empty takes the next one
	// from the root's counter.
	SpawnID string
}

// newChildRegistry builds a sub-agent's registry the way New builds the
// root's, from the parent's setup at spawn time, at scope. At the depth cap
// it withholds spawn_subagent.
func (a *Agent) newChildRegistry(scope ToolScope) *ToolRegistry {
	tc := a.toolContext
	if tc == nil {
		tc = NewToolContext(&RuntimeView{}, nil)
	}
	r := NewToolRegistry(tc)
	var cfg registryConfig
	if a.tools != nil {
		cfg = a.tools.childRegistryConfig(scope, a.mcpRegistry)
	} else {
		cfg = registryConfig{Scope: scope, MCP: a.mcpRegistry, Child: true}
	}
	if a.subAgentDepth+1 >= maxSubAgentDepth {
		cfg.Withheld = append(cfg.Withheld, "spawn_subagent")
	}
	configureRegistry(r, cfg)
	return r
}

// buildChildAgent constructs a scoped child Agent for spawn_subagent.
// Approvals, the confirm func and the running cap stay on the root; the child
// gets its own store (its async tasks fold into its answer), its own todo
// list, and a snapshot of the parent's shell runners under runnerMu. Its
// stream writer is io.Discard: its answer comes back as the tool result.
func (a *Agent) buildChildAgent(spec childSpec) *Agent {
	tc := a.toolContext
	if tc == nil {
		tc = NewToolContext(&RuntimeView{}, nil)
	}
	if spec.Scope == "" {
		spec.Scope = a.effectiveScope()
	}
	childTools := spec.Tools
	if childTools == nil {
		childTools = a.newChildRegistry(spec.Scope)
	}
	if spec.SpawnID == "" {
		spec.SpawnID = a.nextSpawnID()
	}

	// Snapshot parent runners under lock so child construction does not race
	// with a concurrent /model runner refresh on the parent.
	a.runnerMu.RLock()
	parentShell := a.runShell
	parentOnNode := a.runOnNode
	a.runnerMu.RUnlock()

	// One read lock for the pair so a concurrent SetBackend cannot hand the
	// child a backend with the previous backend's trust classification.
	parentClient, parentClass, parentBud, parentModel := a.backendState()
	conv := chat.NewConversation(a.maxTokens)
	conv.SetTokenBudget(historyLimit(a.maxTokens, parentBud.targetWindow, a.followModelWindow))

	spawnPath := spec.SpawnID
	if a.spawnPath != "" {
		spawnPath = a.spawnPath + "/" + spec.SpawnID
	}
	sessionCtx, sessionCancel := context.WithCancel(a.sessionContext())
	child := &Agent{
		client:                  parentClient,
		conv:                    conv,
		tools:                   childTools,
		runShell:                parentShell,
		runOnNode:               parentOnNode,
		runTask:                 a.runTask,
		safety:                  a.safety,
		output:                  io.Discard,
		maxTurns:                spec.MaxTurns,
		maxTokens:               a.maxTokens,
		followModelWindow:       a.followModelWindow,
		bud:                     parentBud, // starts from the parent's; learns on its own
		verbose:                 a.verbose,
		dryRun:                  a.dryRun, // cascade --dry-run so children do not execute for real
		toolContext:             tc,
		model:                   parentModel,
		allowRawCommandEvidence: a.allowRawCommandEvidence,
		securityClass:           parentClass,
		mcpRegistry:             a.mcpRegistry,
		autonomy:                a.top().Autonomy(),
		subAgentDepth:           a.subAgentDepth + 1,
		// Own store: a child's async tasks fold into its own answer.
		backgroundTasks: newBackgroundTaskStore(),
		root:            a.top(),
		parent:          a,
		spawnScope:      spec.Scope,
		unattended:      spec.Async || a.unattended,
		spawnID:         spec.SpawnID,
		spawnPath:       spawnPath,
		sessionCtx:      sessionCtx,
		sessionCancel:   sessionCancel,
	}
	if !spec.Async && a.observer != nil {
		child.observer = &childObserver{inner: a.observer, prefix: spec.SpawnID + "/", quiet: child.quiet}
	}
	child.sessionLog = a.sessionLog.childView(child.subAgentDepth, spec.SpawnID, spawnPath, child.quiet)
	canDelegate := childTools.Visible("spawn_subagent")
	child.conv.Append(chat.Message{Role: chat.RoleSystem, Content: buildSubAgentSystemPrompt(spec.Target, spec.SysExtra, canDelegate)})
	child.conv.Append(chat.Message{Role: chat.RoleSystem, Content: visibleToolsMessage(childTools)})
	return child
}

// finalAssistantText returns the content of the last assistant message in the
// conversation that has non-tool-call text content.
func finalAssistantText(conv *chat.Conversation) string {
	msgs := conv.Messages()
	for _, m := range slices.Backward(msgs) {
		if m.Role == chat.RoleAssistant && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			return m.Content
		}
	}
	return ""
}

// buildSubAgentSystemPrompt is the child's own system prompt. Its tools are
// listed by the visible-tools message that follows it, built from its
// registry, so this prompt names none.
func buildSubAgentSystemPrompt(targetNode, extra string, canDelegate bool) string {
	var b strings.Builder
	b.WriteString("You are an AXIS sub-agent: a focused, delegated agent running inside a parent agent session. ")
	b.WriteString("Your output is advisory and must be grounded in tool results — never fabricate.\n\n")
	if targetNode = strings.TrimSpace(targetNode); targetNode != "" {
		fmt.Fprintf(&b, "Your target node is %q. Prefer tools scoped to that node unless observed state requires another choice.\n\n", targetNode)
	}
	if extra != "" {
		b.WriteString(extra)
		b.WriteString("\n\n")
	}
	if canDelegate {
		b.WriteString("You may delegate one level further with spawn_subagent, passing a full brief (objective, output_format, sources, boundary).\n\n")
	}
	b.WriteString("When done, produce a concise final text answer summarizing what you found or did.\n")
	return b.String()
}
