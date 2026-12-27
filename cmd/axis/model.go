package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/modelinventory"
	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/runtimectx"
	"github.com/toasterbook88/axis/internal/state"
	"github.com/toasterbook88/axis/internal/transport"
)

var loadModelSnapshot = func(ctx context.Context) (*models.ClusterSnapshot, error) {
	rt, err := runtimectx.Load(ctx)
	if err != nil {
		return nil, err
	}
	if rt == nil || rt.Snapshot == nil {
		return nil, fmt.Errorf("no cluster snapshot")
	}
	return rt.Snapshot, nil
}

var loadModelConfig = func() (*config.Config, error) {
	return config.Load(config.DefaultConfigPath())
}

var signalModelDaemonRefresh = func(ctx context.Context, cacheAddr, trigger string) error {
	return refreshDaemonCacheWithTrigger(ctx, cacheAddr, trigger)
}

type modelProcessRunner interface {
	Start(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, plan modellife.StartPlan) error
	Stop(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, target modellife.StopTarget) (modelStopDisposition, error)
	Probe(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, port int) error
	Await(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, instance models.ModelInstance, opts modellife.AwaitOptions) (models.ModelOperationReceipt, error)
	Query(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, instance models.ModelInstance, req modellife.QueryRequest) (modellife.QueryResult, error)
	Evict(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, targets []modellife.EvictTarget, mode modellife.EvictMode) (modellife.EvictResult, error)
	Resume(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, receipt modellife.EvictionReceipt) error
}

var defaultModelRunner modelProcessRunner = liveModelRunner{}

func modelCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "model",
		Short: "Inspect resident models, plan a placement, or manage llama-server, Ollama, and MLX",
	}
	cmd.AddCommand(modelListCmd(), modelCatalogCmd())
	cmd.AddCommand(modelInspectCmd())
	cmd.AddCommand(modelDependenciesCmd())
	cmd.AddCommand(modelPlanCmd(), modelCompareCmd())
	cmd.AddCommand(modelLaunchManifestCmd())
	addManagedGuardCommand(cmd)
	addManagedApplyCommand(cmd)
	cmd.AddCommand(modelStartCmd())
	cmd.AddCommand(modelStopCmd())
	cmd.AddCommand(modelEvictCmd())
	cmd.AddCommand(modelResumeCmd())
	cmd.AddCommand(modelAwaitCmd())
	cmd.AddCommand(modelQueryCmd())
	return cmd
}

func modelPlanCmd() *cobra.Command {
	var cacheAddr, format, writeProfile, intentPath string
	var port int
	var live bool
	cmd := &cobra.Command{
		Use:          "plan <spec|weights> | --intent <file>",
		Short:        "Dry-run evaluation of cluster nodes for model placement",
		SilenceUsage: true,
		Args: func(cmd *cobra.Command, args []string) error {
			if isEngineIntentPlan(cmd) {
				return cobra.NoArgs(cmd, args)
			}
			return cobra.ExactArgs(1)(cmd, args)
		},
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if isEngineIntentPlan(cmd) {
				return validateEngineIntentFlags(cmd, &format)
			}
			return validateOutputFormat(&format, "text", "json", "yaml")(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 45*time.Second)
			defer cancel()
			if isEngineIntentPlan(cmd) {
				return runEngineIntentPlan(ctx, cmd, intentPath, time.Now().UTC())
			}
			return runModelPlan(ctx, cmd, args[0], port, live, cacheAddr, format)
		},
	}
	cmd.Flags().IntVar(&port, "port", 8080, "Target listen port to verify availability")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", false, "Bypass daemon cache and perform live fleet discovery")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text, json, or yaml")
	cmd.Flags().StringVar(&writeProfile, "write-profile", "", "Write the selected axis.model-run/v1 profile to this path")
	cmd.Flags().StringVar(&intentPath, "intent", "", "Plan an approved model intent from the local daemon publication and private evidence")
	return cmd
}

func modelStartCmd() *cobra.Command {
	var node, weights, cacheAddr, format, fromPlan, nGPULayers, ollamaModel, ollamaKeepAlive, mlxModel string
	var port, ctxSize, batchSize, ubatchSize, threads, mainGPU, ollamaNumCtx, prefillStepSize, kvBits int
	var promptCacheBytes int64
	var live bool
	cmd := &cobra.Command{
		Use:   "start [model]",
		Short: "Place a model on the node that already has its runtime",
		Long: `Daily path: axis model start <model>

Read the snapshot, pick one complete node that already has the runtime, and print that choice. A resident model is reported and left running. An Ollama server that is already listening and lists the model is loaded on 127.0.0.1:11434.

Explicit pin: --node with --weights and --port, --ollama-model, --mlx-model, or --from-plan. mlx_lm.server's HTTP API is not for production.

For MLX, "started" means the mlx_lm.server process is running and its HTTP endpoint responds to /v1/models. Upstream mlx-lm loads weights on demand, so HTTP readiness does not guarantee that model weights are fully loaded into memory.`,
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if err := validateOutputFormat(&format, "text", "json", "yaml")(cmd, args); err != nil {
				return err
			}
			if len(args) == 1 {
				return requireDailyModelStart(cmd)
			}
			return requireModelStartIdentity(cmd)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 45*time.Second)
			defer cancel()
			if len(args) == 1 {
				return runDailyModelStart(ctx, cmd, args[0])
			}
			return runModelStart(ctx, cmd, node, weights, port, defaultModelRunner)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Cluster node name (required unless --from-plan supplies it)")
	cmd.Flags().StringVar(&weights, "weights", "", "GGUF path on a named local volume (required unless --from-plan supplies it)")
	cmd.Flags().IntVar(&port, "port", 0, "Listen port (required unless --from-plan has an explicit port)")
	cmd.Flags().StringVar(&fromPlan, "from-plan", "", "Read an axis.model-run/v1 profile JSON file")
	cmd.Flags().StringVar(&nGPULayers, "n-gpu-layers", "", "llama-server -ngl value: an integer >= 1, auto, or all")
	cmd.Flags().IntVar(&ctxSize, "ctx-size", 0, "llama-server context length (-c); omitted when unset")
	cmd.Flags().IntVar(&batchSize, "batch-size", 0, "llama-server logical batch size (-b); omitted when unset")
	cmd.Flags().IntVar(&ubatchSize, "ubatch-size", 0, "llama-server physical batch size (-ub); omitted when unset")
	cmd.Flags().IntVar(&threads, "threads", 0, "llama-server threads (-t); must be within observed CPU cores")
	cmd.Flags().IntVar(&mainGPU, "main-gpu", 0, "llama-server --main-gpu; omitted unless set; must match an observed nvidia-smi index")
	cmd.Flags().StringVar(&ollamaModel, "ollama-model", "", "Ollama model name to load on 127.0.0.1:11434; replaces --weights")
	cmd.Flags().StringVar(&ollamaKeepAlive, "ollama-keep-alive", "", "Ollama keep_alive for this load; omitted unless set")
	cmd.Flags().IntVar(&ollamaNumCtx, "ollama-num-ctx", 0, "Ollama options.num_ctx; omitted unless set")
	cmd.Flags().StringVar(&mlxModel, "mlx-model", "", "Local MLX weight directory on a named volume; replaces --weights. The MLX HTTP API is not for production. 'Started' means the server process is running and /v1/models responds; weights may still be loading.")
	cmd.Flags().IntVar(&prefillStepSize, "prefill-step-size", 0, "mlx_lm.server --prefill-step-size; omitted unless set")
	cmd.Flags().Int64Var(&promptCacheBytes, "prompt-cache-bytes", 0, "mlx_lm.server --prompt-cache-bytes; omitted unless set")
	cmd.Flags().IntVar(&kvBits, "kv-bits", 0, "mlx_lm.server --kv-bits; omitted unless set")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", false, "Bypass daemon cache and perform live fleet discovery")
	cmd.Flags().StringVar(&format, "format", "text", "Start operation receipt format: text, json, or yaml")
	return cmd
}

func modelStopCmd() *cobra.Command {
	var node, cacheAddr, format, ollamaModel string
	var port int
	var live bool
	cmd := &cobra.Command{
		Use:          "stop [generation-id]",
		Short:        "Stop an observed llama-server or MLX generation, unload an Ollama model, or use legacy node/port flags",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		PreRunE:      validateOutputFormat(&format, "text", "json", "yaml"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 20*time.Second)
			defer cancel()
			if strings.TrimSpace(ollamaModel) != "" {
				if len(args) == 1 || port != 0 {
					return fmt.Errorf("--ollama-model cannot be combined with a generation ID or --port")
				}
				if strings.TrimSpace(node) == "" {
					return fmt.Errorf(`required flag(s) "node" not set`)
				}
				return runOllamaModelStop(ctx, cmd, node, ollamaModel, cacheAddr, format, live)
			}
			if len(args) == 1 {
				if strings.TrimSpace(node) != "" || port != 0 {
					return fmt.Errorf("generation ID cannot be combined with --node or --port")
				}
				if live {
					// A generation stop acts only on daemon-published evidence for
					// that exact generation; a live rediscovery cannot supply it.
					return fmt.Errorf("--live cannot be combined with a generation ID: generation stops use the daemon's published evidence")
				}
				return runModelStopGeneration(ctx, cmd, args[0], cacheAddr, format, defaultModelRunner)
			}
			return runModelStop(ctx, cmd, node, port, defaultModelRunner)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Legacy cluster node name, or the node whose Ollama server unloads --ollama-model")
	cmd.Flags().IntVar(&port, "port", 0, "Legacy llama-server listen port")
	cmd.Flags().StringVar(&ollamaModel, "ollama-model", "", "Unload this model from the Ollama server already listening on 127.0.0.1:11434")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().StringVar(&format, "format", "text", "Generation-stop receipt format: text, json, or yaml")
	cmd.Flags().BoolVar(&live, "live", false, "Resolve the node by live discovery instead of the daemon cache (--ollama-model and --node/--port stops)")
	return cmd
}

func modelEvictCmd() *cobra.Command {
	var node, cacheAddr, format, mode string
	var gpuIndex int
	var all, live bool
	cmd := &cobra.Command{
		Use:          "evict [target-spec]",
		Short:        "Preempt resident models from GPU and neutralize supervisor restart loops",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		PreRunE:      validateOutputFormat(&format, "text", "json", "yaml"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			targetSpec := ""
			if len(args) == 1 {
				targetSpec = args[0]
			}
			return runModelEvict(ctx, cmd, targetSpec, node, gpuIndex, all, mode, live, cacheAddr, format, defaultModelRunner)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Target cluster node (defaults to local node)")
	cmd.Flags().IntVar(&gpuIndex, "gpu", -1, "Target models occupying a specific physical GPU index")
	cmd.Flags().BoolVar(&all, "all", false, "Evict all resident models across all GPUs on the target node")
	cmd.Flags().StringVar(&mode, "mode", "stop", "Eviction strategy: stop (supervisor stop), freeze (cgroup freeze), force")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", true, "Select targets from a fresh snapshot. Set --live=false to use the daemon cache")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text, json, or yaml")
	return cmd
}

func modelResumeCmd() *cobra.Command {
	var receiptID, node, cacheAddr, format string
	var timeout time.Duration
	var live bool
	cmd := &cobra.Command{
		Use:          "resume [target-spec]",
		Short:        "Restore previously evicted models from receipt or unit name",
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		PreRunE:      validateOutputFormat(&format, "text", "json", "yaml"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout+10*time.Second)
			defer cancel()
			targetSpec := ""
			if len(args) == 1 {
				targetSpec = args[0]
			}
			return runModelResume(ctx, cmd, targetSpec, receiptID, node, timeout, live, cacheAddr, format, defaultModelRunner)
		},
	}
	cmd.Flags().StringVar(&receiptID, "receipt", "", "Restore models using an eviction receipt ID")
	cmd.Flags().StringVar(&node, "node", "", "Target cluster node")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "Maximum time to wait for model readiness probe")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", false, "Bypass daemon cache and perform live fleet discovery")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text, json, or yaml")
	return cmd
}

