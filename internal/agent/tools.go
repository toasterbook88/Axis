package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/chat"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/knowledge"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/placement"
	"github.com/toasterbook88/axis/internal/procutil"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/safety"
)

// ToolRegistry maps tool names to their definitions and executors.
type ToolRegistry struct {
	defs      []chat.ToolDef
	executors map[string]ToolExecutor
	// todos is the session-scoped todo list, owned by the registry so the
	// todo tool persists state across turns without external plumbing.
	todos *todoStore
	// checkpoints snapshots file content before each mutation so undo_last
	// and review_changes can recover prior state within a session.
	checkpoints *checkpointer
	scope       ToolScope
	// extraAllowed grants visibility to dynamically registered tool names
	// (session-added tools, test probes) on top of the static scope lists.
	extraAllowed map[string]bool
	// mcpAutoApproved holds the mcp_<server>_<tool> names the operator listed
	// in mcp_servers.<server>.auto_approve_tools. Only these external tools
	// skip confirmation.
	mcpAutoApproved map[string]bool
	// mcpServers maps registered mcp_<server>_<tool> names back to their source
	// server key without ambiguous underscore splitting.
	mcpServers map[string]string
	// withheld names tools this registry never offers, whatever the scope.
	// A sub-agent at the nesting cap withholds spawn_subagent so its prompt
	// agrees with the depth check in dispatchSubagent.
	withheld map[string]bool
	// child marks a sub-agent's registry. Its tool list tells the model to
	// report a needed mode in its answer instead of asking the operator.
	child bool
	// eagerAllowlist holds normalized non-empty tool names that remain eager in
	// Defs() when set. nil means default deferral (mcp_* deferred and the
	// deferredBuiltin set; other built-ins eager).
	eagerAllowlist map[string]bool
	// disableDeferral forces all permitted non-bridge tools into Defs() and omits
	// the tool_search/tool_call bridge, taking precedence over eagerAllowlist.
	disableDeferral bool
	// resultCapBytes mirrors Conversation's RoleTool byte cap for schema and file pagination.
	resultCapBytes int
	// consultResolver resolves consult_model's seat argument. Nil means the
	// tool returns an error and does not call a backend.
	consultResolver ConsultResolver
}

// mcpAutoApprovedTool reports whether name is an external MCP tool the
// operator allowlisted for calls without confirmation.
func (r *ToolRegistry) mcpAutoApprovedTool(name string) bool {
	return r != nil && r.mcpAutoApproved[name]
}

// ToolExecutor runs a tool and returns its string result.
type ToolExecutor func(ctx context.Context, args json.RawMessage) (string, error)

// ShellRunner executes an approved shell command and returns the tool-visible
// output. CLI callers can route this through guarded AXIS execution.
type ShellRunner func(context.Context, string) (string, error)

// NewToolRegistry creates the default set of agent tools.
func NewToolRegistry(tc *ToolContext) *ToolRegistry {
	r := &ToolRegistry{executors: make(map[string]ToolExecutor), todos: newTodoStore(), checkpoints: newCheckpointer(), scope: ScopeObserve}
	r.registerStatus(tc)
	r.registerFacts(tc)
	r.registerModels(tc)
	r.registerPlace(tc)
	r.registerSummary(tc)
	r.registerReservations(tc)
	r.registerTerminalTools()
	r.registerReadFile()
	r.registerWriteFile()
	r.registerEditFile()
	r.registerMultiEdit()
	r.registerListDirectory()
	r.registerGrepSearch()
	r.registerShell()
	r.registerGitTools()
	r.registerRemoteExecutionTool()
	r.registerSubAgent()
	r.registerRunOnNode(tc)
	r.registerRemoteReadFile(tc)
	r.registerRemoteGrep(tc)
	r.registerRemoteList(tc)
	r.registerFleetExec(tc)
	r.registerRemoteWriteFile(tc)
	r.registerRemoteTailLogs(tc)
	r.registerTodo(r.todos)
	r.registerUndoLast()
	r.registerReviewChanges()
	r.registerWebFetch()
	r.registerWebSearch()
	r.registerSymbolSearch()
	r.registerBackgroundTools()
	r.registerSessionBranchTools()
	r.registerDeferredBridgeTools()
	r.registerConsultModel()
	return r
}

// SetScope changes which registered tools Defs and Execute will offer.
// The default is observe.
func (r *ToolRegistry) SetScope(scope ToolScope) {
	if scope == "" {
		scope = ScopeObserve
	}
	r.scope = scope
}

// SetEagerTools sets an allowlist of tool names kept eager in Defs(). Trims
// whitespace and drops empty names so blank input preserves default MCP-only
// deferral mode. Fails closed: unlisted scope-prohibited tools remain hidden.
func (r *ToolRegistry) SetEagerTools(names []string) {
	if r == nil {
		return
	}
	r.eagerAllowlist = normalizeToolNames(names)
}

// SetDisableDeferral toggles whether all permitted non-bridge tools remain
// eager in Defs() (taking precedence over SetEagerTools).
func (r *ToolRegistry) SetDisableDeferral(disable bool) {
	if r == nil {
		return
	}
	r.disableDeferral = disable
}

// SetResultCapBytes sets the output byte budget for tool_search and read_file. Non-positive values
// use chat.ToolResultCap(0).
func (r *ToolRegistry) SetResultCapBytes(limit int) {
	if r == nil {
		return
	}
	r.resultCapBytes = limit
}

func (r *ToolRegistry) toolResultCapBytes() int {
	if r != nil && r.resultCapBytes > 0 {
		return r.resultCapBytes
	}
	return chat.ToolResultCap(0)
}

// allowExtra grants visibility for a dynamically registered tool that is
// not in the static scope lists (session-added tools, test probes). It
// survives scope changes but cannot override the never set, and cannot
// elevate exec-tier tools outside ScopeExec.
func (r *ToolRegistry) allowExtra(name string) {
	if r.extraAllowed == nil {
		r.extraAllowed = make(map[string]bool)
	}
	r.extraAllowed[name] = true
}

