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

- Add `docs/runbooks/external-agent-substrate.md`: preferred surfaces, exit
  codes, Truth Rule / advisory banner, A2A local-only until auth exists, recipe
  block with RFC 2606 / docs IPs only.
- **Cache footgun (required runbook sentences):** `axis status` and
  `axis task place` are cache-first (optional `--live` / `--cached-only`).
  `axis task context` live-sweeps unless `--cached` or `--cached-only`; it has
  **no `--live` flag**; `--cached` does not apply the 5-minute stale gate used by
  status/place (a stale publication can still be returned as `daemon-cache`).
  Preferred recipe for daemon-backed context: `axis task context --format json --cached "…"`.
- Link from README experimental-commands table (MCP row) and `AGENTS.md` §1
  (one line, not a tutorial). There is no README “Integrations” heading.
- Refresh `docs/integrations/agent-hooks-and-mcp.md` to live events + in-process
  interest registry + stubbed bidirectional callbacks; remove “late May 2026 /
  no formal lifecycle events”.
- Fix `docs/runbooks/local-assist.md` (`axis agent`, not `axis chat`).
- Correct MCP transport claims: stdio default **plus** Streamable HTTP
  (`--transport http`, requires `--token-env`) in the MCP runbook, the README
  MCP row, `docs/architecture.md`, and `STRUCTURE.md` (not runbook-only).
- `docs/current-state.md`: sole remaining v2 stub is `GET /v2/history` → 501.
- `IMPROVEMENTS.md`: historical banner; demote live routes marked 501.
- Note `internal/a2a` in `docs/lifecycle.md` if missing.
- Update MCP tool counts in every file `hack/verify-doc-facts.sh` checks
  (AGENTS, README, architecture, current-state, lifecycle) **and** the MCP /
  substrate runbooks by hand (the gate does not read those runbooks).

### 2. MCP reservation read tools + schema hygiene

**New tools** (read-only, `WithReadOnlyHintAnnotation(true)`):

| Tool | Args | Behavior |
| --- | --- | --- |
| `list_reservations` | optional `node` | `LockFile` + `LoadReadOnly` + `UnlockFile`; return entries (optional node filter via `Entries` / `EntriesForNode`) and `summary` from `Ledger.Summary()`. Stale and expired entries are **returned, not reclaimed**. Does not invent capacity; ledger is local state. |
| `inspect_reservation` | required `id` | Same load path; return the matching entry or a tool error if missing. Stale/expired ids still return the entry when present on disk. |

**Registration site (required):** put both tools in `internal/mcp/reservations.go`
(or another non-`triangle.go` file). `hack/verify-doc-facts.sh` counts every
`s.AddTool(` in `triangle.go` as an advisory lease; read tools there make
23/20/3 impossible. Counts become **23 tools (20 read-only + 3 advisory lease)**.

**Schema hygiene:**

- `axis_tools`: return the MCP server’s own tool names/descriptions/annotations
  (not `daemon.ToolDefinitions()` HTTP catalog). Implementation: pass the
  `*mcpserver.MCPServer` into the handler (or build a static inventory function
  used by registration and by the tool) so the list matches `s.AddTool` reality.
- `simulate_workload_plan`: remove the unused `cached` boolean argument; cache
  behavior remains serve-time `--cached` / session cache only. Document in the
  runbook.
- `triangle_request_lease` / `triangle_release_lease`:
  `WithDestructiveHintAnnotation(true)`. `triangle_heartbeat_lease`:
  `WithDestructiveHintAnnotation(false)` (extends TTL; not a delete). Load
  with `LoadReadOnly` before `Heartbeat` so a TTL refresh does not reclaim
  unrelated stale/expired siblings. Keep descriptions honest that writes are
  real ledger state under advisory policy.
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
- `warnings`: always an array (may be empty). When mapping snapshot warnings,
  use `{kind,message}` only (drop `Node` — intentional; `machineWarning` has no
  node field). `task place` has no snapshot in `data`; include snapshot warnings
  in the envelope only when the command path still has the snapshot in hand;
  otherwise `warnings` may be empty even if the underlying read had warnings.

#### Envelope `ok` / `status` table (keyed by command `source`)

Priority: apply the first matching row. Successful `status` / `task place` never
return a stale *publication* as `daemon-cache` when the 5-minute gate trips —
`--cached-only` errors; otherwise the loader yields `live-fallback`.
`task context --cached` can still surface an aged `daemon-cache` (no 5-minute
gate); that row is intentional.