func modelAwaitCmd() *cobra.Command {
	var cacheAddr, format string
	var timeout, interval time.Duration
	var live bool
	cmd := &cobra.Command{
		Use:          "await <instance-id>",
		Short:        "Wait for a resident model instance to become ready to serve",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		PreRunE:      validateOutputFormat(&format, "text", "json", "yaml"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout+5*time.Second)
			defer cancel()
			return runModelAwait(ctx, cmd, args[0], timeout, interval, live, cacheAddr, format, defaultModelRunner)
		},
	}
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "Maximum time to wait for instance readiness")
	cmd.Flags().DurationVar(&interval, "interval", 500*time.Millisecond, "Polling interval between readiness probes")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", false, "Bypass daemon cache and perform live fleet discovery")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text, json, or yaml")
	return cmd
}

func modelQueryCmd() *cobra.Command {
	var cacheAddr, format, node string
	var timeout time.Duration
	var maxTokens int
	var temperature float64
	var live bool
	cmd := &cobra.Command{
		Use:          "query <instance-id|model> <prompt>",
		Short:        "Query a resident model instance with a prompt",
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		PreRunE:      validateOutputFormat(&format, "text", "json", "yaml"),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
			defer cancel()
			return runModelQuery(ctx, cmd, args[0], args[1], node, maxTokens, temperature, live, cacheAddr, format, defaultModelRunner)
		},
	}
	cmd.Flags().StringVar(&node, "node", "", "Filter candidate instances by node name")
	cmd.Flags().IntVar(&maxTokens, "max-tokens", 512, "Maximum tokens to generate")
	cmd.Flags().Float64Var(&temperature, "temperature", 0.7, "Sampling temperature")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "Request timeout")
	cmd.Flags().StringVar(&cacheAddr, "cache-addr", api.DefaultAddr(), "Address of the local AXIS daemon cache")
	cmd.Flags().BoolVar(&live, "live", false, "Bypass daemon cache and perform live fleet discovery")
	cmd.Flags().StringVar(&format, "format", "text", "Output format: text, json, or yaml")
	return cmd
}

func runModelAwait(ctx context.Context, cmd *cobra.Command, targetID string, timeout, interval time.Duration, live bool, cacheAddr, format string, runner modelProcessRunner) error {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return fmt.Errorf("instance ID is required")
	}

	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "await", false)
	if err != nil {
		return err
	}

	inventory := modelinventory.FromSnapshot(snap, source)
	var instance *models.ModelInstance
	for i := range inventory.Instances {
		inst := &inventory.Instances[i]
		if inst.ID == targetID || inst.GenerationID == targetID || strings.EqualFold(inst.Model, targetID) {
			instance = inst
			break
		}
	}
	if instance == nil {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("model instance %q not found in %s inventory", targetID, sourceOrLive(source)),
		}
	}

	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, instance.Node)
	if err != nil {
		return err
	}

	opts := modellife.AwaitOptions{
		Timeout:        timeout,
		Interval:       interval,
		SnapshotSource: source,
		SnapshotAt:     snap.Timestamp,
	}
	if snap.Publication != nil {
		opts.PublicationID = snap.Publication.ID
	}

	receipt, awaitErr := runner.Await(ctx, nf, cfgNode, *instance, opts)
	if format == "json" || format == "yaml" {
		if writeErr := printOutput(cmd.OutOrStdout(), receipt, format); writeErr != nil {
			return writeErr
		}
	} else {
		if receipt.Status == models.ModelOperationCompleted {
			if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "ready %s:%d instance %s in %dms operation %s\n",
				receipt.Node, receipt.Port, receipt.InstanceID, receipt.DurationMS, receipt.ID); writeErr != nil {
				return writeErr
			}
		} else {
			if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "%s %s:%d instance %s: %s operation %s\n",
				receipt.Disposition, receipt.Node, receipt.Port, receipt.InstanceID, receipt.Error, receipt.ID); writeErr != nil {
				return writeErr
			}
		}
	}

	if awaitErr != nil || receipt.Status != models.ModelOperationCompleted {
		errMsg := receipt.Error
		if errMsg == "" && awaitErr != nil {
			errMsg = awaitErr.Error()
		}
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("model await on %s:%d: %s", instance.Node, instance.Port, errMsg),
		}
	}
	return nil
}

func runModelQuery(ctx context.Context, cmd *cobra.Command, target, prompt, nodeFilter string, maxTokens int, temperature float64, live bool, cacheAddr, format string, runner modelProcessRunner) error {
	target = strings.TrimSpace(target)
	if target == "" {
		return fmt.Errorf("target instance ID or model name is required")
	}
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return fmt.Errorf("prompt cannot be empty")
	}

	startedAt := time.Now().UTC()
	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "query", false)
	if err != nil {
		return err
	}

	inventory := modelinventory.FromSnapshot(snap, source)
	var instance *models.ModelInstance
	for i := range inventory.Instances {
		inst := &inventory.Instances[i]
		if nodeFilter != "" && !strings.EqualFold(inst.Node, nodeFilter) {
			continue
		}
		if inst.ID == target || inst.GenerationID == target || strings.EqualFold(inst.Model, target) {
			instance = inst
			break
		}
	}
	if instance == nil {
		msg := fmt.Sprintf("model instance or name %q not found in %s inventory", target, sourceOrLive(source))
		if nodeFilter != "" {
			msg = fmt.Sprintf("model instance or name %q on node %q not found in %s inventory", target, nodeFilter, sourceOrLive(source))
		}
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: msg,
		}
	}

	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, instance.Node)
	if err != nil {
		return err
	}

	var tempPtr *float64
	if cmd.Flags().Changed("temperature") || temperature != 0 {
		tempPtr = &temperature
	}

	req := modellife.QueryRequest{
		Model:       instance.Model,
		Prompt:      prompt,
		MaxTokens:   maxTokens,
		Temperature: tempPtr,
	}

	result, queryErr := runner.Query(ctx, nf, cfgNode, *instance, req)

	receipt := models.ModelOperationReceipt{
		Schema:           "axis.model-operation/v1",
		ID:               models.GenerateID("mo"),
		Action:           models.ModelOperationQuery,
		Status:           models.ModelOperationCompleted,
		Disposition:      "answered",
		InstanceID:       instance.ID,
		GenerationID:     instance.GenerationID,
		Node:             instance.Node,
		Engine:           instance.Engine,
		Port:             instance.Port,
		PID:              instance.PID,
		Model:            instance.Model,
		SnapshotSource:   source,
		SnapshotAt:       snap.Timestamp,
		StartedAt:        startedAt,
		CompletedAt:      time.Now().UTC(),
		DurationMS:       result.DurationMS,
		PromptTokens:     result.PromptTokens,
		CompletionTokens: result.CompletionTokens,
		TotalTokens:      result.TotalTokens,
		EndpointURL:      result.Endpoint,
		ResponseText:     result.Content,
	}
	if snap.Publication != nil {
		receipt.PublicationID = snap.Publication.ID
	}
	if queryErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = queryErr.Error()
	}

	if format == "json" || format == "yaml" {
		if writeErr := printOutput(cmd.OutOrStdout(), receipt, format); writeErr != nil {
			return writeErr
		}
	} else {
		if queryErr == nil {
			if _, writeErr := fmt.Fprintln(cmd.OutOrStdout(), result.Content); writeErr != nil {
				return writeErr
			}
		} else {
			if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "query failed on %s:%d: %s operation %s\n",
				instance.Node, instance.Port, receipt.Error, receipt.ID); writeErr != nil {
				return writeErr
			}
		}
	}

	if queryErr != nil {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("model query on %s:%d failed: %v", instance.Node, instance.Port, queryErr),
		}
	}
	return nil
}

// loadModelCommandSnapshot is the single snapshot-acquisition seam for the
// model subcommands: cache-first unless --live, with an explicit opt-in
// fallback to live collection for advisory planning (plan). Mutating or
// target-executing commands (start/stop/await/query) never fall back silently —
// they must run against the snapshot the daemon published, or fail loudly.
// model evict passes live=true by default because it kills the selected PIDs.
// --live=false still fails closed when the cache is missing.
func loadModelCommandSnapshot(ctx context.Context, live bool, cacheAddr, command string, allowLiveFallback bool) (*models.ClusterSnapshot, string, error) {
	if live {
		snap, err := loadModelSnapshot(ctx)
		if err != nil {
			return nil, "", fmt.Errorf("collect live cluster snapshot for model %s: %w", command, err)
		}
		return snap, "live", nil
	}
	snap, source, err := fetchModelInventorySnapshot(ctx, cacheAddr)
	if err == nil {
		return snap, source, nil
	}
	if !allowLiveFallback {
		return nil, "", fmt.Errorf("load cluster snapshot from daemon cache for model %s: %w (use --live for an explicit live collection)", command, err)
	}
	// Auto-degrade: an advisory dry-run should not hard-fail just because
	// this node runs no daemon (status already falls back to live). The
	// snapshot source is printed with the output, so the operator always
	// sees which path produced it.
	fallback, liveErr := loadModelSnapshot(ctx)
	if liveErr != nil {
		return nil, "", fmt.Errorf("load cluster snapshot from daemon cache for model %s: %w (live collection also failed: %v; use --live for an explicit live collection)", command, err, liveErr)
	}
	return fallback, "live-fallback", nil
}

func runModelPlan(ctx context.Context, cmd *cobra.Command, specOrWeights string, port int, live bool, cacheAddr, format string) error {
	input, err := inspectModelInput(specOrWeights)
	if err != nil {
		return ExitCodeError{Code: ExitErrNoNodesFit, Message: err.Error()}
	}
	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "plan", true)
	if err != nil {
		return err
	}

	spec, err := input.resolve(snap)
	if err != nil {
		// An unresolvable spec is a "no placement target exists" condition,
		// not a generic crash: reuse the taxonomy's dedicated code.
		return ExitCodeError{Code: ExitErrNoNodesFit, Message: err.Error()}
	}

	plan, err := modelplan.PlanSingleNode(snap, spec, port)
	if err != nil {
		return err
	}
	st, err := state.Load()
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: skipping observation-based exclusions: %v\n", err)
	} else {
		applyLlamaServerObservedExclusions(&plan, snap, st)
	}
	plan.SnapshotSource = source
	if cmd.Flags().Changed("port") && plan.Selected != nil {
		plan.Selected.PortSource = models.PortSourceExplicit
	}
	if err := writeSelectedRunProfile(cmd, plan.Selected); err != nil {
		return err
	}

	if format == "json" || format == "yaml" {
		if writeErr := printOutput(cmd.OutOrStdout(), plan, format); writeErr != nil {
			return writeErr
		}
	} else {
		if _, writeErr := fmt.Fprint(cmd.OutOrStdout(), modelplan.FormatModelPlacementPlanText(plan)); writeErr != nil {
			return writeErr
		}
	}

	if len(plan.Candidates) == 0 {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: "model plan: no eligible placement candidates found",
		}
	}
	return nil
}

// Prefer the exact path, then a model name, then a bare filename. Within
// a match class a native row takes precedence over an archived manifest.
func lookupModelWeight(input string, nodes []models.NodeFacts, local bool) *models.DiskWeight {
	clean := path.Clean(input)
	bare := !strings.Contains(input, "/")
	var best *models.DiskWeight
	bestRank := 0
	bestNative := false
	for _, n := range nodes {
		for i := range n.DiskWeights {
			w := &n.DiskWeights[i]
			if !w.Runnable() {
				continue
			}
			var rank int
			switch {
			case path.Clean(w.Path) == clean:
				rank = 3
			case local:
				continue
			case strings.EqualFold(w.Name, input):
				rank = 2
			case bare && strings.EqualFold(path.Base(w.Path), input):
				rank = 1
			default:
				continue
			}
			native := models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil
			// A qualified Ollama name may contain a slash. Never turn an
			// explicit path into a different native file via a name match.
			if !bare && rank == 2 && (native || w.Name != input) {
				continue
			}
			if rank > bestRank || (rank == bestRank && native && !bestNative) {
				best, bestRank, bestNative = w, rank, native
			}
		}
	}
	return best
}

