# MCP Network Tools Runbook

AXIS exposes a read-only MCP surface over stdio so external MCP clients can inspect cluster state without adding a daemon.

## Start

```bash
go run ./cmd/axis mcp serve
```

## Available surfaces

- Resource: `cluster://snapshot`

**Read-only diagnostic tools (19, all carry `readOnlyHint: true`):**

- Tool: `axis_network_audit`: local TCP binding observations, explicit unknowns; no remote reachability or authentication claim
- Tool: `cluster_snapshot`
- Tool: `placement_decision`
- Tool: `simulate_workload_plan`
- Tool: `verify_execution_safety`
- Tool: `inference_route_explain`
- Tool: `model_catalog`: every observed model per node (loaded/installed, on-node/cloud-proxy, capabilities) plus the nodes that could not be observed; the same document as `axis model catalog` and `GET /v2/models`
- Tool: `axis_health`
- Tool: `axis_tools`
- Tool: `ip_addr`
- Tool: `tailscale_status`
- Tool: `tailscale_ping`
- Tool: `wireguard_status`
- Tool: `docker_ps`
- Tool: `ssh_connectivity_test`
- Tool: `git_status`
- Tool: `list_lifecycle_events`
- Tool: `get_recent_events`
- Tool: `register_event_interest`

**Advisory lease tools (3, not marked read-only — they write to the local reservation ledger):**

- Tool: `triangle_request_lease`
- Tool: `triangle_release_lease`
- Tool: `triangle_heartbeat_lease`

Registrations live in `internal/mcp/server.go` (`registerTools`, 16), `internal/mcp/inference_route.go` (1), `internal/mcp/model_catalog.go` (`registerModelTools`, 1 plus the inference route), `internal/mcp/network_audit.go` (1), and `internal/mcp/triangle.go` (`registerTriangleTools`, 3).

## Verify

```bash
go test ./...
go run ./cmd/axis task context "set up wireguard between two nodes"
go run ./cmd/axis mcp serve --transport stdio
```

## Safety

- 19 of 22 tools are read-only; the 3 `triangle_*_lease` tools are advisory lease primitives that write to the local reservation ledger and are not marked read-only.
- No secrets are exposed.
- AXIS still uses the same discovery, snapshot, placement, and SSH transport code paths.
