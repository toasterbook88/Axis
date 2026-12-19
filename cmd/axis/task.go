package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/git"
	"github.com/toasterbook88/axis/internal/knowledge"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/scripts"
	"github.com/toasterbook88/axis/internal/skills"
	"github.com/toasterbook88/axis/internal/state"
	"github.com/toasterbook88/axis/internal/turboexec"
	"github.com/toasterbook88/axis/internal/ui"
)

var loadPlacementState = state.Load
var fetchTaskSnapshot = daemon.FetchSnapshot
var loadTaskLiveSnapshot = discoverLiveSnapshot
var loadTaskRunRuntime = runtimectx.Load
var prepareTaskGuarded = execution.PrepareGuardedExecution
var runPreparedTaskGuarded = execution.RunPreparedExecution
var taskRunStdinIsTerminal = ui.StdinIsTerminal
var taskRunStdoutIsTerminal = ui.StdoutIsTerminal
var taskRunLivenessProbe = execution.ProbeLocalInferenceEndpoint

// rankingHeadlineLabel returns the ranking-metric name for the placement
// headline, falling back to "ranking unavailable" when the structured ranking
// is absent. FitScore is intentionally not the headline (placement-selection-
// contract): it is a diagnostic suitability score, not the sort key.
func rankingHeadlineLabel(d models.PlacementDecision) string {
	if d.Ranking != nil {
		return d.Ranking.Metric.Name
	}
	return "ranking unavailable"
}

func rankingHeadlineValue(d models.PlacementDecision) string {
	if d.Ranking == nil {
		return ""
	}
	return placement.FormatRankingMetricValue(d.Ranking.Metric)
}

// printExecutionRanking renders the structured ranking for task run / dry-run.
// FitScore is reported separately as a diagnostic, never as the ranking key.
func printExecutionRanking(w io.Writer, ranking *models.PlacementRanking) {
	if ranking == nil {
		fmt.Fprintln(w, "  Ranking: unavailable")
		return
	}
	fmt.Fprintf(w, "  Ranking: objective=%s (%s), %s=%s, provenance=%s, decisive=%s",
		ranking.Objective,
		ranking.Source,
		ranking.Metric.Name,
		placement.FormatRankingMetricValue(ranking.Metric),
		ranking.Metric.Provenance,
		ranking.DecisiveBy)
	if ranking.DegradedTo != "" {
		fmt.Fprintf(w, ", degraded_to=%s (%s)", ranking.DegradedTo, ranking.Degradation)
	}
	fmt.Fprintln(w)
	if tie := ranking.TieBreak; tie != nil {
		fmt.Fprintf(w, "  Tie-break: %s (%s vs %s)\n", tie.Criterion, tie.WinnerValue, tie.RunnerValue)
	}
}

var taskRunStderrIsTerminal = ui.StderrIsTerminal
var signalTaskRunDaemonRefresh = func(ctx context.Context, trigger string) error {
	return refreshDaemonCacheWithTrigger(ctx, api.DefaultAddr(), trigger)
}
var getGitRepoState = git.GetRepoState

func taskCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "task",
		Short: "Task placement, context emission, and execution",
	}
	cmd.AddCommand(taskPlaceCmd())
	cmd.AddCommand(taskContextCmd())
	cmd.AddCommand(taskRunCmd())
	cmd.AddCommand(taskHistoryCmd())
	cmd.AddCommand(taskLogsCmd())
	cmd.AddCommand(taskDelegateCmd())
	cmd.AddCommand(taskStatusCmd())
	cmd.AddCommand(taskApproveCmd())
	cmd.AddCommand(taskRejectCmd())
	return cmd
}

type taskPlaceOutput struct {
	Source   string                   `json:"source" yaml:"source"`
	Age      string                   `json:"age,omitempty" yaml:"age,omitempty"`
	Decision models.PlacementDecision `json:"decision" yaml:"decision"`
}