// A resident is identified by name and runtime. A bare filename is a
// fallback, and a manifest's byte count describes JSON, not the resident.
func lookupModelResident(input string, nodes []models.NodeFacts) (*models.ResidentModel, error) {
	bare := !strings.Contains(input, "/")
	var match *models.ResidentModel
	var hasOllama, ambiguous bool
	for _, node := range nodes {
		for i := range node.ResidentModels {
			res := &node.ResidentModels[i]
			if res.Name != input && !(bare && strings.EqualFold(res.Name, input)) {
				continue
			}
			hasOllama = hasOllama || strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)
			if match != nil && (!strings.EqualFold(strings.TrimSpace(match.Runtime), strings.TrimSpace(res.Runtime)) ||
				match.WeightSizeMB != res.WeightSizeMB || match.Name != res.Name) {
				ambiguous = true
			}
			match = res
		}
	}
	// Only Ollama has qualified resident names. Treat other paths as
	// files, but include all runtimes when testing a name for ambiguity.
	if !bare && !hasOllama {
		return nil, nil
	}
	if ambiguous {
		return nil, fmt.Errorf("ambiguous resident %q, supply a weights path or explicit model spec", input)
	}
	return match, nil
}

func residentModelSpec(res models.ResidentModel) models.ModelSpec {
	weightMB := res.WeightSizeMB
	if weightMB <= 0 {
		weightMB = 2048
	}
	format := models.ModelFormatGGUF
	engine := models.EngineLlamaCpp
	if strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama) {
		format = models.ModelFormatOllama
		engine = models.EngineOllama
	}
	return models.ModelSpec{
		Schema:           "axis.model-spec/v1",
		ID:               models.ModelSpecID(res.Name, format, weightMB),
		Name:             res.Name,
		Format:           format,
		Source:           "resident-model",
		ObservedAt:       time.Now().UTC(),
		Accelerators:     []models.AcceleratorType{models.AcceleratorCUDA, models.AcceleratorMetal, models.AcceleratorROCm, models.AcceleratorCPU},
		SupportedEngines: []string{engine},
		ParallelismModes: []string{"single-node"},
		Memory: models.ModelMemoryRequirements{
			WeightSizeMB:      weightMB,
			ContextOverheadMB: 512,
			RuntimeOverheadMB: 256,
			RecommendedVRAMMB: weightMB + 512,
		},
	}
}

// A single placement spec cannot describe different artifacts at the same
// path. A parsed local spec bypasses this inference.
func conflictingNativeWeight(best models.DiskWeight, nodes []models.NodeFacts) bool {
	name := path.Clean(best.Path)
	for _, n := range nodes {
		for _, w := range n.DiskWeights {
			if !w.Runnable() || path.Clean(w.Path) != name || models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) != nil {
				continue
			}
			if w.Bytes != best.Bytes || w.ModelFormat() != best.ModelFormat() {
				return true
			}
		}
	}
	return false
}

// A local weights argument may be many gigabytes. A binary GGUF
// header (magic followed by a version containing NUL) cannot begin a
// JSON or YAML spec. A text key that starts with GGUF is still valid.
func readSpecContent(r io.Reader) ([]byte, error) {
	reader := bufio.NewReader(r)
	header, _ := reader.Peek(8)
	if bytes.HasPrefix(header, []byte("GGUF")) && bytes.IndexByte(header, 0) >= 0 {
		return nil, nil
	}
	return io.ReadAll(reader)
}

func localModelSpec(input string) (models.ModelSpec, bool) {
	file, err := os.Open(input)
	if err != nil {
		return models.ModelSpec{}, false
	}
	defer file.Close()
	content, err := readSpecContent(file)
	if err != nil || len(content) == 0 {
		return models.ModelSpec{}, false
	}
	var spec models.ModelSpec
	if json.Unmarshal(content, &spec) == nil && spec.Validate() == nil {
		return spec, true
	}
	var yamlSpec models.ModelSpec
	if yaml.Unmarshal(content, &yamlSpec) == nil && yamlSpec.Validate() == nil {
		return yamlSpec, true
	}
	return models.ModelSpec{}, false
}

// Check the existing local file's location as well as its spelling.
// Never substitute a local absolute path into a target command.
func checkLocalModelPath(input string) error {
	if err := models.CheckModelInputPath(input); err != nil {
		return err
	}
	// EvalSymlinks on a relative path leaves a logical working
	// directory unresolved. Keep parent components until resolution.
	if !filepath.IsAbs(input) {
		wd, err := os.Getwd()
		if err != nil {
			return err
		}
		input = wd + string(os.PathSeparator) + input
		if err := models.CheckModelInputPath(input); err != nil {
			return err
		}
	}
	// Check the containing directory even when the final symlink
	// points out of the manifest tree.
	dir, name := filepath.Split(input)
	if parent, err := filepath.EvalSymlinks(dir); err == nil {
		if err := models.CheckModelInputPath(filepath.Join(parent, name)); err != nil {
			return err
		}
	}
	if resolved, err := filepath.EvalSymlinks(input); err == nil {
		return models.CheckModelInputPath(resolved)
	}
	return nil
}

type modelPlanInput struct {
	raw  string
	file os.FileInfo
	spec *models.ModelSpec
}

// Inspect once before discovery. A local spec may be in a parent
// directory. Only the weights are forwarded to another machine.
func inspectModelInput(input string) (modelPlanInput, error) {
	m := modelPlanInput{raw: input}
	if input == "" {
		return m, fmt.Errorf("model spec or weights path is required")
	}
	if err := checkLocalModelPath(input); err != nil {
		return m, err
	}
	if fi, err := os.Stat(input); err == nil && fi.Mode().IsRegular() {
		m.file = fi
		if spec, ok := localModelSpec(input); ok {
			m.spec = &spec
			return m, models.CheckNativeWeights(spec.Format, spec.Source, spec.WeightsPath)
		}
	}
	return m, models.CheckNativeWeights("", "", input)
}

func (m modelPlanInput) resolve(snap *models.ClusterSnapshot) (models.ModelSpec, error) {
	if m.spec != nil {
		return *m.spec, nil
	}
	input, local := m.raw, m.file != nil
	if snap != nil {
		w := lookupModelWeight(input, snap.Nodes, local)
		// Exact files precede resident names. Never let a name-only disk
		// match silently change the runtime of an Ollama resident.
		if !local && (w == nil || path.Clean(w.Path) != path.Clean(input)) {
			res, err := lookupModelResident(input, snap.Nodes)
			if err != nil {
				return models.ModelSpec{}, err
			}
			if res != nil && (w == nil || strings.EqualFold(strings.TrimSpace(res.Runtime), models.EngineOllama)) {
				return residentModelSpec(*res), nil
			}
		}
		if w != nil {
			if models.CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) == nil && conflictingNativeWeight(*w, snap.Nodes) {
				return models.ModelSpec{}, fmt.Errorf("conflicting native inventory at %q, supply an explicit model spec", w.Path)
			}
			return models.ModelSpecFromDiskWeight(*w), nil
		}
	}
	if local {
		return models.ModelSpecFromPath(input, m.file.Size()), nil
	}

	// Preserve the estimate for an unobserved file.
	base := filepath.Base(input)
	ext := strings.ToLower(filepath.Ext(base))
	if ext == ".gguf" || ext == ".safetensors" || strings.Contains(input, "/") {
		name := strings.TrimSuffix(base, ext)
		spec := models.ModelSpecFromPath(input, 2048*1024*1024)
		spec.Name = name
		return spec, nil
	}

	return models.ModelSpec{}, fmt.Errorf("unable to resolve model spec or weights for %q (not found in local filesystem or cluster disk weights)", input)
}

// Check again at dispatch. Configuration lookup and engine probes may
// outlive the evidence that allowed the target to be selected.
func checkModelLaunchEvidence(node models.NodeFacts, action string) error {
	if node.CapacityConflict != "" {
		return fmt.Errorf("cannot %s model on %q: identity conflict: %s", action, node.Name, node.CapacityConflict)
	}
	if !node.CapacityEligible() {
		return fmt.Errorf("cannot %s model on %q: complete resource observation required", action, node.Name)
	}
	now := time.Now()
	if !node.RuntimeEvidence.Current(now) || node.CoreIssue(now) != "" {
		return fmt.Errorf("cannot %s model on %q: current core and runtime evidence required", action, node.Name)
	}
	return nil
}

func runModelStart(ctx context.Context, cmd *cobra.Command, nodeName, weights string, port int, runner modelProcessRunner) error {
	startedAt := time.Now().UTC()
	live, _ := cmd.Flags().GetBool("live")
	cacheAddr, _ := cmd.Flags().GetString("cache-addr")
	if cacheAddr == "" {
		cacheAddr = api.DefaultAddr()
	}
	format, _ := cmd.Flags().GetString("format")
	if format == "" {
		format = "text"
	}
	profile, err := profileForModelStart(cmd, nodeName, weights, port)
	if err != nil {
		return err
	}
	if profile.Engine == "" || profile.Engine == models.EngineLlamaCpp {
		if err := profile.CheckNativeWeights(); err != nil {
			return err
		}
	}
	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "start", false)
	if err != nil {
		return err
	}
	if profile.SnapshotPublicationID == "" && snap.Publication != nil {
		profile.SnapshotPublicationID = snap.Publication.ID
	}

	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, profile.Node)
	if err != nil {
		return err
	}
	if err := checkModelLaunchEvidence(nf, "start"); err != nil {
		return err
	}
	if profile.Engine == models.EngineOllama {
		return placeOllamaModel(ctx, cmd, nf, cfgNode, profile, source, snap, startedAt, format)
	}

	for _, res := range nf.ResidentModels {
		if res.Port == profile.Port {
			errMsg := fmt.Sprintf("port %d already occupied by resident model %q (%s)", profile.Port, res.Name, res.Runtime)
			exitMsg := fmt.Sprintf("refusing to start model on %s:%d: %s", nf.Name, profile.Port, errMsg)
			return rejectModelStart(cmd, snap, source, nf, profile, nil, startedAt, "port_occupied", errMsg, exitMsg, format)
		}
	}

	if profile.Engine == models.EngineMLX {
		return placeMLXModel(ctx, cmd, nf, cfgNode, profile, source, snap, startedAt, format)
	}

	if gpuIdx, res, occupied := findResidentGPUConflict(nf); occupied {
		portDetail := ""
		if res.Port > 0 {
			portDetail = fmt.Sprintf(" on port %d", res.Port)
		}
		errMsg := fmt.Sprintf("GPU %d already occupied by resident model %q (%s%s); llama-server launch does not isolate GPU devices", gpuIdx, res.Name, res.Runtime, portDetail)
		exitMsg := fmt.Sprintf("refusing to start model on %s GPU %d: %s", nf.Name, gpuIdx, errMsg)
		return rejectModelStart(cmd, snap, source, nf, profile, &gpuIdx, startedAt, "gpu_occupied", errMsg, exitMsg, format)
	}

	plan, err := modellife.PlanStartProfile(nf, profile)
	if err != nil {
		return err
	}

	if err := checkModelLaunchEvidence(nf, "start"); err != nil {
		return err
	}
	startErr := runner.Start(ctx, nf, cfgNode, plan)
	if startErr != nil {
		startErr = fmt.Errorf("model start failed: %w", startErr)
	} else if probeErr := runner.Probe(ctx, nf, cfgNode, plan.Port); probeErr != nil {
		startErr = fmt.Errorf("readiness probe failed after dispatch: %w", probeErr)
	}

	executable := "llama-server"
	if len(plan.Argv) > 0 {
		executable = plan.Argv[0]
	}

	receipt := models.ModelOperationReceipt{
		Schema:           "axis.model-operation/v1",
		ID:               models.GenerateID("mo"),
		Action:           models.ModelOperationStart,
		Status:           models.ModelOperationCompleted,
		Disposition:      "started",
		Node:             plan.Node,
		Engine:           plan.Profile.Engine,
		Port:             plan.Port,
		Model:            path.Base(plan.Weights),
		Weights:          plan.Weights,
		Volume:           plan.Volume,
		Executable:       executable,
		SnapshotSource:   source,
		SnapshotAt:       snap.Timestamp,
		StartedAt:        startedAt,
		CompletedAt:      time.Now().UTC(),
		SpecSource:       plan.Profile.SpecSource,
		DeviceKind:       plan.Profile.DeviceKind,
		DeviceIndex:      plan.Profile.DeviceIndex,
		VRAMFreeMeasured: plan.Profile.VRAMFreeMeasured,
		PortSource:       plan.Profile.PortSource,
		DeviceNote:       models.MainGPUPinNote(plan.Profile.DeviceIndex),
	}
	if snap.Publication != nil {
		receipt.PublicationID = snap.Publication.ID
	}
	if startErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = startErr.Error()
	} else if warning := recordLlamaServerObservation(ctx, cmd, nf, cfgNode, plan, startedAt); warning != "" {
		receipt.Warnings = append(receipt.Warnings, warning)
	}

	if writeErr := writeModelStartReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	if startErr != nil {
		return startErr
	}
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func warnModelDaemonRefresh(ctx context.Context, cmd *cobra.Command, cacheAddr, trigger string) {
	// Post-operation refresh is best effort. Keep its original five-second
	// cap and stop sooner if the model operation is canceled.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := signalModelDaemonRefresh(ctx, cacheAddr, trigger); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: daemon cache refresh failed: %v\n", err)
	}
}

