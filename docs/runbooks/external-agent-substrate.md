# Using Axis as an agent substrate

How external coding agents, MCP clients, HTTP bots, and local automations should
consume Axis. This is **not** the contributor guide (`AGENTS.md`).

## Truth Rule

MCP, HTTP, A2A, and `axis agent` output are **advisory** unless backed by a real
snapshot or live probe. Prefer payloads that carry `source` / `age` (and, for
machine JSON, `axis.output/v1`). When unsure, surfaces must say "not observed" —
never invent cluster inventory.

## Preferred surfaces (today)

| Job | Prefer |
| --- | --- |
| Compact placement-aware context for an LLM | `axis task context --format json --cached "…"` |
| Editor / agent-host tools | `axis mcp serve` (stdio or Streamable HTTP) |
| Local machine JSON fact plane | unix socket `~/.axis/axis.sock` → `/snapshot`, `/v2/*` |
| Placement with exit codes | `axis task place --format json` (exit **3** when nothing fits) |
| Daemon / cache health envelope | `axis daemon status` (`axis.output/v1`) |

Do **not** treat `axis agent` chat text as cluster truth — call tools or the
CLI/HTTP/MCP fact plane instead.

## Cache vs live (important)

- `axis status` and `axis task place` are **cache-first**. Use `--live` to force
  a sweep; `--cached-only` fails instead of falling back.
- `axis task context` **live-sweeps by default**. Pass `--cached` or
  `--cached-only` to read the daemon publication. There is **no `--live` flag**.
  `--cached` does **not** apply the 5-minute stale gate used by status/place — an
  aged publication can still return as `daemon-cache`. Prefer `--cached` when the
  daemon is up and you want a stable substrate read.

## MCP notes

- **27 tools:** 24 read-only diagnostics + 3 advisory lease writers
  (`triangle_*_lease`). Lease tools mutate the real local ledger under advisory
  policy; they are not an execution bypass.
- `list_reservations` / `inspect_reservation` read the ledger with
  `LoadReadOnly` (no reclaim). `triangle_heartbeat_lease` also loads with
  `LoadReadOnly` before writing the heartbeat (liveness refresh; does not
  extend expiry), so it does not reclaim unrelated stale/expired siblings
  (`destructiveHint: false`).
- `triangle_request_lease` accepts `duration_seconds` up to 86400 (24 h) and
  refuses more; 0 or omitted gives 120 s. A lease cannot be extended. Request
  a new lease with a fresh `id` for longer work; repeating the first request is
  refused as a duplicate, even after release. If both do not fit on the node,
  release the first; another requester can take the capacity in between.
- `placement_decision` returns the selected node; `simulate_workload_plan`
  returns the ranked candidate list. Cache behavior is serve-time `--cached` /
  session cache — there is no per-call `cached` argument on simulate.
- `axis_tools` lists **this MCP server’s** tools (not the HTTP `/tools` catalog).
- Transports: stdio (default) or `--transport http` (requires `--token-env`;
  non-loopback also needs `--allow-insecure-http`). Not mounted on `axis serve`.

Canonical inventory: `docs/runbooks/mcp-network-tools.md`.

## HTTP / A2A

- Default listener: `~/.axis/axis.sock` + bearer (`~/.axis/token` or
  `AXIS_API_TOKEN`).
- Sole remaining v2 stub observed: `GET /v2/history` → 501.
- A2A observe skills work on the **local** unix socket. Cross-node dial to
  `nodes.yaml` peers is wired but **not functional** (auth and reachability
  failures; see the A2A runbook for the distinct timeout vs 401 cases).
  Do not rely on `axis task delegate <remote-node>` until a reviewed credential
  model lands. See `docs/runbooks/a2a-task-delegation.md`.

## Exit codes (bots)

| Code | Meaning |
| --- | --- |
| 0 | OK |
| 1 | Generic error |
| 2 | Config load |
| 3 | No node fits (placement) |
| 4 | Command fail |
| 5 | Context write |
| 6 | I/O |
| 7 | Model unlisted |

`axis status`, `axis task place`, and `axis task context` with `--format json`
emit `axis.output/v1` (prior payload under `data`). See `docs/machine-output.md`.

## Recipe

```bash
# Daemon-backed compact context (preferred when axis serve / daemon is up)
axis task context --format json --cached "compile a large rust project"

# MCP for editors / agent hosts
axis mcp serve --transport stdio
# or: axis mcp serve --transport http --token-env AXIS_API_TOKEN

# Local HTTP fact plane (documentation addresses only in examples)
S=~/.axis/axis.sock; T=$(cat ~/.axis/token)
curl -s -H "Authorization: Bearer $T" --unix-socket "$S" http://localhost/v2/cluster
curl -s -H "Authorization: Bearer $T" --unix-socket "$S" http://localhost/snapshot

axis daemon status   # axis.output/v1
```

## See also

- `docs/runbooks/mcp-network-tools.md`
- `docs/runbooks/a2a-task-delegation.md`
- `docs/machine-output.md`
- `docs/integrations/agent-hooks-and-mcp.md`