func (r *ToolRegistry) extraVisible(name string) bool {
	if r.extraAllowed == nil {
		return false
	}
	_, registered := r.executors[name]
	return r.extraAllowed[name] && registered
}

func (r *ToolRegistry) callableNonBridge(name string) bool {
	if r == nil {
		return false
	}
	return r.callableNonBridgeInScope(name, r.scope)
}

func (r *ToolRegistry) callableNonBridgeInScope(name string, scope ToolScope) bool {
	if r == nil || name == "" || r.withheld[name] || neverTool(name) || name == "axis_summary" || isBridgeTool(name) {
		return false
	}
	// A registry with no resolver cannot reach a seat. Advertise the tool
	// only where the command wired one, so a child or library caller never
	// sees a tool whose every call would fail.
	if name == consultModelTool && r.consultResolver == nil {
		return false
	}
	if execTool(name) && scope != ScopeExec {
		return false
	}
	if scope != ScopeCluster && r.extraVisible(name) {
		return true
	}
	return toolVisible(name, scope)
}

func (r *ToolRegistry) eager(name string) bool {
	if r == nil || r.scope == ScopeCluster || r.disableDeferral {
		return true
	}
	if len(r.eagerAllowlist) > 0 {
		return r.eagerAllowlist[name]
	}
	if deferredBuiltin(name) {
		return false
	}
	return !isExternalMCPTool(name)
}

func (r *ToolRegistry) hasDeferredTools() bool {
	if r == nil || r.scope == ScopeCluster || r.disableDeferral {
		return false
	}
	for _, def := range r.defs {
		name := def.Function.Name
		if r.callableNonBridge(name) && !r.eager(name) {
			return true
		}
	}
	return false
}

// IsDeferred reports whether name is callable in the current scope and
// currently withheld from Defs() behind the tool_search/tool_call bridge.
func (r *ToolRegistry) IsDeferred(name string) bool {
	return r != nil && r.callableNonBridge(name) && !r.eager(name)
}

func (r *ToolRegistry) registeredNames() []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.defs))
	for _, def := range r.defs {
		out = append(out, def.Function.Name)
	}
	return out
}

func (r *ToolRegistry) callableNonBridgeNames() []string {
	if r == nil {
		return nil
	}
	var out []string
	for _, def := range r.defs {
		if r.callableNonBridge(def.Function.Name) {
			out = append(out, def.Function.Name)
		}
	}
	return out
}

func (r *ToolRegistry) callableEntryMap() map[string]ToolCatalogEntry {
	out := make(map[string]ToolCatalogEntry)
	if r == nil {
		return out
	}
	for _, def := range r.defs {
		name := def.Function.Name
		if r.callableNonBridge(name) {
			out[name] = ToolCatalogEntry{Def: def, Deferred: !r.eager(name)}
		}
	}
	return out
}

// CatalogEntries returns every visible tool definition (both eager and
// deferred, plus the bridge pair when active) in deterministic order.
func (r *ToolRegistry) CatalogEntries() []ToolCatalogEntry {
	if r == nil {
		return nil
	}
	bridgeActive := r.hasDeferredTools()
	out := make([]ToolCatalogEntry, 0, len(r.defs))
	var bridges []chat.ToolDef
	for _, def := range r.defs {
		name := def.Function.Name
		if isBridgeTool(name) {
			if bridgeActive {
				bridges = append(bridges, def)
			}
			continue
		}
		if r.callableNonBridge(name) {
			out = append(out, ToolCatalogEntry{Def: def, Deferred: !r.eager(name)})
		}
	}
	for _, b := range bridges {
		out = append(out, ToolCatalogEntry{Def: b, Deferred: false})
	}
	return out
}

// DeferredCatalogEntries returns sorted catalog entries for all permitted tools
// withheld behind the deferred bridge in the current scope.
func (r *ToolRegistry) DeferredCatalogEntries() []ToolCatalogEntry {
	if r == nil || r.scope == ScopeCluster || r.disableDeferral {
		return nil
	}
	var out []ToolCatalogEntry
	for _, def := range r.defs {
		name := def.Function.Name
		if r.callableNonBridge(name) && !r.eager(name) {
			out = append(out, ToolCatalogEntry{Def: def, Deferred: true})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Def.Function.Name < out[j].Def.Function.Name
	})
	return out
}

// Defs returns the eager tool definitions sent on model requests in the current scope.
func (r *ToolRegistry) Defs() []chat.ToolDef {
	if r == nil {
		return nil
	}
	out := make([]chat.ToolDef, 0, len(r.defs))
	for _, entry := range r.CatalogEntries() {
		if !entry.Deferred {
			out = append(out, entry.Def)
		}
	}
	return out
}

// visible reports whether the model may call name in the current scope.
// Never-set, dropped names, and exec-tier tools outside ScopeExec deny
// before any dynamic extra grant applies.
func (r *ToolRegistry) visible(name string) bool {
	if isBridgeTool(name) {
		return r.hasDeferredTools()
	}
	return r.callableNonBridge(name)
}

// visibleUnderFull reports whether --autonomy full (ScopeExec) would let
// the model call name.
func (r *ToolRegistry) visibleUnderFull(name string) bool {
	if r == nil || name == "" || r.withheld[name] || neverTool(name) || name == "axis_summary" || isBridgeTool(name) {
		return false
	}
	if _, ok := r.executors[name]; !ok {
		return false
	}
	return r.callableNonBridgeInScope(name, ScopeExec)
}

// Visible reports whether the model may call name in the current scope.
func (r *ToolRegistry) Visible(name string) bool {
	if r == nil {
		return false
	}
	return r.visible(name)
}

// Execute dispatches a registered tool. Model-facing calls go through
// Agent dispatch, which rejects names that are not Visible. Operator
// surfaces (slash commands, harness scripts) may call scope-hidden tools
// here, but the never set denies unconditionally.
func (r *ToolRegistry) Execute(ctx context.Context, name string, args json.RawMessage) (string, error) {
	// The never set denies unconditionally — no scope grant, no direct
	// surface, no child run can reach these executors.
	if neverTool(name) {
		return "", fmt.Errorf("tool %q not available in this mode", name)
	}
	exec, ok := r.executors[name]
	if !ok {
		return "", fmt.Errorf("unknown tool %q — available tools: %s", name, r.visibleNames())
	}
	switch name {
	case "write_file", "edit_file", "multi_edit", "undo_last":
		fileEditMu.Lock()
		defer fileEditMu.Unlock()
	}
	return exec(ctx, args)
}