func writeModelStartReceipt(cmd *cobra.Command, receipt models.ModelOperationReceipt, format string) error {
	if format == "json" || format == "yaml" {
		return printOutput(cmd.OutOrStdout(), receipt, format)
	}
	if receipt.Status == models.ModelOperationCompleted {
		if receipt.Engine == models.EngineOllama {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "placed ollama model %s on %s operation %s\n",
				receipt.Model, receipt.Node, receipt.ID)
			return err
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "started %s on %s:%d volume %s operation %s\n",
			receipt.Executable, receipt.Node, receipt.Port, receipt.Volume, receipt.ID); err != nil {
			return err
		}
		if receipt.DeviceNote != "" {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\n", receipt.DeviceNote); err != nil {
				return err
			}
		}
		for _, warning := range receipt.Warnings {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "warning: %s\n", warning); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s:%d: %s operation %s\n",
		receipt.Disposition, receipt.Node, receipt.Port, receipt.Error, receipt.ID)
	return err
}

func runModelStop(ctx context.Context, cmd *cobra.Command, nodeName string, port int, runner modelProcessRunner) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	cacheAddr, _ := cmd.Flags().GetString("cache-addr")
	if cacheAddr == "" {
		cacheAddr = api.DefaultAddr()
	}
	live, _ := cmd.Flags().GetBool("live")
	nf, cfgNode, err := resolveModelStopTargetNode(ctx, nodeName, cacheAddr, live)
	if err != nil {
		return err
	}
	disposition, err := runner.Stop(ctx, nf, cfgNode, modellife.StopTarget{Port: port})
	if err != nil {
		return err
	}
	// Report what was actually observed. Only "stopped" is a successful
	// lifecycle transition; the rest mean nothing was stopped, so they must
	// not print success, and must fail for shell automation.
	if _, writeErr := fmt.Fprintf(cmd.OutOrStdout(), "%s %s:%d\n", disposition, nf.Name, port); writeErr != nil {
		return writeErr
	}
	if disposition == modelStopStopped {
		warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
		return nil
	}
	return ExitCodeError{
		Code:    ExitErrCommandFail,
		Message: fmt.Sprintf("model stop on %s:%d: %s", nf.Name, port, modelStopExplanation(disposition)),
	}
}

func runModelStopGeneration(ctx context.Context, cmd *cobra.Command, generationID, cacheAddr, format string, runner modelProcessRunner) error {
	generationID = strings.TrimSpace(generationID)
	if strings.HasPrefix(generationID, "mi-") {
		return fmt.Errorf("%s is a stable slot ID and cannot authorize a stop; use the instance generation_id", generationID)
	}
	if !strings.HasPrefix(generationID, "mg-") {
		return fmt.Errorf("model generation ID must start with mg-")
	}
	startedAt := time.Now().UTC()
	snap, source, err := fetchModelInventorySnapshot(ctx, cacheAddr)
	if err != nil {
		return fmt.Errorf("load model generation from daemon cache: %w", err)
	}
	inventory := modelinventory.FromSnapshot(snap, source)
	if inventory.PublicationID == "" {
		return fmt.Errorf("daemon cache has no bound publication ID; refusing lifecycle mutation")
	}
	var instance *models.ModelInstance
	for i := range inventory.Instances {
		if inventory.Instances[i].GenerationID == generationID {
			instance = &inventory.Instances[i]
			break
		}
	}
	if instance == nil {
		return fmt.Errorf("model generation %q not found in %s inventory", generationID, sourceOrLive(inventory.Source))
	}
	if instance.NodeStatus != models.StatusComplete {
		return fmt.Errorf("model generation %s is on node %s with status %s; refusing lifecycle mutation", generationID, instance.Node, instance.NodeStatus)
	}
	if instance.Engine == models.EngineOllama {
		return stopOllamaGeneration(ctx, cmd, snap, instance, cacheAddr, format, startedAt)
	}
	if instance.Engine != models.EngineLlamaCpp && instance.Engine != models.EngineMLX {
		return fmt.Errorf("model generation %s uses unsupported stop engine %q", generationID, instance.Engine)
	}
	target := modellife.StopTarget{
		Port:              instance.Port,
		PID:               instance.PID,
		Executable:        instance.Executable,
		ProcessOwner:      instance.ProcessOwner,
		ProcessStartToken: instance.ProcessStartToken,
		GenerationID:      instance.GenerationID,
		SupervisorType:    instance.SupervisorType,
		SupervisorUnit:    instance.SupervisorUnit,
		GPUIndices:        append([]int(nil), instance.GPUIndices...),
	}
	if instance.Engine == models.EngineMLX {
		target.Engine = models.EngineMLX
	}
	if err := target.Validate(); err != nil {
		return fmt.Errorf("model generation %s has incomplete stop evidence: %w", generationID, err)
	}
	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, instance.Node)
	if err != nil {
		return err
	}
	disposition, stopErr := runner.Stop(ctx, nf, cfgNode, target)
	receipt := models.ModelOperationReceipt{
		Schema:         "axis.model-operation/v1",
		ID:             models.GenerateID("mo"),
		Action:         models.ModelOperationStop,
		Status:         modelStopOperationStatus(disposition, stopErr),
		Disposition:    string(disposition),
		InstanceID:     instance.ID,
		GenerationID:   instance.GenerationID,
		Node:           instance.Node,
		Engine:         instance.Engine,
		Port:           instance.Port,
		PID:            instance.PID,
		SnapshotSource: inventory.Source,
		PublicationID:  inventory.PublicationID,
		SnapshotAt:     inventory.ObservedAt,
		StartedAt:      startedAt,
		CompletedAt:    time.Now().UTC(),
	}
	if stopErr != nil {
		receipt.Disposition = "execution_failed"
		receipt.Error = stopErr.Error()
	}
	if writeErr := writeModelOperationReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	if stopErr != nil {
		return stopErr
	}
	if disposition == modelStopStopped {
		warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
		return nil
	}
	return ExitCodeError{
		Code:    ExitErrCommandFail,
		Message: fmt.Sprintf("model generation stop on %s:%d: %s", instance.Node, instance.Port, modelStopExplanation(disposition)),
	}
}

// An omitted --node means this machine, even if a selector matches only a
// peer. Resolve it before filtering residents. A name must also identify a
// single snapshot entry under the selector's case-insensitive comparison.
func localEvictionNode(nodes []models.NodeFacts) (string, bool) {
	local := -1
	for i, node := range nodes {
		if !models.IsLocalNode(node) {
			continue
		}
		if local != -1 || strings.TrimSpace(node.Name) == "" {
			return "", false
		}
		local = i
	}
	if local == -1 {
		return "", false
	}
	name := nodes[local].Name
	for i, node := range nodes {
		if i != local && strings.EqualFold(node.Name, name) {
			return "", false
		}
	}
	return name, true
}

// The executor treats a matching hostname or address as local. A peer can
// report localhost, so check stronger evidence before using its PIDs locally.
func conflictingLocalEviction(node models.NodeFacts) bool {
	if !models.IsLocalNode(node) {
		return false
	}
	if node.Identity != nil {
		observed := models.NormalizeStableID(node.Identity.StableID)
		if local := models.CurrentLocalStableID(); local != "" && observed != "" {
			return local != observed
		}
	}
	return node.SSHTarget != "" && !models.IsLocalHost(node.SSHTarget)
}