| Command | `source` | Snapshot warnings | Envelope `status` | Envelope `ok` (before decision overlay) |
| --- | --- | --- | --- | --- |
| status, task place | `daemon-cache` or `disk-cache` | empty | `fresh` | `true` |
| status, task place | `daemon-cache` or `disk-cache` | non-empty | `degraded` | `false` |
| status, task place | `live` or `live-runtime` | empty | `fresh` | `true` |
| status, task place | `live` or `live-runtime` | non-empty | `degraded` | `false` |
| status, task place | `live-fallback` | any | `degraded` | `false` |
| task context | `daemon-cache` or `disk-cache` | n/a (ContextOutput has no snapshot warnings list; envelope `warnings` may be empty) | `fresh` | `true` |
| task context | `live` / `live-fallback` / other | n/a | `fresh` if source is `live`; else `degraded` | `true` if source is `live` or `daemon-cache`/`disk-cache`; `false` for `live-fallback` |

`ContextOutput` gains optional `age` (publication cache age string) so bots can
see aged `--cached` reads even when envelope `status` stays `fresh`.

Allowed `status` strings remain those in `docs/machine-output.md`
(`fresh`, `stale`, `degraded`, `unavailable`, `incompatible`). These three
commands do not emit `stale` / `unavailable` / `incompatible` on a successful
JSON write (those dispositions error or fall back before emit, except
`task context --cached` aged cache which stays `fresh` with `ok=true` and the
age visible in `data.age` — bots must read `data`, not assume 5-minute
freshness).

**`task place` decision overlay:** after the table above, if `!decision.OK`, set
envelope `ok=false` (freshness `status` unchanged). Use `data.decision` for
no-fit detail — do not invent a schema `status` for “no fit”.

**Exit codes (breaking, explicit):** today text `task place` exits 3 on no-fit;
`--format json` exits **0** with `"ok": false` in the old payload. This change
makes JSON no-fit exit **3** as well, after writing the enveloped JSON body to
stdout. Document the break in `docs/machine-output.md`.

YAML for `axis status --format yaml` stays the unwrapped `statusOutput` (no
envelope). Text formats unchanged.

Update `docs/machine-output.md` with the migration matrix and stderr/stdout
rules once. Update golden/unit tests that decode these JSON shapes.

### 4. Runtime vs contributor prompt injection

- Add repo-root `AXIS_AGENT.md`: short operator/runtime instructions (Truth Rule,
  prefer tools/fact plane over prose, public-boundary reminder, pointer to the
  substrate runbook). No CI/§8/merge process content.
- Change `loadRepoInstructions` to prefer `AXIS_AGENT.md` over `AGENTS.md` in the
  **same** directory. Walk order unchanged (nearest directory wins). If the
  nearest directory has only `AGENTS.md`, use it. If `AXIS_AGENT.md` exists but
  is empty/whitespace, fall through to `AGENTS.md` in that same directory before
  walking to the parent (same empty-skip spirit as today). Truncation and
  sentinel rules unchanged.
- Update `formatRepoInstructionsBlock` label to name the actual file.
- Update `AGENTS.md` intro: coding agents use `AGENTS.md`; `axis agent` prefers
  `AXIS_AGENT.md` when present.
- Tests: prefer runtime file when both exist; empty runtime falls through to
  same-dir `AGENTS.md`; nearest-dir `AGENTS.md` wins over parent `AXIS_AGENT.md`;
  truncation; injection into system prompt.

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
  (b) new reservation tools round-trip in package tests against a temp ledger
  including a stale entry that remains on disk after list/inspect, (c) JSON
  decode tests for the three enveloped commands plus the ok/status table rows,
  (d) agent injection tests for `AXIS_AGENT.md` preference. No microbenchmark
  required.

## Tests

- `internal/mcp`: list/inspect happy path + missing id + optional `node` filter;
  stale entry still present on disk after list and inspect (`LoadReadOnly`);
  `axis_tools` contains MCP names including the new tools and not HTTP-only
  `axis_execute`; simulate tool schema has no `cached` property;
  `triangle_request_lease` / `triangle_release_lease` DestructiveHint true;
  `triangle_heartbeat_lease` DestructiveHint false and does not reclaim a
  stale sibling (`LoadReadOnly` then `Heartbeat`).
- `cmd/axis`: status / task place / task context JSON decode as `axis.output/v1`
  with prior payload under `data` (including `data.decision` on task place and
  `data.age` on aged cached task context); at least one row from the ok/status
  table (fresh cache, degraded with warnings, live-fallback); task place JSON
  no-fit writes envelope then exits 3; `axis status --format yaml` remains
  unwrapped `statusOutput` (no `schema_version`).
