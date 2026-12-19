# MCP Network Tools Runbook

AXIS exposes a read-only diagnostics + advisory lease MCP surface so external MCP
clients can inspect cluster state without adding execution authority. Default
transport is stdio; Streamable HTTP is also supported.

## Start

```bash
go run ./cmd/axis mcp serve
# or Streamable HTTP (token required even on loopback):
# go run ./cmd/axis mcp serve --transport http --token-env AXIS_API_TOKEN
```

## Available surfaces

- Resource: `cluster://snapshot`

**Read-only diagnostic tools (24, all carry `readOnlyHint: true`):**

- Tool: `axis_network_audit`: local TCP binding observations, explicit unknowns; no remote reachability or authentication claim
- Tool: `cluster_snapshot`
- Tool: `placement_decision`
- Tool: `simulate_workload_plan`
- Tool: `verify_execution_safety`
- Tool: `inference_route_explain`
- Tool: `model_catalog`: every observed model per node (loaded/installed, on-node/cloud-proxy, capabilities) plus the nodes that could not be observed; the same document as `axis model catalog` and `GET /v2/models`
- Tool: `axis_health`
- Tool: `axis_tools` (this MCP server’s catalog — not the HTTP `/tools` list)
- Tool: `list_reservations`
- Tool: `inspect_reservation`
- Tool: `terminal_list` requires host opt-in in `~/.axis/terminals.yaml`. Call it without a node for `summary.report`, totals, and per-host observation times and stale flags. Current and last-seen panes are counted separately. A missing observation leaves the inventory unknown. Host rows count panes by agent status, including blocked. A transcript reference can be an opaque ID or a path and does not grant read permission. Call again with `node` to get a compact `panes` index. Pass `cached_only: true` to reuse the previous observation. Pass its `pane_id` as `pane` and its `terminal_id` as `expect_terminal_id` to `terminal_status` or `terminal_read`.
- Tool: `terminal_status`: live metadata for one Herdr pane (`expect_terminal_id` detects restarts/reuse via `pane_changed`)
- Tool: `terminal_read`: bounded, host-redacted transcript turns or passive `visible` screen output (`untrusted: true`; requires host `allow_read: true`)
- Tool: `ip_addr`
- Tool: `tailscale_status`
- Tool: `tailscale_ping`
- Tool: `wireguard_status`
- Tool: `docker_ps`
- Tool: `ssh_connectivity_test`
- Tool: `git_status`
- Tool: `list_lifecycle_events`
- Tool: `get_recent_events`
- Tool: `register_event_interest` (in-process interest registry; bidirectional callbacks not wired)

**Advisory lease tools (3, not marked read-only — they write to the local reservation ledger; request/release carry `destructiveHint: true`, heartbeat `false`):**

- Tool: `triangle_request_lease` (`duration_seconds` is at most 86400, 24 h; 0 or omitted gives 120 s; request a new lease with a fresh `id` for longer work)
- Tool: `triangle_release_lease`
- Tool: `triangle_heartbeat_lease` (liveness refresh; does not extend expiry: `LoadReadOnly` then `Heartbeat`; does not reclaim unrelated stale/expired siblings)

Registrations live in `internal/mcp/server.go` (`registerTools`), `internal/mcp/inference_route.go`, `internal/mcp/model_catalog.go`, `internal/mcp/network_audit.go`, `internal/mcp/reservations.go` (2 read tools), `internal/mcp/terminals.go` (3 read tools), and `internal/mcp/triangle.go` (`registerTriangleTools`, 3).

External-agent recipe: `docs/runbooks/external-agent-substrate.md`.

## Verify

```bash
go test ./...
go run ./cmd/axis task context --cached "set up wireguard between two nodes"
go run ./cmd/axis mcp serve --transport stdio
```

## Safety

- 24 of 27 tools are read-only; the 3 `triangle_*_lease` tools are advisory lease primitives that write to the local reservation ledger and are not marked read-only.
- No MCP execution bypass; no secrets are exposed.
- AXIS still uses the same discovery, snapshot, placement, and SSH transport code paths.
