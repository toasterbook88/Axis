// Package main is the CLI entry point for AXIS.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/netutil"
	"github.com/toasterbook88/axis/internal/ui"
	"gopkg.in/yaml.v3"
)

// Version is the CLI-visible AXIS version string.
const Version = buildinfo.Version

func main() {
	root := newRootCmd()
	args := normalizeHardwareArgs(os.Args[1:])
	err := executeRoot(root, args)
	_ = events.FlushEvents(1 * time.Second)
	if err != nil {
		os.Exit(writeCommandError(root, args, os.Stderr, err))
	}
}

func writeCommandError(root *cobra.Command, args []string, out io.Writer, err error) int {
	requireDiagnostic := false
	if cmd, _, findErr := root.Find(args); findErr == nil && cmd.Name() == "agent" {
		if machine, gateway := pipedFlagModes(cmd, args); gateway {
			// A machine result has already reported its exit code on stdout.
			requireDiagnostic = !machine
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			out = gatewayStreamOutput(ctx, out)
		}
	}
	if _, writeErr := fmt.Fprintf(out, "error: %v\n", err); writeErr != nil && requireDiagnostic {
		return ExitErrIO
	}
	return ExitCode(err)
}

func bindRootFlags(root *cobra.Command, noColor *bool) {
	root.PersistentFlags().BoolVar(noColor, "no-color", false, "disable colored output")
}

func newRootCmd() *cobra.Command {
	var noColor bool

	root := &cobra.Command{
		Use:           "axis",
		Short:         "AXIS — snapshot-first cluster facts and deterministic placement",
		SilenceErrors: true,
		SilenceUsage:  true,
		Long: `Look first, then act.

  axis cluster status     every node (cache-first for 5 minutes; --live to sweep)
  axis node facts         this machine
  axis agent              ask questions (advisory)
  axis model start        one model name; pick the node that already has the runtime
  axis daemon status      local cache

axis status, axis facts, axis summary, and axis doctor still work.
axis chat and axis llm were removed; use axis agent and axis ai route.`,
		Example: "  axis cluster status\n  axis node facts\n  axis agent\n  axis model start mistral",

		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			ui.Init(noColor)
			if isModelDependencies(cmd) || isEngineIntentPlan(cmd) || isModelLaunchManifest(cmd) || isModelCompare(cmd) || (cmd.Name() == "agent" && cmd.Flags().Changed("gateway")) {
				return nil
			}
			// Initialize and register Cortex client globally (optional cluster integration)
			if client, err := buildCortexClient(5 * time.Second); err == nil {
				events.SetCortexClient(client)
			}
			// Register webhooks globally if configured. Webhooks are an optional
			// advisory surface; a misconfigured URL must not block core fact-plane
			// commands, so degrade gracefully with a warning instead of aborting.
			if cfg, err := config.Load(config.DefaultConfigPath()); err == nil && cfg != nil {
				// Hydrate the SSRF allowlist before validating webhook URLs so
				// operator-approved internal targets (LAN/MCP/Thunderbolt) pass.
				for _, host := range cfg.AllowedInternalHosts {
					netutil.AllowInternalHost(host)
				}
				if err := events.SetWebhooks(cfg.Webhooks); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: %v\n", err)
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// Front door: a bare, interactive `axis` opens the agent
			// (`axis tui` still opens the dashboard). Any argument or a
			// non-TTY session keeps the scripting-safe help text. No flag
			// plumbing: the TTY check decides.
			if len(args) == 0 && isInteractiveFn() {
				return runBareAxis(cmd)
			}
			return cmd.Help()
		},
	}

	bindRootFlags(root, &noColor)

	root.AddGroup(&cobra.Group{
		ID:    "cluster",
		Title: "CLUSTER OPERATIONS",
	})
	root.AddGroup(&cobra.Group{
		ID:    "task",
		Title: "TASK MANAGEMENT",
	})
	root.AddGroup(&cobra.Group{
		ID:    "setup",
		Title: "SETUP & DAEMON",
	})
	root.AddGroup(&cobra.Group{
		ID:    "ai",
		Title: "AI ASSISTANCE & MCP",
	})
	root.AddGroup(&cobra.Group{
		ID:    "meta",
		Title: "METADATA & UTILITIES",
	})

	cmdUpdate := updateCmd()
	cmdUpdate.GroupID = "meta"
	cmdVersion := versionCmd()
	cmdVersion.GroupID = "meta"
	cmdInit := initCmd()
	cmdInit.GroupID = "setup"
	cmdMesh := meshCmd()
	cmdMesh.GroupID = "setup"
	cmdFacts := factsCmd()
	cmdFacts.GroupID = "cluster"
	cmdStatus := statusCmd()
	cmdStatus.GroupID = "cluster"
	cmdTask := taskCmd()
	cmdTask.GroupID = "task"
	cmdPlacement := placementCmd()
	cmdPlacement.GroupID = "task"
	cmdMcp := mcpCmd()
	cmdMcp.GroupID = "ai"
	cmdServe := serveCmd()
	cmdServe.GroupID = "setup"
	cmdDaemon := daemonCmd()
	cmdDaemon.GroupID = "setup"
	cmdLlm := llmCmd()
	cmdLlm.GroupID = "ai"
	cmdLlm.Hidden = true
	cmdAI := aiCmd()
	cmdAI.GroupID = "ai"
	cmdCortex := cortexCmd()
	cmdCortex.GroupID = "ai"
	cmdCortex.Hidden = true
	cmdChat := chatCmd()
	cmdChat.GroupID = "ai"
	cmdChat.Hidden = true
	cmdAgent := agentCmd()
	cmdAgent.GroupID = "ai"
	cmdTUI := tuiCmd()
	cmdTUI.GroupID = "setup"
	cmdContext := contextCmd()
	cmdContext.GroupID = "meta"
	cmdContext.Hidden = true
	cmdProfile := profileCmd()
	cmdProfile.GroupID = "task"
	cmdProfile.Hidden = true
	cmdScripts := scriptsCmd()
	cmdScripts.GroupID = "meta"
	cmdScripts.Hidden = true
	cmdSkills := skillsCmd()
	cmdSkills.GroupID = "meta"
	cmdSkills.Hidden = true
	cmdCompletion := completionCmd()
	cmdCompletion.GroupID = "meta"
	cmdDoctor := doctorCmd()
	cmdDoctor.GroupID = "cluster"
	cmdSummary := summaryCmd()
	cmdSummary.GroupID = "cluster"
	cmdReservations := reservationsCmd()
	cmdReservations.GroupID = "task"
	cmdObservations := observationsCmd()
	cmdObservations.GroupID = "task"
	cmdObservations.Hidden = true
	cmdCapability := capabilityCmd()
	cmdCapability.GroupID = "task"
	cmdModel := modelCmd()
	cmdModel.GroupID = "ai"
	cmdMcp.Hidden = true
	cmdCluster := clusterCmd()
	cmdCluster.GroupID = "cluster"
	cmdNode := nodeCmd()
	cmdNode.GroupID = "cluster"
	cmdTerminal := terminalCmd()
	cmdTerminal.GroupID = "cluster"

	cmdNetwork := networkCmd()
	cmdNetwork.GroupID = "setup"
	root.AddCommand(cmdNetwork)
	root.AddCommand(cmdUpdate)
	root.AddCommand(cmdCluster)
	root.AddCommand(cmdNode)
	root.AddCommand(cmdTerminal)

	root.AddCommand(cmdVersion)
	root.AddCommand(cmdInit)
	root.AddCommand(cmdMesh)
	root.AddCommand(cmdFacts)
	root.AddCommand(cmdStatus)
	root.AddCommand(cmdTask)
	root.AddCommand(cmdPlacement)
	root.AddCommand(cmdMcp)
	root.AddCommand(cmdServe)
	root.AddCommand(cmdDaemon)
	root.AddCommand(cmdLlm)
	root.AddCommand(cmdAI)
	root.AddCommand(cmdCortex)
	root.AddCommand(cmdChat)
	root.AddCommand(cmdAgent)
	root.AddCommand(cmdTUI)
	root.AddCommand(cmdContext)
	root.AddCommand(cmdProfile)
	root.AddCommand(cmdScripts)
	root.AddCommand(cmdSkills)
	root.AddCommand(cmdCompletion)
	root.AddCommand(cmdDoctor)
	root.AddCommand(cmdSummary)
	root.AddCommand(cmdReservations)
	root.AddCommand(cmdObservations)
	root.AddCommand(cmdCapability)
	root.AddCommand(cmdModel)

	ui.ApplyHelpTemplate(root)

	return root
}