func taskPlaceCmd() *cobra.Command {
	var format string
	var cached bool
	var cachedOnly bool
	var live bool
	var cacheAddr string
	var requireLabels []string
	var objective string
	var osName string
	var archName string

	cmd := &cobra.Command{
		Use:   "place [description]",
		Short: "Select the best node to run a task (advisory only)",
		Args:  cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOutputFormat(&format, "text", "json")(cmd, args); err != nil {
				return err
			}
			return rejectLiveAndCachedOnly(live, cachedOnly)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			desc := args[0]
			labelReq, err := parseRequireLabels(requireLabels)
			if err != nil {
				return err
			}
			obj, err := placement.ParseObjective(objective)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
			defer cancel()
			// --cached matches the default cache-first read and does not override --live.
			_ = cached

			read, err := loadCommandSnapshot(
				ctx,
				live,
				cachedOnly,
				func(ctx context.Context) (*models.ClusterSnapshot, string, error) {
					return fetchTaskSnapshot(ctx, cacheAddr)
				},
				loadTaskLiveSnapshot,
			)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: %v\n", err)
				return err
			}
			explanation, source, age, err := explainPlacementFromSnapshot(
				ctx, desc, labelReq, obj, osName, archName, read.snap, read.source, read.age,
			)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: %v\n", err)
				return err
			}
			decision := explanation.Decision
			// Surface deterministic per-node exclusion reasons in
			// decision.Reasoning so JSON consumers see them too (the text
			// path prints explanation.Excluded separately below).
			if !decision.OK {
				for _, excluded := range explanation.Excluded {
					decision.Reasoning = append(decision.Reasoning,
						excluded.Node+": "+strings.Join(excluded.Reasons, "; "))
				}
			}

			if format == "json" {
				warnCount := 0
				if read.snap != nil {
					warnCount = len(read.snap.Warnings)
				}
				status, ok := envelopeDisposition(source, warnCount)
				if !decision.OK {
					ok = false
				}
				if writeErr := writeMachineOutput(
					cmd.OutOrStdout(),
					"task place",
					status,
					ok,
					taskPlaceOutput{
						Source:   source,
						Age:      age,
						Decision: decision,
					},
					machineWarningsFromSnapshot(read.snap),
				); writeErr != nil {
					return writeErr
				}
				if !decision.OK {
					return ExitCodeError{Code: ExitErrNoNodesFit, Message: "no suitable node found"}
				}
				return nil
			}

			// Human-readable output
			var rendered strings.Builder
			w := &rendered
			fmt.Fprintf(w, "%s %s\n", ui.Dim("Source:"), formatReadOrigin(source, age))
			if !decision.OK {
				fmt.Fprintf(w, "%s %s\n", ui.Red("✗"), "No suitable node found.")
				for _, r := range decision.Reasoning {
					fmt.Fprintf(w, "  %s %s\n", ui.Dim("-"), r)
				}
				// Deterministic per-node exclusion reasons (incl. required
				// label failures) so operators can see why each node is out.
				for _, excluded := range explanation.Excluded {
					fmt.Fprintf(w, "%s %s\n", ui.Dim("·"), ui.Bold(excluded.Node))
					for _, reason := range excluded.Reasons {
						fmt.Fprintf(w, "    %s %s\n", ui.Dim("-"), reason)
					}
				}
				if _, writeErr := fmt.Fprint(cmd.OutOrStdout(), rendered.String()); writeErr != nil {
					return writeErr
				}
				return ExitCodeError{Code: ExitErrNoNodesFit, Message: "no suitable node found"}
			}

			locality := ui.Dim("remote")
			if decision.IsLocal {
				locality = ui.Green("local")
			}
			fmt.Fprintf(w, "%s %s (%s, %s %s)\n",
				ui.Green("✓"),
				ui.Bold(decision.Node),
				locality,
				ui.Dim(rankingHeadlineLabel(decision)),
				ui.Cyan(rankingHeadlineValue(decision)))
			if decision.Tool != "" {
				fmt.Fprintf(w, "  %s %s\n", ui.Dim("Tool:"), decision.Tool)
			}
			fmt.Fprintf(w, "  %s\n", ui.Dim("Reason:"))
			for _, r := range decision.Reasoning {
				fmt.Fprintf(w, "    %s %s\n", ui.Dim("-"), r)
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), rendered.String())
			return err
		},
	}

	cmd.Flags().StringVar(&format, "format", "text", "Output format: text or json")
	cmd.Flags().BoolVar(&cached, "cached", false, "Read the daemon publication when it is inside the 5-minute stale threshold (this is the default)")
	cmd.Flags().BoolVar(&cachedOnly, "cached-only", false, "Require a fresh daemon publication; fail instead of falling back to a live sweep")
	cmd.Flags().BoolVar(&live, "live", false, "Perform a live cluster discovery sweep instead of reading the daemon publication")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS API daemon cache (Unix socket or TCP host:port)")
	cmd.Flags().StringArrayVar(&requireLabels, "require-label", nil, "required node label k=v (repeatable; ALL must match — conjunction)")
	cmd.Flags().StringVar(&objective, "objective", "", "Placement ranking objective: capacity (default), spread, headroom, or fastest")
	cmd.Flags().StringVar(&osName, "os", "", "Required operating system, such as linux or darwin. Empty does not filter")
	cmd.Flags().StringVar(&archName, "arch", "", "Required architecture. amd64 matches x86_64, and arm64 matches aarch64. Empty does not filter")
	return cmd
}

// parseRequireLabels converts k=v flag values into the conjunction map.
// Errors on malformed pairs, pairs outside the node-label charset, and
// duplicate keys with conflicting values.
func parseRequireLabels(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, p := range pairs {
		k, v, ok := strings.Cut(p, "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("invalid --require-label %q: expected k=v", p)
		}
		// Same charset as node config labels. A pair the config would
		// reject must be a CLI error, not a filter that matches nobody.
		probe := config.NodeConfig{Name: "require-label", Labels: map[string]string{k: v}}
		if err := probe.ValidateLabels(); err != nil {
			return nil, fmt.Errorf("invalid --require-label %q: %w", p, err)
		}
		if prev, dup := out[k]; dup && prev != v {
			return nil, fmt.Errorf("conflicting --require-label values for key %q", k)
		}
		out[k] = v
	}
	return out, nil
}

