package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/git"
	"github.com/toasterbook88/axis/internal/mcpclient"
)

// maxParallelTools caps concurrent tool calls within a single agent turn.
const maxParallelTools = 6

type TaskRequest struct {
	Description     string `json:"description"`
	Mode            string `json:"mode,omitempty"`
	TargetNode      string `json:"target_node,omitempty"`
	MemoryRequestMB int64  `json:"memory_request_mb,omitempty"`
	MemoryMaxMB     int64  `json:"memory_max_mb,omitempty"`
	ExposePorts     string `json:"expose_ports,omitempty"`
}

// TaskRunner executes an approved cluster task.
type TaskRunner func(ctx context.Context, prepared execution.PreparedExecution) (string, error)

// Agent drives a multi-turn tool-calling loop on top of the chat client.
// It is strictly a consumer of the fact plane — its output is never cluster truth.
type Agent struct {
	client  ChatBackend
	conv    *chat.Conversation
	tools   *ToolRegistry
	confirm ConfirmFunc
	// baseConfirm is the surface-installed confirm without autonomy
	// wrapping. It still carries --auto-approve when that flag was set:
	// SetConfirm re-applies the flag, and SetAutonomy re-wraps this instead
	// of StdinConfirm so a raw-mode surface's confirm survives mode changes.
	baseConfirm ConfirmFunc
	// autoApprove is the construction-time --auto-approve flag. It has to
	// live on the agent because the console replaces the surface callback
	// via SetConfirm after New.
	autoApprove bool
	runShell    ShellRunner
	runOnNode   NodeShellRunner
	runTask     TaskRunner
	safety      ShellSafetyGate
	output      io.Writer
	observer    Observer
	sessionLog  *DailySessionLog
	runMu       sync.Mutex
	// outcomeMu guards lastOutcome, which records how the most recent run
	// ended (run_outcome.go). It is separate from runMu so a caller can read
	// the outcome without waiting on a run in progress.
	outcomeMu    sync.Mutex
	lastOutcome  RunOutcome
	scopeRefused []string
	maxTurns     int
	maxTokens    int
	// followModelWindow is set when the operator did not pass --max-tokens.
	// The request ceiling and the conversation cap then track the served window.
	followModelWindow bool
	verbose           bool
	dryRun            bool
	toolContext       *ToolContext
	model             string
	// sessionSummary is the cluster summary taken when the agent was built.
	// It is sent with each user message, not in the system prompt.
	sessionSummary string
	// sessionGit is the git repository context taken when the agent was
	// built. Like sessionSummary, it is sent with each user message.
	sessionGit string
	// now returns the local time for the per-turn date line. Nil means
	// time.Now; tests set it.
	now func() time.Time
	// usageMu guards the session usage accumulator. Responses report real
	// token counts on the returned Message (Ollama final chunk, cloud usage
	// block); accumulateUsage totals them. Stats() reads it from the tea
	// event loop and the -p summary reads it after Run returns.
	usageMu                 sync.RWMutex
	usageIn                 int
	usageOut                int
	usageTurns              int
	allowRawCommandEvidence bool
	// clientMu guards client, model, securityClass and bud, which SetBackend swaps while the console
	// startup goroutine finishes model resolution and other goroutines (slash commands,
	// subagents, evidence) read them. Never hold it across ChatStream or any callback: read
	// the backend into a local via Backend/backendState and use the local. It is a leaf
	// lock; no other Agent mutex is acquired while it is held.
	clientMu      sync.RWMutex
	securityClass BackendSecurityClass
	bud           budgetState // context budget tied to the backend (budget.go)
	// sessionApproved lists the tools the operator approved for the rest of
	// the session ("always"). It is per tool: approving one tool, such as a
	// read-only MCP query, must not approve shell commands or MCP writes.
	sessionApproved map[string]bool
	// blockAll is toggled when the operator selects "never" in confirmation.
	blockAll    bool
	mcpRegistry *mcpclient.Registry
	// dispatchMu guards sessionApproved, blockAll, and the confirm func.
	// It must not be held across a blocking confirm: the console footer
	// calls Autonomy() on the UI goroutine, and that takes this lock.
	// Holding it while the UI paints deadlocks the approval overlay, so
	// the screen stays on "working".
	dispatchMu sync.Mutex
	// confirmGate serializes operator prompts so concurrent tool calls
	// do not interleave overlays. It is not taken by the UI goroutine.
	confirmGate sync.Mutex
	// runnerMu protects runShell/runOnNode against concurrent /model refresh
	// while tool dispatch and background launches read them.
	runnerMu sync.RWMutex
	// subAgentDepth tracks nesting of spawn_subagent calls to prevent runaway
	// recursion. The root agent is depth 0; children inherit depth+1.
	subAgentDepth int
	// backgroundTasks tracks async commands started by run_background so the
	// agent can poll them with check_task without blocking the loop.
	backgroundTasks *backgroundTaskStore
	// branchStack holds session branch snapshots for branch_session /
	// rollback_session, letting the model try risky approaches and rewind.
	branchStack []branchSnapshot
	// autonomy tracks the active autonomy policy for the session.
	autonomy AutonomyMode

	// root is the session's top agent and parent the agent that spawned
	// this one; both are nil on the root. A sub-agent reads approvals, the
	// confirm func and the sub-agent count from root (peer_loop.go).
	root, parent *Agent
	// spawnID is a sub-agent's session-unique id ("sa-N"), taken from the
	// root's counter at spawn. It tags the sub-agent's events, session-log
	// records, receipt and folded results.
	spawnID string
	// spawnPath is the spawn ids from the root down to this sub-agent
	// ("sa-1/sa-3"). It prefixes the sub-agent's call ids.
	spawnPath string
	// spawnScope is the scope a sub-agent was built with: its parent's scope
	// at spawn time. The child's effective scope is the lower of this and the
	// root's current scope.
	spawnScope ToolScope
	// unattended marks an async sub-agent: a tool that needs approval is
	// refused under the root's current mode instead of prompting.
	unattended bool
	// sessionCtx ends when the session closes (Close on the root) or, for a
	// sub-agent, when its task is cancelled. Runs and tool calls derive from it.
	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	// closed is set once on the root by Close.
	closed atomic.Bool
	// discarded is set when a wait dropped this sub-agent's task: its late
	// events and log records are ignored.
	discarded atomic.Bool
	// subMu guards the running sub-agent counts and the spawn counter on
	// the root.
	subMu                 sync.Mutex
	runningSubAgents      int
	runningAsyncSubAgents int
	spawnSeq              int
}

