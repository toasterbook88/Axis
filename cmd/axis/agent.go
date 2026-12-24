package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/agent"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/knowledge"
	"github.com/toasterbook88/axis/internal/mcpclient"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/ui"
)

var loadAgentShellRuntime = runtimectx.LoadCached
var loadAgentLiveRuntime = runtimectx.LoadLive
var runGuardedAgentShell = execution.RunGuarded
var runDaemonGuardedAgentShell = daemon.RunGuardedStream
var fetchAgentDaemonMeta = daemon.FetchMeta
var signalAgentDaemonRefresh = func(ctx context.Context, trigger string) error {
	return refreshDaemonCacheWithTrigger(ctx, api.DefaultAddr(), trigger)
}
var agentDaemonExecutionAddr = api.DefaultAddr

// defaultAgentMaxTokens is the budget when the served window is unknown and
// the operator did not pass --max-tokens.
const defaultAgentMaxTokens = 32768 // interlinked: defer ubs_magic_number_no_const -- this line is the named constant

// agentStartupBackendFn lets command tests stop after backend setup, before
// any generation.
var agentStartupBackendFn = setupAgentStartupBackend

func agentCmd() *cobra.Command {
	var (
		model                   string
		gatewayURL              string
		roleFlag                string
		timeout                 time.Duration
		maxTokens               int
		maxTurns                int
		autoApprove             bool
		autonomy                string
		eagerTools              []string
		disableToolDeferral     bool
		systemMsg               string
		resume                  bool
		verbose                 bool
		dryRun                  bool
		provider                string
		cloudModel              string
		cheapModel              string
		allowRawCommandEvidence bool
		selectModel             bool
		useConsole              bool
		plain                   bool
		printMode               bool
		evidenceStdin           bool
		format                  string
		live                    bool
		deskLeasePath           string
	)

	cmd := &cobra.Command{
		Use:   "agent [instruction...]",
		Short: "Agentic tool-calling assistant",
		Long: "Run an AI agent that can call AXIS tools to answer cluster questions.\n\n" +
			"The agent uses local Ollama (/api/chat) or configured cloud providers (--provider, --cloud-model) with tool calling.\n" +
			"It can run read-only cluster queries (status, facts, placement) and\n" +
			"execute shell commands through guarded AXIS execution with operator confirmation.\n\n" +
			"Agent output is advisory only — it is a consumer of the fact plane,\n" +
			"never a source of cluster truth.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			if cmd.Flags().Changed("gateway") {
				return runGatewayOnly(ctx, cmd, args, gatewayOnlyOptions{
					endpoint: gatewayURL, model: model, format: format, system: systemMsg,
					print: printMode, selectModel: selectModel, timeout: timeout, maxTokens: maxTokens,
				})
			}
			if err := validateOutputFormat(&format, "text", "json")(cmd, args); err != nil {
				return err
			}
			if format == "json" && !printMode {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--format json requires -p/--print"}
			}
			jsonMode := printMode && format == "json"
			// From here on a -p --format json run writes one document on
			// stdout whatever happens. runOneShotPiped writes it once the agent
			// runs; a failure before that writes a failed document here.
			pipedRan := false
			if jsonMode {
				defer func() {
					if retErr != nil && !pipedRan {
						writePipedStartupFailure(cmd.OutOrStdout(), retErr, maxTurns)
					}
				}()
			}
			if _, err := agent.ParseAutonomyMode(autonomy); err != nil {
				return err
			}
			if jsonMode && deskLeasePath != "" {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--desk-lease cannot be combined with --format json"}
			}
			if printMode && maxTurns < 1 {
				return ExitCodeError{Code: ExitErrGeneric, Message: "--max-turns must be at least 1 with -p/--print"}
			}
			if evidenceStdin {
				if !printMode || resume || deskLeasePath != "" {
					return fmt.Errorf("bounded input requires -p without --resume or --desk-lease")
				}
				if len(args) > 0 || selectModel {
					return fmt.Errorf("--evidence-stdin cannot use --select or positional arguments")
				}
				prompt, err := readEvidencePrompt(ctx, cmd.InOrStdin())
				if err != nil {
					return err
				}
				args = []string{prompt}
			}
			// A desk lease is a private job. Decide it before any cluster lookup.
			if deskLeasePath != "" {
				return runDeskLease(cmd.OutOrStdout(), deskLeasePath, strings.Join(args, " "), time.Now())
			}

			var a *agent.Agent
			defer func() {
				if a == nil {
					return
				}
				// Sub-agents end with the session: -p, a one-shot prompt, the
				// REPL and the console all close here.
				closeAgentSession(a, cmd.ErrOrStderr())
				stats := a.Stats()
				usageIn, usageOut, usageTurns := a.UsageStats()
				if usageTurns > 0 {
					// Real per-turn usage from the backend: prefer it over
					// the char/4 whole-conversation estimate. The cost line
					// below still comes from the backend's lifetime totals
					// (which include estimated turns and subagent traffic),
					// so the token rows are labeled "(real)".
					stats.TokensIn, stats.TokensOut = usageIn, usageOut
				}
				if stats.TokensIn > 0 || stats.TokensOut > 0 {
					totalTokens := stats.TokensIn + stats.TokensOut
					w := cmd.ErrOrStderr()

					fmt.Fprintln(w)
					ui.WhiteColor.Fprintf(w, "  ┌────────────────────────────────────────────────────────┐\n")
					ui.WhiteColor.Fprintf(w, "  │                    SESSION SUMMARY                     │\n")
					ui.WhiteColor.Fprintf(w, "  ├────────────────────────────────────────────────────────┤\n")

					realNote := ""
					if usageTurns > 0 {
						realNote = " (real)"
					}
					totalStr := fmt.Sprintf("%-36d", totalTokens)
					inStr := fmt.Sprintf("%-30d", stats.TokensIn)
					outStr := fmt.Sprintf("%-30d", stats.TokensOut)

					fmt.Fprintf(w, "  │  Tokens Consumed:  %s │\n", ui.Bold(totalStr))
					fmt.Fprintf(w, "  │    - Input:  %s%s │\n", ui.Dim(inStr), realNote)
					fmt.Fprintf(w, "  │    - Output: %s%s │\n", ui.Dim(outStr), realNote)
					if stats.Cost > 0 {
						costStr := fmt.Sprintf("$%-35.4f", stats.Cost)
						fmt.Fprintf(w, "  │  Estimated Cost:   %s │\n", ui.Green(costStr))
					}
					ui.WhiteColor.Fprintf(w, "  └────────────────────────────────────────────────────────┘\n")
				}
			}()

			// Console path: paint first, finish startup in the background.
			// Print mode, positional prompts, --plain, and non-TTY keep the
			// synchronous path below unchanged (a --console routing error
			// also falls through, to fail exactly where it always has).
			if !printMode && len(args) == 0 {
				if routeConsole, rerr := routeAgentInteractive(useConsole, plain, consoleTTY()); rerr == nil && routeConsole {
					var err error
					a, err = runAgentConsoleStartup(ctx, agentStartupInputs{
						model: model, role: roleFlag, provider: provider, cloudModel: cloudModel, cheapModel: cheapModel,
						systemMsg: systemMsg, maxTurns: maxTurns, maxTokens: maxTokens, followModelWindow: !cmd.Flags().Changed("max-tokens"), timeout: timeout,
						autoApprove: autoApprove, autonomy: autonomy, eagerTools: eagerTools, disableToolDeferral: disableToolDeferral,
						verbose: verbose, dryRun: dryRun,
						allowRawCommandEvidence: allowRawCommandEvidence, resume: resume, selectModel: selectModel,
						live: live, out: cmd.OutOrStdout(),
					}, cmd.ErrOrStderr())
					return err
				}
			}

			loader := loadAgentShellRuntime
			if live {
				loader = runtimectx.LoadLive
			}

			rt, err := loader(ctx)
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s Could not load cluster context: %v\n", ui.Yellow("⚠"), err)
			}
			// --role and --model are mutually exclusive.
			if strings.TrimSpace(model) != "" && strings.TrimSpace(roleFlag) != "" {
				return fmt.Errorf("use either --model or --role, not both")
			}
			explicitModel := strings.TrimSpace(model) != ""
			// --role fills model from ai.yaml when --model is empty.
			if strings.TrimSpace(model) == "" && strings.TrimSpace(roleFlag) != "" {
				if fromRole := modelFromAIRoleFn(roleFlag); fromRole != "" {
					model = fromRole
				} else {
					return fmt.Errorf("unknown or empty ai.yaml role %q (axis ai roles)", roleFlag)
				}
			}
			// Display / last-resort resolution (always non-empty when possible).
			currentModel := resolveAgentModel(model, rt)
			// Startup request: explicit --model, else chat.default_model / warm preferred / ai role default.
			// Empty means "pick from catalog" (first usable local, then priority cloud).
			startupRequestedModel := effectiveStartupRequestedModel(model, rt)
			if verbose && strings.TrimSpace(model) == "" {
				if startupRequestedModel != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Resolved model: %s\n", startupRequestedModel)
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "Resolved model: %s\n", currentModel)
				}
			}
			w := cmd.OutOrStdout()
			errW := cmd.ErrOrStderr()
			// --format json keeps stdout for the result document: the model
			// picker and the assistant stream go to stderr instead.
			streamW := w
			if jsonMode {
				streamW = errW
			}

			fmt.Fprintln(errW, ui.Dim("advisory: agent output is not cluster truth — it uses tools to read the fact plane"))

			// Load runtime context for tools and safety.
			cluster, k, tc := agentToolRuntime(rt, loader)

			// Load MCP servers and connect.
			var mcpReg *mcpclient.Registry
			if rt != nil && rt.Config != nil {
				mcpReg = mcpclient.NewRegistry()
				if len(rt.Config.MCPServers) > 0 {
					if verbose {
						fmt.Fprintln(errW, "Connecting to MCP servers...")
					}
					mcpReg.ConnectAll(ctx, rt.Config)
					defer mcpReg.Close()
				}
			}

			// Determine and configure backend via extracted setupAgentStartupBackend.
			startupBackend, err := agentStartupBackendFn(agentStartupBackendParams{
				Model:                 model,
				ExplicitModel:         explicitModel,
				StartupRequestedModel: startupRequestedModel,
				Provider:              provider,
				CloudModel:            cloudModel,
				CheapModel:            cheapModel,
				SelectModel:           selectModel,
				Verbose:               verbose,
				RT:                    rt,
				Ctx:                   ctx,
				In:                    startupSelectionInput(evidenceStdin),
				Out:                   streamW,
				ErrOut:                errW,
			})
			if err != nil {
				return err
			}
			activeTarget := startupBackend.ActiveTarget
			backend := startupBackend.Backend
			choices := startupBackend.Choices

			endpoint := activeTarget.Endpoint
			if endpoint == "" {
				endpoint = chat.DefaultEndpoint
			}

			sessionLog := openAgentSessionLog(activeTarget, func(msg string) {
				fmt.Fprintf(errW, "warning: %s\n", msg)
			})
			// -p records the approvals it had to deny so the run can report
			// needs_input.
			pipedPending := &pipedApprovals{}
			window := modelWindowLimit(ctx, activeTarget, rt, maxTokens)
			cfg := buildAgentSessionConfig(agentSessionParams{
				Endpoint:                endpoint,
				Model:                   activeTarget.Model,
				Backend:                 backend,
				MaxTurns:                maxTurns,
				MaxTokens:               maxTokens,
				ContextWindow:           window,
				FollowModelWindow:       !cmd.Flags().Changed("max-tokens"),
				Observer:                observerForPipedMode(printMode, errW, verbose),
				Confirm:                 confirmForPipedMode(printMode, errW, pipedPending),
				AutoApprove:             autoApprove,
				Autonomy:                agent.AutonomyMode(autonomy),
				EagerTools:              eagerTools,
				DisableToolDeferral:     disableToolDeferral,
				SystemExtra:             systemMsg,
				Verbose:                 verbose,
				DryRun:                  dryRun,
				AllowRawCommandEvidence: allowRawCommandEvidence,
				BackendSecurityClass:    activeTarget.SecurityClass,
				Cluster:                 cluster,
				Knowledge:               k,
				ToolContext:             tc,
				Output:                  streamW,
				MCPRegistry:             mcpReg,
				RuntimeLoader:           loader,
				SessionLog:              sessionLog,
			})

			a = agent.New(cfg)
			a.SetConsultResolver(consultModelResolver(loader))

			// Resume previous conversation if requested.
			historyPath := chat.PersistPath("agent")
			if resume {
				if n, err := resumeConversation(a, historyPath, sessionLog); err != nil {
					fmt.Fprintf(errW, "warning: could not resume conversation: %v\n", err)
				} else if n > 0 {
					fmt.Fprintf(errW, "Resumed %d messages from previous session.\n", n)
				}
			}

			// Single-shot mode. -p selects the piped output contract:
			// assistant text on stdout, tool badges on stderr, no banner,
			// fail-closed confirm. Positional without -p keeps that legacy
			// output contract. Neither one-shot path rewrites the resume file.
			if printMode && len(args) == 0 {
				return ExitCodeError{Code: ExitErrGeneric, Message: "-p/--print requires a prompt argument"}
			}
			if len(args) > 0 {
				instruction := strings.Join(args, " ")
				// One-shot runs append to the daily session log. They do not
				// replace agent-history.json, which is the interactive resume file.
				if printMode {
					pipedRan = true
					return runOneShotPiped(ctx, a, instruction, pipedRunOptions{
						Out: w, ErrW: errW, Timeout: timeout, Format: format, Approvals: pipedPending,
					})
				}
				legacyOneShotBanner(errW, activeTarget.Model, maxTurns)

				return runOneShotLegacy(ctx, a, instruction, w, errW, timeout)
			}

			// REPL runtime extracted to agent_repl.go (runAgentInteractive).
			return runAgentInteractive(agentREPLConfig{
				Agent:         a,
				MCPRegistry:   mcpReg,
				ActiveTarget:  activeTarget,
				Timeout:       timeout,
				Plain:         plain,
				HistoryPath:   historyPath,
				UseConsole:    useConsole,
				AutoApprove:   autoApprove,
				Autonomy:      autonomy,
				MaxTurns:      maxTurns,
				ModelChoices:  choices,
				Ctx:           ctx,
				Out:           w,
				ErrOut:        errW,
				RuntimeLoader: loader,
			})
		},
	}

	cmd.Flags().StringVar(&gatewayURL, "gateway", "", "Use an explicit HTTPS inference gateway with --print and --model or --select (optional AXIS_GATEWAY_API_KEY)")
	cmd.Flags().StringVarP(&model, "model", "m", "", "Model tag (default: agent.default_model, warm preferred, or ai.yaml role default)")

	cmd.Flags().StringVar(&roleFlag, "role", "", "Inference role from ~/.axis/ai.yaml (sets model from that role when --model is empty)")
	cmd.Flags().DurationVarP(&timeout, "timeout", "t", 5*time.Minute, "Per-request timeout")
	cmd.Flags().IntVar(&maxTokens, "max-tokens", defaultAgentMaxTokens, "Maximum context tokens. Omit to follow the observed model window. An incomplete model group caps even an explicit limit at 32768 or a smaller known window.")
	cmd.Flags().IntVar(&maxTurns, "max-turns", 25, "Maximum agent loop iterations per query")
	cmd.Flags().BoolVar(&autoApprove, "auto-approve", false, "Auto-approve safe commands (safety score < 70). consult_model still asks")
	cmd.Flags().StringVar(&autonomy, "autonomy", "default", "Autonomy mode: cluster (AXIS cluster reads only), default (prompt for mutations), edit (auto-approve file edits, prompt commands), full (auto-approve all but specific safety risks, safety-blocked commands, unlisted MCP tools, and consult_model)")
	cmd.Flags().StringSliceVar(&eagerTools, "eager-tools", nil, "Comma-separated allowlist of permitted tool names kept eager in requests (demotes other permitted tools behind tool_search/tool_call)")
	cmd.Flags().BoolVar(&disableToolDeferral, "no-defer-tools", false, "Disable deferred tool loading and send all permitted non-bridge tool schemas on every round")
	cmd.Flags().StringVar(&systemMsg, "system", "", "Extra text appended to system prompt")
	cmd.Flags().BoolVar(&resume, "resume", false, "Resume previous conversation from history")
	cmd.Flags().BoolVar(&verbose, "verbose", false, "Emit trace output for tool calls and turns")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Plan tool calls without executing them")
	cmd.Flags().StringVar(&provider, "provider", "auto", "Inference provider to use (local, cloud, auto)")
	cmd.Flags().StringVar(&cloudModel, "cloud-model", "", "Model name for cloud provider")
	cmd.Flags().StringVar(&cheapModel, "cheap-model", "", "Cheap/fast model for simple turns (enables multi-model routing; uses the same cloud provider as --cloud-model)")
	cmd.Flags().BoolVar(&allowRawCommandEvidence, "allow-raw-command-evidence", false, "Include raw command text in local backend evidence")
	cmd.Flags().BoolVarP(&selectModel, "select", "s", false, "Interactively select the model to use on startup")
	cmd.Flags().BoolVar(&useConsole, "console", false, "Force the transcript console (deprecated: the console is now the default on an interactive terminal; use --plain for the legacy REPL). Approvals: y yes, n no; Enter does not approve")
	cmd.Flags().BoolVar(&plain, "plain", false, "Run the legacy line-at-a-time REPL instead of the transcript console (takes precedence over --console)")
	cmd.Flags().BoolVar(&evidenceStdin, "evidence-stdin", false, "Read JSON question, chunks and optional semantic indices and keep on stdin (-p). Ranking is local. Selected text follows normal routing including remote backends and session logs.")
	cmd.Flags().BoolVarP(&printMode, "print", "p", false, "One-shot piped execution: assistant text on stdout, tool badges and summary on stderr, no banner. Exit codes: 0 answered, 8 stopped at --max-turns (also without -p), 9 needs an approval -p cannot give, 4 failed")
	cmd.Flags().StringVar(&format, "format", "text", "Output format for -p: text, or json (one axis.output/v1 document on stdout with outcome, state, reason, turns, final_text, pending_approvals and exit_code; the streamed text goes to stderr)")
	cmd.Flags().StringVar(&deskLeasePath, "desk-lease", "", "Private job: read a seat lease file and send one completion only when that lease is usable")
	cmd.Flags().BoolVar(&live, "live", false, "Perform a live cluster discovery sweep instead of reading cached state")
	// A flag Cobra cannot parse fails before RunE, so the -p --format json
	// failure document is written by executeRoot, which needs to know the
	// error came from here.
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return agentFlagError{err: err} })
	return cmd
}