// fileEditMu serializes the tools that read a local file and write it back.
// Calls in one model reply run in parallel, so two edits to one file would
// otherwise overwrite each other. Sub-agents share it.
var fileEditMu sync.Mutex

// HasTool returns true if the named tool is registered.
func (r *ToolRegistry) HasTool(name string) bool {
	_, ok := r.executors[name]
	return ok
}

func (r *ToolRegistry) visibleNames() string {
	names := make([]string, 0, len(r.defs))
	for _, def := range r.defs {
		if r.visible(def.Function.Name) {
			names = append(names, def.Function.Name)
		}
	}
	return strings.Join(names, ", ")
}

func (r *ToolRegistry) add(name, description string, params json.RawMessage, exec ToolExecutor) {
	r.defs = append(r.defs, chat.ToolDef{
		Type: "function",
		Function: chat.ToolDefFunction{
			Name:        name,
			Description: description,
			Parameters:  params,
		},
	})
	r.executors[name] = exec
}

// --- Tool: axis_status ---

func (r *ToolRegistry) registerStatus(tc *ToolContext) {
	r.add("axis_status",
		"Return a compact human-readable summary of the current AXIS cluster status. Includes node count, health, resources, and warnings. Use this for cluster overview questions.",
		json.RawMessage(`{"type":"object","properties":{}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			view := tc.GetView()
			if view == nil || view.Snapshot == nil {
				return "No cluster snapshot available — cluster may not be configured.", nil
			}
			return summarizeSnapshot(view.Snapshot), nil
		},
	)
}

// --- Tool: axis_facts ---

type factsArgs struct {
	Node string `json:"node,omitempty"`
}

func (r *ToolRegistry) registerFacts(tc *ToolContext) {
	r.add("axis_facts",
		"Return a detailed human-readable summary of hardware facts for a cluster node (CPU, RAM, disk, GPUs, installed tools, Ollama models, resident models). Defaults to the local node if 'node' is not specified.",
		json.RawMessage(`{"type":"object","properties":{"node":{"type":"string","description":"Optional node name or hostname to inspect (e.g. 'lab-2', 'lab-3', 'lab-1'). If omitted, defaults to the local node."}}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a factsArgs
			if len(args) > 0 && string(args) != "{}" && string(args) != "null" {
				_ = json.Unmarshal(args, &a)
			}
			view := tc.GetView()
			if view == nil || view.Snapshot == nil || len(view.Snapshot.Nodes) == 0 {
				return "No cluster snapshot available — cluster may not be configured.", nil
			}
			target := strings.TrimSpace(a.Node)
			if target == "" {
				if n, ok := models.FindLocalNode(view.Snapshot.Nodes); ok {
					return summarizeNodeFacts(n), nil
				}
				return summarizeNodeFacts(view.Snapshot.Nodes[0]), nil
			}
			for _, n := range view.Snapshot.Nodes {
				if strings.EqualFold(n.Name, target) || strings.EqualFold(n.Hostname, target) {
					return summarizeNodeFacts(n), nil
				}
			}
			known := make([]string, 0, len(view.Snapshot.Nodes))
			for _, n := range view.Snapshot.Nodes {
				known = append(known, n.Name)
			}
			return fmt.Sprintf("Node %q not found in cluster snapshot. Known nodes: %s", target, strings.Join(known, ", ")), nil
		},
	)
}

// --- Tool: axis_models ---

type modelsArgs struct {
	Node string `json:"node,omitempty"`
}

func (r *ToolRegistry) registerModels(tc *ToolContext) {
	r.add("axis_models",
		"Discover AI models across the cluster: active resident model instances (in VRAM/RAM), local Ollama models on nodes, and configured inference roles and backends from ai.yaml. Optionally filter by node.",
		json.RawMessage(`{"type":"object","properties":{"node":{"type":"string","description":"Optional node name to filter models by (e.g. 'lab-1', 'lab-3')"}}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a modelsArgs
			if len(args) > 0 && string(args) != "{}" && string(args) != "null" {
				_ = json.Unmarshal(args, &a)
			}
			view := tc.GetView()
			var snap *models.ClusterSnapshot
			if view != nil {
				snap = view.Snapshot
			}
			aiCfg, _ := config.LoadAIOrEmpty("")
			return summarizeClusterModels(snap, aiCfg, strings.TrimSpace(a.Node)), nil
		},
	)
}

// --- Tool: axis_place ---

type placeArgs struct {
	Description   string   `json:"description"`
	MinRAMMB      int64    `json:"min_ram_mb,omitempty"`
	RequiredTools []string `json:"required_tools,omitempty"`
	RequireGPU    bool     `json:"require_gpu,omitempty"`
	PreferLocal   bool     `json:"prefer_local,omitempty"`
	Objective     string   `json:"objective,omitempty"`
	OS            string   `json:"os,omitempty"`
	Arch          string   `json:"arch,omitempty"`
}

func (r *ToolRegistry) registerPlace(tc *ToolContext) {
	r.add("axis_place",
		"Select the best node for a task description and optional explicit constraints (min_ram_mb, required_tools, require_gpu, prefer_local, objective, os, arch). Returns a human-readable placement decision with winning node, fit score, decisive criteria, runner-up candidate nodes, and excluded node reasons. objective is capacity (default), spread, headroom, or fastest. os and arch are hard filters; empty does not filter.",
		json.RawMessage(`{"type":"object","properties":{"description":{"type":"string","description":"What the task needs to do"},"min_ram_mb":{"type":"integer","description":"Optional minimum free RAM in MB required for the task"},"required_tools":{"type":"array","items":{"type":"string"},"description":"Optional list of tool names required on the node (e.g. ['docker', 'go'])"},"require_gpu":{"type":"boolean","description":"Optional requirement that the node must have a dedicated GPU"},"prefer_local":{"type":"boolean","description":"Optional preference to keep execution on the local node if eligible"},"objective":{"type":"string","description":"Placement ranking objective: capacity (default), spread, headroom, or fastest"},"os":{"type":"string","description":"Optional operating system the node must match, such as linux or darwin"},"arch":{"type":"string","description":"Optional architecture. amd64 matches x86_64 and arm64 matches aarch64"}},"required":["description"]}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a placeArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for axis_place: expected {\"description\": \"...\"}, got: %s", string(args))
			}
			if a.Description == "" {
				return "", fmt.Errorf("axis_place requires a non-empty \"description\" argument")
			}
			view := tc.GetView()
			if view == nil || view.Snapshot == nil || len(view.Snapshot.Nodes) == 0 {
				return "Placement: no nodes available in snapshot.", nil
			}
			obj, err := placement.ParseObjective(a.Objective)
			if err != nil {
				return "", err
			}
			reqs := placement.ApplyExplicitConstraints(placement.InferRequirements(a.Description), obj, a.OS, a.Arch)
			if a.MinRAMMB > 0 {
				reqs.MinFreeRAMMB = a.MinRAMMB
			}
			if len(a.RequiredTools) > 0 {
				reqs.RequiredTools = append(reqs.RequiredTools, a.RequiredTools...)
			}
			if a.RequireGPU {
				reqs.RequireGPU = true
				reqs.PreferredBackends = append(reqs.PreferredBackends, "cuda", "metal", "rocm")
			}
			if a.PreferLocal {
				reqs.Description += " local"
			}
			explanation := placement.ExplainPlacement(reqs, view.Snapshot.Nodes, view.State)
			return summarizePlacementExplanation(explanation), nil
		},
	)
}