- `internal/agent`: `AXIS_AGENT.md` preferred; empty runtime → same-dir
  `AGENTS.md`; nearer `AGENTS.md` beats parent `AXIS_AGENT.md`; truncation;
  injection into system prompt.
- `hack/verify-doc-facts.sh` / related count strings updated.

## Review

Kind: spec
Reviewer: fresh-context subagent (Cursor Task)
Model: Grok (grok-4.7-high); Claude Opus 5.5 and GPT-5.6 Sol unavailable on this run's weekly usage
Base: 34b6389a206fd278ac2b2a354abd41dd0f74433e
Head: 9042bd332fadaadc2d0e161b4c77313e0cb2412f
Date: 2026-12-03
Verdict: approve-with-changes

1. Major: envelope status rules contradicted each other on successful reads. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: replaced contradictory ok/status bullets with the source-keyed table and explicit task-context / live-fallback rules.

2. Major: read-only reservation tools specified Ledger.Load, which deletes stale leases. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: LoadReadOnly; stale/expired returned, not reclaimed; stale-on-disk test required.

3. Major: "keep exit code 3" was not the current JSON no-fit behavior. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: JSON no-fit exit 3 called out as an explicit breaking change; body written before non-zero exit.

4. Major: registering read tools in triangle.go cannot satisfy 23/20/3. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: register read tools only outside triangle.go.

5. Major: preferred task-context recipe did not match that command's cache behavior. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: required runbook sentences for the task-context cache footgun; recipe uses --cached.

6. Minor: doc edits named a README section that is not there and left other stdio-only claims. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: README link target plus stdio/HTTP claims in README, architecture, STRUCTURE; runbook counts by hand.

7. Minor: listed tests stayed green if several specified behaviors were wrong. Fixed in 07c74aa214ea96a8b267e520d2e5880aec55c20f: expanded test list (node filter, three DestructiveHint values, yaml unwrap, nearest-directory preference).

Questions:

- If AXIS_AGENT.md in a directory is empty or whitespace, does loadRepoInstructions fall through to AGENTS.md in that same directory? verified: empty AXIS_AGENT.md falls through to same-dir AGENTS.md.

- When mapping snapshot warnings into machineWarning, is dropping Node intentional? verified: dropping Node on mapped warnings is intentional.

Kind: diff
Reviewer: fresh-context subagent A (Cursor Task)
Model: Grok (grok-4.7-high)
Base: 5a8c9015f2fb3cbe488498afe60ee163946f13f1
Head: e16cf469f5afaaf474016b4ffbc697048c8d166a
Date: 2026-12-03
Verdict: approve-with-changes

1. Minor: committed tests never decode axis task context JSON and task-place test skips data.decision. Fixed in 95ba7ccdcb2bc2dc628565bfe667eec60e3d45c9: added TestTaskContextJSONUsesAxisOutputV1, TestTaskContextCachedJSONIncludesAge, and data.decision assertion on no-fit.

Questions:

- Task context leaves envelope warnings empty even when the snapshot has warnings. verified: intentional per the ok/status table (n/a; envelope warnings may be empty).

- Substrate A2A blurb collapsed distinct failure modes. verified: softened to point at the A2A runbook for timeout vs 401.

Kind: diff
Reviewer: independent fresh-context subagent B (Cursor Task)
Model: Grok (grok-4.7-xhigh)
Base: 5a8c9015f2fb3cbe488498afe60ee163946f13f1
Head: e16cf469f5afaaf474016b4ffbc697048c8d166a
Date: 2026-12-03
Verdict: approve-with-changes

1. Major: aged task-context JSON was fresh with no readable age. Fixed in 95ba7ccdcb2bc2dc628565bfe667eec60e3d45c9: ContextOutput.age from publicationAge; machine-output and spec updated.

2. Minor: JSON decode coverage short of task context and data on task place. Fixed in 95ba7ccdcb2bc2dc628565bfe667eec60e3d45c9 (same tests as review A).

3. Minor: refreshed event catalog omitted eight live events. Fixed in 95ba7ccdcb2bc2dc628565bfe667eec60e3d45c9: hooks doc lists all twenty event constants.

4. Minor: daemon publication_id binding removed from machine-output.md. Fixed in 95ba7ccdcb2bc2dc628565bfe667eec60e3d45c9: restored under the daemon-status row.