type LineReader interface {
	Readline() (string, error)
}

type UnbufferedLineReader struct {
	reader io.Reader
}

func (u *UnbufferedLineReader) Readline() (string, error) {
	var buf []byte
	b := make([]byte, 1)
	for {
		n, err := u.reader.Read(b)
		if n > 0 {
			if b[0] == '\n' {
				if len(buf) > 0 && buf[len(buf)-1] == '\r' {
					buf = buf[:len(buf)-1]
				}
				return string(buf), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			if err == io.EOF && len(buf) > 0 {
				return string(buf), nil
			}
			return "", err
		}
	}
}

type agentREPLSession struct {
	commitModel  func(func() error) error
	Agent        *agent.Agent
	MCPRegistry  *mcpclient.Registry
	Runtime      func(context.Context) (*runtimectx.Context, error)
	Selector     ui.Selector
	In           LineReader
	Out          io.Writer
	ErrOut       io.Writer
	ActiveTarget ModelChoice
}

func sessionRuntimeLoader(session *agentREPLSession) func(context.Context) (*runtimectx.Context, error) {
	if session != nil && session.Runtime != nil {
		return session.Runtime
	}
	return loadAgentShellRuntime
}

type REPLSelector struct {
	terminal ui.TerminalIO
	in       LineReader
	out      io.Writer
}

func (s *REPLSelector) Select(ctx context.Context, title string, options []ui.SelectOption) (ui.SelectResult, error) {
	if s.terminal.IsTTY() {
		res, err := ui.Select(ctx, s.terminal, title, options)
		if err == nil {
			return res, nil
		}
	}

	if !s.terminal.IsTTY() {
		fmt.Fprintln(s.out, title)
		for _, opt := range options {
			status := ""
			if opt.Disabled {
				status = " (disabled)"
			}
			lbl := ui.StripANSIAndControls(opt.Label)
			det := ui.StripANSIAndControls(opt.Detail)
			if det != "" {
				fmt.Fprintf(s.out, "  - %s: %s%s\n", lbl, det, status)
			} else {
				fmt.Fprintf(s.out, "  - %s%s\n", lbl, status)
			}
		}
		return ui.SelectResult{Selected: false}, nil
	}

	fmt.Fprintln(s.out, title)
	for i, opt := range options {
		status := ""
		if opt.Disabled {
			status = " (disabled)"
		}
		fmt.Fprintf(s.out, "  [%d] %s - %s%s\n", i+1, opt.Label, opt.Detail, status)
	}

	for {
		fmt.Fprint(s.out, "Enter choice number: ")
		line, err := s.in.Readline()
		if err != nil {
			return ui.SelectResult{Selected: false}, err
		}
		line = strings.TrimSpace(line)
		var choice int
		_, err = fmt.Sscanf(line, "%d", &choice)
		if err != nil || choice < 1 || choice > len(options) || options[choice-1].Disabled {
			fmt.Fprintln(s.out, "Invalid choice, please try again.")
			continue
		}
		return ui.SelectResult{
			ID:       options[choice-1].ID,
			Index:    choice - 1,
			Selected: true,
		}, nil
	}
}

// runPlainAgentREPL is the fallback scanner-based REPL when readline is unavailable.
func runPlainAgentREPL(ctx context.Context, a *agent.Agent, w, errW io.Writer, timeout time.Duration, historyPath string, mcpReg *mcpclient.Registry, activeTarget ModelChoice, optionalLoader ...func(context.Context) (*runtimectx.Context, error)) error {
	fmt.Fprintln(errW, ui.Yellow("Note: using plain input mode (no arrow keys or history)"))
	inReader := &UnbufferedLineReader{reader: os.Stdin}

	loader := loadAgentShellRuntime
	if len(optionalLoader) > 0 && optionalLoader[0] != nil {
		loader = optionalLoader[0]
	}

	session := &agentREPLSession{
		Agent:        a,
		MCPRegistry:  mcpReg,
		Runtime:      loader,
		Selector:     &REPLSelector{terminal: ui.NewStdTerminal(os.Stdin, w), in: inReader, out: w},
		In:           inReader,
		Out:          w,
		ErrOut:       errW,
		ActiveTarget: activeTarget,
	}

	for {
		fmt.Fprint(session.ErrOut, ui.Cyan("✨ axis ❯ "))
		line, err := session.In.Readline()
		if err != nil {
			if err != io.EOF {
				return ExitCodeError{Code: ExitErrIO, Message: fmt.Sprintf("input stream closed: %v", err)}
			}
			break
		}
		_, shouldBreak := replTurn(session, ctx, timeout, line)
		if shouldBreak {
			break
		}
	}

	if historyPath != "" && a.Conversation().HistoryCount() > 0 {
		_ = saveAgentConversation(a.Conversation(), historyPath, errW)
	}

	return nil
}

func saveAgentConversation(conversation *chat.Conversation, historyPath string, errW io.Writer) error {
	if err := conversation.SaveToFile(historyPath); err != nil {
		fmt.Fprintf(errW, "warning: could not save conversation: %v\n", err)
		return err
	}
	return nil
}

// handleREPLSlashCommand is defined in agent_slash.go (dispatch table).

func agentRequestContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		return context.WithCancel(parent)
	}
	return context.WithTimeout(parent, timeout)
}