// --- Tool: axis_summary ---

func (r *ToolRegistry) registerSummary(tc *ToolContext) {
	r.add("axis_summary",
		"Return an ultra-compact one-line summary of the cluster (node count, health, total RAM). Good for quick status checks.",
		json.RawMessage(`{"type":"object","properties":{}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			view := tc.GetView()
			if view == nil || view.Snapshot == nil {
				return "No cluster snapshot available.", nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "%d nodes (%d reachable), status: %s",
				view.Snapshot.Summary.TotalNodes, view.Snapshot.Summary.ReachableNodes, view.Snapshot.Status)
			if view.Snapshot.Summary.TotalRAMMB > 0 {
				fmt.Fprintf(&b, ", %d MB RAM total, %d MB free",
					view.Snapshot.Summary.TotalRAMMB, view.Snapshot.Summary.TotalFreeRAMMB)
			}
			if len(view.Snapshot.Warnings) > 0 {
				fmt.Fprintf(&b, ", %d warnings", len(view.Snapshot.Warnings))
			}
			return b.String(), nil
		},
	)
}

// --- Tool: axis_reservations ---

func (r *ToolRegistry) registerReservations(tc *ToolContext) {
	r.add("axis_reservations",
		"List active reservations and task assignments across the cluster.",
		json.RawMessage(`{"type":"object","properties":{}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			view := tc.GetView()
			if view != nil && view.Ledger != nil {
				return formatLedgerReservations(view.Ledger.Entries(), time.Now()), nil
			}
			if view == nil || view.State == nil || len(view.State.Nodes) == 0 {
				return "No reservation state available.", nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Active reservations for %d nodes:\n", len(view.State.Nodes))
			for name, ns := range view.State.Nodes {
				if ns.ActiveTasks == 0 && ns.ReservedMB == 0 {
					continue
				}
				fmt.Fprintf(&b, "- %s: %d active tasks, %d MB reserved\n", name, ns.ActiveTasks, ns.ReservedMB)
				if ns.LastTask != "" {
					fmt.Fprintf(&b, "  Last task: %s\n", truncateRunes(ns.LastTask, 60))
				}
				if len(ns.ActiveExecs) > 0 {
					fmt.Fprintf(&b, "  Active execs: %s\n", strings.Join(ns.ActiveExecs, ", "))
				}
			}
			return b.String(), nil
		},
	)
}

// formatLedgerReservations renders the reservation ledger, the authority that
// axis reservations list and placement overlays read.
func formatLedgerReservations(entries []reservation.Entry, now time.Time) string {
	if len(entries) == 0 {
		return "No active reservations."
	}
	byNode := map[string][]reservation.Entry{}
	for _, e := range entries {
		byNode[e.Node] = append(byNode[e.Node], e)
	}
	limits := reservation.DefaultLimits()
	var b strings.Builder
	fmt.Fprintf(&b, "Active reservations for %d nodes:\n", len(byNode))
	for _, node := range slices.Sorted(maps.Keys(byNode)) {
		var total int64
		for _, e := range byNode[node] {
			total += e.RAMMB
		}
		fmt.Fprintf(&b, "- %s: %d reservations, %d MB reserved\n", node, len(byNode[node]), total)
		slices.SortFunc(byNode[node], func(x, y reservation.Entry) int { return strings.Compare(x.ID, y.ID) })
		for _, e := range byNode[node] {
			fmt.Fprintf(&b, "  %s: %d MB, %s", e.ID, e.RAMMB, e.ClassifyLiveness(now, limits))
			if e.OwnerSurface != "" {
				fmt.Fprintf(&b, ", owner %s", e.OwnerSurface)
			}
			if e.Description != "" {
				fmt.Fprintf(&b, ", %s", truncateRunes(e.Description, 60))
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// --- Tool: read_file ---

type readFileArgs struct {
	Path      string `json:"path"`
	StartLine *int   `json:"start_line"`
	MaxLines  *int   `json:"max_lines"`
}

func (r *ToolRegistry) registerReadFile() {
	r.add("read_file",
		"Read local text under the working directory. Use max_lines for excerpts and start_line (1-based) to continue. Report any omissions.",
		json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Relative or absolute file path"},"start_line":{"type":"integer","minimum":1},"max_lines":{"type":"integer","minimum":1}},"required":["path"]}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a readFileArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for read_file: %w", err)
			}
			if a.Path == "" {
				return "", fmt.Errorf("read_file requires a non-empty \"path\" argument")
			}
			if (a.StartLine != nil && *a.StartLine <= 0) || (a.MaxLines != nil && *a.MaxLines <= 0) {
				return "", fmt.Errorf("start_line and max_lines must be positive integers")
			}
			if err := ctx.Err(); err != nil {
				return "", err
			}
			limit := min(maxFileReadBytes, r.toolResultCapBytes())
			if share, ok := ctx.Value(fileReadBudgetKey{}).(int); ok {
				limit = min(limit, share)
			}
			if limit < minFileReadBytes {
				return "", fmt.Errorf("too little context for read_file, try a fresh session")
			}
			clean, err := validateToolPath(a.Path)
			if err != nil {
				return "", err
			}
			f, err := os.Open(clean)
			if err != nil {
				return "", fmt.Errorf("cannot read file %q: %w", clean, err)
			}
			defer f.Close()

			return readFilePage(ctx, f, a, limit)
		},
	)
}

// --- Tool: list_directory ---

type listDirArgs struct {
	Path     string `json:"path"`
	Depth    int    `json:"depth,omitempty"`
	DirsOnly bool   `json:"dirs_only,omitempty"`
}

func (r *ToolRegistry) registerListDirectory() {
	r.add("list_directory",
		"List files and directories at a given path. Returns a human-readable directory listing. Paths are restricted to the current working directory and its subdirectories for safety.",
		json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Relative or absolute directory path (defaults to '.')"},"depth":{"type":"integer","description":"Depth limit for recursive tree listing (1 for flat listing, up to 3 for directory tree)"},"dirs_only":{"type":"boolean","description":"If true, only directories are included in the listing"}}}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a listDirArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for list_directory: expected {\"path\": \"...\"}, got: %s", string(args))
			}
			if a.Path == "" {
				a.Path = "."
			}
			clean, err := validateToolPath(a.Path)
			if err != nil {
				return "", err
			}

			depth := a.Depth
			if depth < 1 {
				depth = 1
			} else if depth > 3 {
				depth = 3
			}

			// Recursive tree listing when depth > 1. Dot-entries are listed, as in
			// the flat listing, but never descended into (.git, caches).
			if depth > 1 {
				topEntries, err := os.ReadDir(clean)
				if err != nil {
					return "", fmt.Errorf("cannot read directory %q: %w", clean, err)
				}
				var b strings.Builder
				fmt.Fprintf(&b, "Directory: %s (tree depth %d)\n", clean, depth)
				count := 0
				truncated := false
				const maxTreeEntries = 150
				var walk func(entries []os.DirEntry, dirPath string, currentDepth int, prefix string)
				walk = func(entries []os.DirEntry, dirPath string, currentDepth int, prefix string) {
					for _, e := range entries {
						name := e.Name()
						if a.DirsOnly && !e.IsDir() {
							continue
						}
						// Mark truncation only when an eligible entry is actually
						// left out, so a listing of exactly the cap is complete.
						if count >= maxTreeEntries {
							truncated = true
							return
						}
						count++
						if !e.IsDir() {
							b.WriteString(prefix)
							b.WriteString(name)
							b.WriteString("\n")
							continue
						}
						b.WriteString(prefix)
						b.WriteString(name)
						b.WriteString("/\n")
						if currentDepth >= depth || strings.HasPrefix(name, ".") {
							continue
						}
						sub, err := os.ReadDir(filepath.Join(dirPath, name))
						if err != nil {
							b.WriteString(prefix)
							b.WriteString("  [unreadable]\n")
							continue
						}
						walk(sub, filepath.Join(dirPath, name), currentDepth+1, prefix+"  ")
					}
				}
				walk(topEntries, clean, 1, "  ")
				if truncated {
					fmt.Fprintf(&b, "... (truncated at %d entries)\n", maxTreeEntries)
				}
				return b.String(), nil
			}

			// Flat listing (depth == 1)
			entries, err := os.ReadDir(clean)
			if err != nil {
				return "", fmt.Errorf("cannot read directory %q: %w", clean, err)
			}
			var b strings.Builder
			const maxDirEntries = 100

			if a.DirsOnly {
				dirCount := 0
				for _, e := range entries {
					if e.IsDir() {
						dirCount++
					}
				}
				fmt.Fprintf(&b, "Directory: %s (%d directories)\n", clean, dirCount)
				listed := 0
				for _, e := range entries {
					if !e.IsDir() {
						continue
					}
					if listed >= maxDirEntries {
						fmt.Fprintf(&b, "... and %d more directories\n", dirCount-listed)
						break
					}
					b.WriteString(e.Name())
					b.WriteString("/\n")
					listed++
				}
				return b.String(), nil
			}

			fmt.Fprintf(&b, "Directory: %s (%d entries)\n", clean, len(entries))
			for i, e := range entries {
				if i >= maxDirEntries {
					fmt.Fprintf(&b, "... and %d more entries\n", len(entries)-i)
					break
				}
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				b.WriteString(name)
				b.WriteByte('\n')
			}
			return b.String(), nil
		},
	)
}