// New creates an Agent from the given configuration.
func New(cfg Config) *Agent {
	if cfg.Endpoint == "" {
		cfg.Endpoint = chat.DefaultEndpoint
	}
	if cfg.MaxTurns <= 0 {
		cfg.MaxTurns = 25
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 32768
	}
	if cfg.Output == nil {
		cfg.Output = io.Discard
	}

	client := cfg.Backend
	if client == nil {
		client = chat.NewClient(cfg.Endpoint, cfg.Model)
	}
	conv := chat.NewConversation(cfg.MaxTokens)
	conv.SetTokenBudget(historyLimit(cfg.MaxTokens, cfg.ContextWindow, cfg.FollowModelWindow))

	// Build system prompt.
	// The session-start cluster summary (free RAM changes every session) goes
	// with the user message, not here, so separate runs share one cacheable
	// system prompt. See turn_context.go.
	sysPrompt := chat.BuildSystemPrompt(nil, cfg.SystemExtra)

	// Git context (HEAD, dirty count) changes whenever the operator commits
	// or edits a file between runs, so it goes with the user message too.
	gitContext := ""
	if repoState, err := git.GetRepoState("."); err == nil && repoState.IsRepo {
		gitContext = formatGitContext(repoState)
	}

	// Inject nearest AXIS_AGENT.md (preferred) or AGENTS.md when present —
	// truthful workspace context for the operator's repo, subordinate to the
	// Truth Rule. AXIS_AGENT.md is the short runtime profile; AGENTS.md remains
	// the contributor guide for coding agents.
	if path, content, ok := loadRepoInstructions("."); ok {
		sysPrompt += formatRepoInstructionsBlock(path, content)
	}

	sysPrompt += "\n\nYou have access to tools. When you need cluster data or file operations, use the tools rather than guessing. " +
		"If a tool call fails, read the error and try a corrected call. " +
		"Never fabricate tool results. Footer status is chrome, not cluster inventory.\n"
	conv.Append(chat.Message{Role: chat.RoleSystem, Content: sysPrompt})

	// Build tool registry.
	tc := cfg.ToolContext
	if tc == nil {
		tc = NewToolContext(&RuntimeView{}, nil)
	}
	tools := NewToolRegistry(tc)
	configureRegistry(tools, registryConfig{
		Scope:           ScopeFor(cfg.Autonomy),
		EagerTools:      cfg.EagerTools,
		DisableDeferral: cfg.DisableToolDeferral,
		ResultCap:       chat.ToolResultCap(cfg.MaxTokens),
		MCP:             cfg.MCPRegistry,
	})
	conv.Append(chat.Message{Role: chat.RoleSystem, Content: visibleToolsMessage(tools)})
	// When Cortex cluster-memory tools are connected, make them first-class:
	// instruct the model to recall before non-trivial work, remember discoveries,
	// lock shared files before mutation, and publish significant events — so
	// multi-agent cluster work stays coherent across sessions and nodes.
	if tools.HasTool("mcp_cortex_recall") || tools.HasTool("mcp_cortex_remember") {
		conv.Append(chat.Message{Role: chat.RoleSystem, Content: cortexMemoryGuidance()})
	}
	// Build confirmation function.
	confirm := cfg.Confirm
	if confirm == nil {
		confirm = StdinConfirm()
	}
	if cfg.AutoApprove {
		confirm = AutoApproveConfirm(70, confirm)
	}
	// Autonomy mode takes precedence over the legacy AutoApprove flag,
	// wrapping the (possibly already-auto-approving) confirm with the
	// mode-specific policy.
	baseConfirm := confirm
	if cfg.Autonomy != "" && cfg.Autonomy != AutonomyDefault {
		confirm = autonomyConfirm(cfg.Autonomy, confirm)
	}

	// Build safety gate.
	safetyGate := DefaultSafetyGate(tc)
	if cfg.ShellTimeout <= 0 {
		cfg.ShellTimeout = 5 * time.Minute
	}
	runShell := cfg.RunShell
	if runShell == nil {
		runShell = ExecuteShellWithTimeout(cfg.ShellTimeout)
	}
	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	return &Agent{
		sessionCtx:              sessionCtx,
		sessionCancel:           sessionCancel,
		bud:                     budgetState{targetWindow: max(0, cfg.ContextWindow)},
		sessionSummary:          chat.FormatClusterSummary(cfg.Cluster),
		sessionGit:              gitContext,
		client:                  client,
		conv:                    conv,
		tools:                   tools,
		confirm:                 confirm,
		baseConfirm:             baseConfirm,
		autoApprove:             cfg.AutoApprove,
		runShell:                runShell,
		runOnNode:               cfg.RunOnNode,
		runTask:                 cfg.RunTask,
		safety:                  safetyGate,
		output:                  cfg.Output,
		maxTurns:                cfg.MaxTurns,
		maxTokens:               cfg.MaxTokens,
		followModelWindow:       cfg.FollowModelWindow,
		verbose:                 cfg.Verbose,
		dryRun:                  cfg.DryRun,
		toolContext:             tc,
		model:                   cfg.Model,
		allowRawCommandEvidence: cfg.AllowRawCommandEvidence,
		securityClass:           cfg.BackendSecurityClass,
		mcpRegistry:             cfg.MCPRegistry,
		backgroundTasks:         newBackgroundTaskStore(),
		autonomy:                cfg.Autonomy,
		observer:                cfg.Observer,
		sessionLog:              cfg.SessionLog,
	}
}