func appendWarningIfMissing(snap *models.ClusterSnapshot, warning models.Warning) {
	models.AppendWarningIfMissing(snap, warning)
}

type taskRunIntent struct {
	command              string
	label                string
	matchedScript        *scripts.Script
	matchedSkill         *skills.LearnedSkill
	requiresConfirmation bool
}

func resolveTaskRunIntent(input string, execFlag, scriptFlag bool, skillStore *skills.Store) (taskRunIntent, error) {
	if execFlag && scriptFlag {
		return taskRunIntent{}, fmt.Errorf("use either --exec for a raw command or --script for a known script/skill, not both")
	}

	var intent taskRunIntent
	if skillStore != nil {
		if skill, ok := skillStore.BestMatch(input); ok {
			skillCopy := skill
			intent.matchedSkill = &skillCopy
		}
	}
	if script, ok := scripts.GetBestScript(input); ok {
		scriptCopy := script
		intent.matchedScript = &scriptCopy
	}

	if execFlag {
		intent.command = input
		intent.label = "raw command"
		return intent, nil
	}

	if scriptFlag {
		if intent.matchedScript != nil {
			intent.command = intent.matchedScript.Command
			intent.label = fmt.Sprintf("fallback script %q", intent.matchedScript.Name)
			return intent, nil
		}
		if intent.matchedSkill != nil {
			intent.command = intent.matchedSkill.Command
			intent.label = fmt.Sprintf("learned skill %q", intent.matchedSkill.ID)
			return intent, nil
		}
		return taskRunIntent{}, fmt.Errorf("no known script or learned skill matches %q", input)
	}

	if intent.matchedScript != nil {
		intent.command = intent.matchedScript.Command
		intent.label = fmt.Sprintf("fallback script %q", intent.matchedScript.Name)
		intent.requiresConfirmation = true
		return intent, nil
	}
	if intent.matchedSkill != nil {
		intent.command = intent.matchedSkill.Command
		intent.label = fmt.Sprintf("learned skill %q", intent.matchedSkill.ID)
		intent.requiresConfirmation = true
		return intent, nil
	}

	return taskRunIntent{}, fmt.Errorf("refusing to execute implicitly: use --exec for a raw command or --script for a known script/skill")
}