func runModelEvict(ctx context.Context, cmd *cobra.Command, targetSpec, nodeName string, gpuIndex int, all bool, modeStr string, live bool, cacheAddr, format string, runner modelProcessRunner) error {
	startedAt := time.Now().UTC()
	mode := modellife.EvictMode(strings.TrimSpace(modeStr))
	if mode == "" {
		mode = modellife.EvictModeStop
	}

	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "evict", false)
	if err != nil {
		return err
	}

	inventory := modelinventory.FromSnapshot(snap, source)
	if len(inventory.Instances) == 0 {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: "no resident model instances found",
		}
	}
	if nodeName == "" {
		var ok bool
		nodeName, ok = localEvictionNode(snap.Nodes)
		if !ok {
			return ExitCodeError{
				Code:    ExitErrCommandFail,
				Message: "cannot identify a unique local node for eviction. Specify --node explicitly",
			}
		}
	}

	var candidates []models.ModelInstance
	for _, inst := range inventory.Instances {
		if !strings.EqualFold(inst.Node, nodeName) {
			continue
		}
		matchesTarget := targetSpec != "" && (strings.EqualFold(inst.ID, targetSpec) ||
			strings.EqualFold(inst.GenerationID, targetSpec) ||
			strings.EqualFold(inst.Model, targetSpec) ||
			strings.EqualFold(inst.SupervisorUnit, targetSpec) ||
			(inst.Port > 0 && targetSpec == strconv.Itoa(inst.Port)))
		// --gpu is a filter on whatever target or --all selected. It also
		// selects on its own. An index match is required whenever it is set,
		// including when --all would otherwise keep every resident.
		if !matchesTarget && !all && (targetSpec != "" || gpuIndex < 0) {
			continue
		}
		if gpuIndex >= 0 {
			matchesGPU := slices.Contains(inst.GPUIndices, gpuIndex)
			if !matchesGPU {
				continue
			}
		}
		candidates = append(candidates, inst)
	}

	if len(candidates) == 0 {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("no resident model instances matched evict criteria (target: %q, node: %q, gpu: %d, all: %v)", targetSpec, nodeName, gpuIndex, all),
		}
	}

	targetNodeName := candidates[0].Node
	for _, c := range candidates {
		if c.Node != targetNodeName {
			return ExitCodeError{
				Code:    ExitErrCommandFail,
				Message: "eviction across multiple nodes in a single command is not supported; target nodes individually with --node",
			}
		}
	}

	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, targetNodeName)
	if err != nil {
		return err
	}
	if conflictingLocalEviction(nf) {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("cannot evict on node %q: conflicting local identity", nf.Name),
		}
	}

	var targets []modellife.EvictTarget
	var evictedInsts []modellife.EvictedInstanceReceipt
	for _, inst := range candidates {
		targets = append(targets, modellife.EvictTarget{
			InstanceID:        inst.ID,
			GenerationID:      inst.GenerationID,
			Model:             inst.Model,
			Port:              inst.Port,
			PID:               inst.PID,
			Executable:        inst.Executable,
			ProcessOwner:      inst.ProcessOwner,
			ProcessStartToken: inst.ProcessStartToken,
			SupervisorType:    inst.SupervisorType,
			SupervisorUnit:    inst.SupervisorUnit,
			GPUIndices:        append([]int(nil), inst.GPUIndices...),
			WeightSizeMB:      inst.WeightSizeMB,
			SizeVRAMMB:        inst.SizeVRAMMB,
		})

		evictedInsts = append(evictedInsts, modellife.EvictedInstanceReceipt{
			InstanceID:     inst.ID,
			Model:          inst.Model,
			Port:           inst.Port,
			PID:            inst.PID,
			GPUIndices:     append([]int(nil), inst.GPUIndices...),
			SupervisorType: inst.SupervisorType,
			SupervisorUnit: inst.SupervisorUnit,
		})
	}

	result, evictErr := runner.Evict(ctx, nf, cfgNode, targets, mode)
	reclaimedMB := int64(0)
	vramObserved := false
	// Freeze keeps the allocation. A node-wide delta is not split across
	// instances, and an unmeasured stop must not reuse the snapshot size.
	if evictErr == nil && mode != modellife.EvictModeFreeze && result.VRAMMeasured {
		reclaimedMB = result.ReclaimedVRAMMB
		vramObserved = true
		if len(evictedInsts) == 1 {
			evictedInsts[0].VRAMFreedMB = reclaimedMB
		}
	}

	receipt := modellife.EvictionReceipt{
		Schema:           "axis.eviction-receipt/v1",
		ID:               models.GenerateID("mo"),
		Node:             nf.Name,
		Action:           "evict",
		Mode:             string(mode),
		Status:           models.ModelOperationCompleted,
		Disposition:      "evicted",
		ReclaimedVRAMMB:  reclaimedMB,
		VRAMObserved:     vramObserved,
		DurationMS:       time.Since(startedAt).Milliseconds(),
		EvictedInstances: evictedInsts,
		SnapshotSource:   source,
		StartedAt:        startedAt,
		CompletedAt:      time.Now().UTC(),
	}
	if snap.Publication != nil {
		receipt.PublicationID = snap.Publication.ID
	}
	if evictErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = evictErr.Error()
	} else {
		receipt.ResumeCommand = fmt.Sprintf("axis model resume --receipt %s", receipt.ID)
		if _, saveErr := modellife.SaveEvictionReceipt(receipt); saveErr != nil {
			receipt.Status = models.ModelOperationFailed
			receipt.Disposition = "failed"
			receipt.Error = saveErr.Error()
			evictErr = saveErr
		} else {
			events.EmitToBuffer(nil, events.EventModelEvicted, map[string]any{
				"receipt_id":        receipt.ID,
				"node":              receipt.Node,
				"reclaimed_vram_mb": receipt.ReclaimedVRAMMB,
				"evicted_instances": len(receipt.EvictedInstances),
			})
		}
	}

	if writeErr := writeModelEvictReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	if evictErr != nil {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("eviction failed on %s: %v", nf.Name, evictErr),
		}
	}
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func runModelResume(ctx context.Context, cmd *cobra.Command, targetSpec, receiptID, nodeName string, timeout time.Duration, live bool, cacheAddr, format string, runner modelProcessRunner) error {
	startedAt := time.Now().UTC()
	if strings.TrimSpace(receiptID) == "" && strings.TrimSpace(targetSpec) == "" {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: "must specify a target-spec or --receipt <id> to resume",
		}
	}

	snap, source, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "resume", false)
	if err != nil {
		return err
	}

	var receipt *modellife.EvictionReceipt
	if strings.TrimSpace(receiptID) != "" {
		loaded, loadErr := modellife.LoadEvictionReceipt(receiptID)
		if loadErr != nil {
			return ExitCodeError{
				Code:    ExitErrCommandFail,
				Message: fmt.Sprintf("unable to load receipt %q: %v", receiptID, loadErr),
			}
		}
		receipt = loaded
	} else {
		unit := targetSpec
		if !strings.HasSuffix(unit, ".service") {
			unit += ".service"
		}
		inventory := modelinventory.FromSnapshot(snap, source)
		var found *models.ModelInstance
		for i := range inventory.Instances {
			inst := &inventory.Instances[i]
			if nodeName != "" && !strings.EqualFold(inst.Node, nodeName) {
				continue
			}
			if strings.EqualFold(inst.SupervisorUnit, unit) || strings.EqualFold(inst.SupervisorUnit, targetSpec) {
				found = inst
				break
			}
		}
		if found == nil || strings.TrimSpace(found.SupervisorType) == "" {
			return ExitCodeError{
				Code:    ExitErrCommandFail,
				Message: "supervisor type unknown",
			}
		}
		receipt = &modellife.EvictionReceipt{
			Schema: "axis.eviction-receipt/v1",
			ID:     models.GenerateID("mo"),
			Node:   found.Node,
			Action: "resume",
			EvictedInstances: []modellife.EvictedInstanceReceipt{
				{
					InstanceID:     found.ID,
					Model:          found.Model,
					Port:           found.Port,
					PID:            found.PID,
					SupervisorType: found.SupervisorType,
					SupervisorUnit: found.SupervisorUnit,
				},
			},
		}
	}

	targetNode := receipt.Node
	if targetNode == "" {
		targetNode = nodeName
	}

	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, targetNode)
	if err != nil {
		return err
	}

	if err := checkModelLaunchEvidence(nf, "resume"); err != nil {
		return err
	}
	resumeErr := runner.Resume(ctx, nf, cfgNode, *receipt)
	if resumeErr == nil && ctx.Err() != nil {
		resumeErr = ctx.Err()
	}
	if resumeErr == nil {
		for _, inst := range receipt.EvictedInstances {
			if inst.Port < 1 || inst.Port > 65535 {
				continue
			}
			opts := modellife.AwaitOptions{
				Timeout:        timeout,
				SnapshotSource: source,
				SnapshotAt:     snap.Timestamp,
			}
			if snap.Publication != nil {
				opts.PublicationID = snap.Publication.ID
			}
			_, awaitErr := runner.Await(ctx, nf, cfgNode, models.ModelInstance{
				ID:             inst.InstanceID,
				Model:          inst.Model,
				Node:           nf.Name,
				Port:           inst.Port,
				PID:            inst.PID,
				SupervisorType: inst.SupervisorType,
				SupervisorUnit: inst.SupervisorUnit,
			}, opts)
			if awaitErr != nil {
				resumeErr = awaitErr
				break
			}
			if ctx.Err() != nil {
				resumeErr = ctx.Err()
				break
			}
		}
	}

	resumedReceipt := modellife.EvictionReceipt{
		Schema:           "axis.eviction-receipt/v1",
		ID:               models.GenerateID("mo"),
		Node:             nf.Name,
		Action:           "resume",
		Status:           models.ModelOperationCompleted,
		Disposition:      "resumed",
		DurationMS:       time.Since(startedAt).Milliseconds(),
		EvictedInstances: receipt.EvictedInstances,
		SnapshotSource:   source,
		StartedAt:        startedAt,
		CompletedAt:      time.Now().UTC(),
	}
	if snap.Publication != nil {
		resumedReceipt.PublicationID = snap.Publication.ID
	}
	if resumeErr != nil {
		resumedReceipt.Status = models.ModelOperationFailed
		resumedReceipt.Disposition = "failed"
		resumedReceipt.Error = resumeErr.Error()
	} else {
		events.EmitToBuffer(nil, events.EventModelResumed, map[string]any{
			"receipt_id": receipt.ID,
			"node":       nf.Name,
		})
	}

	if writeErr := writeModelEvictReceipt(cmd, resumedReceipt, format); writeErr != nil {
		return writeErr
	}
	if resumeErr != nil {
		return ExitCodeError{
			Code:    ExitErrCommandFail,
			Message: fmt.Sprintf("resume failed on %s: %v", nf.Name, resumeErr),
		}
	}
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func writeModelEvictReceipt(cmd *cobra.Command, receipt modellife.EvictionReceipt, format string) error {
	if format == "json" || format == "yaml" {
		return printOutput(cmd.OutOrStdout(), receipt, format)
	}
	if receipt.Status == models.ModelOperationCompleted {
		if receipt.Action == "resume" {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "resumed on %s in %dms operation %s\n",
				receipt.Node, receipt.DurationMS, receipt.ID)
			return err
		}
		targetDesc := fmt.Sprintf("%d instance(s)", len(receipt.EvictedInstances))
		if len(receipt.EvictedInstances) == 1 {
			targetDesc = receipt.EvictedInstances[0].Model
		}
		switch {
		case receipt.Mode == string(modellife.EvictModeFreeze):
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "evicted %s on %s (reclaimed 0 MiB in %dms) receipt %s\n",
				targetDesc, receipt.Node, receipt.DurationMS, receipt.ID)
			return err
		case receipt.VRAMObserved:
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "evicted %s on %s (reclaimed %d MiB observed in %dms) receipt %s\n",
				targetDesc, receipt.Node, receipt.ReclaimedVRAMMB, receipt.DurationMS, receipt.ID)
			return err
		default:
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "evicted %s on %s (VRAM unmeasured in %dms) receipt %s\n",
				targetDesc, receipt.Node, receipt.DurationMS, receipt.ID)
			return err
		}
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %s operation %s\n",
		receipt.Disposition, receipt.Node, receipt.Error, receipt.ID)
	return err
}

func modelStopOperationStatus(disposition modelStopDisposition, err error) models.ModelOperationStatus {
	if err != nil {
		return models.ModelOperationFailed
	}
	switch disposition {
	case modelStopStopped:
		return models.ModelOperationCompleted
	case modelStopNotRunning:
		return models.ModelOperationNoOp
	default:
		return models.ModelOperationRejected
	}
}

func writeModelOperationReceipt(cmd *cobra.Command, receipt models.ModelOperationReceipt, format string) error {
	if format == "json" || format == "yaml" {
		return printOutput(cmd.OutOrStdout(), receipt, format)
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s:%d generation %s operation %s\n",
		receipt.Disposition, receipt.Node, receipt.Port, receipt.GenerationID, receipt.ID)
	return err
}

func modelStopExplanation(d modelStopDisposition) string {
	switch d {
	case modelStopNotRunning:
		return "no listener was running on that port"
	case modelStopManagedOwner:
		return "the process belongs to a managed deployment and requires its approved operation"
	case modelStopWrongOwner:
		return "the listener is not an axis-managed llama-server; refusing to kill it"
	case modelStopInspectionUnavailable:
		return "target ownership could not be verified"
	case modelStopGenerationMismatch:
		return "the process generation changed or was replaced; refusing to kill it"
	default:
		return string(d)
	}
}

func resolveFromDaemonCache(ctx context.Context, cacheAddr, nodeName string, targetCfg *config.NodeConfig) (models.NodeFacts, *config.NodeConfig, bool) {
	if cacheAddr == "" {
		cacheAddr = api.DefaultAddr()
	}
	snap, _, err := fetchModelInventorySnapshot(ctx, cacheAddr)
	if err != nil || snap == nil {
		return models.NodeFacts{}, nil, false
	}
	if nodeName == "" {
		localNF, ok := models.FindLocalNode(snap.Nodes)
		if !ok {
			return models.NodeFacts{}, nil, false
		}
		return localNF, targetCfg, true
	}
	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, nodeName)
	if err != nil {
		return models.NodeFacts{}, nil, false
	}
	return nf, cfgNode, true
}

func makeLocalNodeFacts(nodeName, role string) models.NodeFacts {
	localHostname, _ := os.Hostname()
	if nodeName == "" {
		if localHostname != "" {
			nodeName = localHostname
		} else {
			nodeName = "local"
		}
	}
	return models.NodeFacts{
		Name:     nodeName,
		Role:     role,
		Hostname: localHostname,
		Identity: &models.NodeIdentity{
			StableID: models.CurrentLocalStableID(),
		},
		Addresses: []models.NetworkAddress{
			{Address: "127.0.0.1", Scope: "loopback"},
		},
	}
}

// resolveModelStopTargetNode finds the node for a legacy --node/--port stop.
// The daemon cache is consulted first unless live is set; the fallback is live
// (local facts, or a fresh cluster snapshot for a remote node).
func resolveModelStopTargetNode(ctx context.Context, nodeName, cacheAddr string, live bool) (models.NodeFacts, *config.NodeConfig, error) {
	nodeName = strings.TrimSpace(nodeName)
	cfg, _ := loadModelConfig()

	var targetCfg *config.NodeConfig
	if cfg != nil {
		for i := range cfg.Nodes {
			if (nodeName == "" && cfg.Nodes[i].IsLocal()) || (nodeName != "" && cfg.Nodes[i].Name == nodeName) {
				targetCfg = &cfg.Nodes[i]
				break
			}
		}
	}
	if nodeName == "" && targetCfg != nil {
		nodeName = targetCfg.Name
	}

	if !live {
		if nf, cfgNode, ok := resolveFromDaemonCache(ctx, cacheAddr, nodeName, targetCfg); ok {
			return nf, cfgNode, nil
		}
	}

	isLocal := (targetCfg != nil && targetCfg.IsLocal()) ||
		nodeName == "" ||
		models.IsLocalTarget(nodeName, "") ||
		nodeName == "localhost" ||
		nodeName == "127.0.0.1"

	if isLocal {
		role := ""
		if targetCfg != nil {
			role = targetCfg.Role
		}
		return makeLocalNodeFacts(nodeName, role), targetCfg, nil
	}

	if nodeName == "" {
		return models.NodeFacts{}, nil, fmt.Errorf("node is required")
	}
	snap, err := loadModelSnapshot(ctx)
	if err != nil {
		return models.NodeFacts{}, nil, err
	}
	return resolveModelNodeFromSnapshot(snap, nodeName)
}