// Run executes one full agent turn: the user prompt goes in, the agent loops
// through tool calls until the model produces a text response or hits the
// turn limit.
// SetConfirm replaces the confirmation function. A surface that owns the
// terminal installs its own here: the default reads os.Stdin directly, which
// would corrupt a raw-mode input loop.
//
// It takes both the run lock (so it cannot land midway through a turn) and
// dispatchMu, which guards confirm/baseConfirm against SetAutonomy and
// dispatchToolCall.
func (a *Agent) SetConfirm(fn ConfirmFunc) {
	if fn == nil {
		return
	}
	// Re-apply --auto-approve before storing the surface callback. New
	// wraps it once; the console calls SetConfirm afterwards and must not
	// discard that wrap. Autonomy stays outside, applied by wrapConfirm.
	if a.autoApprove {
		fn = AutoApproveConfirm(70, fn)
	}
	a.runMu.Lock()
	defer a.runMu.Unlock()
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	a.baseConfirm = fn
	a.confirm = a.wrapConfirm(fn)
}

// askConfirm runs the operator prompt without holding dispatchMu.
// confirmGate keeps concurrent prompts from drawing on top of each other.
//
// A sub-agent asks through the root: one confirm func, one overlay gate and
// one approval state per session. An async sub-agent cannot prompt; it is
// decided by the root's current mode with every prompt refused.
func (a *Agent) askConfirm(ctx context.Context, tool, desc string, score int) ConfirmResult {
	root := a.top()
	root.dispatchMu.Lock()
	fn := root.confirm
	mode := root.autonomy
	root.dispatchMu.Unlock()
	var result ConfirmResult
	switch {
	case a.unattended:
		result = autonomyConfirm(mode, refuseUnattended)(tool, desc, score)
		if result == ConfirmNo {
			markUnattendedRefusal(ctx)
		}
	case fn == nil:
		return ConfirmNo
	default:
		result = root.gatedConfirm(ctx, fn, tool, desc, score)
	}
	a.sessionLog.noteApproval(toolCallIDFrom(ctx), tool, result)
	return result
}

