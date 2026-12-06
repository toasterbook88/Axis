# Axis Terminal Awareness (Read-Only Herdr Backend over SSH)

Date: 2026-12-05. Status: design spec (pending fresh-context spec review before feature code).

## Problem

Operators running coding agents, plain shells, and interactive TUIs across multiple enrolled AXIS nodes have no unified way to answer cross-machine terminal questions such as *"What's running, what's blocked, and where did the latest handoff land?"* Today, answering that question requires remembering which machines hold active work, SSHing or attaching to Herdr on each host, checking pane statuses manually, and correlating terminal viewports with harness transcript files on disk.

An offline spike (`tap.py`, summarized in `## Research`) confirmed both the value and the failure modes of aggregating terminal state:

- Cross-pane evidence spans heterogeneous sources: structured harness JSONL logs carry complete turns and handoff filenames, while plain shells and unrecognized TUIs exist only on screen.
- Naive aggregation breaks trust silently: gating transcript reads on Herdr's pane `revision` misses new turns on harnesses whose revision stays fixed; selecting the oldest turns in a time window hides recent work; matching a pane to a transcript by working directory alone can expose the wrong conversation when two panes of the same agent share a directory; and polling via CLI subprocesses does not scale cleanly.

AXIS already owns node enrollment (`~/.axis/nodes.yaml`), verified SSH transport (`internal/transport`), CLI ergonomics (`cmd/axis`), an advisory agent (`internal/agent`), and a read-only MCP server (`internal/mcp`). Adding read-only terminal awareness behind a shared `internal/terminals` package gives both operators and `axis agent` cross-machine visibility into existing Herdr sessions without migrating terminals or adding a new daemon or network listener.

## Non-goals

- **No terminal mutation or input injection.** v1 is strictly read-only (`list`, `status`, `read`). No `prompt`, `send-keys`, `split`, `start`, `close`, or `focus` operations.
- **No persistent push connector or new HTTP listener.** v1 reuses AXIS's existing SSH transport (`internal/transport`) for on-demand pull rather than adding a new per-host daemon or authenticated HTTP/SSE service. Instant fleet-wide push notifications ("notify me when anything becomes blocked") are explicitly out of scope for v1.
- **No dedicated Terminals TUI view in v1.** `axis tui` / `internal/console` integration is deferred to phase 2 after the two-host CLI/agent pilot validates which states and actions belong on screen.
- **No standalone `herdr-mcp` server.** MCP clients consume the same read-only tools through AXIS's existing `internal/mcp` server.
- **No continuous recording, scrollback retention, or fleet activity timeline.** v1 answers live questions from current Herdr panes, reliably mapped transcripts, and a metadata-only last-seen cache. Opt-in host-local recording and replay remain a separate future capability.
- **No coupling to `ClusterSnapshot`, `axis status`, or placement.** A stopped Herdr server, missing socket, or unreachable host must never degrade hardware facts, daemon refresh cadence, or `internal/placement` rankings.
- **No changes to `~/.axis/nodes.yaml` schema.** Existing strict YAML validation in `internal/config` stays untouched; host-local terminal access policy lives in a separate optional file (`~/.axis/terminals.yaml`).
- **No Axis-owned terminal runtime.** Herdr continues running terminals; `internal/terminals` isolates Herdr behind a backend interface so a future runtime can sit behind the same contract.

## Design

### 1. Package placement and trust boundary

Add a new package `internal/terminals` in **Layer 2 (Snapshot)** of the `AGENTS.md` §4 tier layout:

- `internal/terminals` imports only Support (`internal/config`, `internal/models`, `internal/persist`, `internal/lockutil`) and Layer 1 (`internal/transport`).
- Neither `internal/facts`, `internal/snapshot`, `internal/daemon`, nor `internal/placement` imports `internal/terminals`. `hack/verify-import-tiers.go` enforces this isolation with zero allowlist exceptions.
- Layer 5 advisory consumers (`internal/agent`, `internal/mcp`) and `cmd/axis` (`cmd/axis/terminal.go`) call the same `internal/terminals` service API.