// guardedAgentShellRunner runs local shell via guarded execution (local node pin).
func guardedAgentShellRunner(model string, optionalLoader ...func(context.Context) (*runtimectx.Context, error)) agent.ShellRunner {
	return guardedAgentCommandRunner(model, "", optionalLoader...)
}

// guardedAgentCommandRunner builds a ShellRunner that executes through Layer 4.
// When requestedNode is empty, the canonical local node is resolved from the snapshot.
// When set, RequestedNode is pinned (agent run_on_node) with OwnerSurfaceAgentRunOnNode.
func guardedAgentCommandRunner(model, requestedNode string, optionalLoader ...func(context.Context) (*runtimectx.Context, error)) agent.ShellRunner {
	loader := loadAgentShellRuntime
	if len(optionalLoader) > 0 && optionalLoader[0] != nil {
		loader = optionalLoader[0]
	}
	return func(ctx context.Context, command string) (string, error) {
		rt, err := loader(ctx)
		if err != nil {
			return "", fmt.Errorf("load runtime context for guarded execution: %w", err)
		}
		if rt == nil {
			return "", fmt.Errorf("runtime context unavailable for guarded execution (nil loader result)")
		}

		nodeName := strings.TrimSpace(requestedNode)
		ownerSurface := execution.OwnerSurfaceAgentRunShell
		if nodeName != "" {
			ownerSurface = execution.OwnerSurfaceAgentRunOnNode
		} else {
			if rt.Snapshot != nil {
				if localNode, ok := models.FindLocalNode(rt.Snapshot.Nodes); ok {
					nodeName = localNode.Name
				}
			}
			if nodeName == "" {
				return "", fmt.Errorf("local node resolution failed: could not identify canonical local node name from snapshot")
			}
		}

		req := execution.GuardedExecutionRequest{
			Description:      command,
			Mode:             execution.ModeExec,
			Confirm:          execution.ConfirmWord,
			RequestedNode:    nodeName,
			OwnerSurface:     ownerSurface,
			OwnerLabel:       strings.TrimSpace(model),
			Events:           events.GuardedExecutionSink{},
			BuildContextJSON: knowledge.ExecutionContextJSON,
			OnStateChange: func(_ context.Context, trigger string, _ execution.GuardedExecutionResult) {
				scheduleAgentDaemonRefresh(trigger)
			},
		}

		if resp, usedDaemon, err := tryGuardedAgentShellViaDaemon(ctx, rt, req); usedDaemon {
			if err != nil {
				return "", fmt.Errorf("daemon guarded execution: %w", err)
			}
			return marshalGuardedExecutionPayload(resp, nil)
		}

		// The daemon's /run and axis task run observe live before each command.
		// Without a daemon the cached snapshot expires after CoreMaxAge, and
		// admission would then refuse every command, on this machine too.
		if !hasCurrentNode(rt, nodeName) {
			if live, liveErr := loadAgentLiveRuntime(ctx); liveErr == nil && live != nil {
				rt = live
			}
		}

		resp, runErr := runGuardedAgentShell(ctx, rt, req)
		return marshalGuardedExecutionPayload(resp, runErr)
	}
}