// wrapConfirm applies the active autonomy policy to a base confirm.
// Callers must hold a lock covering confirm/autonomy.
func (a *Agent) wrapConfirm(fn ConfirmFunc) ConfirmFunc {
	if a.autonomy != "" && a.autonomy != AutonomyDefault {
		return autonomyConfirm(a.autonomy, fn)
	}
	return fn
}

// Run executes one full agent turn. Calls are serialized: the conversation is
// not safe for concurrent mutation, so a caller that abandons a turn (a
// cancellation the backend never acknowledged) blocks here until that turn
// actually exits rather than racing it.
func (a *Agent) Run(ctx context.Context, userPrompt string) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()
	return a.runLocked(ctx, userPrompt, time.Time{})
}

// SetAutonomy updates the autonomy mode and its confirmation policy,
// re-wrapping the surface-installed base confirm rather than StdinConfirm.
func (a *Agent) SetAutonomy(mode AutonomyMode) {
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	a.autonomy = mode
	if a.tools != nil {
		a.tools.SetScope(ScopeFor(mode))
		a.refreshVisibleTools()
	}
	base := a.baseConfirm
	if base == nil {
		base = StdinConfirm()
	}
	// Same composition as New: default mode is the surface callback
	// (including --auto-approve); every other mode wraps it.
	a.confirm = a.wrapConfirm(base)
}

func visibleToolsMessage(r *ToolRegistry) string {
	if r == nil {
		return VisibleToolPrompt(nil)
	}
	defs := r.Defs()
	names := make([]string, 0, len(defs))
	for _, def := range defs {
		names = append(names, def.Function.Name)
	}
	prompt := visibleToolPrompt(names, r.scope, r.child)
	if cat := formatDeferredCatalog(r.DeferredCatalogEntries()); cat != "" {
		prompt += "\n" + cat
	}
	return prompt
}

func (a *Agent) refreshVisibleTools() {
	if a == nil || a.conv == nil {
		return
	}
	msg := chat.Message{Role: chat.RoleSystem, Content: visibleToolsMessage(a.tools)}
	msgs := a.conv.Messages()
	for i, m := range msgs {
		if m.Role == chat.RoleSystem && strings.HasPrefix(m.Content, "Tools you may call right now:") {
			a.conv.ReplaceRange(i, i+1, []chat.Message{msg})
			return
		}
	}
	a.conv.Append(msg)
}

// RunWithSinks executes one turn against turn-scoped sinks, restoring the
// previous ones when it returns. A surface that stamps events with the turn
// that produced them constructs a fresh observer and writer per turn and
// passes them here; because the swap happens under the same lock as the run,
// an abandoned turn keeps writing to its own sinks and can never be
// misattributed to the turn that replaced it.
//
// Either sink may be nil to leave that one unchanged.
func (a *Agent) RunWithSinks(ctx context.Context, userPrompt string, obs Observer, out io.Writer) error {
	return a.runWithSinks(ctx, userPrompt, obs, out, time.Time{})
}