func taskRunCmd() *cobra.Command {
	var execFlag, scriptFlag, dryRunFlag bool
	var exposePortFlag string
	var memoryRequestMB int64
	var memoryMaxMB int64
	cmd := &cobra.Command{
		Use:   "run [description-or-command]",
		Short: "Run task on best node (explicit only — advisory placement first)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			input := args[0]
			if exposePortFlag != "" {
				if _, _, err := execution.ParseExposePorts(exposePortFlag); err != nil {
					return fmt.Errorf("invalid --expose-port flag: %w", err)
				}
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
			defer cancel()

			rt, err := loadTaskRunRuntime(ctx)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: failed to load runtime context: %v\n", err)
				return ExitCodeError{Code: ExitErrConfigLoad, Message: fmt.Sprintf("failed to load runtime context: %v", err)}
			}

			skillStore := rt.Skills
			intent, err := resolveTaskRunIntent(input, execFlag, scriptFlag, skillStore)
			if err != nil {
				return err
			}

			w := cmd.OutOrStdout()
			if intent.requiresConfirmation {
				fmt.Fprintf(w, "\nSuggested %s for %q:\n%s\n", intent.label, input, intent.command)
				return fmt.Errorf("refusing to execute implicitly; re-run with --script to execute the suggestion or --exec to run a raw command")
			}

			mode := execution.ModeExec
			if scriptFlag {
				mode = execution.ModeScript
			}

			req := execution.GuardedExecutionRequest{
				Description:      input,
				Mode:             mode,
				Confirm:          execution.ConfirmWord,
				ExposePorts:      exposePortFlag,
				MemoryRequestMB:  memoryRequestMB,
				MemoryMaxMB:      memoryMaxMB,
				OwnerSurface:     execution.OwnerSurfaceTaskRun,
				Stdout:           os.Stdout,
				Stderr:           os.Stderr,
				Events:           events.GuardedExecutionSink{},
				BuildContextJSON: knowledge.ExecutionContextJSON,
				LivenessProbe:    taskRunLivenessProbe,
				OnStateChange: func(_ context.Context, trigger string, _ execution.GuardedExecutionResult) {
					scheduleTaskRunDaemonRefresh(trigger)
				},
				OnReady: func(resp execution.GuardedExecutionResult) {
					fmt.Fprintf(w, "Selected node: %s\n", resp.Node)
					printExecutionRanking(w, resp.Ranking)
					for _, reason := range resp.Reasoning {
						fmt.Fprintf(w, "  - %s\n", reason)
					}
					if intent.matchedSkill != nil && scriptFlag {
						fmt.Fprintf(w, "\n=== AXIS LEARNED SKILL: %s ===\n%s\n", intent.matchedSkill.ID, intent.matchedSkill.Description)
					} else if intent.matchedScript != nil && scriptFlag {
						fmt.Fprintf(w, "\n=== MOLE FALLBACK SCRIPT: %s ===\n%s\n", intent.matchedScript.Name, intent.matchedScript.Description)
					}
					fmt.Fprintf(w, "\n=== EXECUTING ON %s ===\n%s\n\n", resp.Node, resp.Command)
				},
			}

			prepared, err := prepareTaskGuarded(ctx, rt, req)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if prepared.Result.Blocked {
				return printBlockedResult(cmd.OutOrStdout(), prepared.Result)
			}
			if err != nil && prepared.Result.Error == "no suitable node found" {
				for _, reason := range prepared.Result.Reasoning {
					fmt.Fprintf(w, "  - %s\n", reason)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: no suitable node found\n")
				return ExitCodeError{Code: ExitErrNoNodesFit, Message: "no suitable node found"}
			}
			if err != nil {
				return err
			}

			if dryRunFlag {
				return printDryRunPlan(cmd.OutOrStdout(), prepared)
			}

			if taskRunUsesTTYPrompt() {
				proceed, err := confirmTaskRunExecution(cmd, prepared)
				if err != nil {
					return err
				}
				if !proceed {
					fmt.Fprintln(cmd.ErrOrStderr(), "aborted; nothing executed")
					return nil
				}
			}

			resp, err := runTaskRunRequest(ctx, prepared)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil && resp.Error == "no suitable node found" {
				for _, reason := range resp.Reasoning {
					fmt.Fprintf(w, "  - %s\n", reason)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: no suitable node found\n")
				return ExitCodeError{Code: ExitErrNoNodesFit, Message: "no suitable node found"}
			}
			if err != nil {
				if s := formatObservationSummary(resp); s != "" {
					fmt.Fprintln(w, s)
				}
				return err
			}
			if s := formatObservationSummary(resp); s != "" {
				fmt.Fprintln(w, s)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&execFlag, "exec", false, "run raw command (required for safety)")
	cmd.Flags().BoolVar(&scriptFlag, "script", false, "run multi-line script")
	cmd.Flags().BoolVar(&dryRunFlag, "dry-run", false, "show the execution plan without running anything")
	cmd.Flags().StringVar(&exposePortFlag, "expose-port", "", "expose port: <remote>[:<local>] (e.g. 8080:8080 or just 8080)")
	cmd.Flags().Int64Var(&memoryRequestMB, "memory-request", 0, "explicit memory request in MB")
	cmd.Flags().Int64Var(&memoryMaxMB, "memory-max", 0, "explicit memory max in MB")
	return cmd
}

func scheduleTaskRunDaemonRefresh(trigger string) {
	scheduleBestEffortDaemonRefresh("task-run", trigger, signalTaskRunDaemonRefresh)
}

func runTaskRunRequest(ctx context.Context, prepared execution.PreparedExecution) (execution.GuardedExecutionResult, error) {
	return runPreparedTaskGuarded(ctx, prepared)
}

func taskRunUsesTTYPrompt() bool {
	return taskRunStdinIsTerminal() && taskRunStdoutIsTerminal() && taskRunStderrIsTerminal()
}

func confirmTaskRunExecution(cmd *cobra.Command, prepared execution.PreparedExecution) (bool, error) {
	errW := cmd.ErrOrStderr()
	locality := "remote"
	if prepared.Result.IsLocal {
		locality = "local"
	}
	workloadClass := string(prepared.Requirements.Workload.Class)
	if workloadClass == "" {
		workloadClass = "unknown"
	}

	fmt.Fprintln(errW, "About to run guarded execution:")
	fmt.Fprintf(errW, "  Node: %s\n", prepared.Result.Node)
	fmt.Fprintf(errW, "  Workload: %s\n", workloadClass)
	fmt.Fprintf(errW, "  Fit score: %d/100 (diagnostic; not the ranking key)\n", prepared.Result.FitScore)
	printExecutionRanking(errW, prepared.Result.Ranking)
	fmt.Fprintf(errW, "  Reservation headroom: %dMB\n", prepared.ReservationMB)
	fmt.Fprintf(errW, "  Locality: %s\n", locality)
	fmt.Fprintf(errW, "  Command: %s\n", prepared.Command)
	fmt.Fprint(errW, "Proceed? [y/N]: ")

	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

func printDryRunPlan(w io.Writer, prepared execution.PreparedExecution) error {
	fmt.Fprintln(w, ui.Bold("=== DRY RUN - Execution Plan ==="))
	fmt.Fprintln(w)
	fmt.Fprintf(w, "  Node: %s\n", prepared.Result.Node)
	fmt.Fprintf(w, "  Mode: %s\n", prepared.Result.Mode)
	fmt.Fprintf(w, "  Intent: %s\n", prepared.Result.Intent)
	fmt.Fprintf(w, "  Command: %s\n", prepared.Command)
	printExecutionRanking(w, prepared.Result.Ranking)
	fmt.Fprintf(w, "  Diagnostic suitability: %d/100 (not the ranking key)\n", prepared.Result.FitScore)
	fmt.Fprintf(w, "  Locality: %s\n", localityLabel(prepared.Result.IsLocal))
	fmt.Fprintf(w, "  Reservation: %dMB\n", prepared.ReservationMB)
	if prepared.Result.Tool != "" {
		fmt.Fprintf(w, "  Tool: %s\n", prepared.Result.Tool)
	}
	if prepared.Requirements.Workload.Class != "" {
		fmt.Fprintf(w, "  Workload: %s\n", prepared.Requirements.Workload.Class)
	}
	if len(prepared.Result.Reasoning) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "  %s\n", ui.Dim("Reasoning:"))
		for _, r := range prepared.Result.Reasoning {
			fmt.Fprintf(w, "    %s %s\n", ui.Dim("-"), r)
		}
	}
	if len(prepared.ExtraEnv) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintf(w, "  %s\n", ui.Dim("Extra environment:"))
		for _, env := range prepared.ExtraEnv {
			fmt.Fprintf(w, "    %s\n", env)
		}
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, ui.Dim("Nothing was executed. Remove --dry-run to run."))
	return nil
}

func localityLabel(isLocal bool) string {
	if isLocal {
		return "local"
	}
	return "remote"
}

func printBlockedResult(w io.Writer, resp execution.GuardedExecutionResult) error {
	var out strings.Builder
	fmt.Fprintln(&out, "\n=== SAFETY BLOCKED ===")
	fmt.Fprintf(&out, "Reason: %s\n", resp.BlockReason)
	fmt.Fprintf(&out, "Safety score: %d/100\n", resp.DumbScore)
	fmt.Fprintln(&out, "Nothing was executed. Fix your request.")
	_, err := fmt.Fprint(w, out.String())
	return err
}

func formatObservationSummary(resp execution.GuardedExecutionResult) string {
	if resp.WallTimeMS <= 0 {
		return ""
	}
	parts := []string{fmt.Sprintf("wall %dms", resp.WallTimeMS)}
	if resp.ObservedRSSMB > 0 {
		parts = append(parts, fmt.Sprintf("observed RSS %dMB", resp.ObservedRSSMB))
	}
	if resp.ObservedVRAMMB > 0 {
		parts = append(parts, fmt.Sprintf("observed VRAM %dMB", resp.ObservedVRAMMB))
	}
	if !resp.OK {
		parts = append(parts, "unsuccessful")
	}
	return fmt.Sprintf("Recorded observation: %s", strings.Join(parts, ", "))
}

// === NEW: axis task context <description> — zero-risk token saver ===
func taskContextCmd() *cobra.Command {
	var cached bool
	var cachedOnly bool
	var cacheAddr string
	var format string

	cmd := &cobra.Command{
		Use:     "context [description]",
		Short:   "Emit 200-token context block for Gemini/Codex/Copilot/OpenCode",
		Args:    cobra.ExactArgs(1),
		PreRunE: validateOutputFormat(&format, "text", "json"),
		RunE: func(cmd *cobra.Command, args []string) error {
			desc := args[0]
			ctx, cancel := context.WithTimeout(cmd.Context(), 60*time.Second)
			defer cancel()
			cacheRequested := cached || cachedOnly

			snap, source, err := collectStatusSnapshot(
				ctx,
				cacheRequested,
				cachedOnly,
				func(ctx context.Context) (*models.ClusterSnapshot, string, error) {
					return fetchTaskSnapshot(ctx, cacheAddr)
				},
				loadTaskLiveSnapshot,
			)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "error: failed to load snapshot: %v\n", err)
				return ExitCodeError{Code: ExitErrConfigLoad, Message: fmt.Sprintf("failed to load snapshot: %v", err)}
			}

			reqs := placement.InferRequirements(desc)

			st, _ := state.Load()
			if st != nil {
				state.Maintain(st)
			}
			skillStore, _ := skills.Load()

			if format == "json" {
				out := buildContextJSON(snap, reqs, desc, source, st, skillStore)
				status, ok := taskContextEnvelopeDisposition(source)
				return writeMachineOutput(
					cmd.OutOrStdout(),
					"task context",
					status,
					ok,
					out,
					nil,
				)
			}
			return printContextBlock(cmd.OutOrStdout(), snap, reqs, desc, source, st, skillStore)
		},
	}
	cmd.Flags().BoolVar(&cached, "cached", false, "Use the local daemon snapshot cache when available")
	cmd.Flags().BoolVar(&cachedOnly, "cached-only", false, "Require daemon cache; fail instead of falling back to live discovery")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS API daemon cache (Unix socket or TCP host:port)")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text or json")
	return cmd
}