// hasCurrentNode reports whether the snapshot holds a capacity observation of
// name that guarded execution can still use.
func hasCurrentNode(rt *runtimectx.Context, name string) bool {
	if rt.Snapshot == nil {
		return false
	}
	for _, n := range rt.Snapshot.Nodes {
		if strings.EqualFold(n.Name, name) {
			return n.Status == models.StatusComplete && n.CoreIssue(time.Now()) == ""
		}
	}
	return false
}

func tryGuardedAgentShellViaDaemon(ctx context.Context, rt *runtimectx.Context, req execution.GuardedExecutionRequest) (execution.GuardedExecutionResult, bool, error) {
	addr := agentDaemonExecutionAddr()
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if _, err := fetchAgentDaemonMeta(probeCtx, addr); err != nil {
		return execution.GuardedExecutionResult{}, false, nil
	}

	resp, err := runDaemonGuardedAgentShell(ctx, addr, req, execution.LocalExecutionOrigin(rt))
	return resp, true, err
}

func marshalGuardedExecutionPayload(resp execution.GuardedExecutionResult, runErr error) (string, error) {
	if runErr != nil && resp.Error == "" {
		resp.Error = runErr.Error()
	}
	if resp.Error != "" {
		resp.OK = false
	}
	payload, err := json.Marshal(resp)
	if err != nil {
		return "", fmt.Errorf("marshal guarded execution result: %w", err)
	}
	return string(payload), nil
}

