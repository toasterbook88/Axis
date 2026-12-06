# Axis Terminal Awareness (Read-Only Herdr Backend over SSH)

Date: 2026-12-05. Status: spec reviewed (`approve-with-changes`, all findings resolved; ready for feature implementation).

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
  - `Node`, `Session`, `PaneID`, `WorkspaceID`, `TabID`, `TabName`, `Title`, `CWD`, `ForegroundCWD`
  - `Agent` (nullable string), `AgentStatus` (`idle | working | blocked | done | unknown | none` — keeping `unknown` and plain-shell `none` distinct from `idle`)
  - `LiveProcs` (`[]string`, foreground process names from `pane.process_info` to prove liveness rather than trusting stale TUI screen frames; `nil` when `pane.process_info` fails for that pane)
  - `Revision` (`uint64`, from `session.snapshot` — never from `pane.read`)
  - `AgentSession` (`*SessionRef`: `{Source, Kind, Value}`)
  - `ReadAllowed` (`bool`) and `ReadDeniedReason` (`string`, populated when host policy opts out content reads while keeping discovery visible)
  - `ObservedAt` (`time.Time`, RFC 3339 UTC)
- `HostInventory`:
  - `Node`, `Session`, `HostStatus` (`live | cached | unreachable | herdr_unavailable | disabled | error`)
  - `ObservedAt` (`time.Time`, when this host was last successfully probed), `Stale` (`bool`), `ErrorCode` (`string`, e.g. `axis_not_found`, `policy_error`, `remote_exec_failed`), `Error` (`string`, redacted)
  - `Panes` (`[]PaneSummary`)
- `TranscriptTurn`:
  - `Timestamp` (`*time.Time`, RFC 3339 UTC; `nil` only when the source format carries no per-turn timestamp)
  - `Role` (`string`: `"user"` or `"assistant"`)
  - `Text` (`string`, redacted and bounded)
  - `SourceFormat` (`string`: `"claude" | "codex" | "grok" | "omp" | "agy"`)
- `PaneReadResponse`:
  - `Node`, `Session`, `PaneID`
  - `Source` (`transcript | visible | recent_unwrapped | unavailable`)
  - `ObservedAt` (`time.Time`), `Truncated` (`bool`), `Redactions` (`int`)
  - `TranscriptStatus` (`resolved | ambiguous | unavailable | not_requested`) and `TranscriptNote` (explains ambiguity or fallback)
  - `Turns` (`[]TranscriptTurn`, chronological, populated when `Source == "transcript"`)
  - `Excerpt` (`string`, bounded and redacted, populated for screen reads)
  - `ErrorCode` (`string`, e.g. `read_denied`, `read_source_not_passive`, `pane_not_found`, `herdr_unavailable`, `policy_error`, `remote_exec_failed`) and `Error` (`string`, redacted)
  - `Untrusted` (`bool`, always `true` — marks terminal/transcript bytes as untrusted evidence with no control authority)

### 3. Local Herdr socket client (NDJSON over Unix socket)

`internal/terminals/herdr.go` speaks NDJSON directly over the local Herdr Unix socket (`net.DialTimeout("unix", sockPath, d)`), avoiding `herdr` CLI subprocesses:

- Socket resolution:
  - If `session == ""` or `"default"`: `$HERDR_CONFIG_PATH` parent directory if set, else `$XDG_CONFIG_HOME/herdr/herdr.sock` or `~/.config/herdr/herdr.sock` (on macOS, also check `~/Library/Application Support/herdr/herdr.sock` if `~/.config/herdr/herdr.sock` does not exist, matching Herdr's platform config dir).
  - If named session (`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`): `<config-dir>/sessions/<session>/herdr.sock`.
- Protocol-22 wire methods used (verified in `## Research`):
  1. `session.snapshot` (`params: {}`) → reads `result.snapshot` (workspaces, tabs, panes, `revision`, `agent`, `agent_status`, `agent_session`, `cwd`, `foreground_cwd`, `scroll`).
  2. `pane.process_info` (`params: {"pane_id": id}`) → reads `result.process_info` foreground process names to distinguish live panes from exited TUI buffers. If `pane.process_info` fails for an individual pane (e.g., `pane_not_found` because the pane closed mid-list), degrade only that pane (`LiveProcs: nil`) rather than failing the host inventory, and enforce a per-host deadline across all probes.
  3. `pane.read` (`params: {"pane_id": id, "source": src, "lines": n, "format": "text", "strip_ansi": true}`) → reads `result.read` (`text`, `truncated`, `source`).
- Wire pitfalls handled explicitly:
  - `ReadSource` wire enum uses snake_case `recent_unwrapped` (not the CLI flag spelling `recent-unwrapped`).
  - `pane.read` can return `revision: 0` even when `session.snapshot` reports a non-zero revision; `Revision` is always taken from `session.snapshot`.
  - When the socket is absent or returns `ECONNREFUSED`, the host returns `HostStatus: "herdr_unavailable"` cleanly rather than a transport failure.

### 4. Cross-machine SSH pull and independent freshness cache

`internal/terminals/coordinator.go` fans out over AXIS's existing `internal/transport.SSHExecutor` (using `nodes.yaml` hostnames, fallbacks, ports, users, and host-key verification):

- **Local host short-circuit:** For the node matching `node.IsLocal()` (`config.NodeConfig.IsLocal()`, which checks `StableID` and `DialHostnames()` without touching `ClusterSnapshot`), or when `--local` is passed, invoke the local backend directly in-process without SSH.
- **Remote host shell & binary resolution:** Wrap remote `SSHExecutor` instances with `transport.WithBashForced` (matching `internal/facts/remote.go`) so POSIX lookup works even when a remote node's login shell is `fish`. Resolve the `axis` binary explicitly before invoking it because non-interactive `sshd` sessions on macOS, NixOS, and user installs omit `/usr/local/bin`, `/opt/homebrew/bin`, `~/.local/bin`, and `/run/current-system/sw/bin`:
  - Probe `command -v axis` first, then fall back in order to `/usr/local/bin/axis`, `/opt/homebrew/bin/axis`, `$HOME/.local/bin/axis`, and `/run/current-system/sw/bin/axis`. If none is executable, emit a structured `HostStatus: "error"` / `ErrorCode: "axis_not_found"` result.
- **Remote host invocation:** Run constrained commands with strictly validated, single-quoted arguments (allowlisted regexes for `--session`, `--pane`, `--source`, positive integer `--lines`/`--limit`, RFC 3339 `--since`):
  - Discovery: `"$AXIS_BIN" terminal list --local --session '<sess>' --format json`
  - Single-pane status: `"$AXIS_BIN" terminal status --local --session '<sess>' --pane '<pane>' --format json`
  - Inspection: `"$AXIS_BIN" terminal read --local --session '<sess>' --pane '<pane>' --source '<src>' [--lines <n>] [--limit <k>] [--since '<ts>'] --format json` (omit `--lines` when defaulted so remote `--local` applies its viewport-aware default deterministically).
- **Remote `--local --format json` exit/error contract:** When invoked with `--local --format json`, structured domain outcomes (`herdr_unavailable`, `disabled`, `policy_error`, `read_denied`, `read_source_not_passive`, `pane_not_found`) serialize a valid JSON `HostInventory` or `PaneReadResponse` (with `ErrorCode` + redacted `Error`) to stdout and exit `0` so the coordinator distinguishes domain outcomes from SSH transport failures. Unexpected crashes or CLI usage errors exit non-zero and are surfaced by the coordinator as `ErrorCode: "remote_exec_failed"` with redacted stderr/stdout.
- **Bounded concurrency & per-host deadlines:** Fan-out uses a worker pool (default concurrency `4`), per-host deadline (`5s` for `list`/`status`, `8s` for `read`), and partial-result collection so an offline laptop never delays or cancels results from reachable hosts.
- **Independent freshness cache (`~/.axis/terminals-cache.json`, mode `0600`):**
  - Stores only `HostInventory` metadata (never excerpts, turns, or screen text) via atomic `internal/persist` writes under `internal/lockutil`.
  - On a live probe: a connected host with `HostStatus == "live"` replaces its cached pane list (closed panes disappear immediately). A connected host with `HostStatus == "disabled"` or `ErrorCode == "policy_error"` **clears** its previously cached panes so opting out immediately removes stale visibility. An unreachable host preserves its last-known `Panes` with `HostStatus: "unreachable"`, `Stale: true`, and the prior `ObservedAt` timestamp so callers see *"last known working · host unreachable (observed 14m ago)"*.
  - `axis terminal list` defaults to live SSH pull across enrolled nodes (or `--node <name>` for one host) and updates the cache; `--cached-only` reads `~/.axis/terminals-cache.json` without network calls.
  - `axis terminal read` always fetches live from the target host; if the host is unreachable or the pane closed mid-read, it returns a structured `PaneReadResponse` error (`Source: "unavailable"`, `ErrorCode`, `Error`) without failing sibling reads.

### 5. Discovery vs. inspection, transcript resolution, and passive screen reads

Discovery (`list`, `status`) and inspection (`read`) are separate operations:

1. **Transcript-first resolution (`--source auto` or `transcript`):**
   - Transcript reads **do not gate on Herdr's pane `revision`**. Every read checks the mapped transcript file's current bytes directly so harnesses with fixed pane revisions never miss new turns.
   - **Strict ID & path confinement:**
     - `Kind == "id"` values must match the single-segment regex `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$` (rejecting `/`, `\`, `..`, NUL, or empty strings).
     - Both `Kind == "path"` and resolved `Kind == "id"` targets must pass `filepath.EvalSymlinks`, be regular files, and reside strictly inside the allowlisted harness root for that agent:
       - `claude`: `~/.claude/projects/*/<id>.jsonl` (`type == "user"|"assistant"`, RFC 3339 `timestamp`, `message.content`)
       - `codex`: `~/.codex/sessions/YYYY/MM/DD/*<id>.jsonl` (`type == "response_item"`, `payload.type == "message"`, RFC 3339 `timestamp`)
       - `grok`: `~/.grok/agent-host/projects/*/agent-transcripts/<id>/<id>.jsonl` (`role == "user"|"assistant"`, embedded `<timestamp>` tag in user text)
       - `omp`: `~/.omp/agent/sessions/**/<file>.jsonl` (`Kind == "path"`, `type == "message"`, `timestamp`)
       - `agy`: `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl` (`role`/`type` turn records, `timestamp`)
   - **Ambiguity rule:** If `agent_session` is absent, fails validation, does not match an exact confined regular file, or matches more than one candidate (for example, two `agy` panes sharing a working directory where one has no session ID), set `TranscriptStatus: "ambiguous"` (or `"unavailable"`), never guess by directory or file mtime, and under `--source auto` fall back to a passive `visible` screen read (if allowed by policy) while clearly reporting `TranscriptNote`.
   - **Bounded scanning, time filtering, and ordering:** Read at most a bounded tail window from EOF (`2 MiB` max per transcript file) so large JSONL logs cannot blow memory or SSH deadlines. Parse timestamps per turn, filter turns with `ts >= since` **before** taking the **newest `limit` turns** (default `limit = 8`, hard cap `25`), emit those turns in chronological order, and enforce the same **`16 KiB` serialized payload byte cap** (`Truncated: true` when trimmed) as screen reads.
2. **Screen reads (`visible` default; gated `recent-unwrapped`):**
   - Default screen source is `visible`, which is guaranteed passive on Herdr and never triggers alt-screen history scrolling.
   - `--source recent-unwrapped` (wire `recent_unwrapped`) is an explicit opt-in mode. Because Herdr's agent-automation contract allows `recent` reads that exceed viewport rows on recognized agent panes to drive application-owned history scrolling, the host helper applies a fail-closed passivity guard to **every recognized agent pane (`pane.Agent != nil`)**, regardless of `agent_status` (`idle`, `done`, `blocked`, `unknown`, `working`):
     - If `pane.scroll == nil` or `pane.scroll.viewport_rows == 0`, fail closed with `ErrorCode: "read_source_not_passive"` (caller must use `visible`).
     - If `--lines` was omitted (defaulted), compute `effectiveLines = min(40, pane.scroll.viewport_rows)`.
     - If the caller explicitly passes `--lines N` with `N > pane.scroll.viewport_rows`, reject deterministically with `ErrorCode: "read_source_not_passive"` (both locally and over SSH, since the coordinator omits `--lines` when defaulted).
     - On plain shells (`pane.Agent == nil`), default `lines = 40`, max `lines = 120`.
     - Hard output byte cap: `16 KiB` per read response, setting `Truncated: true` whenever trimmed.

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
  - **Fail-closed on policy errors:** On any parse, schema, or read error other than `os.ErrNotExist`, fail closed on **both** `allow_list = false` and `allow_read = false`, returning `HostStatus: "error"` / `ErrorCode: "policy_error"` with zero panes listed and zero reads permitted.
  - If `allow_list: false`, the host returns `HostStatus: "disabled"` and zero panes.
  - **`cwd_prefix` boundary matching:** Clean both paths with `filepath.Clean` and match strictly on path-segment boundaries (`p == prefix || strings.HasPrefix(p, prefix+string(os.PathSeparator))`) across **both** `pane.cwd` and `pane.foreground_cwd` (deny if either matches), preventing sibling-path false positives (e.g., `/home/user/private-keys-public`) and `cd` drift between spawn and foreground directories.
  - If a pane matches `deny_read` (or `allow_read: false`), `list`/`status` still shows the pane with `ReadAllowed: false` and `ReadDeniedReason`, while `read` refuses with `Source: "unavailable"`, `ErrorCode: "read_denied"`, and no content.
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
   - `axis terminal status [--node <name>] --pane <pane-id> [--session <name>] [--local] [--format text|json]` (`--node` required unless `--local` is set)
   - `axis terminal read [--node <name>] --pane <pane-id> [--session <name>] [--source auto|transcript|visible|recent-unwrapped] [--lines N] [--since <dur|rfc3339>] [--limit N] [--local] [--format text|json]` (`--node` required unless `--local` is set)
   - Exit codes reuse existing constants in `cmd/axis/exit.go` (`ExitOK`, `ExitErrGeneric`, `ExitErrConfigLoad`, `ExitErrIO`) — no new exit code.
   - Implementation updates `AGENTS.md` §4 (`internal/terminals` in Layer 2, MCP tool count `23 → 26`, `20 → 23 read-only + 3 advisory lease`), §5 (`30 → 31` top-level commands), `README.md`, `docs/architecture.md`, `docs/current-state.md`, `docs/lifecycle.md`, `docs/runbooks/mcp-network-tools.md`, and existing MCP tool-count tests (`internal/mcp/http_test.go`, `internal/mcp/reservations_test.go`) so `hack/verify-doc-facts.sh` and `hack/verify-import-tiers.go` pass.
2. **`axis agent` tools (`internal/agent/tools_terminals.go`, `confirm.go`, `scope.go`, `dispatch.go`):**
   - `axis_terminal_list`, `axis_terminal_status`, `axis_terminal_read`.
   - Added to `isReadOnlyTool` (`internal/agent/confirm.go`) and `observeTool` (`internal/agent/scope.go`); `axis_terminal_list` and `axis_terminal_status` also join `clusterTool` (metadata-only), while `axis_terminal_read` requires at least `ScopeObserve` so cluster-only scope cannot read arbitrary terminal contents.
   - `formatToolResultSummary` prints compact counts (`axis_terminal_list: N panes across M hosts (K unreachable)`).
3. **Existing AXIS MCP server (`internal/mcp/terminals.go`):**
   - `terminal_list`, `terminal_status`, `terminal_read` — all registered with `mcpproto.WithReadOnlyHintAnnotation(true)`.

### 8. Verification and test plan

Unit and contract tests (100% hermetic — fake Unix socket server + stubbed `SSHExecutor`, touching zero real `~/.axis` or live Herdr state):

- **Herdr socket client (`internal/terminals/herdr_test.go`):** NDJSON framing against a temp Unix socket; verifies `session.snapshot`, `pane.process_info` (including partial degradation when one pane returns `pane_not_found`), `pane.read` with `visible` and `recent_unwrapped` (confirming underscore wire spelling), `revision` sourced from snapshot even when `pane.read` returns `0`, missing socket → `herdr_unavailable`, and malformed JSON handling.
- **Passive `recent_unwrapped` guard:** verifies fail-closed `read_source_not_passive` when `pane.scroll == nil` or `viewport_rows == 0`, default `min(40, viewport_rows)` clamping when `--lines` is omitted, explicit rejection when `--lines > viewport_rows` across all `agent_status` values (`idle`, `done`, `blocked`, `unknown`, `working`) on recognized agent panes, and bounded reads up to 120 lines on plain shells.
- **Transcript resolution & ordering (`internal/terminals/transcript_test.go`):**
  - Turn added while pane `revision` stays fixed is returned on the next `read`.
  - Session crossing the `since` window excludes older turns, selects the **newest** `limit` eligible turns, returns them chronologically, and enforces both the `2 MiB` tail-scan budget and `16 KiB` response byte cap (`Truncated: true`).
  - `agent_session` IDs containing `..`, `/`, `\`, or symlink escapes outside allowlisted harness roots are rejected cleanly.
  - Two `agy` panes in the same `cwd` with distinct IDs resolve independently; when one lacks an ID or collides, returns `TranscriptStatus: "ambiguous"` and falls back to `visible` under `auto` without leaking the sibling transcript.
- **Policy & fail-closed redaction (`internal/terminals/policy_test.go`, `redact_test.go`):**
  - Unknown YAML key or corrupt `terminals.yaml` fails closed on **both** `allow_list = false` and `allow_read = false` (`ErrorCode: "policy_error"`).
  - `deny_read` keeps pane in `list` (`ReadAllowed: false`) and blocks `read` (`ErrorCode: "read_denied"`).
  - `cwd_prefix` matches on cleaned path-segment boundaries across both `cwd` and `foreground_cwd`, and does not match sibling prefixes (`/home/user/private-keys-public`).
  - Redaction table covers full PEM, truncated PEM (header + base64 body with no `END`, preserving unrelated trailing lines), AWS/GitHub/OpenAI/Slack/Bearer/JWT/URL-userinfo/env/query-param secrets, and benign fixtures.
- **Coordinator SSH fan-out & cache (`internal/terminals/coordinator_test.go`):**
  - `node.IsLocal()` short-circuits locally without SSH; remote calls wrap `SSHExecutor` in `transport.WithBashForced`, resolve `axis` via standard install-path fallbacks, and report `ErrorCode: "axis_not_found"` when missing.
  - Two hosts online + one host timing out: online hosts succeed within deadline; offline host returns `HostStatus: "unreachable"`, `Stale: true`, preserving last-seen `ObservedAt` and panes from cache.
  - Connected host returning `HostStatus: "disabled"` clears previously cached panes; closed pane on a reconnected host disappears on next live refresh.
  - Remote `--local --format json` domain errors (`read_denied`, `read_source_not_passive`) parse cleanly as `PaneReadResponse` without being misclassified as SSH transport errors.
  - Argument validation rejects shell metacharacters in `pane_id` or `session`.
- **Surface wiring (`cmd/axis/terminal_test.go`, `internal/agent/tools_terminals_test.go`, `internal/mcp/terminals_test.go`):** verifies JSON/text output, `--node` optional with `--local`, `Untrusted: true`, scope gating (`clusterTool` vs `observeTool`), and MCP `ReadOnlyHint` annotations + updated count tests.
- **Two-host pilot acceptance (manual after implementation):** Run *"What's running, what's blocked, and where is the latest handoff?"* across two enrolled hosts (`node-1`, `node-2`) containing a recognized agent, a plain shell, and an unrecognized TUI; disconnect `node-2` and re-run; verify source-pane attribution, stale last-observed labeling on `node-2`, and unchanged `axis status` / `axis task place`.

## Alternatives

- **Persistent authenticated host HTTP/SSE connector (Transport B).** Gives real-time push ("notify when blocked") and sub-second fan-out, but requires enrolled nodes to run and authenticate a network listener (`axis serve`) and adds a second cross-node transport alongside SSH. Deferred until the SSH-pull pilot proves whether instant push notifications are actually needed.
- **Standalone `herdr-mcp` server.** Fast to prototype outside AXIS, but duplicates node enrollment, SSH routing, and MCP configuration across harnesses and conflicts with keeping MCP surfaces consolidated. Rejected in favor of AXIS's existing CLI, `axis agent`, and `internal/mcp`.
- **Folding Herdr panes into `ClusterSnapshot` / `internal/daemon`.** Would let `axis status` carry terminal state for free, but couples hardware/placement health to terminal multiplexer availability and inflates every 60s daemon snapshot. Rejected to preserve the fact-plane boundary.
- **Subprocess wrapper around `herdr` CLI (`herdr api snapshot`, `herdr pane read`).** Simpler than a Unix socket client, but forks multiple processes per poll/read, hits the CLI-vs-envelope parse asymmetry (`pane read --format text` has no JSON wrapper), and adds CLI flag drift. Rejected because direct NDJSON over the Unix socket is ~1–3 ms and schema-typed.
- **Continuous background recording / tap daemon in v1.** Useful for overnight shell-error replay, but introduces disk retention, secret-at-rest risk, and background CPU before validating on-demand inspection value. Deferred to an opt-in phase after the pilot.

## Research

- **Herdr Socket API & Agent Automation** ([socket-api](https://herdr.dev/tui/docs/socket-api/#event-subscriptions), [reading-panes](https://herdr.dev/tui/docs/socket-api/#reading-panes), [agent-automation](https://herdr.dev/tui/docs/agent-automation/#alternate-screen-history-reads)): Documents the local Unix socket protocol, passive `visible` reads, and the caveat that `recent` reads extending beyond viewport rows on idle recognized agents can drive application-owned history scrolling.
- **Installed Herdr protocol verification (2026-12-05, Herdr `0.9.5`, protocol `22`, schema version `1`):**
  - `herdr api schema --json` top-level structure is `{protocol: 22, schema_version: 1, schemas: {request, success_response, error_response, event, subscription_event}}` with 89 `pane.*`/`agent.*`/`session.*`/`tab.*`/`workspace.*`/`events.*` method/event constants.
  - `schemas.request.$defs.ReadSource` enum is `["visible", "recent", "recent_unwrapped", "detection"]` (underscore `recent_unwrapped`, unlike the CLI hyphen `--source recent-unwrapped`).
  - Direct NDJSON Unix socket measurements on a 12-pane local session: warm `session.snapshot` **1.0 ms** (cold **28.2 ms**, 15,656 B), 12 sequential `pane.process_info` calls **9.2 ms** (**0.77 ms/pane**, total snapshot + 12 `process_info` = **10.2 ms**, confirming 50 panes fit comfortably under 50 ms inside the 5 s per-host deadline), `pane.read(visible, lines=40)` **2.5 ms** (4,562 B, wrapped in `result.read`, with `revision: 0` even when `session.snapshot` reported `revision: 808`), and `pane.read(recent_unwrapped, lines=40)` **3.2 ms**.
- **Throwaway local spike measurements (2026-12-05, 12 panes, 4 harness types):**
  - Distilling ~90 MB of on-disk harness JSONL logs plus live pane metadata produced a 13.4 KB digest in ~0.3 s, surfacing an approval timeout in a log-less TUI pane, a new handoff in a transcript, and a newly spawned agent pane.
  - The spike also exposed four concrete defects directly addressed in this design: subprocess polling overhead, fixed-revision panes stopping updates when transcript reads are revision-gated, oldest-vs-newest prompt slicing hiding recent work, and greedy truncated-PEM regexes swallowing trailing benign lines.
- **Google Antigravity Hooks & transcript layout** ([antigravity.google/docs/hooks](https://antigravity.google/docs/hooks)): Confirms conversation-scoped session identifiers as the join key required to disambiguate multiple panes sharing one working directory.
- **Optimization chosen:** Direct NDJSON over the local Unix socket (~10 ms for 12-pane inventory + liveness, ~2.5 ms per read, zero subprocess forks) combined with SSH fan-out bounded to concurrency 4 and 5 s/8 s per-host deadlines, keeping idle-host overhead at zero when no terminal query is issued.

## Review

Kind: spec
Reviewer: fresh-context subagent (Antigravity CLI, given only docs/superpowers/review-prompt.md and its five inputs)
Model: Google Gemini (same vendor family as the author; fresh top-tier session)
Base: 86227a8e2b89ff2f76d93121a70ff701f396e42f
Head: b2d079d3b4dc876682fb6a532f1631a982625a9a
Date: 2026-12-05
Verdict: approve-with-changes

1. Major: local host short-circuit named `models.FindLocalNode`, which requires `[]models.NodeFacts` from `ClusterSnapshot` rather than `config.NodeConfig`. Fixed in 5deb98ca: §4 now uses `node.IsLocal()` (`config.NodeConfig.IsLocal()`), keeping `internal/terminals` completely independent of `ClusterSnapshot`.

2. Major: remote SSH invocation ran bare `axis` without `transport.WithBashForced` or standard install-path fallbacks, which fails with exit 127 on non-interactive `sshd` sessions (macOS, NixOS, user installs, or `fish` login shells). Fixed in 5deb98ca: §4 wraps remote `SSHExecutor` with `transport.WithBashForced`, resolves `axis` via `command -v axis` plus `/usr/local/bin/axis`, `/opt/homebrew/bin/axis`, `$HOME/.local/bin/axis`, and `/run/current-system/sw/bin/axis` (emitting `ErrorCode: "axis_not_found"` if absent), and §8 adds coordinator unit tests for binary resolution and missing-`axis` reporting.

3. Major: incomplete wire and schema contracts (`HostStatus` omitted `"disabled"`, `PaneReadResponse` lacked `ErrorCode`/`Error`, `--local --format json` exit/error contract was unspecified, `TranscriptTurn` had no fields, remote `status` invocation was omitted, and `--node` was shown required even with `--local`). Fixed in 5deb98ca: added `"disabled"` to `HostStatus` (clearing cached panes on connected opt-out), defined `TranscriptTurn` and `PaneReadResponse.ErrorCode`/`Error`, specified exit-0 JSON domain-error serialization under `--local --format json`, added remote `status` dispatch, and made `[--node <name>]` optional when `--local` is set.

4. Major: fail-closed security and passivity gaps (`terminals.yaml` errors did not fail closed on `allow_list`, `agent_session` ID refs lacked single-segment/symlink confinement, transcript reads lacked byte and scan caps, nullable `pane.scroll` and `--lines` SSH defaulting were unspecified, and `cwd_prefix` lacked path-segment boundary and `foreground_cwd` checks). Fixed in 5deb98ca: §5 and §6 fail closed on both `allow_list = false` and `allow_read = false` on policy error, confine `agent_session` IDs with single-segment regex + `EvalSymlinks` under allowlisted roots, apply a `2 MiB` tail-scan budget and `16 KiB` response cap to transcript reads, fail closed with `read_source_not_passive` when `pane.scroll == nil` or `viewport_rows == 0` (omitting defaulted `--lines` over SSH), and match cleaned `cwd_prefix` segment boundaries across both `cwd` and `foreground_cwd`, with unit tests in §8.

5. Minor: doc-fact update checklist cited stale Base MCP count (`21 -> 24`) and omitted three docs checked by `hack/verify-doc-facts.sh`. Fixed in 5deb98ca: §7 now lists `23 -> 26 (20 -> 23 read-only + 3 advisory lease)` across `AGENTS.md`, `README.md`, `docs/architecture.md`, `docs/current-state.md`, `docs/lifecycle.md`, `docs/runbooks/mcp-network-tools.md`, and the MCP count tests.

Questions:

- Does Herdr 0.9.5 also drive application-owned history scrolling on `recent_unwrapped` reads exceeding `viewport_rows` when a recognized agent pane is `blocked` or `unknown`, not only `idle`/`done`? Became part of the design in 5deb98ca: §5.2 applies the fail-closed viewport passivity guard to every recognized agent pane (`pane.Agent != nil`) regardless of `agent_status`.
- What are the exact allowed harness store roots, session-ID filename patterns, and JSONL turn schemas for `claude`, `codex`, `grok`, and `omp`? Became part of the design in 5deb98ca: §5.1 pins the exact allowlisted roots, filename patterns, and turn schemas for `claude`, `codex`, `grok`, `omp`, and `agy`.
- Does sequential `pane.process_info` probing fit inside the 5 s per-host deadline on multi-pane hosts, and does a per-pane failure degrade only that pane's `LiveProcs`? Verified: live probe on a 12-pane local Herdr 0.9.5 session measured `session.snapshot` at 1.0 ms and 12 sequential `pane.process_info` calls at 9.2 ms (0.77 ms/pane, total 10.2 ms; ~39 ms projected for 50 panes), and §3 + §8 in 5deb98ca specify per-pane `LiveProcs: nil` degradation on `pane_not_found`.