func printContextBlock(w io.Writer, snap *models.ClusterSnapshot, reqs models.TaskRequirements, task, source string, st *state.ClusterState, skillStore *skills.Store) error {
	_, err := fmt.Fprintln(w, buildContextBlock(snap, reqs, task, source, st, skillStore))
	return err
}

// ContextOutput is the structured JSON form of the context block — suitable
// for programmatic injection into LLM system prompts.
type ContextOutput struct {
	Node             string         `json:"node"`
	FitScore         int            `json:"fit_score"`
	RAMFreeMB        int64          `json:"ram_free_mb"`
	RAMReservableMB  int64          `json:"ram_reservable_mb,omitempty"`
	RAMAllocatableMB int64          `json:"ram_allocatable_mb,omitempty"`
	Pressure         string         `json:"pressure"`
	Tools            []string       `json:"tools"`
	RecentDecisions  []string       `json:"recent_decisions,omitempty"`
	Skills           []string       `json:"skills,omitempty"`
	Source           string         `json:"source"`
	Age              string         `json:"age,omitempty"`
	Task             string         `json:"task"`
	GeneratedAt      time.Time      `json:"generated_at"`
	Git              *git.RepoState `json:"git,omitempty"`
}

func buildContextJSON(snap *models.ClusterSnapshot, reqs models.TaskRequirements, task, source string, st *state.ClusterState, skillStore *skills.Store) ContextOutput {
	out := ContextOutput{
		Source:      sourceOrLive(source),
		Task:        task,
		GeneratedAt: time.Now().UTC(),
	}
	if age, ok := publicationAge(snap); ok {
		out.Age = age.Round(time.Second).String()
	}
	if snap == nil || len(snap.Nodes) == 0 {
		return out
	}
	best, ok := selectContextNode(snap.Nodes, reqs)
	if !ok {
		return out
	}
	out.Node = best.Name
	if best.Resources != nil {
		out.RAMFreeMB = best.Resources.RAMFreeMB
		out.RAMReservableMB = best.ReservableRAM()
		out.RAMAllocatableMB = best.RAMAllocatableMB
		out.Pressure = best.Resources.Pressure
	}
	out.Tools = toolsList(best)
	var clusterState *state.ClusterState
	if st != nil {
		clusterState = st
	}
	out.FitScore = placement.ComputeFitScore(best, models.IsLocalNode(best), clusterState)

	if st != nil {
		last := st.Decisions
		if len(last) > 5 {
			last = last[len(last)-5:]
		}
		out.RecentDecisions = last
	}
	if skillStore != nil {
		for _, s := range skillStore.Skills {
			out.Skills = append(out.Skills, s.Description)
		}
	}
	gitState, _ := getGitRepoState(".")
	if gitState.IsRepo {
		out.Git = &gitState
	}
	return out
}

