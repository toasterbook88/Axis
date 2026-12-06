package agent

import "strings"

// ToolScope is the set of tools the model may see and call.
// Cluster is the narrowest: AXIS cluster reads only. Observe is the default
// and adds workspace and git reads. Edit adds workspace writes and review
// tools. Exec is the guarded-exec grant: edit plus run_shell and
// axis_run_task. Tools in the never set stay registered for safety routes
// but are never advertised and never dispatched.
type ToolScope string

const (
	ScopeCluster ToolScope = "cluster"
	ScopeObserve ToolScope = "observe"
	ScopeEdit    ToolScope = "edit"
	ScopeExec    ToolScope = "exec"
)

// ScopeFor maps an autonomy mode onto a tool scope.
// cluster is the cluster-only grant. default is observe. edit is the
// explicit edit grant. full is the guarded-exec grant.
func ScopeFor(mode AutonomyMode) ToolScope {
	switch mode {
	case AutonomyCluster:
		return ScopeCluster
	case AutonomyEdit:
		return ScopeEdit
	case AutonomyFull:
		return ScopeExec
	default:
		return ScopeObserve
	}
}

// DisplayScope is the footer name for a mode. It is cluster, observe, edit,
// or exec, never a raw autonomy string and never a fleet fraction.
func DisplayScope(mode AutonomyMode) string {
	switch ScopeFor(mode) {
	case ScopeCluster:
		return "cluster"
	case ScopeEdit:
		return "edit"
	case ScopeExec:
		return "exec"
	default:
		return "observe"
	}
}

// clusterTool is the cluster grant: reads of the AXIS fact plane and
// placement, with no workspace, git, or MCP access.
func clusterTool(name string) bool {
	switch name {
	case "axis_status", "axis_facts", "axis_models", "axis_place", "axis_reservations",
		"axis_terminal_list", "axis_terminal_status":
		return true
	default:
		return false
	}
}

func observeTool(name string) bool {
	switch name {
	case "read_file", "list_directory", "grep_search", "symbol_search", "todo",
		"axis_status", "axis_facts", "axis_models", "axis_place", "axis_reservations",
		"axis_terminal_list", "axis_terminal_status", "axis_terminal_read",
		"git_status", "git_diff", "git_log", consultModelTool:
		return true
	default:
		return false
	}
}

// editTool is the edit-grant set: workspace writes. run_shell is NOT here —
// it joins the exec grant with axis_run_task (guarded execution).
func editTool(name string) bool {
	switch name {
	case "write_file", "edit_file", "multi_edit":
		return true
	default:
		return false
	}
}

// execTool is the guarded-exec grant set. Tools here are visible only at
// ScopeExec and always route through their confirm/safety dispatch paths:
// run_shell through dispatchShell, axis_run_task through dispatchRunTask.
func execTool(name string) bool {
	switch name {
	case "run_shell", "axis_run_task":
		return true
	default:
		return false
	}
}

func neverTool(name string) bool {
	switch name {
	case "fleet_exec", "run_on_node", "remote_write_file",
		"remote_tail_logs", "run_background":
		return true
	default:
		return false
	}
}

// delegateTool is the peer-loop set: spawning a sub-agent and reading the
// tasks an async one leaves in the store. It is visible at observe, edit and
// exec and hidden at cluster. Delegation never widens what a session can do:
// a child shares the root's approvals and is capped at the root's scope.
func delegateTool(name string) bool {
	switch name {
	case "spawn_subagent", "check_task", "list_background_tasks":
		return true
	default:
		return false
	}
}

// remoteReadTool is the bounded read-only set over a configured node's SSH
// dial. It is visible at observe, edit and exec and hidden at cluster, so a
// sub-agent given a target node can read there.
func remoteReadTool(name string) bool {
	switch name {
	case "remote_read_file", "remote_grep", "remote_list":
		return true
	default:
		return false
	}
}

func terminalTool(name string) bool {
	switch name {
	case "axis_terminal_list", "axis_terminal_status", "axis_terminal_read":
		return true
	default:
		return false
	}
}

// deferredBuiltin is the built-in tools that load behind the tool_search and
// tool_call bridge unless an eager allowlist names them or deferral is off.
func deferredBuiltin(name string) bool {
	return delegateTool(name) || remoteReadTool(name) || terminalTool(name)
}