func scheduleAgentDaemonRefresh(trigger string) {
	scheduleBestEffortDaemonRefresh("agent", trigger, signalAgentDaemonRefresh)
}

func guardedAgentTaskRunner() agent.TaskRunner {
	return func(ctx context.Context, prepared execution.PreparedExecution) (string, error) {
		prepared.Request.OnStateChange = func(_ context.Context, trigger string, _ execution.GuardedExecutionResult) {
			scheduleAgentDaemonRefresh(trigger)
		}
		resp, runErr := execution.RunPreparedExecution(ctx, prepared)
		return marshalGuardedExecutionPayload(resp, runErr)
	}
}

// Model resolution, catalog choices, and startup backend helpers extracted to agent_startup_model.go.

var tokenRegex = regexp.MustCompile(`(?i)(bearer|token|key|auth|password|secret|credential)[=:\s]+[A-Za-z0-9\-_./\+=]+`)
var urlSecretRegex = regexp.MustCompile(`(?i)(token|key|password|pass|secret|auth)=[^&\s]+`)

func printAgentFacts(w, errW io.Writer, rt *runtimectx.Context) {
	if rt == nil || rt.Snapshot == nil {
		fmt.Fprintln(errW, ui.Yellow("No cluster snapshot available"))
		return
	}
	n, ok := models.FindLocalNode(rt.Snapshot.Nodes)
	if !ok {
		fmt.Fprintln(errW, ui.Yellow("Local node not found in snapshot"))
		return
	}
	fmt.Fprintf(w, "Node: %s (%s/%s)\n", n.Name, n.OS, n.Arch)
	if n.Resources != nil {
		fmt.Fprintf(w, "CPU: %d cores\n", n.Resources.CPUCores)
		fmt.Fprintf(w, "RAM: %d MB total, %d MB free\n", n.Resources.RAMTotalMB, n.Resources.RAMFreeMB)
	}
	if len(n.ResidentModels) == 0 {
		fmt.Fprintln(w, "Residents: none")
		return
	}
	fmt.Fprintln(w, "Residents:")
	for _, rm := range n.ResidentModels {
		fmt.Fprintf(w, "  %s  runtime=%s  port=%d\n", rm.Name, rm.Runtime, rm.Port)
	}
}