func buildContextBlock(snap *models.ClusterSnapshot, reqs models.TaskRequirements, task, source string, st *state.ClusterState, skillStore *skills.Store) string {
	if snap == nil || len(snap.Nodes) == 0 {
		return "No nodes found in cluster."
	}

	best, ok := selectContextNode(snap.Nodes, reqs)
	if !ok {
		return describeIneligibleNodes(snap.Nodes, time.Now())
	}

	gpuSummary := ""
	ramSummary := "unknown"
	pressure := "unknown"
	extraLines := ""
	if best.Resources != nil {
		reservable := best.ReservableRAM()
		if best.RAMReservedMB > 0 || best.RAMAllocatableMB > 0 {
			ramSummary = fmt.Sprintf("%dMB allocatable (%dMB reserved of %dMB reservable)", best.RAMAllocatableMB, best.RAMReservedMB, reservable)
		} else {
			ramSummary = fmt.Sprintf("%dMB free", best.Resources.RAMFreeMB)
		}
		pressure = best.Resources.Pressure
		if len(best.Resources.GPUs) > 0 {
			parts := make([]string, 0, len(best.Resources.GPUs))
			for _, g := range best.Resources.GPUs {
				p := g.Model
				if g.VRAMMB > 0 {
					p += fmt.Sprintf(" %dMB", g.VRAMMB)
				}
				if len(g.Capabilities) > 0 {
					p += fmt.Sprintf(" [%s]", strings.Join(g.Capabilities, ","))
				}
				parts = append(parts, p)
			}
			gpuSummary = strings.Join(parts, "; ")
		}
	}
	// Resident models are the strongest warm-start signal for inference
	// tasks: a node already serving the model skips the weight load.
	if len(best.ResidentModels) > 0 {
		parts := make([]string, 0, len(best.ResidentModels))
		for _, rm := range best.ResidentModels {
			p := fmt.Sprintf("%s on %s:%d", rm.Name, rm.Runtime, rm.Port)
			if rm.SizeVRAMMB > 0 {
				p += fmt.Sprintf(" (%dMB VRAM)", rm.SizeVRAMMB)
			}
			parts = append(parts, p)
		}
		extraLines += "\n- Resident models here: " + strings.Join(parts, "; ")
	}
	// Disk weights tell the LLM what can be started locally without a
	// download; distinct from resident (loaded) models.
	if runnable := models.RunnableDiskWeights(best.DiskWeights); len(runnable) > 0 {
		weights := make([]string, 0, 3)
		for i, dw := range runnable {
			if i >= 3 {
				weights = append(weights, fmt.Sprintf("+%d more", len(runnable)-3))
				break
			}
			w := fmt.Sprintf("%s (%s)", dw.Name, dw.Format)
			weights = append(weights, w)
		}
		extraLines += "\n- Weights on disk here: " + strings.Join(weights, ", ")
	}
	if best.TurboQuant != nil && best.TurboQuant.Supported && len(best.TurboQuant.Backends) > 0 {
		status := "detected"
		if best.TurboQuant.Verified {
			status = "verified"
		}
		line := fmt.Sprintf("TurboQuant %s: %s", status, strings.Join(best.TurboQuant.Backends, ", "))
		if len(best.TurboQuant.Capabilities) > 0 {
			line += fmt.Sprintf(" (%s)", strings.Join(best.TurboQuant.Capabilities, ", "))
		}
		extraLines += "\n- " + line
	}
	if matrix := turboQuantCapabilityMatrix(snap.Nodes); matrix != "" {
		extraLines += "\n- TurboQuant matrix: " + matrix
	}

	// Recent placement decisions give the LLM cluster history context.
	if st != nil && len(st.Decisions) > 0 {
		last := st.Decisions
		if len(last) > 5 {
			last = last[len(last)-5:]
		}
		extraLines += "\n- Recent placements: " + strings.Join(last, " | ")
	}

	// Learned skills tell the LLM what tasks have been validated on this cluster.
	if skillStore != nil && len(skillStore.Skills) > 0 {
		names := make([]string, 0, len(skillStore.Skills))
		for _, s := range skillStore.Skills {
			names = append(names, s.Description)
		}
		if len(names) > 5 {
			names = names[:5]
		}
		extraLines += "\n- Known skills: " + strings.Join(names, ", ")
	}

	gitState, _ := getGitRepoState(".")
	if gitState.IsRepo {
		commitShort := gitState.Commit
		if len(commitShort) > 8 {
			commitShort = commitShort[:8]
		}
		gitDetails := fmt.Sprintf("branch %s (commit %s)", gitState.Branch, commitShort)
		if gitState.Subject != "" {
			gitDetails += fmt.Sprintf(" - %s", gitState.Subject)
		}
		if gitState.IsDirty {
			gitDetails += fmt.Sprintf(" [dirty: %d files]", gitState.DirtyCount)
		} else {
			gitDetails += " [clean]"
		}
		if gitState.AheadCount > 0 || gitState.BehindCount > 0 {
			gitDetails += fmt.Sprintf(" [ahead %d, behind %d]", gitState.AheadCount, gitState.BehindCount)
		}
		extraLines += "\n- Git: " + gitDetails
	}

	return fmt.Sprintf(`AXIS CLUSTER CONTEXT (paste as system prompt):

- Source: %s
- Best node: %s (%s, %s pressure)%s
- Context hint: %s
- Tools: %v
- Summary: %s
- Task: %s
- Read-only tools: `+"`axis mcp serve`"+` (MCP), `+"`axis status --cached`"+`, `+"`axis task place <desc>`"+`, `+"`axis model list`"+`%s

Be precise. Use real node names and tools above. Placement is advisory:
execute via `+"`axis task run --script/--exec`"+` (guarded, reserved, confirmed)
or model lifecycle via `+"`axis model start <model>`"+` (picks the node that already has the runtime).`,
		sourceOrLive(source), best.Name, ramSummary, pressure,
		gpuLine(gpuSummary), contextHint(reqs), toolsList(best),
		clusterSummaryLine(snap), task, extraLines)
}