func resolveModelNodeFromSnapshot(snap *models.ClusterSnapshot, name string) (models.NodeFacts, *config.NodeConfig, error) {
	if snap == nil {
		return models.NodeFacts{}, nil, fmt.Errorf("no cluster snapshot")
	}
	var nf *models.NodeFacts
	nodes := models.CapacityView(snap.Nodes)
	for i := range nodes {
		if nodes[i].Name == name {
			nf = &nodes[i]
			break
		}
	}
	if nf == nil {
		return models.NodeFacts{}, nil, fmt.Errorf("node %s not in snapshot", name)
	}
	cfg, err := loadModelConfig()
	if err != nil {
		return *nf, nil, err
	}
	for i := range cfg.Nodes {
		if cfg.Nodes[i].Name == name {
			return *nf, &cfg.Nodes[i], nil
		}
	}
	if models.IsLocalNode(*nf) {
		return *nf, nil, nil
	}
	return *nf, nil, fmt.Errorf("node %s has no configuration entry", name)
}

type liveModelRunner struct{}

func (liveModelRunner) Start(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, plan modellife.StartPlan) error {
	if err := modellife.ExecArgvMatchesProfile(plan); err != nil {
		return err
	}
	if len(plan.Argv) == 0 {
		return fmt.Errorf("empty argv")
	}
	out, err := runOnNodeCapturing(ctx, node, cfgNode, shellStart(plan.Argv, plan.Port))
	if err == nil {
		return nil
	}
	// SSH separates stderr and the local executor combines it with stdout.
	// Only project known markers into the receipt, never shell source.
	for line := range strings.Lines(out) {
		switch strings.TrimSpace(line) {
		case "axis-start-result:weights":
			return startCheckError{"expected a readable regular file with GGUF magic", err}
		case "axis-start-result:server":
			return startCheckError{"llama-server executable unavailable", err}
		case "axis-start-result:nohup":
			return startCheckError{"nohup executable unavailable", err}
		}
	}
	return err
}

// The original transport error carries the full script. Retain its cause
// for errors.Is and errors.As without printing the script on refusal.
type startCheckError struct {
	reason string
	cause  error
}

func (e startCheckError) Error() string { return e.reason }
func (e startCheckError) Unwrap() error { return e.cause }

func (liveModelRunner) Stop(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, target modellife.StopTarget) (modelStopDisposition, error) {
	script := shellStopTarget(target)
	out, err := runOnNodeCapturing(ctx, node, cfgNode, script)
	return classifyModelStop(out, err)
}

func (liveModelRunner) Probe(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, port int) error {
	script := shellProbe(port)
	var last error
	for range 10 {
		if err := runOnNode(ctx, node, cfgNode, script); err == nil {
			return nil
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if last == nil {
		last = fmt.Errorf("probe failed")
	}
	return last
}

func (r liveModelRunner) Await(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, instance models.ModelInstance, opts modellife.AwaitOptions) (models.ModelOperationReceipt, error) {
	opts.ProbeFn = func(probeCtx context.Context) error {
		script := shellProbe(instance.Port)
		return runOnNode(probeCtx, node, cfgNode, script)
	}
	return modellife.AwaitInstance(ctx, instance, opts)
}

func (r liveModelRunner) Query(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, instance models.ModelInstance, req modellife.QueryRequest) (modellife.QueryResult, error) {
	start := time.Now()
	if models.IsLocalNode(node) {
		return queryLocalModel(ctx, node, cfgNode, instance, req)
	}
	script, err := shellQuery(instance.Port, req)
	if err != nil {
		return modellife.QueryResult{}, err
	}
	out, err := runOnNodeCapturing(ctx, node, cfgNode, script)
	if err != nil {
		return modellife.QueryResult{}, fmt.Errorf("remote query on %s:%d failed: %w (output: %s)", node.Name, instance.Port, err, strings.TrimSpace(out))
	}
	const maxResponseBytes = 10 * 1024 * 1024
	raw := []byte(out)
	if len(raw) > maxResponseBytes {
		raw = raw[:maxResponseBytes]
	}
	return modellife.ParseQueryResponse(raw, time.Since(start), fmt.Sprintf("%s:%d", node.Name, instance.Port))
}

func (liveModelRunner) Evict(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, targets []modellife.EvictTarget, mode modellife.EvictMode) (modellife.EvictResult, error) {
	script := modellife.BuildEvictShellScript(targets, mode)
	out, err := runOnNodeCapturing(ctx, node, cfgNode, script)
	if err != nil {
		return modellife.EvictResult{}, fmt.Errorf("evict on %s failed: %w (output: %s)", node.Name, err, strings.TrimSpace(out))
	}
	result, err := modellife.ParseEvictOutput(out)
	if err != nil {
		return modellife.EvictResult{}, fmt.Errorf("evict on %s: %w (output: %s)", node.Name, err, strings.TrimSpace(out))
	}
	return result, nil
}

func (liveModelRunner) Resume(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, receipt modellife.EvictionReceipt) error {
	script := modellife.BuildResumeShellScript(receipt)
	out, err := runOnNodeCapturing(ctx, node, cfgNode, script)
	if err != nil {
		return fmt.Errorf("resume on %s failed: %w (output: %s)", node.Name, err, strings.TrimSpace(out))
	}
	if !strings.Contains(out, modellife.EvictMarkerOk) {
		return fmt.Errorf("resume on %s did not emit confirmation marker (output: %s)", node.Name, strings.TrimSpace(out))
	}
	return nil
}

func shellQuery(port int, req modellife.QueryRequest) (string, error) {
	var messages []map[string]string
	if strings.TrimSpace(req.SystemPrompt) != "" {
		messages = append(messages, map[string]string{
			"role":    "system",
			"content": req.SystemPrompt,
		})
	}
	messages = append(messages, map[string]string{
		"role":    "user",
		"content": req.Prompt,
	})
	payload := map[string]any{
		"model":    req.Model,
		"messages": messages,
		"stream":   false,
	}
	if req.MaxTokens > 0 {
		payload["max_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(
		"curl -fsS -X POST http://127.0.0.1:%d/v1/chat/completions -H 'Content-Type: application/json' -d %s",
		port, shellQuote(string(body)),
	), nil
}

func shellStart(argv []string, port int) string {
	// ArgvFromProfile emits a fixed "-m path" prefix. Inspect that exact
	// argument on the target, including renamed JSON and symlink aliases.
	if len(argv) < 3 || argv[1] != "-m" {
		return "echo 'missing llama-server weights argument' >&2; exit 1"
	}
	check := "w=" + shellQuote(argv[2]) + `; if [ ! -f "$w" ] || ! magic=$(LC_ALL=C head -c 4 < "$w") || [ "$magic" != GGUF ]; then
    echo 'axis-start-result:weights'
    echo 'refusing llama-server input: expected a readable regular file with GGUF magic' >&2
    exit 1
fi
for tool in nohup ` + shellQuote(argv[0]) + `; do
    case "$tool" in
        */*) exe=$tool ;;
        *) exe=$(command -v "$tool") || exe='' ;;
    esac
    if [ ! -f "$exe" ] || [ ! -x "$exe" ]; then
        if [ "$tool" = nohup ]; then echo 'axis-start-result:nohup'; else echo 'axis-start-result:server'; fi
        exit 1
    fi
done; `
	return check + shellStartLabeled("llama-server", argv, port)
}

func shellStartLabeled(label string, argv []string, port int) string {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		quoted[i] = shellQuote(a)
	}
	return shellListenerLookup(port) + fmt.Sprintf(
		"if test -n \"$_axis_pids\"; then "+
			"echo \"refusing to start %s: port %d already has listener pid(s) $_axis_pids\" >&2; exit 1; fi; "+
			"nohup %s >/dev/null 2>&1 &",
		label, port, strings.Join(quoted, " "),
	)
}

func shellStopTarget(target modellife.StopTarget) string {
	pids := "$_axis_pids"
	processPreflight := "_axis_live_pids=''; for _axis_pid in $_axis_pids; do " +
		"if _axis_pid_is_unmanaged \"$_axis_pid\"; then _axis_live_pids=\"$_axis_live_pids $_axis_pid\"; fi; done; " +
		"_axis_pids=$_axis_live_pids; " +
		"if test -z \"$_axis_pids\"; then echo '" + modelStopMarker + "not_running'; exit 0; fi; "
	generationPreflight := ""
	if target.IsGenerationBound() {
		pids = strconv.Itoa(target.PID)
		processPreflight = ""
		generationPreflight = "_axis_pid_is_unmanaged " + pids + " || _axis_unknown_owner; "
	}
	unitCheck := modellife.LegacyUnitCheck(target.SupervisorType, target.SupervisorUnit)
	supervisor := ""
	scope := modellife.LegacySystemdScope(target.SupervisorType)
	if scope != "" && strings.TrimSpace(target.SupervisorUnit) != "" {
		unitCheck += "_axis_stop_unit=$_axis_native_id; "
		supervisor = modellife.LegacyUnitRecheck(scope, `"$_axis_stop_unit"`) +
			"if systemctl " + scope + " stop -- \"$_axis_stop_unit\" 2>/dev/null; then _axis_stopped=1; fi; "
	}
	ownerGuard := shellLlamaServerOwnerGuard(target.Port)
	if target.Engine == models.EngineMLX {
		ownerGuard = shellMLXOwnerGuard(target.Port)
	}
	// Target checks print their markers on stderr. The SSH executor returns
	// stdout only, so send stderr to stdout before any check runs.
	return "exec 2>&1; " + modellife.LegacyOwnershipGuard + unitCheck + shellListenerLookup(target.Port) +
		"if test -z \"$_axis_pids\"; then echo '" + modelStopMarker + "not_running'; exit 0; fi; " +
		processPreflight + ownerGuard + shellGenerationGuard(target) + generationPreflight +
		"_axis_stopped=0; " + supervisor +
		"for _axis_pid in " + pids + "; do if _axis_pid_is_unmanaged \"$_axis_pid\"; then kill -KILL \"$_axis_pid\" || exit $?; _axis_stopped=1; fi; done; " +
		"if [ \"$_axis_stopped\" = 1 ]; then echo '" + modelStopMarker + "stopped'; else echo '" + modelStopMarker + "not_running'; fi"
}

func shellGenerationGuard(target modellife.StopTarget) string {
	if !target.IsGenerationBound() {
		return ""
	}
	return fmt.Sprintf(
		"_axis_matched=false; "+
			"for _axis_pid in $_axis_pids; do "+
			"if test \"$_axis_pid\" = \"%d\"; then "+
			"_axis_start=$(ps -p \"$_axis_pid\" -o lstart= 2>/dev/null | awk '{$1=$1; print}' || echo \"\"); "+
			"if test \"$_axis_start\" = %s; then _axis_matched=true; break; fi; "+
			"fi; "+
			"done; "+
			"if test \"$_axis_matched\" != true; then "+
			"echo 'axis model generation mismatch: target pid or start time changed' >&2; "+
			"echo '"+modelStopMarker+"generation_mismatch' >&2; exit 1; fi; ",
		target.PID,
		shellQuote(target.ProcessStartToken),
	)
}

func shellLlamaListenerGuard(port int) string {
	return shellListenerLookup(port) + fmt.Sprintf(
		"if test -z \"$_axis_pids\"; then echo \"no listener on port %d\" >&2; exit 1; fi; ",
		port,
	) + shellLlamaServerOwnerGuard(port)
}

func shellProbe(port int) string {
	// A healthy llama-server may protect its model list. Only fall back to
	// that endpoint when /health is unsupported, never while loading.
	curl := fmt.Sprintf("curl -q --noproxy '*' -sS --max-time 5 -o /dev/null -w '%%{http_code}' http://127.0.0.1:%d", port)
	return shellLlamaListenerGuard(port) +
		"_axis_status=$(" + curl + "/health) || exit $?; " +
		"case \"$_axis_status\" in 404|405) _axis_status=$(" + curl + "/v1/models) || exit $?;; esac; " +
		"test \"$_axis_status\" = 200"
}

func shellMLXProbe(port int) string {
	return shellListenerLookup(port) + fmt.Sprintf(
		"if test -z \"$_axis_pids\"; then echo \"no listener on port %d\" >&2; exit 1; fi; ",
		port,
	) + shellMLXOwnerGuard(port) + fmt.Sprintf(
		"curl -fsS --max-time 5 http://127.0.0.1:%d/v1/models >/dev/null",
		port,
	)
}

func shellMLXOwnerGuard(port int) string {
	return fmt.Sprintf(
		"if ! command -v ps >/dev/null 2>&1; then echo 'axis model requires ps to verify process ownership' >&2; echo '"+modelStopMarker+"inspection_unavailable' >&2; exit 127; fi; "+
			"for _axis_pid in $_axis_pids; do "+
			"case \"$_axis_pid\" in ''|*[!0-9]*) echo \"refusing invalid listener pid $_axis_pid\" >&2; exit 1;; esac; "+
			"_axis_comm=$(ps -p \"$_axis_pid\" -o comm=) || exit $?; _axis_comm=${_axis_comm##*/}; "+
			"if test \"$_axis_comm\" = mlx_lm.server; then continue; fi; "+
			"_axis_args=$(ps -p \"$_axis_pid\" -o args=) || exit $?; "+
			"if printf '%%s\\n' \"$_axis_args\" | awk 'BEGIN{ok=0} {for(i=1;i<NF;i++) if($i==\"-m\" && $(i+1)==\"mlx_lm.server\") ok=1} END{exit ok?0:1}'; then continue; fi; "+
			// Entry-point form: argv[0] is an mlx_lm.server script, or a Python
			// interpreter (macOS framework builds report comm as Python) whose
			// script argument is mlx_lm.server. Only those positions count; an
			// unrelated argument that merely ends in mlx_lm.server does not.
			"if printf '%%s\\n' \"$_axis_args\" | awk '{n=split($1,a,\"/\"); b=a[n]; if(b==\"mlx_lm.server\") exit 0; if(b ~ /^[Pp]ython[0-9.]*$/ && NF>=2){m=split($2,c,\"/\"); if(c[m]==\"mlx_lm.server\") exit 0} exit 1}'; then continue; fi; "+
			"echo \"refusing port %d: pid $_axis_pid is $_axis_comm, not mlx_lm.server\" >&2; echo '"+modelStopMarker+"wrong_owner' >&2; exit 1; "+
			"done; ",
		port,
	)
}

const (
	llamaSampleRAMPrefix  = "axis-llama-sample:ram "
	llamaSampleVRAMPrefix = "axis-llama-sample:vram "
	llamaSampleRAMFailed  = "axis-llama-sample:ram-failed"
)

func shellLlamaServerSample(port int, deviceIndex *int) string {
	script := shellListenerLookup(port) + shellLlamaServerOwnerGuard(port) +
		`if test -z "$_axis_pids"; then echo '` + llamaSampleRAMFailed + `' >&2; exit 1; fi; ` +
		`_axis_peak=0; _axis_any=0; ` +
		`for _axis_pid in $_axis_pids; do ` +
		`_axis_rss=$(ps -p "$_axis_pid" -o rss=) || { echo '` + llamaSampleRAMFailed + `' >&2; exit 1; }; ` +
		`_axis_mib=$((_axis_rss / 1024)); ` +
		`if test "$_axis_mib" -gt "$_axis_peak"; then _axis_peak=$_axis_mib; fi; ` +
		`_axis_any=1; ` +
		`done; ` +
		`if test "$_axis_any" != 1; then echo '` + llamaSampleRAMFailed + `' >&2; exit 1; fi; ` +
		`echo "` + llamaSampleRAMPrefix + `$_axis_peak"; `
	if deviceIndex == nil {
		return script
	}
	return script + fmt.Sprintf(`_axis_want=%d; `, *deviceIndex) +
		`_axis_smi=$(nvidia-smi --query-gpu=index,memory.used --format=csv,noheader,nounits 2>/dev/null) || _axis_smi=""; ` +
		`_axis_used=$(printf '%s\n' "$_axis_smi" | awk -F, -v want="$_axis_want" '{ idx=$1; gsub(/ /, "", idx); used=$2; gsub(/ /, "", used); if (idx == want && used ~ /^[0-9]+$/) { print used; exit } }'); ` +
		`if test -n "$_axis_used"; then echo "` + llamaSampleVRAMPrefix + `$_axis_used"; fi; `
}

func parseLlamaServerSample(out string) (ram int64, ramOK bool, vram int64, vramOK bool) {
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, llamaSampleRAMPrefix):
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, llamaSampleRAMPrefix)), 10, 64)
			if err == nil && n >= 0 {
				ram, ramOK = n, true
			}
		case strings.HasPrefix(line, llamaSampleVRAMPrefix):
			n, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, llamaSampleVRAMPrefix)), 10, 64)
			if err == nil && n >= 0 {
				vram, vramOK = n, true
			}
		}
	}
	return ram, ramOK, vram, vramOK
}

