package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/ui"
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
		"Delegate a focused sub-task to a child agent that runs its own tool-calling loop, "+
			"scoped to a target cluster node. The caller must pass a brief: objective, output_format, "+
			"sources, and boundary. A missing field is refused. The child does the task and returns its own "+
			"final text; the parent must not invent that answer. "+
			"Set async=true to run in the background and receive a task id immediately for check_task. "+
			"The sub-agent inherits the active model and auto-approve setting. "+
			"Nesting is capped (sub-agents cannot spawn their own sub-agents beyond depth 2).",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"prompt":{"type":"string","description":"The delegated sub-task instruction for the child agent"},
				"objective":{"type":"string","description":"What the child must accomplish"},
				"output_format":{"type":"string","description":"The shape of the child's final answer"},
				"sources":{"type":"string","description":"Tools or sources the child may use"},
				"boundary":{"type":"string","description":"What the child must not do"},
				"target_node":{"type":"string","description":"Cluster node the sub-agent should focus on (optional; if omitted the sub-agent chooses via placement)"},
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
// tool call. The child shares the parent's backend (LLM) but gets a fresh,
// focused conversation and a toolset biased toward the target node. It runs
// to completion (or its turn budget) and returns the child's final answer.
func (a *Agent) dispatchSubagent(ctx context.Context, args json.RawMessage) (string, error) {
	// After "never", a child must not run either: it would start unblocked
	// with the parent's earlier "always" approvals.
	a.dispatchMu.Lock()
	blocked := a.blockAll
	a.dispatchMu.Unlock()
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

	maxTurns := sa.MaxTurns
	if maxTurns <= 0 {
		maxTurns = defaultSubAgentMaxTurns
	}

	sysExtra := fmt.Sprintf("You are a focused sub-agent (depth %d) delegated a single sub-task. "+
		"Operate primarily on the cluster node %q using run_on_node / remote_read_file / remote_grep / remote_list. "+
		"Investigate, run what's needed, then return a concise final answer to the parent agent. "+
		"Do not spawn further sub-agents. "+
		"Objective: %s. Output format: %s. Sources and tools: %s. Boundary: %s.",
		a.subAgentDepth+1, firstNonEmpty(sa.TargetNode, "chosen by placement"),
		strings.TrimSpace(sa.Objective), strings.TrimSpace(sa.OutputFormat),
		strings.TrimSpace(sa.Sources), strings.TrimSpace(sa.Boundary))

	child := a.buildChildAgent(maxTurns, sa.TargetNode, sysExtra)

	if sa.Async {
		if a.backgroundTasks == nil {
			return "", fmt.Errorf("background task store not configured")
		}
		taskCtx, cancel := context.WithCancel(context.Background())
		task := &backgroundTask{
			command:   fmt.Sprintf("[subagent on %s] %s", firstNonEmpty(sa.TargetNode, "auto"), truncateRunes(sa.Prompt, 100)),
			node:      sa.TargetNode,
			startedAt: time.Now(),
			cancel:    cancel,
		}
		task.id = a.backgroundTasks.nextID()
		a.backgroundTasks.add(task)

		go func() {
			defer cancel()
			runErr := child.Run(taskCtx, sa.Prompt)
			answer, outcome := subAgentResult(taskCtx, child, runErr)
			if strings.TrimSpace(answer) != "" {
				task.appendOutput([]byte(answer))
			}
			var err error // a nil *SubAgentError must stay a nil error
			if outcome != nil {
				err = outcome
				task.appendOutput(fmt.Appendf(nil, "\n[subagent error: %s]\n", err.Error()))
			}
			task.finish(err, outcome)
		}()

		if a.verbose {
			fmt.Fprintf(a.output, "\n%s Spawned background sub-agent %s (depth %d, target=%s, max_turns=%d)\n",
				ui.Cyan("⤷"), task.id, child.subAgentDepth, firstNonEmpty(sa.TargetNode, "auto"), maxTurns)
		}
		return fmt.Sprintf("Sub-agent task %s started in background on %s (prompt: %s). Use `check_task` with id %q to monitor output.",
			task.id, firstNonEmpty(sa.TargetNode, "auto"), truncateRunes(sa.Prompt, 80), task.id), nil
	}

	if a.verbose {
		fmt.Fprintf(a.output, "\n%s Spawning sub-agent (depth %d, target=%s, max_turns=%d)\n",
			ui.Cyan("⤷"), child.subAgentDepth, firstNonEmpty(sa.TargetNode, "auto"), maxTurns)
	}

	answer, outcome := subAgentResult(ctx, child, child.Run(ctx, sa.Prompt))
	if outcome != nil {
		return "", outcome
	}
	return answer, nil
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

// buildChildAgent constructs a scoped child Agent for spawn_subagent.
// The child gets its own backgroundTasks store (registry exposes async tools)
// and a snapshot of the parent's shell runners under runnerMu.
func (a *Agent) buildChildAgent(maxTurns int, targetNode, sysExtra string) *Agent {
	tc := a.toolContext
	if tc == nil {
		tc = NewToolContext(&RuntimeView{}, nil)
	}
	childTools := NewToolRegistry(tc)

	// The child inherits the parent's confirm func, per-tool session
	// approvals and session block, read together under dispatchMu. It does
	// not get a blanket yes.
	confirm, approvals, blocked := a.approvalSnapshot()

	// Snapshot parent runners under lock so child construction does not race
	// with a concurrent /model runner refresh on the parent.
	a.runnerMu.RLock()
	parentShell := a.runShell
	parentOnNode := a.runOnNode
	a.runnerMu.RUnlock()

	// One read lock for the pair so a concurrent SetBackend cannot hand the
	// child a backend with the previous backend's trust classification.
	parentClient, parentClass, parentBud := a.backendState()

	child := &Agent{
		client:                  parentClient,
		conv:                    chat.NewConversation(a.maxTokens),
		tools:                   childTools,
		confirm:                 confirm,
		runShell:                parentShell,
		runOnNode:               parentOnNode,
		runTask:                 a.runTask,
		safety:                  a.safety,
		output:                  a.output,
		maxTurns:                maxTurns,
		maxTokens:               a.maxTokens,
		bud:                     parentBud, // starts from the parent's; learns on its own
		verbose:                 a.verbose,
		dryRun:                  a.dryRun, // cascade --dry-run so children do not execute for real
		toolContext:             tc,
		model:                   a.Model(),
		allowRawCommandEvidence: a.allowRawCommandEvidence,
		securityClass:           parentClass,
		mcpRegistry:             a.mcpRegistry,
		sessionApproved:         approvals,
		blockAll:                blocked,
		subAgentDepth:           a.subAgentDepth + 1,
		// Own store: child registry exposes run_background/check_task/list_*.
		// Sharing the parent's store would mix IDs across agent scopes.
		backgroundTasks: newBackgroundTaskStore(),
	}
	child.conv.Append(chat.Message{Role: chat.RoleSystem, Content: buildSubAgentSystemPrompt(targetNode, sysExtra)})
	return child
}

// finalAssistantText returns the content of the last assistant message in the
// conversation that has non-tool-call text content.
func finalAssistantText(conv *chat.Conversation) string {
	msgs := conv.Messages()
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Role == chat.RoleAssistant && len(m.ToolCalls) == 0 && strings.TrimSpace(m.Content) != "" {
			return m.Content
		}
	}
	return ""
}