// expandHome replaces a leading ~ or ~/ with the user's home directory.
func expandHome(p string) string {
	if p == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
	} else if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// validateToolPath validates and resolves a path for file tools, preventing
// directory traversal outside the current working directory. Symlinks are
// resolved before the bounds check to prevent symlink-based escapes.
func validateToolPath(p string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot determine working directory: %w", err)
	}
	clean := filepath.Clean(expandHome(p))
	if !filepath.IsAbs(clean) {
		clean = filepath.Join(cwd, clean)
	}
	// Resolve symlinks to their real destination.
	resolved, err := filepath.EvalSymlinks(clean)
	if err != nil {
		// Fallback: if path has no extension and clean + ".md" exists, try that.
		if filepath.Ext(clean) == "" {
			if mdResolved, mdErr := filepath.EvalSymlinks(clean + ".md"); mdErr == nil {
				resolved = mdResolved
				err = nil
			}
		}
		if err != nil {
			return "", fmt.Errorf("cannot resolve path %q: %w", p, err)
		}
	}
	// Ensure the resolved path is within cwd.
	rel, err := filepath.Rel(cwd, resolved)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", p, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes working directory", p)
	}
	return resolved, nil
}

// --- Tool: run_shell ---

type shellArgs struct {
	Command string `json:"command"`
	Cwd     string `json:"cwd,omitempty"`
}