func printAgentCluster(w, errW io.Writer, rt *runtimectx.Context) {
	if rt == nil || rt.Snapshot == nil || len(rt.Snapshot.Nodes) == 0 {
		fmt.Fprintln(errW, ui.Yellow("No nodes found in session snapshot."))
		return
	}
	var listItems []NodeListItem
	for _, n := range rt.Snapshot.Nodes {
		var ramTotal, ramFree int
		var pressure string
		var gpus []string
		if n.Resources != nil {
			ramTotal = int(n.Resources.RAMTotalMB)
			ramFree = int(n.Resources.RAMFreeMB)
			pressure = string(n.Resources.Pressure)
			for _, g := range n.Resources.GPUs {
				gpus = append(gpus, g.Model)
			}
		}
		listItems = append(listItems, NodeListItem{
			Name:     n.Name,
			Status:   string(n.Status),
			OS:       n.OS,
			Arch:     n.Arch,
			RAMTotal: ramTotal,
			RAMFree:  ramFree,
			Pressure: pressure,
			GPUs:     gpus,
			IsLocal:  models.IsLocalNode(n),
			Reserved: n.RAMReservedMB,
		})
	}
	if rt.Snapshot.Timestamp.IsZero() {
		fmt.Fprintln(w, "Snapshot Source: session-snapshot (age unknown)")
	} else {
		fmt.Fprintf(w, "Snapshot Source: session-snapshot (age %s)\n", time.Since(rt.Snapshot.Timestamp).Round(time.Minute))
	}

	fmt.Fprint(w, RenderNodeTable(listItems))
}