func (a *Agent) runWithSinks(ctx context.Context, userPrompt string, obs Observer, out io.Writer, answerAt time.Time) error {
	a.runMu.Lock()
	defer a.runMu.Unlock()

	prevObs, prevOut := a.observer, a.output
	if obs != nil {
		a.observer = obs
	}
	if out != nil {
		a.output = out
	}
	defer func() { a.observer, a.output = prevObs, prevOut }()

	return a.runLocked(ctx, userPrompt, answerAt)
}

func (a *Agent) dropLatestPrompt(prompt string) {
	if a == nil || a.conv == nil {
		return
	}
	msgs := a.conv.Messages()
	for i, msg := range slices.Backward(msgs) {
		if msg.Role == chat.RoleUser && msg.Content == prompt {
			a.conv.ReplaceRange(i, i+1, nil)
			return
		}
	}
}

func (a *Agent) runLocked(ctx context.Context, userPrompt string, answerAt time.Time) (err error) {
	// stop is RunStopAnswered once the model answers. decided is set once,
	// by decideStop from one ctx.Err() read (ctxErr), and everything after
	// the decision reads it: the outcome, the session log and the ceiling
	// notice cannot disagree even if a cancel lands after it.
	var (
		stop    RunStop
		decided RunStop
		ctxErr  error
		rounds  int
	)
	// The run ends with the session: Close on the root, or the cancel of a
	// sub-agent's task, reaches a call already in flight.
	// The outcome reads the caller's ctx first: a parent context that is not
	// a standard one (tests use such) need not reach the derived ctx's Err.
	outer := ctx
	if a.sessionCtx != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stopAfter := context.AfterFunc(a.sessionCtx, cancel)
		defer stopAfter()
	}
	runCtxErr := func() error {
		if err := outer.Err(); err != nil {
			return err
		}
		return ctx.Err()
	}
	a.resetScopeRefused()
	a.conv.Append(chat.Message{Role: chat.RoleUser, Content: userPrompt})
	startIn, startOut, startUsageTurns := a.UsageStats()
	if a.sessionLog != nil {
		a.sessionLog.beginTurn(a, userPrompt)
	}
	defer func() {
		if decided == RunStopNone {
			ctxErr = runCtxErr()
			decided = decideStop(ctxErr, stop, err)
		}
		a.setRunOutcome(RunOutcome{Stop: decided, Turns: rounds, MaxTurns: a.maxTurns})
		if a.sessionLog != nil {
			a.sessionLog.finishTurn(a, err, ctxErr, decided, startIn, startOut, startUsageTurns)
		}
	}()

	for turn := 0; turn < a.maxTurns; turn++ {
		// A non-standard caller ctx reaches the derived ctx asynchronously,
		// so a round could start after the caller's ctx ended. Stop as the
		// stream would have.
		if err := outer.Err(); err != nil {
			return fmt.Errorf("chat stream (turn %d): %w", turn, err)
		}
		if err := a.runSessionErr(outer); err != nil {
			return err
		}
		a.syncChildScope()
		if a.verbose {
			a.emitTurnStarted(turn+1, a.maxTurns)
		}
		// Snapshot backend and trust class once per model round so
		// compaction, evidence selection and the stream all use the same
		// pair even if SetBackend swaps mid-round. A swap applies from the
		// next round, which may be inside the same operator prompt. Re-reading
		// would let local-only evidence (chosen for a local class) be streamed
		// to a newly installed remote backend.
		backend, class, bud, _ := a.backendState()
		// Per-turn context: the session-start cluster summary, the session-start
		// git context, today's date, prompt evidence and a live cluster
		// snapshot (node health, free memory, resident models) so the agent
		// can adapt placement mid-task. All of them change between runs, so
		// they are placed with the newest user message, not in the system
		// prompt (turn_context.go). It is built before compaction so the
		// budget counts it; sendRound (request.go) fits and sends the request.
		turnContext := []string{a.sessionSummary, a.sessionGit, currentDateLine(a.clock()), a.retrieveEvidence(userPrompt, class), a.clusterContextSnippet()}
		final := turn > 0 && !answerAt.IsZero() && (turn+1 == a.maxTurns || !a.clock().Before(answerAt))
		var resp chat.Message
		var visible []chat.ToolDef
		if final {
			resp, visible, err = a.sendAnswer(ctx, backend, bud, userPrompt, turnContext)
		} else {
			resp, err = a.sendRound(ctx, backend, bud, userPrompt, turnContext)
		}
		if err != nil {
			if turn == 0 {
				a.dropLatestPrompt(userPrompt)
			}
			return fmt.Errorf("chat stream (turn %d): %w", turn, err)
		}
		rounds = turn + 1
		if err := a.runSessionErr(outer); err != nil {
			// Closed while the request was in flight: the round counts, but
			// its response is dropped and none of its tool calls run.
			return err
		}
		a.accumulateUsage(resp.UsageTokensIn, resp.UsageTokensOut)
		if final {
			if err := validateAnswer(resp, visible); err != nil {
				return errors.Join(err, runCtxErr())
			}
		}
		a.sessionLog.noteResponse(resp)
		a.conv.Append(resp)

		// If no tool calls, the model produced a final text answer — done.
		if len(resp.ToolCalls) == 0 {
			stop = RunStopAnswered
			return nil
		}

		// Process tool calls. Dry-run calls are handled inline (instant); live
		// calls dispatch concurrently with a bounded worker pool so independent
		// reads/runs proceed in parallel. Results are appended to the conversation
		// in the original tool-call order so tool_call_id alignment is preserved.
		var liveCalls []chat.ToolCall
		for _, tc := range resp.ToolCalls {
			a.emitToolCalled(tc.ID, tc.Function.Name, string(tc.Function.Arguments))
			if a.dryRun {
				a.emitToolSkipped(tc.ID, tc.Function.Name, "dry-run")
				a.conv.Append(chat.Message{
					Role:       chat.RoleTool,
					ToolCallID: tc.ID,
					Content:    fmt.Sprintf("[dry-run] %s execution skipped", tc.Function.Name),
				})
				continue
			}
			liveCalls = append(liveCalls, tc)
		}

		if len(liveCalls) > 0 {
			batchCtx := a.withFileReadBudget(ctx, liveCalls, userPrompt, turnContext)
			type toolResult struct {
				result string
				err    error
			}
			results := make([]toolResult, len(liveCalls))
			var outMu sync.Mutex
			var wg sync.WaitGroup
			concurrency := min(len(liveCalls), maxParallelTools)
			sem := make(chan struct{}, concurrency)
			for i, tc := range liveCalls {
				wg.Add(1)
				go func(i int, tc chat.ToolCall) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					result, elapsed, err := a.timedDispatch(batchCtx, tc)
					if result != "" {
						a.sessionLog.noteToolOutput(tc.ID, tc.Function.Name, result, err == nil)
					}
					outMu.Lock()
					if err != nil {
						a.emitToolFailed(tc.ID, tc.Function.Name, err, elapsed)
					} else {
						a.emitToolSucceeded(tc.ID, tc.Function.Name, a.completedToolSummary(tc, result), len(result), elapsed)
					}
					outMu.Unlock()
					results[i] = toolResult{result: result, err: err}
				}(i, tc)
			}
			wg.Wait()

			// Append to conversation in original order (tool_call_id alignment).
			for i, tc := range liveCalls {
				if results[i].err != nil {
					errMsg := fmt.Sprintf("Error executing tool %q: %s", tc.Function.Name, results[i].err.Error())
					a.conv.Append(chat.Message{
						Role:       chat.RoleTool,
						ToolCallID: tc.ID,
						Content:    errMsg,
					})
					continue
				}
				a.conv.Append(chat.Message{
					Role:       chat.RoleTool,
					ToolCallID: tc.ID,
					Content:    toolResultContent(results[i].result),
				})
			}
		}
	}

	// The loop used every turn without a final answer. Run still returns
	// nil, as it always has, so interactive surfaces keep the conversation
	// going; LastRunOutcome reports RunStopTurnCeiling for callers that
	// must tell this apart from an answer. A cancel or deadline that the
	// last round's tools absorbed is decided here too, so it neither prints
	// the ceiling notice nor reports the ceiling.
	ctxErr = runCtxErr()
	decided = decideStop(ctxErr, RunStopNone, nil)
	if decided == RunStopTurnCeiling {
		a.emitMaxTurnsReached(a.maxTurns)
	}
	return nil
}