// ShellSafetyGate is called before executing any shell command. It receives
// the command string and returns (allow bool, reason string, score int).
// If allow is false, the command is not executed and reason is returned to the model.
type ShellSafetyGate func(command string) (allow bool, reason string, score int)

// DefaultSafetyGate uses the safety package to gate shell commands.
func DefaultSafetyGate(tc *ToolContext) ShellSafetyGate {
	return func(command string) (bool, string, int) {
		var k *knowledge.ClusterKnowledge
		if tc != nil {
			if view := tc.GetView(); view != nil {
				k = view.Knowledge
			}
		}
		var snap *models.ClusterSnapshot
		if k != nil {
			snap = &k.Snapshot
		}
		result := safety.Check(snap, command, nil)
		if result.Blocked {
			return false, fmt.Sprintf("blocked (score %d/100): %s", result.Score, result.Reason), result.Score
		}
		return true, result.Reason, result.Score
	}
}

func (r *ToolRegistry) registerShell() {
	r.add("run_shell",
		"Execute a shell command through the agent execution gate. CLI callers may route this through guarded AXIS execution with placement and reservation protection. A rule-based safety check denies a few destructive patterns, which the operator must then explicitly override, and misses many others (for example find -delete, writes to ~/.ssh/authorized_keys, curl -T uploads). Once the operator approves run_shell for the session, every command the check does not deny runs without a prompt. Do not rely on the check: avoid destructive or data-exfiltrating commands unless the user asked for them.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"command":{"type":"string","description":"The shell command to execute"},
				"cwd":{"type":"string","description":"Optional working directory to execute the command in"}
			},
			"required":["command"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a shellArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for run_shell: expected {\"command\": \"...\"}, got: %s", string(args))
			}
			if a.Command == "" {
				return "", fmt.Errorf("run_shell requires a non-empty \"command\" argument")
			}
			// Shell execution is handled by the agent loop after safety + confirmation.
			// This executor is a placeholder — the Agent dispatches shell commands specially.
			return "", fmt.Errorf("run_shell must be dispatched through the agent safety gate")
		},
	)
}

// ExecuteShell runs a local shell command with a default 30s timeout and captures output.
// This is kept for backward compatibility.
func ExecuteShell(ctx context.Context, command string) (string, error) {
	return ExecuteShellWithTimeout(30*time.Second)(ctx, command)
}

// ExecuteShellWithTimeout returns a ShellRunner configured with a specific command timeout.
func ExecuteShellWithTimeout(timeout time.Duration) ShellRunner {
	return func(ctx context.Context, command string) (string, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		cmd := procutil.CommandContext(ctx, "sh", "-c", command)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		err := cmd.Run()
		output := stdout.String()
		if stderr.Len() > 0 {
			output += "\n[stderr] " + stderr.String()
		}

		if ctx.Err() == context.DeadlineExceeded {
			return output + fmt.Sprintf("\n[timeout after %v]", timeout), fmt.Errorf("command timed out after %v", timeout)
		}
		if procutil.LeftPipesOpen(err) {
			// The shell exited 0, but its output pipe stayed open. Report
			// success, and say so after the cap so the notice survives it.
			return CapShellOutput(output) + "\n" + procutil.IncompleteOutputNotice, nil
		}
		if err != nil {
			return output + "\n[exit error] " + err.Error(), nil
		}

		// Cap output to prevent blowing up the context window.
		output = CapShellOutput(output)
		return output, nil
	}
}

// MaxShellOutputRunes is the rune cap applied to captured shell output so a
// verbose command cannot flood the model context window or a console
// transcript. Every shell execution surface must apply it.
const MaxShellOutputRunes = 16000

// CapShellOutput truncates s to MaxShellOutputRunes runes, appending the
// standard shell-output truncation marker when the cap bites.
func CapShellOutput(s string) string {
	if len([]rune(s)) <= MaxShellOutputRunes {
		return s
	}
	return truncateRunes(s, MaxShellOutputRunes) + fmt.Sprintf("\n... [truncated to %d chars]", MaxShellOutputRunes)
}

// validateToolPathForWrite validates and resolves a path for writing files,
// supporting files and directories that do not exist yet.
func validateToolPathForWrite(p string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("cannot determine working directory: %w", err)
	}
	clean := filepath.Clean(expandHome(p))
	if !filepath.IsAbs(clean) {
		clean = filepath.Join(cwd, clean)
	}

	// Since the file/directory may not exist, resolve the closest existing ancestor.
	dir := filepath.Dir(clean)
	for {
		if _, err := os.Stat(dir); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("cannot resolve path %q: %w", p, err)
	}

	relDir, err := filepath.Rel(dir, clean)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", p, err)
	}
	resolved := filepath.Join(resolvedDir, relDir)

	rel, err := filepath.Rel(cwd, resolved)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", p, err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes working directory", p)
	}
	return resolved, nil
}

// --- Tool: write_file ---