func agentStatusStrip(target ModelChoice) string {
	model := strings.TrimSpace(target.Model)
	if model == "" {
		model = "(none)"
	}
	ep := strings.TrimSpace(target.Endpoint)
	ep = strings.TrimPrefix(ep, "http://")
	ep = strings.TrimPrefix(ep, "https://")
	if i := strings.Index(ep, "/"); i >= 0 {
		ep = ep[:i]
	}
	if ep == "" {
		ep = "(default)"
	}
	status := "probed"
	if target.Disabled {
		status = "stale"
	}
	return fmt.Sprintf("[model: %s] [endpoint: %s] [status: %s]", model, ep, status)
}

func redactSecrets(s string) string {
	s = tokenRegex.ReplaceAllString(s, "$1=[REDACTED]")
	s = urlSecretRegex.ReplaceAllString(s, "$1=[REDACTED]")
	return s
}

func sanitizeDiagnosticsText(s string) string {
	s = ui.StripANSIAndControls(s)
	return redactSecrets(s)
}

func printAgentSessionDetails(w io.Writer, target ModelChoice, autoApprove bool, autonomy string, mcpCount int, maxTurns int) {
	safetyStr := agentSafetyLabel(autoApprove, autonomy)
	mcpStr := "None connected"
	if mcpCount > 0 {
		mcpStr = fmt.Sprintf("%d connected", mcpCount)
	}

	printRow := func(label, value string, isBold bool) {
		valPlain := ui.StripANSIAndControls(value)
		pad := max(38-len(valPlain), 0)
		valDisp := value
		if isBold {
			valDisp = ui.Bold(value)
		}
		fmt.Fprintf(w, "  │  %s:  %s%s │\n", label, valDisp, strings.Repeat(" ", pad))
	}

	endpoint := target.Endpoint
	if endpoint == "" {
		endpoint = "(default)"
	}
	provider := target.DisplayProvider()
	if target.Protocol != "" {
		provider = fmt.Sprintf("%s [%s]", provider, target.Protocol)
	}
	ui.WhiteColor.Fprintln(w, "  ┌────────────────────────────────────────────────────────┐")
	ui.WhiteColor.Fprintln(w, "  │                     SESSION ACTIVE                     │")
	ui.WhiteColor.Fprintln(w, "  ├────────────────────────────────────────────────────────┤")
	printRow("Active Model", target.Model, true)
	printRow("Provider    ", provider, false)
	printRow("Endpoint    ", endpoint, false)
	if target.Node != "" {
		printRow("Node        ", target.Node, false)
	}
	printRow("Safety Gate ", safetyStr, false)
	printRow("MCP Servers ", mcpStr, false)
	printRow("Max Turns   ", fmt.Sprintf("%d", maxTurns), false)
	ui.WhiteColor.Fprintln(w, "  └────────────────────────────────────────────────────────┘")
	fmt.Fprintln(w, agentStatusStrip(target))
	fmt.Fprintln(w)
}