func shellLlamaServerOwnerGuard(port int) string {
	return fmt.Sprintf(
		"if ! command -v ps >/dev/null 2>&1; then echo 'axis model requires ps to verify process ownership' >&2; echo '"+modelStopMarker+"inspection_unavailable' >&2; exit 127; fi; "+
			"for _axis_pid in $_axis_pids; do "+
			"case \"$_axis_pid\" in ''|*[!0-9]*) echo \"refusing invalid listener pid $_axis_pid\" >&2; exit 1;; esac; "+
			"_axis_cmd=$(ps -p \"$_axis_pid\" -o comm=) || exit $?; _axis_cmd=${_axis_cmd##*/}; "+
			"if test \"$_axis_cmd\" != llama-server; then "+
			"echo \"refusing port %d: pid $_axis_pid is $_axis_cmd, not llama-server\" >&2; echo '"+modelStopMarker+"wrong_owner' >&2; exit 1; fi; "+
			"done; ",
		port,
	)
}

func shellListenerLookup(port int) string {
	return fmt.Sprintf(
		"if command -v fuser >/dev/null 2>&1; then "+
			"_axis_pids=$(fuser %d/tcp 2>/dev/null); _axis_rc=$?; "+
			"elif command -v lsof >/dev/null 2>&1; then "+
			"_axis_pids=$(lsof -nP -tiTCP:%d -sTCP:LISTEN); _axis_rc=$?; "+
			"else echo 'axis model requires fuser or lsof to inspect port ownership' >&2; echo '"+modelStopMarker+"inspection_unavailable' >&2; exit 127; fi; "+
			"if test \"$_axis_rc\" -gt 1; then exit \"$_axis_rc\"; fi; "+
			"true; ",
		port, port,
	)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func runOnNode(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, script string) error {
	_, err := runOnNodeCapturing(ctx, node, cfgNode, script)
	return err
}

// runNodeScript is the local-or-SSH seam for Ollama and MLX. Tests replace it.
// llama-server start and stop keep calling runOnNodeCapturing directly.
var runNodeScript = runOnNodeCapturing

// runLlamaServerSample is the post-probe RSS seam. Production calls
// runOnNodeCapturing, so a remote node is sampled over its SSH session and a
// local node is sampled with the local executor. Tests replace it.
var runLlamaServerSample = runOnNodeCapturing

func recordLlamaServerObservation(ctx context.Context, cmd *cobra.Command, node models.NodeFacts, cfgNode *config.NodeConfig, plan modellife.StartPlan, startedAt time.Time) string {
	modelName := llamaServerObservationModelName(plan.Weights)
	obs := models.ExecutionObservation{
		Scope: models.ObservationScope{
			Node:      plan.Node,
			Workload:  models.ClassLlamaServer,
			Backend:   "llama.cpp",
			Tool:      "llama-server",
			ModelName: modelName,
		},
		ObservedAt:    time.Now().UTC(),
		SampleCount:   1,
		LastSuccess:   true,
		WallTimeMS:    observationWallMS(time.Since(startedAt)),
		ModelName:     modelName,
		ContextTokens: copyOptionalInt(plan.Profile.ContextTokens),
		DeviceIndex:   copyOptionalInt(plan.Profile.DeviceIndex),
	}
	warning := ""
	out, err := runLlamaServerSample(ctx, node, cfgNode, shellLlamaServerSample(plan.Port, plan.Profile.DeviceIndex))
	if err != nil {
		warning = "llama-server RSS sample failed"
	} else {
		ram, ramOK, vram, vramOK := parseLlamaServerSample(out)
		if !ramOK {
			warning = "llama-server RSS sample failed"
		} else {
			obs.ObservedRSSMB = ram
			if plan.Profile.DeviceIndex != nil && vramOK {
				obs.ObservedVRAMMB = vram
			}
		}
	}
	if err := state.Update(func(latest *state.ClusterState) error {
		latest.RecordObservation(obs)
		return nil
	}); err != nil && cmd != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "warning: execution observation persistence failed: %v\n", err)
	}
	return warning
}

func observationWallMS(elapsed time.Duration) int64 {
	if elapsed <= 0 {
		return 1
	}
	if ms := elapsed.Milliseconds(); ms > 0 {
		return ms
	}
	return 1
}