// diffFragment renders a <=3-line preview of a file change for the tool
// card: a removed/added count plus the first removed and first added line
// around the first difference. It is deliberately a fragment, not a patch:
// the transcript shows what changed, not the whole file.
func diffFragment(oldContent, newContent string) string {
	oldLines := []string{}
	if oldContent != "" {
		oldLines = strings.Split(strings.TrimRight(oldContent, "\n"), "\n")
	}
	newLines := []string{}
	if newContent != "" {
		newLines = strings.Split(strings.TrimRight(newContent, "\n"), "\n")
	}

	i := 0
	for i < len(oldLines) && i < len(newLines) && oldLines[i] == newLines[i] {
		i++
	}
	j := 0
	for j < len(oldLines)-i && j < len(newLines)-i && oldLines[len(oldLines)-1-j] == newLines[len(newLines)-1-j] {
		j++
	}
	removed := oldLines[i : len(oldLines)-j]
	added := newLines[i : len(newLines)-j]
	if len(removed) == 0 && len(added) == 0 {
		return ""
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d removed, %d added", len(removed), len(added))
	if len(removed) > 0 {
		b.WriteString("\n- ")
		b.WriteString(clipRunesForTool(removed[0], 60))
	}
	if len(added) > 0 {
		b.WriteString("\n+ ")
		b.WriteString(clipRunesForTool(added[0], 60))
	}
	return b.String()
}

// clipRunesForTool truncates to n runes, appending "…" when it bites.
func clipRunesForTool(s string, n int) string {
	if n <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n-1]) + "…"
}

type writeFileArgs struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func (r *ToolRegistry) registerWriteFile() {
	r.add("write_file",
		"Create a new file or overwrite an existing file with the specified content. Paths are restricted to the current working directory and its subdirectories for safety.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"path":{"type":"string","description":"Relative or absolute file path"},
				"content":{"type":"string","description":"The contents to write to the file"}
			},
			"required":["path","content"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a writeFileArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for write_file: %w", err)
			}
			if a.Path == "" {
				return "", fmt.Errorf("write_file requires a non-empty \"path\" argument")
			}
			clean, err := validateToolPathForWrite(a.Path)
			if err != nil {
				return "", err
			}
			if err := os.MkdirAll(filepath.Dir(clean), 0755); err != nil {
				return "", fmt.Errorf("cannot create parent directory: %w", err)
			}
			r.checkpoints.snapshot(clean)
			var oldContent []byte
			if data, err := os.ReadFile(clean); err == nil {
				oldContent = data
			}
			if err := os.WriteFile(clean, []byte(a.Content), 0644); err != nil {
				return "", fmt.Errorf("cannot write file %q: %w", clean, err)
			}
			result := fmt.Sprintf("Successfully wrote %d bytes to %s", len(a.Content), a.Path)
			if frag := diffFragment(string(oldContent), a.Content); frag != "" {
				result += "\n" + frag
			}
			return result, nil
		},
	)
}

// --- Tool: edit_file ---

type editFileArgs struct {
	Path               string `json:"path"`
	TargetContent      string `json:"target_content"`
	ReplacementContent string `json:"replacement_content"`
	ReplaceAll         bool   `json:"replace_all,omitempty"`
}

// applyStrReplace performs a single string replacement on content. When
// replaceAll is false the old string must occur exactly once (anchor-unique),
// otherwise an error is returned so the caller can self-correct rather than
// silently editing the wrong location.
func applyStrReplace(content, old, new string, replaceAll bool) (string, error) {
	if old == "" {
		return "", fmt.Errorf("old_string/target_content is empty")
	}
	count := strings.Count(content, old)
	if count == 0 {
		return "", fmt.Errorf("target text not found in file (0 occurrences)")
	}
	if !replaceAll && count > 1 {
		return "", fmt.Errorf("target text is not unique (found %d occurrences); set replace_all=true to replace all, or provide more surrounding context to make it unique", count)
	}
	if replaceAll {
		return strings.ReplaceAll(content, old, new), nil
	}
	return strings.Replace(content, old, new, 1), nil
}

func (r *ToolRegistry) registerEditFile() {
	r.add("edit_file",
		"Replace a specific block of text in an existing file. The target_content must match exactly. By default it must be unique in the file; set replace_all=true to replace every occurrence. For multiple edits to the same file, prefer multi_edit.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"path":{"type":"string","description":"Relative or absolute file path"},
				"target_content":{"type":"string","description":"The exact block of text to be replaced"},
				"replacement_content":{"type":"string","description":"The new text to replace the target block"},
				"replace_all":{"type":"boolean","description":"Replace every occurrence (default false, requires unique match)","default":false}
			},
			"required":["path","target_content","replacement_content"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a editFileArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for edit_file: %w", err)
			}
			if a.Path == "" {
				return "", fmt.Errorf("edit_file requires a non-empty \"path\" argument")
			}
			clean, err := validateToolPath(a.Path)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(clean)
			if err != nil {
				return "", fmt.Errorf("cannot read file %q: %w", clean, err)
			}
			newContent, err := applyStrReplace(string(data), a.TargetContent, a.ReplacementContent, a.ReplaceAll)
			if err != nil {
				return "", fmt.Errorf("edit_file %q: %w", clean, err)
			}
			r.checkpoints.snapshot(clean)
			if err := os.WriteFile(clean, []byte(newContent), 0644); err != nil {
				return "", fmt.Errorf("cannot write file %q: %w", clean, err)
			}
			n := strings.Count(string(data), a.TargetContent)
			result := ""
			if a.ReplaceAll {
				result = fmt.Sprintf("Replaced %d occurrence(s) in %s", n, a.Path)
			} else {
				result = fmt.Sprintf("Successfully replaced target content in %s", a.Path)
			}
			if frag := diffFragment(string(data), newContent); frag != "" {
				result += "\n" + frag
			}
			return result, nil
		},
	)
}

// --- Tool: multi_edit ---

type multiEditArgs struct {
	Path  string `json:"path"`
	Edits []struct {
		OldString  string `json:"old_string"`
		NewString  string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all,omitempty"`
	} `json:"edits"`
}

