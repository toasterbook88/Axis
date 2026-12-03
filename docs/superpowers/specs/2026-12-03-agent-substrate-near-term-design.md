# Agent substrate near-term (MCP parity, machine output, runtime prompt)

Date: 2026-12-03.

## Problem

External coding agents, MCP clients, and HTTP/A2A bots already have Axis surfaces
(MCP 21 tools, `/v2/*`, `axis task context`, `axis.output/v1` on `daemon status`,
`axis agent`). Friction is integrator clarity and small contract gaps:

1. No first-class “use Axis as substrate” runbook; hooks/MCP and local-assist docs
   are stale (false “no lifecycle events”, removed `axis chat`, stdio-only MCP).
2. MCP can write the reservation ledger (`triangle_*_lease`) but cannot list or
   inspect entries; `axis_tools` returns the HTTP tool catalog, not the 21 MCP
   tools; `simulate_workload_plan` advertises an unused `cached` argument; lease
   tools lack DestructiveHint for well-behaved clients.
3. Only `axis daemon status` uses `axis.output/v1`; `status`, `task place`, and
   `task context` JSON use bespoke top-level shapes.
4. `axis agent` injects the full contributor `AGENTS.md` (CI gates, §8, merge
   rules), which pollutes runtime cluster sessions.

## Non-goals

- No MCP, HTTP, or A2A execution bypass; no `confirm=YES` weakening; no granting
  control authority to lifecycle event subscribers.
- No new MCP tools beyond reservation list/inspect; no `node_facts`, mesh,
  capability, or doctor MCP tools in this change.
- No `axis agent -p --format json` turn envelope (follow-up).
- No cross-node A2A auth, shell confinement, persistent A2A board, or capability
  action gating.
- No merge of `placement_decision` and `simulate_workload_plan` (document only).
- No OpenAPI generation; no changing `task context` cache-default to cache-first
  (document the footgun; CLI default change is a separate footgun-fix).
- No mounting MCP on `axis serve`; HTTP MCP stays a separate process.

## Design

### 1. Docs (exempt from §8 code gate; ship in the same PR)

- Add `docs/runbooks/external-agent-substrate.md`: preferred surfaces
  (`task context --format json`, `mcp serve`, unix-socket `/snapshot` + `/v2/*`),
  exit codes, cache vs `--live`, Truth Rule / advisory banner, A2A local-only
  until auth exists, recipe block with RFC 2606 / docs IPs only.
- Link from README (Integrations / MCP area) and `AGENTS.md` §1 (one line, not a
  tutorial).
- Refresh `docs/integrations/agent-hooks-and-mcp.md` to live events + in-process
  interest registry + stubbed bidirectional callbacks; remove “late May 2026 /
  no formal lifecycle events”.
- Fix `docs/runbooks/local-assist.md` (`axis agent`, not `axis chat`).
- Correct MCP transport claims in the MCP runbook (stdio default; Streamable HTTP
  with `--token-env`).
- `docs/current-state.md`: sole remaining v2 stub is `GET /v2/history` → 501.
- `IMPROVEMENTS.md`: historical banner; demote live routes marked 501.
- Optionally note `internal/a2a` in `docs/lifecycle.md` if missing.
- Update MCP tool counts everywhere `hack/verify-doc-facts.sh` checks (AGENTS,
  README, architecture, current-state, lifecycle, mcp runbook).

### 2. MCP reservation read tools + schema hygiene

**New tools** (read-only, `WithReadOnlyHintAnnotation(true)`):

| Tool | Args | Behavior |
| --- | --- | --- |
| `list_reservations` | optional `node` | Load local ledger (lock+Load); return entries (+ optional node filter) and `summary` from `Ledger.Summary()`. Does not invent capacity; ledger is local state. |
| `inspect_reservation` | required `id` | Same load path; return the matching entry or a tool error if missing. |

Register beside triangle tools in `internal/mcp/triangle.go` (or a sibling
`reservations.go` in the same package). Counts become **23 tools (20 read-only +
3 advisory lease)**.

**Schema hygiene:**

- `axis_tools`: return the MCP server’s own tool names/descriptions/annotations
  (not `daemon.ToolDefinitions()` HTTP catalog). Implementation: pass the
  `*mcpserver.MCPServer` into the handler (or build a static inventory function
  used by registration and by the tool) so the list matches `s.AddTool` reality.
- `simulate_workload_plan`: remove the unused `cached` boolean argument; cache
  behavior remains serve-time `--cached` / session cache only. Document in the
  runbook.
- `triangle_request_lease` / `triangle_release_lease`: add
  `WithDestructiveHintAnnotation(true)` (they mutate the ledger). Heartbeat:
  `WithDestructiveHintAnnotation(false)` (extends TTL; not a delete). Keep
  descriptions honest that writes are real ledger state under advisory policy.