func exportAgentWorklog(a *agent.Agent, customPath string) (string, error) {
	if a == nil || a.Conversation() == nil {
		return "", fmt.Errorf("no active conversation to export")
	}

	exportPath := strings.TrimSpace(customPath)
	if exportPath == "" {
		dir := persist.AxisPath("worklogs")
		if err := persist.EnsurePrivateDir(dir); err != nil {
			return "", err
		}
		exportPath = filepath.Join(dir, fmt.Sprintf("session-%s.md", time.Now().Format("2006-01-02T150405")))
	} else {
		if strings.HasPrefix(exportPath, "~/") {
			home, _ := os.UserHomeDir()
			exportPath = filepath.Join(home, exportPath[2:])
		}
		dir := filepath.Dir(exportPath)
		if err := os.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
	}

	var sb strings.Builder
	sb.WriteString("# AXIS Agent Session Worklog\n\n")
	sb.WriteString(fmt.Sprintf("- **Generated**: %s\n", time.Now().Format(time.RFC3339)))
	sb.WriteString(fmt.Sprintf("- **Model**: %s\n", a.Model()))
	sb.WriteString(fmt.Sprintf("- **Autonomy Mode**: %s\n", a.Autonomy()))
	sb.WriteString(fmt.Sprintf("- **Tokens**: %d / %d\n\n", a.ContextTokens(), a.MaxTokens()))
	sb.WriteString("---\n\n")

	msgs := a.Conversation().Messages()
	for i, m := range msgs {
		switch m.Role {
		case chat.RoleSystem:
			if i == 0 {
				sb.WriteString("### System Prompt\n\n```text\n")
				sb.WriteString(m.Content)
				sb.WriteString("\n```\n\n")
			} else {
				sb.WriteString(fmt.Sprintf("### System Context\n\n%s\n\n", m.Content))
			}
		case chat.RoleUser:
			sb.WriteString(fmt.Sprintf("## Operator\n\n%s\n\n", m.Content))
		case chat.RoleAssistant:
			sb.WriteString("## AXIS Agent\n\n")
			if m.Content != "" {
				sb.WriteString(m.Content)
				sb.WriteString("\n\n")
			}
			if len(m.ToolCalls) > 0 {
				sb.WriteString("**Tool Invocations:**\n")
				for _, tc := range m.ToolCalls {
					sb.WriteString(fmt.Sprintf("- `%s(%s)`\n", tc.Function.Name, string(tc.Function.Arguments)))
				}
				sb.WriteString("\n")
			}
		case chat.RoleTool:
			sb.WriteString(fmt.Sprintf("### Tool Result (`%s`)\n\n```\n%s\n```\n\n", m.ToolCallID, m.Content))
		}
	}

	if err := persist.WriteFileAtomic(exportPath, []byte(sb.String()), 0600); err != nil {
		return "", err
	}
	return exportPath, nil
}

// A stalled stdin producer must not prevent the print-mode process from
// exiting on SIGINT or SIGTERM. The one-shot command owns its input.
func readEvidencePrompt(ctx context.Context, in io.Reader) (string, error) {
	type result struct {
		prompt string
		err    error
	}
	done := make(chan result, 1)
	go func() {
		p, err := agent.EvidencePrompt(in)
		done <- result{p, err}
	}()
	select {
	case <-ctx.Done():
		if closer, ok := in.(io.Closer); ok {
			_ = closer.Close()
		}
		return "", ctx.Err()
	case r := <-done:
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return r.prompt, r.err
	}
}

// An evidence reader owns stdin through EOF, including when it is a TTY.
func startupSelectionInput(consumed bool) *os.File {
	if consumed {
		return nil
	}
	return os.Stdin
}