func (r *ToolRegistry) registerMultiEdit() {
	r.add("multi_edit",
		"Apply multiple text replacements to a single file in one call. Each edit replaces old_string with new_string; edits apply in order to the evolving content. By default each old_string must be unique at apply time; set replace_all=true on an edit to replace all occurrences. The file is written once after all edits succeed. Prefer this over repeated edit_file calls to cut round-trips.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"path":{"type":"string","description":"Relative or absolute file path"},
				"edits":{"type":"array","items":{
					"type":"object",
					"properties":{
						"old_string":{"type":"string","description":"Exact text to find"},
						"new_string":{"type":"string","description":"Replacement text"},
						"replace_all":{"type":"boolean","description":"Replace all occurrences (default false, unique match required)","default":false}
					},
					"required":["old_string","new_string"]
				}}
			},
			"required":["path","edits"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a multiEditArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for multi_edit: %w", err)
			}
			if a.Path == "" {
				return "", fmt.Errorf("multi_edit requires a non-empty \"path\" argument")
			}
			if len(a.Edits) == 0 {
				return "", fmt.Errorf("multi_edit requires at least one edit")
			}
			clean, err := validateToolPath(a.Path)
			if err != nil {
				return "", err
			}
			data, err := os.ReadFile(clean)
			if err != nil {
				return "", fmt.Errorf("cannot read file %q: %w", clean, err)
			}
			content := string(data)
			for i, e := range a.Edits {
				next, err := applyStrReplace(content, e.OldString, e.NewString, e.ReplaceAll)
				if err != nil {
					return "", fmt.Errorf("multi_edit %q edit #%d: %w", clean, i+1, err)
				}
				content = next
			}
			r.checkpoints.snapshot(clean)
			if err := os.WriteFile(clean, []byte(content), 0644); err != nil {
				return "", fmt.Errorf("cannot write file %q: %w", clean, err)
			}
			return fmt.Sprintf("Applied %d edit(s) to %s", len(a.Edits), a.Path), nil
		},
	)
}

// --- Tool: grep_search ---

type grepArgs struct {
	Query      string `json:"query"`
	Path       string `json:"path,omitempty"`
	Regex      bool   `json:"regex,omitempty"`
	Include    string `json:"include,omitempty"`
	MaxMatches int    `json:"max_matches,omitempty"`
}

func (r *ToolRegistry) registerGrepSearch() {
	r.add("grep_search",
		"Search recursively for a pattern in text files within a directory. Skips binary files and hidden directories.",
		json.RawMessage(`{
			"type":"object",
			"properties":{
				"query":{"type":"string","description":"The search term or regular expression pattern to look for"},
				"path":{"type":"string","description":"Directory or file to search (defaults to '.')"},
				"regex":{"type":"boolean","description":"If true, query is evaluated as a regular expression"},
				"include":{"type":"string","description":"Glob to include. Without a slash it matches the file name ('*.go'); with a slash it matches the path relative to the search root ('cmd/*.go')"},
				"max_matches":{"type":"integer","description":"Maximum matches to return (default 50, maximum 200)"}
			},
			"required":["query"]
		}`),
		func(ctx context.Context, args json.RawMessage) (string, error) {
			var a grepArgs
			if err := json.Unmarshal(args, &a); err != nil {
				return "", fmt.Errorf("invalid arguments for grep_search: %w", err)
			}
			if a.Query == "" {
				return "", fmt.Errorf("grep_search requires a non-empty \"query\" argument")
			}
			searchPath := a.Path
			if searchPath == "" {
				searchPath = "."
			}
			clean, err := validateToolPath(searchPath)
			if err != nil {
				return "", err
			}

			var matchRe *regexp.Regexp
			if a.Regex {
				re, err := regexp.Compile(a.Query)
				if err != nil {
					return "", fmt.Errorf("invalid regular expression %q: %w", a.Query, err)
				}
				matchRe = re
			}

			if a.Include != "" {
				if _, err := filepath.Match(a.Include, ""); err != nil {
					return "", fmt.Errorf("invalid include pattern %q: %w", a.Include, err)
				}
			}

			maxMatches := 50
			if a.MaxMatches > 0 {
				maxMatches = min(a.MaxMatches, 200)
			}

			var matches []string
			limitErr := fmt.Errorf("match limit reached")
			err = filepath.Walk(clean, func(path string, info os.FileInfo, err error) error {
				if err != nil {
					return err
				}
				if len(matches) >= maxMatches {
					return limitErr
				}
				// Walk uses Lstat, so reject nested symlinks before os.Open can
				// follow a file link outside the validated search root.
				if info.Mode()&os.ModeSymlink != 0 {
					return nil
				}
				if info.IsDir() {
					name := info.Name()
					if name != "." && name != ".." && strings.HasPrefix(name, ".") {
						return filepath.SkipDir
					}
					return nil
				}
				name := info.Name()
				if strings.HasPrefix(name, ".") {
					return nil
				}
				if a.Include != "" {
					// A pattern with a slash matches the path relative to the
					// search root (cmd/*.go); otherwise the base name (*.go).
					target := name
					if strings.Contains(a.Include, "/") {
						rel, _ := filepath.Rel(clean, path)
						target = filepath.ToSlash(rel)
					}
					if matched, _ := filepath.Match(a.Include, target); !matched {
						return nil
					}
				}

				f, err := os.Open(path)
				if err != nil {
					return nil
				}
				defer f.Close()

				buf := make([]byte, 512)
				n, _ := f.Read(buf)
				for i := range n {
					if buf[i] == 0 {
						return nil
					}
				}

				_, _ = f.Seek(0, 0)
				scanner := bufio.NewScanner(f)
				lineNum := 0
				for scanner.Scan() {
					lineNum++
					line := scanner.Text()
					matched := false
					if matchRe != nil {
						matched = matchRe.MatchString(line)
					} else {
						matched = strings.Contains(line, a.Query)
					}
					if matched {
						rel, _ := filepath.Rel(clean, path)
						if rel == "" || rel == "." {
							rel = filepath.Base(path)
						}
						matches = append(matches, fmt.Sprintf("%s:%d: %s", rel, lineNum, strings.TrimSpace(line)))
						if len(matches) >= maxMatches {
							break
						}
					}
				}
				if err := scanner.Err(); err != nil {
					return nil
				}
				return nil
			})
			if err != nil && err != limitErr {
				return "", fmt.Errorf("search error: %w", err)
			}
			if len(matches) == 0 {
				return fmt.Sprintf("No matches found for %q", a.Query), nil
			}
			return strings.Join(matches, "\n"), nil
		},
	)
}