- Document dual placement tools in the substrate runbook (decision vs ranked
  simulate); do not merge them here.

**Doctrine:** still no MCP execution tool. Lease writes remain the only mutators.

### 3. Broaden `axis.output/v1`

When `--format json` succeeds for:

- `axis status`
- `axis task place`
- `axis task context`

emit `writeMachineOutput` with:

- `schema_version`: `axis.output/v1`
- `command`: `status` | `task place` | `task context`
- `data`: the previous command-specific payload (`statusOutput`,
  `taskPlaceOutput`, `ContextOutput`) unchanged inside `data`
- `warnings`: always an array (may be empty); may include snapshot warnings
  mapped to `{kind,message}` when present on the snapshot
- `ok` / `status`:
  - `status`: `ok=true`, `status=fresh` when source is daemon-cache and age is
    within the normal cache window language already used by the command; use
    `stale` when the rendered age/source indicates a stale cache read; use
    `degraded` when the snapshot carries warnings but is still returned; on
    successful live discovery use `fresh` with `ok=true`. Prefer mapping from
    existing `source`/`age` strings rather than inventing new freshness probes.
  - `task place`: `ok` mirrors `decision.OK`; when no node fits keep exit code 3
    and set `ok=false`, `status` still reflecting snapshot freshness (not “no
    fit” as a schema status — use `ok` + `data.decision` for that). Allowed
    `status` values remain those in `docs/machine-output.md`.
  - `task context`: `ok=true` on successful emit; freshness from `source` as above.

YAML for `axis status --format yaml` stays the unwrapped `statusOutput` (no
envelope) so this PR only migrates the JSON automation path named in research.
Text formats unchanged.

Update `docs/machine-output.md` with the migration matrix and stderr/stdout
rules once. Update golden/unit tests that decode these JSON shapes.

### 4. Runtime vs contributor prompt injection

- Add repo-root `AXIS_AGENT.md`: short operator/runtime instructions (Truth Rule,
  prefer tools/fact plane over prose, public-boundary reminder, pointer to the
  substrate runbook). No CI/§8/merge process content.
- Change `loadRepoInstructions` to prefer `AXIS_AGENT.md` over `AGENTS.md` in the
  same directory walk (nearest directory still wins; if a directory has only
  `AGENTS.md`, use it). Truncation and sentinel rules unchanged.
- Update `formatRepoInstructionsBlock` label to name the actual file.
- Update `AGENTS.md` intro: coding agents use `AGENTS.md`; `axis agent` prefers
  `AXIS_AGENT.md` when present.
- Tests: prefer runtime file when both exist; fall back to `AGENTS.md`; truncation.

## Alternatives

1. **Docs-only PR** — highest leverage for discovery, but leaves the ledger read
   gap and JSON parser fragmentation that bots hit immediately after the runbook.
2. **Wrap MCP list in HTTP `/v2/reservations` proxy only** — bots already have
   HTTP; MCP-first Path 2 still needs parity without forcing a second transport.
3. **Dual-emit both old JSON and envelope** — avoids breakages but forces two
   parsers forever; explicit migration with `data` preserving the old payload is
   enough for one-hop adapters.
4. **Tagged sections inside `AGENTS.md`** — keeps one file but fragile for
   non-Axis repos and still ships contributor noise unless extraction is perfect.
   A sibling `AXIS_AGENT.md` is clearer and opt-in for other repos.

## Research

- Prior art: MCP tool annotations (`readOnlyHint` / `destructiveHint`) as
  advisory client metadata (mcp-go `With*HintAnnotation`); Axis already documents
  they are not a security boundary (`internal/mcp/doc.go`).
- Machine envelope already proven on `daemon status` (`cmd/axis/output.go`,
  `docs/machine-output.md`).
- Path 2 / Phase B in `docs/future-roadmap.md` ranks MCP-native cluster context.
- Measurement: success is (a) doc-facts + MCP registration counts green at 23/20/3,
  (b) new reservation tools round-trip in package tests against a temp ledger,
  (c) JSON golden/decode tests for the three enveloped commands, (d) agent
  injection tests for `AXIS_AGENT.md` preference. No microbenchmark required.

## Tests

- `internal/mcp`: list/inspect happy path + missing id; `axis_tools` contains
  MCP names including the new tools and not HTTP-only `axis_execute`; simulate
  tool schema has no `cached` property; lease tools expose DestructiveHint.
- `cmd/axis`: status / task place / task context JSON decode as `axis.output/v1`
  with prior payload under `data`; task place exit 3 still when `ok=false`.
- `internal/agent`: `AXIS_AGENT.md` preferred; `AGENTS.md` fallback; injection
  into system prompt.
- `hack/verify-doc-facts.sh` / related count strings updated.

## Review

(spec and diff reviews recorded below per AGENTS.md §8)