// formatToolResultSummary produces a human-readable one-line summary of a
// tool result for operator feedback.
func (a *Agent) ToolNames() string {
	if a.tools == nil {
		return ""
	}
	return a.tools.visibleNames()
}

// ToolCatalog returns all visible tool definitions (eager and deferred) for
// operator surfaces such as /tools.
func (a *Agent) ToolCatalog() []ToolCatalogEntry {
	if a.tools == nil {
		return nil
	}
	return a.tools.CatalogEntries()
}

// Autonomy returns the current autonomy mode.
func (a *Agent) Autonomy() AutonomyMode {
	a.dispatchMu.Lock()
	defer a.dispatchMu.Unlock()
	if a.autonomy == "" {
		return AutonomyDefault
	}
	return a.autonomy
}

// ExecuteToolDirect allows direct tool execution (e.g. from slash commands or harness scripts).
func (a *Agent) ExecuteToolDirect(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if a.tools == nil {
		return "", fmt.Errorf("tool registry unavailable")
	}
	return a.tools.Execute(ctx, name, args)
}

// SafetyGate returns the shell safety gate used to check commands.
func (a *Agent) SafetyGate() ShellSafetyGate {
	if a == nil || a.safety == nil {
		return DefaultSafetyGate(nil)
	}
	return a.safety
}