func buildSubAgentSystemPrompt(targetNode, extra string) string {
	var b strings.Builder
	b.WriteString("You are an AXIS sub-agent: a focused, delegated agent running inside a parent agent session. ")
	b.WriteString("Your output is advisory and must be grounded in tool results — never fabricate.\n\n")
	b.WriteString("You have tools to operate across the cluster:\n")
	b.WriteString("- `run_on_node` to run a shell command on a named cluster node (requires confirmation).\n")
	b.WriteString("- `remote_read_file` / `remote_grep` / `remote_list` to inspect files and directories on remote nodes (read-only).\n")
	b.WriteString("- `read_file` / `list_directory` / `grep_search` / `symbol_search` for local inspection.\n")
	b.WriteString("- `run_shell` for a local shell command.\n")
	b.WriteString("- `axis_status` / `axis_facts` / `axis_place` for cluster state and placement.\n")
	b.WriteString("- `git_status` / `git_diff` / `git_log` if a repository is present.\n\n")
	if targetNode = strings.TrimSpace(targetNode); targetNode != "" {
		fmt.Fprintf(&b, "Your assigned target node is %q. Prefer remote tools scoped to that node unless observed state requires another choice.\n\n", targetNode)
	}
	if extra != "" {
		b.WriteString(extra)
		b.WriteString("\n\n")
	}
	b.WriteString("When done, produce a concise final text answer summarizing what you found or did. ")
	b.WriteString("Do not call spawn_subagent (nesting is blocked).\n")
	return b.String()
}