// gpuLine renders the optional GPU segment of the best-node line. Empty
// when the node reports no GPUs, so the line stays truthful.
func gpuLine(gpuSummary string) string {
	if gpuSummary == "" {
		return ""
	}
	return "; GPU: " + gpuSummary
}

func clusterSummaryLine(snap *models.ClusterSnapshot) string {
	if snap == nil {
		return "unknown"
	}
	totalReservable := snap.Summary.TotalReservableMB
	if totalReservable <= 0 {
		for _, node := range models.DecisionView(snap.Nodes, time.Now()) {
			totalReservable += node.ReservableRAM()
		}
	}
	if snap.Summary.TotalAllocatableMB > 0 || snap.Summary.TotalReservedMB > 0 || totalReservable > 0 {
		return fmt.Sprintf("%d nodes, %dMB allocatable across cluster (%dMB reserved of %dMB reservable)",
			len(snap.Nodes), snap.Summary.TotalAllocatableMB, snap.Summary.TotalReservedMB, totalReservable)
	}
	return fmt.Sprintf("%d nodes, %dMB total free RAM", len(snap.Nodes), snap.Summary.TotalFreeRAMMB)
}

func sourceOrLive(source string) string {
	if strings.TrimSpace(source) == "" {
		return "live"
	}
	return source
}

func contextHint(reqs models.TaskRequirements) string {
	if reqs.ContextWindowTokens > 0 {
		return fmt.Sprintf("long-context (~%d tokens)", reqs.ContextWindowTokens)
	}
	return "standard"
}

func selectContextNode(nodes []models.NodeFacts, reqs models.TaskRequirements) (models.NodeFacts, bool) {
	if len(nodes) == 0 {
		return models.NodeFacts{}, false
	}

	// Keep the context block broad: prefer a capable node even if the exact tool is absent.
	reqs.RequiredTools = nil
	ranked := placement.RankCandidates(placement.FilterCandidates(reqs, nodes, nil), reqs, nil)
	if len(ranked) > 0 {
		return ranked[0], true
	}

	for _, n := range models.DecisionView(nodes, time.Now()) {
		if n.CapacityEligible() {
			return n, true
		}
	}

	return models.NodeFacts{}, false
}