func copyOptionalInt(v *int) *int {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

func llamaServerObservationModelName(weights string) string {
	weights = strings.TrimSpace(weights)
	if weights == "" || weights == "." {
		return ""
	}
	base := path.Base(weights)
	if base == "." || base == "/" {
		return ""
	}
	return base
}

func applyLlamaServerObservedExclusions(plan *modelplan.ModelPlacementPlan, snap *models.ClusterSnapshot, st *state.ClusterState) {
	if plan == nil || snap == nil || st == nil {
		return
	}
	modelName := llamaServerObservationModelName(plan.Spec.WeightsPath)
	kept := make([]modelplan.ModelCandidateScore, 0, len(plan.Candidates))
	for _, cand := range plan.Candidates {
		node, ok := modelSnapshotNode(snap, cand.Node)
		if ok {
			if reason, blocked := placement.LlamaServerObservedExclusion(node, modelName, st); blocked {
				plan.Excluded = append(plan.Excluded, modelplan.ModelExcludedCandidate{
					Node:    cand.Node,
					Reasons: []string{reason},
				})
				continue
			}
		}
		kept = append(kept, cand)
	}
	plan.Candidates = kept
	sort.Slice(plan.Excluded, func(i, j int) bool {
		return plan.Excluded[i].Node < plan.Excluded[j].Node
	})
	if len(plan.Candidates) == 0 {
		plan.BestCandidate = ""
		plan.Selected = nil
		return
	}
	plan.BestCandidate = plan.Candidates[0].Node
	plan.Selected = nil
	for i := range snap.Nodes {
		if snap.Nodes[i].Name == plan.BestCandidate {
			selected := models.NewPlanProfile(snap.Nodes[i], plan.Spec, plan.TargetPort, plan.PublicationID)
			plan.Selected = &selected
			return
		}
	}
}

func modelSnapshotNode(snap *models.ClusterSnapshot, name string) (models.NodeFacts, bool) {
	if snap == nil {
		return models.NodeFacts{}, false
	}
	for i := range snap.Nodes {
		if snap.Nodes[i].Name == name {
			return snap.Nodes[i], true
		}
	}
	return models.NodeFacts{}, false
}

func mlxImportObserved(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig) (bool, error) {
	for _, tool := range node.Tools {
		if strings.EqualFold(tool.Name, models.ToolMLXServer) {
			return false, nil
		}
	}
	python := ""
	for _, tool := range node.Tools {
		if strings.EqualFold(tool.Name, "python3") && strings.TrimSpace(tool.Path) != "" {
			python = tool.Path
			break
		}
	}
	if python == "" {
		return false, nil
	}
	script := shellQuote(python) + " -c " + shellQuote("import mlx_lm") + " >/dev/null 2>&1 && echo axis-mlx-import:ok || echo axis-mlx-import:missing"
	out, err := runNodeScript(ctx, node, cfgNode, script)
	if err != nil {
		return false, err
	}
	return strings.Contains(out, "axis-mlx-import:ok"), nil
}

func probeMLXServer(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, port int) error {
	script := shellMLXProbe(port)
	var last error
	for range 10 {
		if _, err := runNodeScript(ctx, node, cfgNode, script); err == nil {
			return nil
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if last == nil {
		last = fmt.Errorf("probe failed")
	}
	return last
}

func placeMLXModel(ctx context.Context, cmd *cobra.Command, node models.NodeFacts, cfgNode *config.NodeConfig, profile models.ModelRunProfile, source string, snap *models.ClusterSnapshot, startedAt time.Time, format string) error {
	if err := profile.Validate(); err != nil {
		return err
	}
	if len(profile.Refusals) > 0 {
		return fmt.Errorf("%s", strings.Join(profile.Refusals, "; "))
	}
	importOK, importErr := mlxImportObserved(ctx, node, cfgNode)
	if importErr != nil {
		return importErr
	}
	argv, err := modellife.MLXArgv(node, profile, importOK)
	if err != nil {
		return err
	}
	volume, _ := models.NamedLocalVolume(node, profile.MLXModel)
	dev := models.ObserveLaunchDevice(node)
	receipt := models.ModelOperationReceipt{
		Schema:         "axis.model-operation/v1",
		ID:             models.GenerateID("mo"),
		Action:         models.ModelOperationStart,
		Status:         models.ModelOperationCompleted,
		Disposition:    "started",
		Node:           node.Name,
		Engine:         models.EngineMLX,
		Port:           profile.Port,
		Model:          path.Base(profile.MLXModel),
		Weights:        profile.MLXModel,
		Volume:         volume,
		Executable:     argv[0],
		SnapshotSource: source,
		StartedAt:      startedAt,
		CompletedAt:    time.Now().UTC(),
		DeviceKind:     dev.Kind,
		PortSource:     profile.PortSource,
	}
	if snap != nil {
		receipt.SnapshotAt = snap.Timestamp
		if snap.Publication != nil {
			receipt.PublicationID = snap.Publication.ID
		}
	}
	script := shellStartLabeled("mlx_lm.server", argv, profile.Port)
	if err := checkModelLaunchEvidence(node, "start"); err != nil {
		return err
	}
	if _, startErr := runNodeScript(ctx, node, cfgNode, script); startErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = startErr.Error()
		receipt.CompletedAt = time.Now().UTC()
		_ = writeModelStartReceipt(cmd, receipt, format)
		return fmt.Errorf("mlx start failed: %w", startErr)
	}
	if probeErr := probeMLXServer(ctx, node, cfgNode, profile.Port); probeErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = probeErr.Error()
		receipt.CompletedAt = time.Now().UTC()
		_ = writeModelStartReceipt(cmd, receipt, format)
		return fmt.Errorf("started but probe failed: %w", probeErr)
	}
	receipt.CompletedAt = time.Now().UTC()
	if writeErr := writeModelStartReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	cacheAddr, _ := cmd.Flags().GetString("cache-addr")
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func placeOllamaModel(ctx context.Context, cmd *cobra.Command, node models.NodeFacts, cfgNode *config.NodeConfig, profile models.ModelRunProfile, source string, snap *models.ClusterSnapshot, startedAt time.Time, format string) error {
	if err := profile.Validate(); err != nil {
		return err
	}
	if len(profile.Refusals) > 0 {
		return fmt.Errorf("%s", strings.Join(profile.Refusals, "; "))
	}
	if err := modellife.OllamaServerReady(node); err != nil {
		return err
	}
	script, err := modellife.OllamaLoadScript(profile.OllamaModel, profile.OllamaKeepAlive, profile.OllamaNumCtx)
	if err != nil {
		return err
	}
	if err := checkModelLaunchEvidence(node, "start"); err != nil {
		return err
	}
	out, runErr := runNodeScript(ctx, node, cfgNode, script)
	receipt := models.ModelOperationReceipt{
		Schema:      "axis.model-operation/v1",
		ID:          models.GenerateID("mo"),
		Action:      models.ModelOperationStart,
		Status:      models.ModelOperationCompleted,
		Disposition: "placed",
		Node:        node.Name,
		Engine:      models.EngineOllama,
		Model:       profile.OllamaModel,
		StartedAt:   startedAt,
		CompletedAt: time.Now().UTC(),
	}
	if snap != nil {
		receipt.SnapshotSource = source
		receipt.SnapshotAt = snap.Timestamp
		if snap.Publication != nil {
			receipt.PublicationID = snap.Publication.ID
		}
	}
	if runErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = runErr.Error()
		_ = writeModelStartReceipt(cmd, receipt, format)
		return fmt.Errorf("ollama place failed: %w", runErr)
	}
	listed, parseErr := modellife.OllamaPSHasModel(out, profile.OllamaModel)
	if parseErr != nil || !listed {
		msg := "ollama /api/ps did not list the model"
		if parseErr != nil {
			msg = parseErr.Error()
		}
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = msg
		_ = writeModelStartReceipt(cmd, receipt, format)
		return fmt.Errorf("%s", msg)
	}
	if writeErr := writeModelStartReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	cacheAddr, _ := cmd.Flags().GetString("cache-addr")
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func runOllamaModelStop(ctx context.Context, cmd *cobra.Command, nodeName, modelName, cacheAddr, format string, live bool) error {
	startedAt := time.Now().UTC()
	snap, _, err := loadModelCommandSnapshot(ctx, live, cacheAddr, "stop", false)
	if err != nil {
		return err
	}
	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, nodeName)
	if err != nil {
		return err
	}
	unloadErr := runOllamaUnload(ctx, nf, cfgNode, modelName)
	receipt := models.ModelOperationReceipt{
		Schema:      "axis.model-operation/v1",
		ID:          models.GenerateID("mo"),
		Action:      models.ModelOperationStop,
		Status:      models.ModelOperationCompleted,
		Disposition: "unloaded",
		Node:        nf.Name,
		Engine:      models.EngineOllama,
		Model:       modelName,
		StartedAt:   startedAt,
		CompletedAt: time.Now().UTC(),
	}
	if unloadErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = unloadErr.Error()
	}
	if writeErr := writeModelOperationReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	if unloadErr != nil {
		return unloadErr
	}
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func stopOllamaGeneration(ctx context.Context, cmd *cobra.Command, snap *models.ClusterSnapshot, instance *models.ModelInstance, cacheAddr, format string, startedAt time.Time) error {
	nf, cfgNode, err := resolveModelNodeFromSnapshot(snap, instance.Node)
	if err != nil {
		return err
	}
	unloadErr := runOllamaUnload(ctx, nf, cfgNode, instance.Model)
	receipt := models.ModelOperationReceipt{
		Schema:       "axis.model-operation/v1",
		ID:           models.GenerateID("mo"),
		Action:       models.ModelOperationStop,
		Status:       models.ModelOperationCompleted,
		Disposition:  "unloaded",
		InstanceID:   instance.ID,
		GenerationID: instance.GenerationID,
		Node:         instance.Node,
		Engine:       models.EngineOllama,
		Model:        instance.Model,
		StartedAt:    startedAt,
		CompletedAt:  time.Now().UTC(),
	}
	if unloadErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "failed"
		receipt.Error = unloadErr.Error()
	}
	if writeErr := writeModelOperationReceipt(cmd, receipt, format); writeErr != nil {
		return writeErr
	}
	if unloadErr != nil {
		return unloadErr
	}
	warnModelDaemonRefresh(ctx, cmd, cacheAddr, "manual")
	return nil
}

func runOllamaUnload(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, modelName string) error {
	if err := modellife.OllamaServerReady(node); err != nil {
		return err
	}
	script, err := modellife.OllamaUnloadScript(modelName)
	if err != nil {
		return err
	}
	out, err := runNodeScript(ctx, node, cfgNode, script)
	if err != nil {
		return fmt.Errorf("ollama unload failed: %w", err)
	}
	listed, err := modellife.OllamaPSHasModel(out, modelName)
	if err != nil {
		return err
	}
	if listed {
		return fmt.Errorf("ollama /api/ps still lists %s", modelName)
	}
	return nil
}

// runOnNodeCapturing is runOnNode that also returns the command output, so
// callers can read a result marker the script emitted. Both transports return
// combined output, including on failure.
func runOnNodeCapturing(ctx context.Context, node models.NodeFacts, cfgNode *config.NodeConfig, script string) (string, error) {
	if models.IsLocalNode(node) {
		ex := transport.NewLocalExecutor()
		return ex.Run(ctx, script)
	}
	if cfgNode == nil {
		return "", fmt.Errorf("node %s has no configuration entry", node.Name)
	}
	spec := cfgNode.SSHDialSpec()
	ex := transport.NewSSHExecutorFromDial(spec.Host, spec.Port, spec.User, spec.DialTimeoutSec, spec.Fallbacks)
	defer ex.Close()
	if err := ex.Connect(ctx); err != nil {
		return "", err
	}
	return ex.Run(ctx, script)
}

// modelStopDisposition is the observed outcome of a stop request. Only
// modelStopStopped is a successful lifecycle transition; the others describe
// states where nothing was stopped, and must not be reported as success.
type modelStopDisposition string

const (
	modelStopStopped               modelStopDisposition = "stopped"
	modelStopNotRunning            modelStopDisposition = "not_running"
	modelStopManagedOwner          modelStopDisposition = "managed_owner"
	modelStopWrongOwner            modelStopDisposition = "wrong_owner"
	modelStopInspectionUnavailable modelStopDisposition = "inspection_unavailable"
	modelStopGenerationMismatch    modelStopDisposition = "generation_mismatch"
)

// modelStopMarker is emitted by the stop script so the outcome survives both
// the local and SSH transports, neither of which exposes a portable exit
// status to the caller.
const modelStopMarker = "axis-stop-result:"

// classifyModelStop maps script output and error into a typed disposition.
// A missing marker with no error is treated as stopped only when the script
// said so; an unrecognized success is an error, never an assumed success.
func classifyModelStop(out string, err error) (modelStopDisposition, error) {
	switch {
	case strings.Contains(out, modellife.LegacyManagedOwnerMarker):
		return modelStopManagedOwner, nil
	case strings.Contains(out, modellife.LegacyOwnershipUnknownMarker),
		strings.Contains(out, modelStopMarker+string(modelStopInspectionUnavailable)):
		return modelStopInspectionUnavailable, nil
	case strings.Contains(out, modelStopMarker+string(modelStopWrongOwner)):
		return modelStopWrongOwner, nil
	case strings.Contains(out, modelStopMarker+string(modelStopGenerationMismatch)):
		return modelStopGenerationMismatch, nil
	case strings.Contains(out, modelStopMarker+string(modelStopNotRunning)):
		return modelStopNotRunning, nil
	case strings.Contains(out, modelStopMarker+string(modelStopStopped)):
		return modelStopStopped, nil
	}
	if err != nil {
		if output := strings.TrimSpace(out); output != "" {
			return "", fmt.Errorf("%w (output: %s)", err, output)
		}
		return "", err
	}
	return "", fmt.Errorf("model stop produced no recognizable result marker")
}

func rejectModelStart(
	cmd *cobra.Command,
	snap *models.ClusterSnapshot,
	source string,
	nf models.NodeFacts,
	profile models.ModelRunProfile,
	deviceIdx *int,
	startedAt time.Time,
	disposition, errMsg, exitMsg, format string,
) error {
	receipt := models.ModelOperationReceipt{
		Schema:         "axis.model-operation/v1",
		ID:             models.GenerateID("mo"),
		Action:         models.ModelOperationStart,
		Status:         models.ModelOperationRejected,
		Disposition:    disposition,
		Node:           nf.Name,
		Engine:         profile.Engine,
		Port:           profile.Port,
		DeviceIndex:    deviceIdx,
		SnapshotSource: source,
		SnapshotAt:     snap.Timestamp,
		StartedAt:      startedAt,
		CompletedAt:    time.Now().UTC(),
		Error:          errMsg,
	}
	if snap.Publication != nil {
		receipt.PublicationID = snap.Publication.ID
	}
	_ = writeModelStartReceipt(cmd, receipt, format)
	return ExitCodeError{
		Code:    ExitErrCommandFail,
		Message: exitMsg,
	}
}

func findResidentGPUConflict(nf models.NodeFacts) (int, models.ResidentModel, bool) {
	// The argv does not restrict visible devices: --main-gpu alone does not
	// isolate a launch. Any observed resident GPU can therefore overlap it.
	for _, res := range nf.ResidentModels {
		if len(res.GPUIndices) > 0 {
			return res.GPUIndices[0], res, true
		}
	}
	return 0, models.ResidentModel{}, false
}