// observeDeferred is registered but not a read. Observe must not advertise it.
// The edit grant reveals undo_last and review_changes. The rest stay hidden
// until a later PR names a grant for them.
func observeDeferred(name string) bool {
	switch name {
	case "undo_last", "review_changes", "branch_session", "rollback_session",
		"web_fetch", "web_search":
		return true
	default:
		return false
	}
}

// toolVisible reports whether name is advertised and callable in scope.
// MCP tools are visible when connected, under their real mcp_ names.
// Unknown names fail closed: a dynamically registered tool must be
// granted visibility via allowExtra before the model can call it.
func toolVisible(name string, scope ToolScope) bool {
	if name == "" || neverTool(name) || name == "axis_summary" {
		return false
	}
	if scope == ScopeCluster {
		return clusterTool(name)
	}
	if strings.HasPrefix(name, "mcp_") || observeTool(name) {
		return true
	}
	if delegateTool(name) || remoteReadTool(name) {
		return true
	}
	if observeDeferred(name) {
		switch name {
		case "undo_last", "review_changes":
			return scope == ScopeEdit || scope == ScopeExec
		default:
			return false
		}
	}
	if editTool(name) {
		return scope == ScopeEdit || scope == ScopeExec
	}
	if execTool(name) {
		// Guarded-exec grant only: always confirm/safety-gated at dispatch.
		return scope == ScopeExec
	}
	return false
}

// VisibleToolPrompt is the system-prompt tool list for the defs the model
// is being offered. It explains the active scope and autonomy escalation without
// advertising prohibited names.
func VisibleToolPrompt(names []string, optScope ...ToolScope) string {
	scope := ScopeObserve
	if len(optScope) > 0 && optScope[0] != "" {
		scope = optScope[0]
	}
	return visibleToolPrompt(names, scope, false)
}

// visibleToolPrompt is VisibleToolPrompt with the reader named. A sub-agent
// answers to its parent, not the operator, so its scope line says to report
// the mode a task needs in its answer instead of asking anyone to elevate.
func visibleToolPrompt(names []string, currScope ToolScope, child bool) string {
	if len(names) == 0 {
		return "Tools you may call right now: none. Do not invent tool names. Footer status is chrome, not cluster inventory."
	}
	var b strings.Builder
	b.WriteString("Tools you may call right now:\n")
	for _, name := range names {
		b.WriteString("- `")
		b.WriteString(name)
		b.WriteString("`\n")
	}
	b.WriteString("Do not call a tool that is not in this list. Footer status is chrome, not cluster inventory.\n")

	if child {
		b.WriteString(childScopeLine(currScope))
		return b.String()
	}

	switch currScope {
	case ScopeCluster:
		b.WriteString("Current autonomy scope: cluster (AXIS cluster reads only; no workspace files, git, or MCP tools). Workspace reads require 'default' autonomy (/autonomy default). When a user request needs files or commands, tell the operator which mode it needs.\n")
	case ScopeObserve:
		b.WriteString("Current autonomy scope: observe (read-only inspection). Workspace file modifications require 'edit' autonomy (/autonomy edit). Shell commands and task runs require 'full' autonomy (/autonomy full). When a user request requires making changes or executing commands, inform the operator to elevate autonomy.")
		if offeredTool(names, consultModelTool) {
			b.WriteString(" `consult_model` sends the prompt to one other configured model.")
		}
		b.WriteString("\n")
	case ScopeEdit:
		b.WriteString("Current autonomy scope: edit (workspace file modifications permitted). Shell commands and task runs require 'full' autonomy (/autonomy full).\n")
	case ScopeExec:
		b.WriteString("Current autonomy scope: exec (guarded shell execution and workspace modifications permitted).\n")
	}

	return b.String()
}

func offeredTool(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// childScopeLine is the scope line of a sub-agent's tool list. The child
// cannot change the mode and cannot reach the operator, so it says what it
// would need in its answer and stops there.
func childScopeLine(scope ToolScope) string {
	const report = " You are a sub-agent: when the task needs a tool outside this list, do not ask anyone to change the mode; say in your final answer which mode the task needs (edit or full) and what you could not do.\n"
	switch scope {
	case ScopeCluster:
		return "Current autonomy scope: cluster (AXIS cluster reads only)." + report
	case ScopeEdit:
		return "Current autonomy scope: edit (workspace file modifications permitted; no shell commands)." + report
	case ScopeExec:
		return "Current autonomy scope: exec (guarded shell execution and workspace modifications permitted).\n"
	default:
		return "Current autonomy scope: observe (read-only inspection)." + report
	}
}
