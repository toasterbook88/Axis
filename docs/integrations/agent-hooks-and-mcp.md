# Integrating AI Agents with AXIS (Hooks, MCP, and Lifecycle Events)

This document describes how AI coding/operations agents (Grok, Claude Code, Cursor, Gemini CLI, Hermes, OpenCode, Aider, etc.) can integrate with AXIS.

For a short “use Axis as substrate today” recipe, prefer
`docs/runbooks/external-agent-substrate.md`.

## Design Goals

- Make AXIS a first-class participant in agentic workflows, not just a passive data source.
- Use open standards (primarily MCP) so any compliant agent can integrate.
- Provide both high-power (MCP) and simple (shell hooks) integration paths.
- Respect Axis philosophy: snapshot-first, truth-order, advisory surfaces, strong safety.

## Recommended Integration Layer: MCP + Lifecycle Events

As of 2026, the **Model Context Protocol (MCP)** is the emerging standard for extending AI agents with external capabilities.

AXIS exposes a solid read-only + advisory MCP server (stdio default, or Streamable HTTP with `--token-env`) and a live lifecycle event buffer. Bidirectional “AXIS calls the agent” hooks remain **stubbed**.

### Current Axis Lifecycle Events

The canonical event names live in `internal/events/events.go`. They follow the naming convention `<domain>.<action>.<qualifier>`.

Current defined events (as of this writing):

- `task.placement.requested`
- `task.execution.pre`
- `task.execution.reserved`
- `task.execution.started`
- `task.execution.post`
- `task.execution.finished`
- `reservation.requested`
- `reservation.granted`
- `reservation.released`
- `daemon.refresh.pre`
- `daemon.refresh.post`
- `snapshot.collected`
- `model.eviction.requested`
- `model.evicted`
- `model.resume.requested`
- `model.resumed`
- `capability.promoted`
- `capability.demoted`
- `capability.ceiling.changed`
- `capability.failure.resolved`

These names are the source of truth. When adding new events, update the constants in `internal/events/events.go` first.

**Important Boundary**: All events are **advisory and observational only**. External agents may observe these events and provide advisory input via MCP, but they must never be granted direct control over execution, placement, or reservations. This respects the core Axis principle: "Optional HTTP, MCP, and execution surfaces must not weaken the fact plane." (See `AGENTS.md`; Copilot surfaces also load the thin entry point `.github/copilot-instructions.md`.)

### Two-Way Integration Model

1. **Agent calls AXIS** (supported today)
   - Via MCP tools (`cluster_snapshot`, `placement_decision`, `list_reservations`, `triangle_request_lease`, etc.)
   - Via HTTP API (`/snapshot`, `/v2/*`)
   - Via CLI (`axis task context`, `axis status`, …)

2. **AXIS calls back into the Agent** (roadmap; not wired)
   - MCP `register_event_interest` records an in-process interest registry and optional callback tool **name**.
   - AXIS does **not** yet invoke those callback tools. Push notifications today are limited to MCP resource-updated notifications for `cluster://snapshot` when the in-process event listener fires.
   - Shell hooks under `.axis/hooks/` are suggested below and are **not** shipped.

This model lets agents stay in control while still getting deep, real-time integration with the cluster daemon — once bidirectional callbacks land behind a reviewed design.

## Lightweight Shell Hooks (Local Only) — proposed

For simpler tools and local scripting, AXIS could also support a `.axis/hooks/` directory (similar to Claude/Grok hooks).

Example structure:
```
.axis/hooks/
├── pre-task-execution.sh
├── post-task-execution.sh
└── on-reservation-requested.sh
```

These would be executed by the `axis` binary/daemon when the corresponding events fire.

**Note**: Shell hooks are secondary and not implemented. MCP is the primary recommended path for serious agent integration.

## Implementation Roadmap (Suggested)

1. **Define and document** the set of lifecycle events (done — `internal/events`).
2. **Expose events via MCP**:
   - `list_lifecycle_events`, `get_recent_events`, `register_event_interest` exist.
   - Bidirectional callback invocation is still stubbed.
3. **Instrument key paths** in the codebase (partial — guarded execution and reservation paths emit events).
4. **Add optional `.axis/hooks/` shell hook support** (lower priority; not shipped).
5. **Provide reference bindings** (stdio + HTTP+token) — see the substrate runbook.

## Current State

- AXIS exposes a solid read-only + advisory MCP server (23 tools: 20 read-only + 3 lease writers).
- Triangle advisory leases (`triangle_request_lease` etc.) write the real local ledger under advisory policy.
- `list_reservations` / `inspect_reservation` provide read parity without reclaiming stale entries.
- Guarded execution already has strong safety (`safety.Check` + structured evaluator).
- Lifecycle events are live and observational; MCP interest registration is in-process only; callbacks are not wired.

## Contributing

When adding new hook points or MCP surfaces:
- Keep them **advisory** where possible (respect the "no execution authority" principle).
- Document them here and in `docs/runbooks/mcp-network-tools.md`.
- Add corresponding tests and examples.
- New MCP tools / output schemas need `AGENTS.md` §8 design + review.

---

**See also**:
- `docs/runbooks/external-agent-substrate.md`
- `docs/runbooks/mcp-network-tools.md`
- `AGENTS.md` (canonical repository knowledge and architecture)
- `AXIS_AGENT.md` (runtime profile injected by `axis agent` when present)
- `.github/copilot-instructions.md` (thin Copilot entry point → `AGENTS.md`)