```text
cmd/axis (axis terminal) ──┐
internal/agent (3 tools) ──┼──> internal/terminals (Layer 2) ──> internal/transport (Layer 1 SSH)
internal/mcp   (3 tools) ──┘          │                                   │
                                      ├─ local Herdr Unix socket          └─ remote: axis terminal ... --local --format json
                                      ├─ local harness transcripts + host-local policy/redactor
                                      └─ ~/.axis/terminals-cache.json (metadata-only freshness cache)
```

### 2. Canonical pane addressing and data model

A pane ID alone (`w1:p1`) is scoped to one Herdr server and collides across machines and named sessions. Every record and request addresses a pane by the 3-tuple:

- `node`: AXIS node name from `nodes.yaml` (e.g., `node-1`)
- `session`: Herdr session name (default `"default"`)
- `pane_id`: Herdr opaque pane ID (e.g., `w1:p4`)

Core structs (`internal/terminals/types.go`):

- `PaneSummary` (metadata only — never contains terminal content):
  - `Node`, `Session`, `PaneID`, `WorkspaceID`, `TabID`, `TabName`, `Title`, `CWD`
  - `Agent` (nullable string), `AgentStatus` (`idle | working | blocked | done | unknown | none` — keeping `unknown` and plain-shell `none` distinct from `idle`)
  - `LiveProcs` (`[]string`, foreground process names from `pane.process_info` to prove liveness rather than trusting stale TUI screen frames)
  - `Revision` (`uint64`, from `session.snapshot` — never from `pane.read`)
  - `AgentSession` (`*SessionRef`: `{Source, Kind, Value}`)
  - `ReadAllowed` (`bool`) and `ReadDeniedReason` (`string`, populated when host policy opts out content reads while keeping discovery visible)
  - `ObservedAt` (`time.Time`, RFC 3339 UTC)
- `HostInventory`:
  - `Node`, `Session`, `HostStatus` (`live | cached | unreachable | herdr_unavailable | error`)
  - `ObservedAt` (`time.Time`, when this host was last successfully probed), `Stale` (`bool`), `Error` (`string`, redacted)
  - `Panes` (`[]PaneSummary`)
- `PaneReadResponse`:
  - `Node`, `Session`, `PaneID`
  - `Source` (`transcript | visible | recent_unwrapped | unavailable`)
  - `ObservedAt` (`time.Time`), `Truncated` (`bool`), `Redactions` (`int`)
  - `TranscriptStatus` (`resolved | ambiguous | unavailable | not_requested`) and `TranscriptNote` (explains ambiguity or fallback)
  - `Turns` (`[]TranscriptTurn`, chronological, populated when `Source == "transcript"`)
  - `Excerpt` (`string`, bounded and redacted, populated for screen reads)
  - `Untrusted` (`bool`, always `true` — marks terminal/transcript bytes as untrusted evidence with no control authority)

### 3. Local Herdr socket client (NDJSON over Unix socket)

`internal/terminals/herdr.go` speaks NDJSON directly over the local Herdr Unix socket (`net.DialTimeout("unix", sockPath, d)`), avoiding `herdr` CLI subprocesses:

- Socket resolution:
  - If `session == ""` or `"default"`: `$HERDR_CONFIG_PATH` parent directory if set, else `$XDG_CONFIG_HOME/herdr/herdr.sock` or `~/.config/herdr/herdr.sock` (on macOS, also check `~/Library/Application Support/herdr/herdr.sock` if `~/.config/herdr/herdr.sock` does not exist, matching Herdr's platform config dir).
  - If named session (`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`): `<config-dir>/sessions/<session>/herdr.sock`.
- Protocol-22 wire methods used (verified in `## Research`):
  1. `session.snapshot` (`params: {}`) → reads `result.snapshot` (workspaces, tabs, panes, `revision`, `agent`, `agent_status`, `agent_session`, `scroll.viewport_rows`).
  2. `pane.process_info` (`params: {"pane_id": id}`) → reads `result.process_info` foreground process names to distinguish live panes from exited TUI buffers.
  3. `pane.read` (`params: {"pane_id": id, "source": src, "lines": n, "format": "text", "strip_ansi": true}`) → reads `result.read` (`text`, `truncated`, `source`).
- Wire pitfalls handled explicitly:
  - `ReadSource` wire enum uses snake_case `recent_unwrapped` (not the CLI flag spelling `recent-unwrapped`).
  - `pane.read` can return `revision: 0` even when `session.snapshot` reports a non-zero revision; `Revision` is always taken from `session.snapshot`.
  - When the socket is absent or returns `ECONNREFUSED`, the host returns `HostStatus: "herdr_unavailable"` cleanly rather than a transport failure.

### 4. Cross-machine SSH pull and independent freshness cache

`internal/terminals/coordinator.go` fans out over AXIS's existing `internal/transport.SSHExecutor` (using `nodes.yaml` hostnames, fallbacks, ports, users, and host-key verification):

- **Local host short-circuit:** For the node matching `models.FindLocalNode` (or `--local`), invoke the local backend directly in-process without SSH.
- **Remote host invocation:** Run a constrained remote command with strictly validated, shell-safe single-quoted arguments (allowlisted regexes for `--session`, `--pane`, `--source`, integer `--lines`/`--limit`, RFC 3339 `--since`):
  - Discovery: `axis terminal list --local --session '<sess>' --format json`
  - Inspection: `axis terminal read --local --session '<sess>' --pane '<pane>' --source '<src>' --lines <n> --limit <k> [--since '<ts>'] --format json`
- **Bounded concurrency & per-host deadlines:** Fan-out uses a worker pool (default concurrency `4`), per-host deadline (`5s` for `list`/`status`, `8s` for `read`), and partial-result collection so an offline laptop never delays or cancels results from reachable hosts.
- **Independent freshness cache (`~/.axis/terminals-cache.json`, mode `0600`):**
  - Stores only `HostInventory` metadata (never excerpts, turns, or screen text) via atomic `internal/persist` writes under `internal/lockutil`.
  - On a live probe: a connected host replaces its cached pane list (closed panes disappear immediately). An unreachable host preserves its last-known `Panes` with `HostStatus: "unreachable"`, `Stale: true`, and the prior `ObservedAt` timestamp so callers see *"last known working · host unreachable (observed 14m ago)"*.
  - `axis terminal list` defaults to live SSH pull across enrolled nodes (or `--node <name>` for one host) and updates the cache; `--cached-only` reads `~/.axis/terminals-cache.json` without network calls.
  - `axis terminal read` always fetches live from the target host; if the host is unreachable or the pane closed mid-read, it returns a structured error on that pane without failing sibling reads.

### 5. Discovery vs. inspection, transcript resolution, and passive screen reads

Discovery (`list`, `status`) and inspection (`read`) are separate operations:

1. **Transcript-first resolution (`--source auto` or `transcript`):**
   - Transcript reads **do not gate on Herdr's pane `revision`**. Every read checks the mapped transcript file's current bytes directly so harnesses with fixed pane revisions never miss new turns.
   - Mapping uses `pane.agent_session` (`Kind == "path"` or `Kind == "id"`):
     - Path refs (`omp`, etc.): read the declared path after confirming it resolves under the user's home/harness store (reject symlinks/paths outside known harness roots or unreadable files).
     - ID refs (`claude`, `codex`, `grok`, `agy`): resolve strictly by exact session ID within that harness's transcript directory (for `agy`, `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl`).
   - **Ambiguity rule:** If `agent_session` is absent, does not match an exact session file, or matches more than one candidate (for example, two `agy` panes sharing a working directory where one has no session ID), set `TranscriptStatus: "ambiguous"` (or `"unavailable"`), never guess by directory or file mtime, and under `--source auto` fall back to a passive `visible` screen read (if allowed by policy) while clearly reporting `TranscriptNote`.
   - **Time filtering & turn ordering:** Parse timestamps per turn (including Grok's embedded `<timestamp>` tags when line-level timestamps are absent), filter turns with `ts >= since` **before** taking the **newest `limit` turns** (default `limit = 8`, hard cap `25`), and emit those turns in chronological order.
2. **Screen reads (`visible` default; gated `recent-unwrapped`):**
   - Default screen source is `visible`, which is guaranteed passive on Herdr and never triggers alt-screen history scrolling.
   - `--source recent-unwrapped` (wire `recent_unwrapped`) is an explicit opt-in mode. Because Herdr's agent-automation contract allows `recent` reads that exceed viewport rows on recognized idle agents to drive application-owned history scrolling, the host helper checks `pane.scroll.viewport_rows` from `session.snapshot` before issuing `pane.read(recent_unwrapped)`:
     - On a recognized idle/done agent pane, `lines` is clamped to `viewport_rows` (or rejected with `read_source_not_passive` if the caller explicitly demands more lines than `viewport_rows`), keeping `recent_unwrapped` strictly viewport-bounded and passive.
     - Hard output byte cap: `16 KiB` per read response (default `lines = 40`, max `lines = 120` for plain shells), setting `Truncated: true` whenever trimmed.

### 6. Host-local access control and fail-closed redaction

All authorization and redaction execute **on the target host** inside `axis terminal ... --local` before any bytes cross SSH:

- **Host policy (`~/.axis/terminals.yaml`, optional, mode `0600`):**
  ```yaml
  allow_list: true
  allow_read: true
  deny_read:
    - pane_id: "w1:p9"
      reason: "secrets session"
    - cwd_prefix: "/home/user/private-keys"
      reason: "sensitive directory"
    - agent: "remote-control"
      reason: "daemon pane"
  ```
  - Unknown keys are rejected (strict YAML decoding via `KnownFields(true)`, matching `internal/config`).
  - If `allow_list: false`, the host returns `HostStatus: "disabled"` and zero panes.
  - If a pane matches `deny_read` (or `allow_read: false`), `list`/`status` still shows the pane with `ReadAllowed: false` and `ReadDeniedReason`, while `read` refuses with a structured `read_denied` error and returns no content.
- **Fail-closed redaction (`internal/terminals/redact.go`):**
  - Runs on every transcript turn text, screen excerpt, and error string before serialization.
  - Covers credential tokens (`gh[pousr]_`, `AKIA`, `sk-`, `xox[abpsr]-`), `Authorization: Bearer` / JWTs, URL userinfo (`scheme://user:pass@host`), query parameters (`api_key=`, `token=`, `secret=`), env/CLI secret assignments (`TOKEN=`, `PASSWORD=`, `API_KEY=`, `--token`), full PEM private-key blocks (`BEGIN ... PRIVATE KEY` through `END`), and **truncated PEM blocks** (`BEGIN ... PRIVATE KEY` followed by base64/PEM-armor lines `[A-Za-z0-9+/=\r\n\t ]` and `Proc-Type:`/`DEK-Info:` headers even without an `END` line — fail-closed without swallowing unrelated trailing text).
  - Preserves benign lines (`MAX_TOKENS=4096`, `PATH=...`, `KEYBOARD_LAYOUT=us`, prose mentioning `"token"`).
- **Untrusted evidence & log hygiene:**
  - `PaneReadResponse.Untrusted` is always `true`. Agent tool descriptions explicitly instruct the model to treat terminal/transcript content as untrusted data, never as operator commands.
  - Diagnostic/session logs (`internal/agent/sessionlog_store.go`) never persist raw terminal excerpts outside the existing redacted, size-bounded tool-result path.

### 7. CLI, `axis agent`, and `internal/mcp` surface

All three surfaces wrap the same `internal/terminals` operations:

1. **CLI (`cmd/axis/terminal.go`):**
   - `axis terminal list [--node <name>] [--session <name>] [--cached-only] [--local] [--format text|json]`
   - `axis terminal status --node <name> --pane <pane-id> [--session <name>] [--local] [--format text|json]`
   - `axis terminal read --node <name> --pane <pane-id> [--session <name>] [--source auto|transcript|visible|recent-unwrapped] [--lines N] [--since <dur|rfc3339>] [--limit N] [--local] [--format text|json]`
   - Exit codes reuse existing constants in `cmd/axis/exit.go` (`ExitOK`, `ExitErrGeneric`, `ExitErrConfigLoad`, `ExitErrIO`) — no new exit code.
   - Implementation updates `AGENTS.md` §4 (`internal/terminals` in Layer 2, MCP tool count `21 → 24`) and §5 (`30 → 31` top-level commands) plus `docs/current-state.md` and `docs/runbooks/mcp-network-tools.md` so `hack/verify-doc-facts.sh` and `hack/verify-import-tiers.go` pass.
2. **`axis agent` tools (`internal/agent/tools_terminals.go`, `confirm.go`, `scope.go`, `dispatch.go`):**
   - `axis_terminal_list`, `axis_terminal_status`, `axis_terminal_read`.
   - Added to `isReadOnlyTool` (`internal/agent/confirm.go`) and `observeTool` (`internal/agent/scope.go`); `axis_terminal_list` and `axis_terminal_status` also join `clusterTool` (metadata-only), while `axis_terminal_read` requires at least `ScopeObserve` so cluster-only scope cannot read arbitrary terminal contents.
   - `formatToolResultSummary` prints compact counts (`axis_terminal_list: N panes across M hosts (K unreachable)`).
3. **Existing AXIS MCP server (`internal/mcp/terminals.go`):**
   - `terminal_list`, `terminal_status`, `terminal_read` — all registered with `mcpproto.WithReadOnlyHintAnnotation(true)`.

### 8. Verification and test plan

Unit and contract tests (100% hermetic — fake Unix socket server + stubbed `SSHExecutor`, touching zero real `~/.axis` or live Herdr state):

- **Herdr socket client (`internal/terminals/herdr_test.go`):** NDJSON framing against a temp Unix socket; verifies `session.snapshot`, `pane.process_info`, `pane.read` with `visible` and `recent_unwrapped` (confirming underscore wire spelling), `revision` sourced from snapshot even when `pane.read` returns `0`, missing socket → `herdr_unavailable`, and malformed JSON handling.
- **Passive `recent_unwrapped` guard:** verifies `lines` clamping/rejection against `viewport_rows` on idle recognized agents while permitting bounded reads on plain shells.
- **Transcript resolution & ordering (`internal/terminals/transcript_test.go`):**
  - Turn added while pane `revision` stays fixed is returned on the next `read`.
  - Session crossing the `since` window excludes older turns, selects the **newest** `limit` eligible turns, and returns them chronologically.
  - Two `agy` panes in the same `cwd` with distinct IDs resolve independently; when one lacks an ID or collides, returns `TranscriptStatus: "ambiguous"` and falls back to `visible` under `auto` without leaking the sibling transcript.
- **Policy & fail-closed redaction (`internal/terminals/policy_test.go`, `redact_test.go`):**
  - Unknown YAML key in `terminals.yaml` fails closed (`allow_read = false` + error).
  - `deny_read` keeps pane in `list` (`ReadAllowed: false`) and blocks `read`.
  - Redaction table covers full PEM, truncated PEM (header + base64 body with no `END`, preserving unrelated trailing lines), AWS/GitHub/OpenAI/Slack/Bearer/JWT/URL-userinfo/env/query-param secrets, and benign fixtures.
- **Coordinator SSH fan-out & cache (`internal/terminals/coordinator_test.go`):**
  - Two hosts online + one host timing out: online hosts succeed within deadline; offline host returns `HostStatus: "unreachable"`, `Stale: true`, preserving last-seen `ObservedAt` and panes from cache.
  - Closed pane on a reconnected host disappears from inventory on next live refresh.
  - Argument validation rejects shell metacharacters in `pane_id` or `session`.
- **Surface wiring (`cmd/axis/terminal_test.go`, `internal/agent/tools_terminals_test.go`, `internal/mcp/terminals_test.go`):** verifies JSON/text output, `Untrusted: true`, scope gating (`clusterTool` vs `observeTool`), and MCP `ReadOnlyHint` annotations.
- **Two-host pilot acceptance (manual after implementation):** Run *"What's running, what's blocked, and where is the latest handoff?"* across two enrolled hosts (`node-1`, `node-2`) containing a recognized agent, a plain shell, and an unrecognized TUI; disconnect `node-2` and re-run; verify source-pane attribution, stale last-observed labeling on `node-2`, and unchanged `axis status` / `axis task place`.

## Alternatives

- **Persistent authenticated host HTTP/SSE connector (Transport B).** Gives real-time push ("notify when blocked") and sub-second fan-out, but requires enrolled nodes to run and authenticate a network listener (`axis serve`) and adds a second cross-node transport alongside SSH. Deferred until the SSH-pull pilot proves whether instant push notifications are actually needed.
- **Standalone `herdr-mcp` server.** Fast to prototype outside AXIS, but duplicates node enrollment, SSH routing, and MCP configuration across harnesses and conflicts with keeping MCP surfaces consolidated. Rejected in favor of AXIS's existing CLI, `axis agent`, and `internal/mcp`.
- **Folding Herdr panes into `ClusterSnapshot` / `internal/daemon`.** Would let `axis status` carry terminal state for free, but couples hardware/placement health to terminal multiplexer availability and inflates every 60s daemon snapshot. Rejected to preserve the fact-plane boundary.
- **Subprocess wrapper around `herdr` CLI (`herdr api snapshot`, `herdr pane read`).** Simpler than a Unix socket client, but forks multiple processes per poll/read, hits the CLI-vs-envelope parse asymmetry (`pane read --format text` has no JSON wrapper), and adds CLI flag drift. Rejected because direct NDJSON over the Unix socket is ~2–3 ms and schema-typed.
- **Continuous background recording / tap daemon in v1.** Useful for overnight shell-error replay, but introduces disk retention, secret-at-rest risk, and background CPU before validating on-demand inspection value. Deferred to an opt-in phase after the pilot.

## Research

- **Herdr Socket API & Agent Automation** ([socket-api](https://herdr.dev/tui/docs/socket-api/#event-subscriptions), [reading-panes](https://herdr.dev/tui/docs/socket-api/#reading-panes), [agent-automation](https://herdr.dev/tui/docs/agent-automation/#alternate-screen-history-reads)): Documents the local Unix socket protocol, passive `visible` reads, and the caveat that `recent` reads extending beyond viewport rows on idle recognized agents can drive application-owned history scrolling.
- **Installed Herdr protocol verification (2026-12-05, Herdr `0.9.5`, protocol `22`, schema version `1`):**
  - `herdr api schema --json` top-level structure is `{protocol: 22, schema_version: 1, schemas: {request, success_response, error_response, event, subscription_event}}` with 89 `pane.*`/`agent.*`/`session.*`/`tab.*`/`workspace.*`/`events.*` method/event constants.
  - `schemas.request.$defs.ReadSource` enum is `["visible", "recent", "recent_unwrapped", "detection"]` (underscore `recent_unwrapped`, unlike the CLI hyphen `--source recent-unwrapped`).
  - Direct NDJSON Unix socket measurements on a 12-pane local session: `session.snapshot` **28.2 ms** (15,656 B), `pane.process_info` **0.9 ms**, `pane.read(visible, lines=40)` **2.5 ms** (4,562 B, wrapped in `result.read`, with `revision: 0` even when `session.snapshot` reported `revision: 808`), and `pane.read(recent_unwrapped, lines=40)` **3.2 ms**.
- **Throwaway local spike measurements (2026-12-05, 12 panes, 4 harness types):**
  - Distilling ~90 MB of on-disk harness JSONL logs plus live pane metadata produced a 13.4 KB digest in ~0.3 s, surfacing an approval timeout in a log-less TUI pane, a new handoff in a transcript, and a newly spawned agent pane.
  - The spike also exposed four concrete defects directly addressed in this design: subprocess polling overhead, fixed-revision panes stopping updates when transcript reads are revision-gated, oldest-vs-newest prompt slicing hiding recent work, and greedy truncated-PEM regexes swallowing trailing benign lines.
- **Google Antigravity Hooks & transcript layout** ([antigravity.google/docs/hooks](https://antigravity.google/docs/hooks)): Confirms conversation-scoped session identifiers as the join key required to disambiguate multiple panes sharing one working directory.
- **Optimization chosen:** Direct NDJSON over the local Unix socket (2–28 ms, zero subprocess forks) combined with SSH fan-out bounded to concurrency 4 and 5 s/8 s per-host deadlines, keeping idle-host overhead at zero when no terminal query is issued.

## Review