func toolsList(n models.NodeFacts) []string {
	var t []string
	seen := make(map[string]struct{}, len(n.Tools))
	for _, tool := range n.Tools {
		if _, ok := seen[tool.Name]; ok {
			continue
		}
		seen[tool.Name] = struct{}{}
		t = append(t, tool.Name)
	}
	return t
}

func turboQuantCapabilityMatrix(nodes []models.NodeFacts) string {
	entries := make([]string, 0, len(nodes))
	for _, node := range nodes {
		if node.TurboQuant == nil || !node.TurboQuant.Supported {
			continue
		}
		entry := fmt.Sprintf("%s=%s/%s", node.Name, turboQuantContextStatus(node), turboQuantExecutionMode(node))
		if len(node.TurboQuant.Backends) > 0 {
			entry += fmt.Sprintf(" (%s)", strings.Join(node.TurboQuant.Backends, ", "))
		}
		entries = append(entries, entry)
	}
	sort.Strings(entries)
	return strings.Join(entries, "; ")
}

func turboQuantContextStatus(node models.NodeFacts) string {
	if node.TurboQuant != nil && node.TurboQuant.Verified {
		return "verified"
	}
	return "detected"
}

func turboQuantExecutionMode(node models.NodeFacts) string {
	return turboexec.ExecutionMode(node)
}

func taskHistoryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Display task execution history",
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := loadPlacementState()
			if err != nil {
				return fmt.Errorf("failed to load state: %w", err)
			}
			var rendered strings.Builder
			out := &rendered
			if len(st.TaskHistory) == 0 {
				fmt.Fprintln(out, "No task execution history found.")
				_, err := fmt.Fprint(cmd.OutOrStdout(), rendered.String())
				return err
			}

			fmt.Fprintln(out, ui.Bold("AXIS Task Execution History"))
			tbl := ui.NewTable("EXEC ID", "TIMESTAMP", "NODE", "EXIT CODE", "OBS RSS", "DURATION", "COMMAND")
			for _, rec := range slices.Backward(st.TaskHistory) {
				execIDShort := rec.ExecID
				parts := strings.SplitN(rec.ExecID, "-", 2)
				if len(parts) == 2 && len(parts[0]) > 8 {
					execIDShort = parts[0][:8] + "..." + "-" + parts[1]
				}

				exitStr := ui.Green("0")
				if rec.ExitCode != 0 {
					exitStr = ui.Red(fmt.Sprintf("%d", rec.ExitCode))
				}

				ramStr := "—"
				if rec.ObservedRSSMB > 0 {
					ramStr = fmt.Sprintf("%d MB", rec.ObservedRSSMB)
				}

				durationStr := fmt.Sprintf("%dms", rec.WallTimeMS)
				if rec.WallTimeMS >= 1000 {
					durationStr = fmt.Sprintf("%.2fs", float64(rec.WallTimeMS)/1000.0)
				}

				cmdShort := rec.Description
				if len(cmdShort) > 40 {
					cmdShort = cmdShort[:37] + "..."
				}

				tbl.AddRow(
					execIDShort,
					rec.Timestamp.Local().Format("2006-01-02 15:04:05"),
					ui.Cyan(rec.Node),
					exitStr,
					ramStr,
					durationStr,
					cmdShort,
				)
			}
			tbl.Render(out)
			fmt.Fprintln(out)
			_, err = fmt.Fprint(cmd.OutOrStdout(), rendered.String())
			return err
		},
	}
	return cmd
}

func taskLogsCmd() *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs [exec-id]",
		Short: "Display standard output and error logs for a task execution",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			execID := strings.TrimSpace(args[0])
			if strings.ContainsAny(execID, "/\\") || strings.Contains(execID, "..") {
				return fmt.Errorf("invalid execution ID: %q", execID)
			}
			logDir := persist.AxisPath("logs")

			logPath := filepath.Join(logDir, fmt.Sprintf("task-%s.log", execID))
			if _, err := os.Stat(logPath); os.IsNotExist(err) {
				// Try wildcard prefix/substring matching in logs directory
				files, err := filepath.Glob(filepath.Join(logDir, fmt.Sprintf("task-*%s*.log", execID)))
				if err == nil && len(files) > 0 {
					logPath = files[0]
				} else {
					return fmt.Errorf("no logs found matching execution ID %q", execID)
				}
			}

			file, err := os.Open(logPath)
			if err != nil {
				return fmt.Errorf("failed to open log file: %w", err)
			}
			defer file.Close()

			out := cmd.OutOrStdout()
			if !follow {
				_, err = io.Copy(out, file)
				return err
			}

			// Print existing contents first
			_, err = io.Copy(out, file)
			if err != nil {
				return err
			}

			return followTaskLog(cmd.Context(), out, file, 250*time.Millisecond)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Stream new logs as they are written")
	return cmd
}

func followTaskLog(ctx context.Context, out io.Writer, file *os.File, pollInterval time.Duration) error {
	reader := bufio.NewReader(file)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if _, writeErr := fmt.Fprint(out, line); writeErr != nil {
				return writeErr
			}
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			return err
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