// SetRunShell replaces the local shell runner (e.g. after /model so OwnerLabel
// provenance matches the live model on the guarded path).
func (a *Agent) SetRunShell(r ShellRunner) {
	if r == nil {
		return
	}
	a.runnerMu.Lock()
	a.runShell = r
	a.runnerMu.Unlock()
}

// SetRunOnNode replaces the node shell runner (paired with SetRunShell after /model).
func (a *Agent) SetRunOnNode(r NodeShellRunner) {
	a.runnerMu.Lock()
	a.runOnNode = r
	a.runnerMu.Unlock()
}

// shellRunner snapshots the current local shell runner under lock.
func (a *Agent) shellRunner() ShellRunner {
	a.runnerMu.RLock()
	r := a.runShell
	a.runnerMu.RUnlock()
	return r
}

// nodeRunner snapshots the current node shell runner under lock.
func (a *Agent) nodeRunner() NodeShellRunner {
	a.runnerMu.RLock()
	r := a.runOnNode
	a.runnerMu.RUnlock()
	return r
}

// AgentStats holds session statistics.
type AgentStats struct {
	TokensIn  int
	TokensOut int
	Cost      float64
}

// accumulateUsage totals one response turn's reported usage. Zero counts
// from backends that do not report usage leave the accumulator untouched,
// so mixed real/estimated sessions never fabricate numbers.
func (a *Agent) accumulateUsage(in, out int) {
	if in <= 0 && out <= 0 {
		return
	}
	a.usageMu.Lock()
	defer a.usageMu.Unlock()
	a.usageIn += in
	a.usageOut += out
	a.usageTurns++
}

// UsageStats returns the session's accumulated real token usage: totals
// plus how many turns reported usage. Turns is zero when the backend
// never reported usage, which distinguishes "no data" from "zero tokens".
func (a *Agent) UsageStats() (in, out, turns int) {
	a.usageMu.RLock()
	defer a.usageMu.RUnlock()
	return a.usageIn, a.usageOut, a.usageTurns
}

// Stats returns the accumulated statistics from the underlying client, if supported.
func (a *Agent) Stats() AgentStats {
	if sp, ok := a.Backend().(interface {
		Stats() (int, int, float64)
	}); ok {
		in, out, cost := sp.Stats()
		return AgentStats{
			TokensIn:  in,
			TokensOut: out,
			Cost:      cost,
		}
	}
	return AgentStats{}
}

type BackendSecurityClass int

const (
	BackendRemote BackendSecurityClass = iota
	BackendLocal
)

var (
	bearerRegex        = regexp.MustCompile(`(?i)(bearer\s+)[a-zA-Z0-9\-\._~\+\/]+=*`)
	apiKeyHeaderRegex  = regexp.MustCompile(`(?i)(x-api-key:\s*)\S+`)
	authHeaderRegex    = regexp.MustCompile(`(?i)(authorization:\s*)\S+`)
	genericSecretRegex = regexp.MustCompile(`(?i)(key|password|secret|token|passwd|credential)(["':=\s]+)([a-zA-Z0-9\-_]{8,})`)
)