func versionCmd() *cobra.Command {
	var localOnly bool
	var cacheAddr string

	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print AXIS version and build info",
		RunE: func(cmd *cobra.Command, args []string) error {
			var rendered strings.Builder
			out := &rendered
			ui.PrintLogo(out, Version)
			fmt.Fprintln(out)
			fmt.Fprintf(out, "axis %s\n", Version)
			if commit := buildinfo.ResolvedCommit(); commit != "" {
				fmt.Fprintf(out, "  commit:   %s\n", commit)
			}
			if built := buildinfo.ResolvedDate(); built != "" {
				fmt.Fprintf(out, "  built:    %s\n", built)
			}
			goVer := buildinfo.GoVersion
			if goVer == "" {
				goVer = runtime.Version()
			}
			fmt.Fprintf(out, "  go:       %s\n", goVer)
			fmt.Fprintf(out, "  platform: %s/%s\n", runtime.GOOS, runtime.GOARCH)

			if !localOnly {
				ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Second)
				defer cancel()
				daemonID, err := versionQueryDaemon(ctx, cacheAddr)
				if err != nil {
					fmt.Fprintf(out, "  daemon:   not responding on %s\n", cacheAddr)
				} else {
					commitNote := ""
					if daemonID.Commit != "" {
						commitNote = " (commit " + daemonID.Commit + ")"
					}
					fmt.Fprintf(out, "  daemon:   v%s%s on %s\n", daemonID.Version, commitNote, cacheAddr)
					cliCommit := buildinfo.ResolvedCommit()
					switch {
					case daemonID.Version != Version:
						fmt.Fprintf(out, "  warning:  daemon version %s differs from CLI version %s\n", daemonID.Version, Version)
					case daemonID.Commit != "" && cliCommit != "" && !buildinfo.SameCommit(daemonID.Commit, cliCommit):
						fmt.Fprintf(out, "  warning:  daemon commit %s differs from CLI commit %s (same version %s)\n", daemonID.Commit, cliCommit, Version)
					}
				}
			}

			_, err := fmt.Fprint(cmd.OutOrStdout(), rendered.String())
			return err
		},
	}
	cmd.Flags().BoolVar(&localOnly, "local", false, "skip querying the running daemon")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS API daemon cache (Unix socket or TCP host:port)")
	return cmd
}

// printOutput marshals data to JSON or YAML and writes to out.
func printOutput(out io.Writer, data any, format string) error {
	switch format {
	case "yaml":
		b, err := yaml.Marshal(data)
		if err != nil {
			return err
		}
		_, err = fmt.Fprint(out, string(b))
		return err
	default:
		b, err := json.MarshalIndent(data, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(b))
		return err
	}
}

func printWarning(out io.Writer, err error) error {
	if err == nil {
		return nil
	}
	_, writeErr := fmt.Fprintf(out, "warning: %v\n", err)
	return writeErr
}
