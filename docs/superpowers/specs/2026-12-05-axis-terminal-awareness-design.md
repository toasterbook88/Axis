# Axis Terminal Awareness (Read-Only Herdr Backend over SSH)

Date: 2026-12-05. Status: implemented on docs/axis-terminal-awareness-spec (two spec reviews + two independent fresh-context diff reviews approved-with-changes; all findings resolved in d1b80aa6).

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
- **No `recent-unwrapped` / scrollback screen reads in v1.** Because a client-side snapshot preflight cannot eliminate the TOCTOU race where a pane resizes or becomes a recognized idle agent between snapshot and read (and Herdr documents that `recent` reads extending past the viewport can drive application-owned history scrolling), v1 ships strictly passive `visible` screen reads. `recent-unwrapped` is deferred until Herdr provides a server-side passive guarantee or a future feature explicitly permits viewport interaction.
- **No continuous recording, scrollback retention, or fleet activity timeline.** v1 answers live questions from current Herdr panes, reliably mapped transcripts, and a metadata-only last-seen cache. Opt-in host-local recording and replay remain a separate future capability.
- **No coupling to `ClusterSnapshot`, `axis status`, or placement.** A stopped Herdr server, missing socket, or unreachable host must never degrade hardware facts, daemon refresh cadence, or `internal/placement` rankings.
- **No changes to `~/.axis/nodes.yaml` schema.** Existing strict YAML validation in `internal/config` stays untouched; host-local terminal opt-in and access policy live in a separate file (`~/.axis/terminals.yaml`).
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
                                      ├─ local harness transcripts + host-local opt-in policy/redactor
                                      └─ ~/.axis/terminals-cache.json (metadata-only freshness cache)
```

### 2. Canonical pane addressing, pane identity, and data model

A pane ID alone (`w1:p1`) is scoped to one Herdr server and can be reused across server restarts or collide across machines and named sessions. Every record and request addresses a pane by the 3-tuple plus an optional expected terminal identity:

- `node`: AXIS node name from `nodes.yaml` (e.g., `node-1`)
- `session`: Herdr session name (default `"default"`)
- `pane_id`: Herdr opaque pane ID (e.g., `w1:p4`)
- `terminal_id`: Herdr per-PTY terminal identifier (`PaneInfo.terminal_id`, e.g., `term_<hex>`), which survives client reconnects and changes when a pane is recreated or the Herdr server restarts.

Core structs (`internal/terminals/types.go`):

- `PaneSummary` (metadata only — never contains terminal content):
  - `Node`, `Session`, `PaneID`, `TerminalID`, `WorkspaceID`, `TabID`, `TabName`, `Title`, `CWD`, `ForegroundCWD`
  - `Agent` (nullable string), `AgentStatus` (`idle | working | blocked | done | unknown | none` — keeping `unknown` and plain-shell `none` distinct from `idle`)
  - `LiveProcs` (`[]string`, foreground process names from `pane.process_info` to prove liveness rather than trusting stale TUI screen frames; `nil` when `pane.process_info` fails for that pane)
  - `Revision` (`uint64`, from `session.snapshot` — never from `pane.read`)
  - `AgentSession` (`*SessionRef`: `{Source, Kind, Value}` — always `nil` when `ReadAllowed == false` so denied panes never leak native session IDs or transcript file paths)
  - `ReadAllowed` (`bool`) and `ReadDeniedReason` (`string`, populated when host policy permits listing while denying content reads)
  - `ObservedAt` (`time.Time`, RFC 3339 UTC)
- `HostInventory`:
  - `Node`, `NodeIdentity` (deterministic hash of enrolled `NodeConfig.StableID` plus normalized `DialHostnames()`, `SSHPort`, and `SSHUser`), `Session`, `ServerSocketID` (Unix socket `(dev, ino, ctime)` fingerprint when available)
  - `HostStatus` (`live | cached | unreachable | herdr_unavailable | disabled | error`)
  - `ObservedAt` (`time.Time`, when this host was last successfully probed), `Stale` (`bool`), `ErrorCode` (`string`, e.g. `axis_not_found`, `policy_error`, `remote_exec_failed`), `Error` (`string`, redacted)
  - `Panes` (`[]PaneSummary`)
- `TranscriptTurn`:
  - `Timestamp` (`*time.Time`, RFC 3339 UTC; `nil` only when the source format carries no per-turn timestamp)
  - `Role` (`string`: `"user"` or `"assistant"`)
  - `Text` (`string`, redacted and bounded)
  - `SourceFormat` (`string`: `"claude" | "codex" | "grok" | "omp" | "agy"`)
- `PaneStatusResponse`:
  - `Node`, `Session`, `PaneID`, `TerminalID` (empty when `ErrorCode == "pane_not_found"`, `"disabled"`, `"policy_error"`, or `"herdr_unavailable"`; current live `TerminalID` when `ErrorCode == "pane_changed"`)
  - `HostStatus` (`live | cached | unreachable | herdr_unavailable | disabled | error`)
  - `ObservedAt` (`time.Time`, RFC 3339 UTC), `Stale` (`bool`)
  - `Pane` (`*PaneSummary`, populated when the pane is resolved and permitted)
  - `ErrorCode` (`string`, e.g. `pane_changed`, `pane_not_found`, `herdr_unavailable`, `disabled`, `policy_error`, `remote_exec_failed`) and `Error` (`string`, redacted)
- `PaneReadResponse`:
  - `Node`, `Session`, `PaneID`, `TerminalID`
  - `Source` (`transcript | visible | unavailable`)
  - `ObservedAt` (`time.Time`), `Truncated` (`bool`), `Redactions` (`int`)
  - `TranscriptStatus` (`resolved | ambiguous | unavailable | not_requested`) and `TranscriptNote` (explains ambiguity or fallback)
  - `Turns` (`[]TranscriptTurn`, chronological, populated when `Source == "transcript"`)
  - `Excerpt` (`string`, bounded and redacted, populated for `visible` screen reads)
  - `ErrorCode` (`string`, e.g. `read_denied`, `pane_changed`, `pane_not_found`, `transcript_unavailable`, `herdr_unavailable`, `policy_error`, `remote_exec_failed`) and `Error` (`string`, redacted)
  - `Untrusted` (`bool`, always `true` — marks terminal/transcript bytes as untrusted evidence with no control authority)

### 3. Local Herdr socket client and session resolution

`internal/terminals/herdr.go` speaks NDJSON directly over the local Herdr Unix socket (`net.DialTimeout("unix", sockPath, d)`), avoiding `herdr` CLI subprocesses.

**Deterministic socket & session resolution order** (explicitly handling non-interactive SSH where pane environment variables are absent):

Let `<config-dir>` be `filepath.Dir($HERDR_CONFIG_PATH)` when `HERDR_CONFIG_PATH` is set, else `$XDG_CONFIG_HOME/herdr` when `XDG_CONFIG_HOME` is set, else `~/.config/herdr` (on macOS, if `~/.config/herdr` does not exist and `~/Library/Application Support/herdr` exists, use `~/Library/Application Support/herdr` as `<config-dir>` for both default and named sessions). Define `resolveSessionSocket(name)` (where `name` must match `^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`): if `terminals.yaml` defines `sessions.<name>.socket_path`, return that path; else if `name == "default"`, return `<config-dir>/herdr.sock`; else return `<config-dir>/sessions/<name>/herdr.sock`.

1. Explicit `--session <name>`: validate `<name>` (reject invalid values with `ErrorCode: "invalid_request"`) and return `resolveSessionSocket(name)`.
2. Host-local `~/.axis/terminals.yaml` settings (when `--session` is omitted): if `socket_path` is set, use it directly; else if `default_session` is set, return `resolveSessionSocket(default_session)`. Both `default_session` and all `sessions` map keys in `terminals.yaml` are validated against the session-name regex (`policy_error` on mismatch). This lets non-interactive SSH hosts pin a named session or non-default socket without relying on shell environment.
3. `HERDR_SOCKET_PATH` environment variable (when set and `--session` is omitted, e.g., local runs inside a Herdr pane).
4. `HERDR_SESSION` environment variable (when set and `--session` is omitted): validate against the session-name regex (reject invalid values with `ErrorCode: "invalid_request"`) and return `resolveSessionSocket($HERDR_SESSION)`.
5. Default socket: `resolveSessionSocket("default")` (`<config-dir>/herdr.sock`).

**Protocol-22 wire methods used** (verified in `## Research`):

1. `session.snapshot` (`params: {}`) → reads `result.snapshot` (workspaces, tabs, panes, `terminal_id`, `revision`, `agent`, `agent_status`, `agent_session`, `cwd`, `foreground_cwd`). Also records `ServerSocketID` from `os.Stat(sockPath)` (`dev`, `ino`, `ctime`).
2. `pane.process_info` (`params: {"pane_id": id}`) → reads `result.process_info` foreground process names to distinguish live panes from exited TUI buffers. If `pane.process_info` fails for an individual pane (e.g., `pane_not_found` because the pane closed mid-list), degrade only that pane (`LiveProcs: nil`) rather than failing the host inventory, and enforce a per-host deadline across all probes.
3. `pane.read` (`params: {"pane_id": id, "source": "visible", "lines": n, "format": "text", "strip_ansi": true}`) → reads `result.read` (`text`, `truncated`, `source`).

**Wire pitfalls handled explicitly:**

- `pane.read` can return `revision: 0` even when `session.snapshot` reports a non-zero revision; `Revision` is always taken from `session.snapshot`.
- `session.snapshot` (protocol 22) exposes no server-wide boot UUID; `pane.terminal_id` (plus socket `stat`) is the verified identity check that survives client reconnects and changes on pane recreation or server restart.
- When the socket is absent or returns `ECONNREFUSED`, the host returns `HostStatus: "herdr_unavailable"` cleanly rather than a transport failure.

### 4. Cross-machine SSH pull, pane identity verification, and node-bound freshness cache

`internal/terminals/coordinator.go` fans out over AXIS's existing `internal/transport.SSHExecutor` (using `nodes.yaml` hostnames, fallbacks, ports, users, and host-key verification):

- **Local host short-circuit:** For the node matching `node.IsLocal()` (`config.NodeConfig.IsLocal()`, which checks `StableID` and `DialHostnames()` without touching `ClusterSnapshot`), or when `--local` is passed, invoke the local backend directly in-process without SSH.
- **Remote host shell & binary resolution:** Wrap remote `SSHExecutor` instances with `transport.WithBashForced` (matching `internal/facts/remote.go`) so POSIX lookup works even when a remote node's login shell is `fish`. Resolve the `axis` binary explicitly before invoking it because non-interactive `sshd` sessions on macOS, NixOS, and user installs omit `/usr/local/bin`, `/opt/homebrew/bin`, `~/.local/bin`, and `/run/current-system/sw/bin`:
  - Probe `command -v axis` first, then fall back in order to `/usr/local/bin/axis`, `/opt/homebrew/bin/axis`, `$HOME/.local/bin/axis`, and `/run/current-system/sw/bin/axis`. If none is executable, emit a structured `HostStatus: "error"` / `ErrorCode: "axis_not_found"` result.
- **Remote host invocation:** Run constrained commands with strictly validated, single-quoted arguments (allowlisted regexes for `--session`, `--pane`, `--expect-terminal-id`, `--source`, positive integer `--lines`/`--limit`, RFC 3339 `--since`):
  - Discovery: `"$AXIS_BIN" terminal list --local [--session '<sess>'] --format json`
  - Single-pane status: `"$AXIS_BIN" terminal status --local [--session '<sess>'] --pane '<pane>' [--expect-terminal-id '<tid>'] --format json`
  - Inspection: `"$AXIS_BIN" terminal read --local [--session '<sess>'] --pane '<pane>' [--expect-terminal-id '<tid>'] --source '<src>' [--lines <n>] [--limit <k>] [--since '<ts>'] --format json`
- **Pane identity verification (`pane_changed` + post-read buffer-and-recheck):** When a read or status check is initiated from inventory (including all `axis agent` and MCP reads after a listing), the caller supplies `--expect-terminal-id <terminal_id>` (validated against `^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`). On the host, after policy opt-in and `deny_list` checks pass (see §6 check order), the helper compares the live pane's `PaneInfo.terminal_id` from `session.snapshot` against the expected value. If they differ, the host refuses to return content/metadata and responds with `ErrorCode: "pane_changed"` plus the current live `TerminalID` (`PaneStatusResponse` for `status`, or `PaneReadResponse` with `Source: "unavailable"` for `read`) so the caller can re-list rather than reading the wrong pane after a Herdr restart or address reuse. Because Herdr protocol-22 `pane.read` does not accept a `terminal_id` precondition, `read` buffers the excerpt/turns on the host and runs a second `session.snapshot` recheck after reading — discarding all buffered content and returning `pane_changed` (or `pane_not_found` if closed/moved into `deny_list`) if the pane changed between the initial snapshot check and the read.
- **Remote `--local --format json` exit/error contract:** When invoked with `--local --format json`, structured domain outcomes (`herdr_unavailable`, `disabled`, `policy_error`, `read_denied`, `pane_changed`, `pane_not_found`, `transcript_unavailable`, `invalid_request`) serialize a valid JSON `HostInventory` (for `list`), `PaneStatusResponse` (for `status`), or `PaneReadResponse` (for `read`, with `Source: "unavailable"`) carrying `ErrorCode` + redacted `Error` to stdout and exit `0` so the coordinator distinguishes domain outcomes from SSH transport failures. Unexpected crashes or CLI usage errors exit non-zero and are surfaced by the coordinator as `ErrorCode: "remote_exec_failed"` with redacted stderr/stdout.
- **Bounded concurrency & per-host deadlines:** Fan-out uses a worker pool (default concurrency `4`), per-host deadline (`5s` for `list`/`status`, `8s` for `read`), and partial-result collection so an offline laptop never delays or cancels results from reachable hosts.
- **Node-identity-bound freshness cache (`~/.axis/terminals-cache.json`, mode `0600`):**
  - Stores only `HostInventory` metadata (never excerpts, turns, or screen text) via atomic `internal/persist` writes under `internal/lockutil`, keyed by `(node, session)` and stamped with `NodeIdentity` (SHA-256 of `StableID` + normalized `DialHostnames()` + `SSHPort` + `SSHUser`).
  - **Node re-enrollment guard:** Whenever loading cached entries for an enrolled node, compare the cached `NodeIdentity` against the current `config.NodeConfig`'s `NodeIdentity`. If they differ (a node name was reassigned to another machine), discard the stale cache entry immediately and never surface old panes as last-seen state for the new host.
  - On a live probe: a connected host with `HostStatus == "live"` replaces its cached pane list (closed panes disappear immediately). A connected host with `HostStatus == "disabled"`, `HostStatus == "herdr_unavailable"`, or `ErrorCode == "policy_error"` **clears** its previously cached panes so stopping Herdr or opting out never leaves phantom panes behind. Cached panes are preserved **only** when the host is transport `"unreachable"` (and `NodeIdentity` matches), marked `HostStatus: "unreachable"`, `Stale: true`, with the prior `ObservedAt` timestamp so callers see *"last known working · host unreachable (observed 14m ago)"*.
  - `axis terminal list` defaults to live SSH pull across enrolled nodes (or `--node <name>` for one host) and updates the cache; `--cached-only` reads `~/.axis/terminals-cache.json` without network calls.
  - `axis terminal read` always fetches live from the target host; if the host is unreachable, the pane closed mid-read, or its `TerminalID` changed, it returns a structured `PaneReadResponse` error (`Source: "unavailable"`, `ErrorCode`, `Error`) without failing sibling reads.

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
       - `agy`: `~/.gemini/antigravity-cli/brain/<id>/.system_generated/logs/transcript.jsonl` (`USER_INPUT` / `PLANNER_RESPONSE` with `created_at`, plus `role`/`type` + `timestamp` fallback)
   - **Ambiguity rule:** If `agent_session` is absent, fails validation, does not match an exact confined regular file, or matches more than one candidate (for example, two `agy` panes sharing a working directory where one has no session ID), set `TranscriptStatus: "ambiguous"` (or `"unavailable"`), never guess by directory or file mtime, and under `--source auto` fall back to a passive `visible` screen read (if allowed by policy) while clearly reporting `TranscriptNote`. Under explicit `--source transcript` on a live pane where the transcript cannot be uniquely resolved, return `ErrorCode: "transcript_unavailable"` (retaining the live `TerminalID`, distinct from `pane_not_found`).
   - **Capture-boundary scanning, time filtering, and ordering:** Read at most a bounded tail window from EOF (`2 MiB` max per transcript file) so large JSONL logs cannot blow memory or SSH deadlines. When `offset > 0` (the seek landed mid-file), **discard all bytes up to and including the first `\n`** so a partial leading JSONL record is never parsed, and silently discard any malformed trailing partial line at EOF. Parse timestamps per turn; for formats where assistant turns carry `Timestamp == nil` (such as Grok, where timestamps live on user turns), carry forward the immediately preceding timestamped turn's timestamp for `--since` eligibility (dropping leading untimestamped turns that have no preceding timestamp when `--since` is set, while preserving `Timestamp == nil` in the emitted `TranscriptTurn`). Filter turns with `effectiveTS >= since` **before** taking the **newest `limit` turns** (default `limit = 8`, hard cap `25`), and emit those turns in chronological order.
2. **Passive screen reads (`visible` only in v1):**
   - `visible` is the sole screen source in v1 (`--source visible`, or fallback from `--source auto`), guaranteeing passive viewport reads that never trigger alt-screen history scrolling regardless of pane resize or status transitions.
   - Default `lines = 40`, max `lines = 120`.
3. **Final serialized payload byte cap (both transcript and screen reads):**
   - Enforce a hard **`16 KiB` (`16384` bytes)** ceiling on the **final JSON-serialized `PaneReadResponse`** (after JSON escaping of quotes, newlines, backslashes, and control/Unicode escapes), not merely the raw pre-escape excerpt length.
   - When the serialized JSON exceeds `16384` bytes, iteratively trim `Excerpt` (keeping the newest tail lines) or drop the oldest `Turns` (and if one turn alone overflows, trim its `Text` tail) and set `Truncated: true` until `len(jsonBytes) <= 16384`.

### 6. Host-local opt-in access control and fail-closed redaction

All authorization and redaction execute **on the target host** inside `axis terminal ... --local` before any bytes cross SSH. **Host-local opt-in is the primary access boundary; pattern redaction is a best-effort defense-in-depth safeguard.**

- **Default-deny host policy (`~/.axis/terminals.yaml`, mode `0600`):**
  ```yaml
  allow_list: true
  allow_read: true
  # Optional overrides for non-interactive SSH hosts:
  # default_session: "default"
  # socket_path: "/run/user/1000/herdr.sock"
  # sessions:
  #   work:
  #     socket_path: "/home/user/.config/herdr/sessions/work/herdr.sock"
  deny_list:
    - cwd_prefix: "/home/user/vault"
      reason: "hidden workspace"
  deny_read:
    - pane_id: "w1:p9"
      reason: "secrets session"
    - cwd_prefix: "/home/user/private-keys"
      reason: "sensitive directory"
    - agent: "remote-control"
      reason: "daemon pane"
  ```
  - **Missing file default (`os.ErrNotExist`):** Default-deny: `allow_list = false`, `allow_read = false`. The host returns `HostStatus: "disabled"` with zero panes and denies all reads (`ErrorCode: "read_denied"`). Upgrading the `axis` binary on an enrolled node never silently exposes panes or terminal content.
  - **Omitted key defaults:** Any omitted boolean (`allow_list`, `allow_read`) defaults to **`false`**. A file containing only `deny_read:` denies both listing and reading; a file containing only `allow_list: true` allows listing metadata while denying all content reads (`ReadAllowed: false`, `ReadDeniedReason: "allow_read not enabled"`). Explicit `allow_read: true` is required for the pilot.
  - **Strict schema & fail-closed on errors:** Unknown keys are rejected (`KnownFields(true)`, matching `internal/config`). On any parse, schema, or read error other than `os.ErrNotExist`, fail closed on **both** `allow_list = false` and `allow_read = false`, returning `HostStatus: "error"` / `ErrorCode: "policy_error"` with zero panes listed and zero reads permitted.
  - **`cwd_prefix` boundary matching:** Clean both paths with `filepath.Clean` and match strictly on path-segment boundaries (`p == prefix || strings.HasPrefix(p, prefix+string(os.PathSeparator))`) across **both** `pane.cwd` and `pane.foreground_cwd` (deny if either matches), preventing sibling-path false positives (e.g., `/home/user/private-keys-public`) and `cd` drift between spawn and foreground directories.
  - **Explicit host-side evaluation order (no existence-oracle leaks):** Every local `list`, `status`, and `read` executes checks in this strict order:
    1. Load and validate `~/.axis/terminals.yaml` (unknown keys, bad YAML, invalid `default_session`/`sessions` keys, or non-`ErrNotExist` IO error → `ErrorCode: "policy_error"`, failing closed on both `allow_list = false` and `allow_read = false`).
    2. Enforce host-level opt-in **before** dialing Herdr: `list` and `status` require `allow_list == true` (else `HostStatus: "disabled"` and zero panes); `read` requires **`allow_list == true && allow_read == true`** (else `ErrorCode: "read_denied"`, with `HostStatus: "disabled"` when `allow_list == false`, so callers cannot probe unlisted panes by guessing `pane_id`s).
    3. Resolve the socket path and query Herdr `session.snapshot` (`HostStatus: "herdr_unavailable"` / `ErrorCode: "herdr_unavailable"` if absent or refused).
    4. Filter/resolve panes against `deny_list`: `list` omits matched panes; `status`/`read` return `ErrorCode: "pane_not_found"` with **empty `TerminalID`** whenever the `pane_id` is absent OR matched by `deny_list`.
    5. On `status`/`read` with `--expect-terminal-id`, compare live `PaneInfo.terminal_id` (only for panes that passed `deny_list`); return `ErrorCode: "pane_changed"` with the live `TerminalID` on mismatch.
    6. On `read`, evaluate `deny_read`; return `Source: "unavailable"`, `ErrorCode: "read_denied"`, and no content on match.
  - **Outbound metadata policy:**
    - Every emitted `PaneSummary.Title`, `TabName`, `CWD`, and `ForegroundCWD` passes through the host-local redactor before leaving the host.
    - When a pane is listed with `ReadAllowed == false` (either `allow_read: false` or matched by `deny_read`), `AgentSession` is cleared (`nil`) so native session IDs and transcript paths are not exposed on non-readable panes.
- **Best-effort fail-closed redaction (`internal/terminals/redact.go`):**
  - Runs on every transcript turn text, screen excerpt, emitted metadata string, and error string before serialization.
  - Covers credential tokens (`gh[pousr]_`, `AKIA`, `sk-`, `xox[abpsr]-`), `Authorization: Bearer` / JWTs, URL userinfo (`scheme://user:pass@host`), query parameters (`api_key=`, `token=`, `secret=`), env/CLI secret assignments (`TOKEN=`, `PASSWORD=`, `API_KEY=`, `--token`), full PEM private-key blocks (`BEGIN ... PRIVATE KEY` through `END`), **truncated-head PEM blocks** (`BEGIN ... PRIVATE KEY` followed by base64/PEM-armor lines `[A-Za-z0-9+/=\r\n\t ]` and `Proc-Type:`/`DEK-Info:` headers without an `END` line), and **truncated-tail PEM blocks** (contiguous base64 lines immediately preceding `-----END [A-Z ]*PRIVATE KEY-----` when the `BEGIN` header scrolled above the viewport) — without swallowing unrelated non-PEM lines.
  - Preserves benign lines (`MAX_TOKENS=4096`, `PATH=...`, `KEYBOARD_LAYOUT=us`, prose mentioning `"token"`).
  - Documented explicitly as a best-effort safeguard: a viewport that starts and ends strictly inside raw unarmored key bytes without headers/footers cannot be distinguished reliably from ordinary base64 text, which is why host-local `allow_read: true` opt-in and `deny_read`/`deny_list` rules are mandatory.
- **Untrusted evidence & log hygiene:**
  - `PaneReadResponse.Untrusted` is always `true`. Agent tool descriptions explicitly instruct the model to treat terminal/transcript content as untrusted data, never as operator commands.
  - Diagnostic/session logs (`internal/agent/sessionlog_store.go`) never persist raw terminal excerpts outside the existing redacted, size-bounded tool-result path.

### 7. CLI, `axis agent`, and `internal/mcp` surface

All three surfaces wrap the same `internal/terminals` operations:

1. **CLI (`cmd/axis/terminal.go`):**
   - `axis terminal list [--node <name>] [--session <name>] [--cached-only] [--local] [--format text|json]`
   - `axis terminal status [--node <name>] --pane <pane-id> [--expect-terminal-id <tid>] [--session <name>] [--local] [--format text|json]` (`--node` required unless `--local` is set)
   - `axis terminal read [--node <name>] --pane <pane-id> [--expect-terminal-id <tid>] [--session <name>] [--source auto|transcript|visible] [--lines N] [--since <dur|rfc3339>] [--limit N] [--local] [--format text|json]` (`--node` required unless `--local` is set)
   - Exit codes reuse existing constants in `cmd/axis/exit.go` (`ExitOK`, `ExitErrGeneric`, `ExitErrConfigLoad`, `ExitErrIO`) — no new exit code.
   - Implementation updates `AGENTS.md` §4 (`internal/terminals` in Layer 2, MCP tool count `23 → 26`, `20 → 23 read-only + 3 advisory lease`), §5 (`30 → 31` top-level commands), `README.md`, `docs/architecture.md`, `docs/current-state.md`, `docs/lifecycle.md`, `docs/runbooks/mcp-network-tools.md`, existing MCP tool-count tests (`internal/mcp/http_test.go`, `internal/mcp/reservations_test.go`), and `internal/agent/scope_cluster_test.go` (`TestClusterScopeAdvertisesOnlyClusterReads`) so `hack/verify-doc-facts.sh` and `hack/verify-import-tiers.go` pass.
2. **`axis agent` tools (`internal/agent/tools_terminals.go`, `confirm.go`, `scope.go`, `dispatch.go`):**
   - `axis_terminal_list`, `axis_terminal_status`, `axis_terminal_read` (accepts optional `expect_terminal_id`).
   - Added to `isReadOnlyTool` (`internal/agent/confirm.go`) and `observeTool` (`internal/agent/scope.go`); `axis_terminal_list` and `axis_terminal_status` also join `clusterTool` (metadata-only), while `axis_terminal_read` requires at least `ScopeObserve` so cluster-only scope cannot read terminal contents. All three tools are registered in `deferredBuiltin` (`internal/agent/scope.go`) so small-context local model prompt budgets in `observe`/`edit`/`exec` stay bounded (loaded on demand via `tool_search`/`tool_call`), while `axis_terminal_list` and `axis_terminal_status` remain eagerly visible in `ScopeCluster` where `tool_search` is unavailable. Host-local default-deny (`allow_read: true` opt-in in `~/.axis/terminals.yaml`) remains enforced on every host even when the agent auto-approves read-only tools.
   - `formatToolResultSummary` prints compact counts (`axis_terminal_list: N panes across M hosts (K unreachable)`).
3. **Existing AXIS MCP server (`internal/mcp/terminals.go`):**
   - `terminal_list`, `terminal_status`, `terminal_read` (accepts optional `expect_terminal_id`) — all registered with `mcpproto.WithReadOnlyHintAnnotation(true)`.

### 8. Verification and test plan

Unit and contract tests (100% hermetic — fake Unix socket server + stubbed `SSHExecutor`, touching zero real `~/.axis` or live Herdr state):

- **Herdr socket client & session resolution (`internal/terminals/herdr_test.go`):**
  - NDJSON framing against a temp Unix socket; verifies `session.snapshot` (including `terminal_id`), `pane.process_info` (including partial degradation when one pane returns `pane_not_found`), `pane.read` with `visible`, `revision` sourced from snapshot even when `pane.read` returns `0`, missing socket → `herdr_unavailable`, and malformed JSON handling.
  - Rejects unsupported `--source` values (including `recent-unwrapped` in v1).
  - Verifies unified socket resolution precedence: explicit `--session`, `terminals.yaml` `socket_path` / `default_session` (including `sessions.<default_session>.socket_path`), `HERDR_SOCKET_PATH`, `HERDR_SESSION` (including invalid-value rejection), and `<config-dir>` with macOS `~/Library/Application Support/herdr` fallback for both default and named sessions.
- **Pane identity & restart/reuse protection (`internal/terminals/identity_test.go`):**
  - Fake-socket post-read TOCTOU replacement test: replaces the pane's `terminal_id` *after* Snapshot #1 and `pane.read`, verifying Axis discards the buffered excerpt and returns `ErrorCode: "pane_changed"` with zero content (plus post-read pane close and post-read `deny_list` move cases).
  - Simulates Herdr server restart (new `terminal_id` + new socket inode for the same `pane_id`) and pane address reuse: read with prior `--expect-terminal-id` returns `ErrorCode: "pane_changed"` and zero content.
  - Read with matching `--expect-terminal-id` succeeds after a client reconnect (same `terminal_id`).
- **Transcript resolution, boundary scanning, and final JSON cap (`internal/terminals/transcript_test.go`):**
  - Turn added while pane `revision` stays fixed is returned on the next `read`.
  - Mid-JSONL tail scan (`file > 2 MiB`): discards partial leading record up to first `\n` and ignores incomplete trailing line at EOF while parsing all valid turns cleanly.
  - Session crossing the `since` window excludes older turns, selects the **newest** `limit` eligible turns, and returns them chronologically; Grok fixture confirms untimestamped assistant replies inherit the preceding user turn's timestamp for `--since` filtering while leading untimestamped turns are excluded.
  - Escape-heavy content (`"`, `\`, `\n`, control chars) verifies final serialized JSON length `len(jsonBytes) <= 16384` with `Truncated: true`.
  - `agent_session` IDs containing `..`, `/`, `\`, or symlink escapes outside allowlisted harness roots are rejected cleanly.
  - Two `agy` panes in the same `cwd` with distinct IDs resolve independently; when one lacks an ID or collides, returns `TranscriptStatus: "ambiguous"` and falls back to `visible` under `auto` without leaking the sibling transcript.
- **Default-deny policy, metadata filtering, and redaction (`internal/terminals/policy_test.go`, `redact_test.go`):**
  - Missing `terminals.yaml` → `allow_list: false`, `allow_read: false` (`HostStatus: "disabled"`, reads return `read_denied`).
  - Omitted-key files (`deny_read:` only → both false; `allow_list: true` only → list succeeds with `ReadAllowed: false`, `AgentSession == nil`, and read returns `read_denied`; `allow_read: true` with omitted `allow_list` → `list`/`status` return `disabled` and `read` returns `read_denied` before dialing Herdr).
  - Unknown YAML key, invalid `default_session`/`sessions` key, or corrupt `terminals.yaml` fails closed on both `allow_list = false` and `allow_read = false` (`ErrorCode: "policy_error"`).
  - `deny_list` omits matched panes from `list` and returns `pane_not_found` with empty `TerminalID` on `status`/`read` even when a stale `--expect-terminal-id` is supplied (no `pane_changed` existence oracle).
  - `deny_read` keeps pane in `list` (`ReadAllowed: false`, `AgentSession == nil`) and blocks `read` (`ErrorCode: "read_denied"`).
  - `cwd_prefix` matches on cleaned path-segment boundaries across both `cwd` and `foreground_cwd`, and does not match sibling prefixes (`/home/user/private-keys-public`).
  - Metadata redaction scrubs secrets from `Title`, `TabName`, `CWD`, and `ForegroundCWD`.
  - Redaction table covers full PEM, truncated-head PEM (preserving trailing non-PEM lines), truncated-tail PEM (`END` preceded by base64 lines when `BEGIN` scrolled off, preserving leading non-PEM lines), AWS/GitHub/OpenAI/Slack/Bearer/JWT/URL-userinfo/env/query-param secrets, and benign fixtures.
- **Coordinator SSH fan-out & node-bound cache (`internal/terminals/coordinator_test.go`):**
  - `node.IsLocal()` short-circuits locally without SSH; remote calls wrap `SSHExecutor` in `transport.WithBashForced`, resolve `axis` via standard install-path fallbacks, and report `ErrorCode: "axis_not_found"` when missing.
  - Two hosts online + one host timing out: online hosts succeed within deadline; offline host returns `HostStatus: "unreachable"`, `Stale: true`, preserving last-seen `ObservedAt` and panes from cache.
  - Node re-enrollment test: changing a node's `StableID` or dial hostname invalidates cached panes for that node name instead of misattributing prior machine state.
  - Connected host returning `HostStatus: "disabled"` or `HostStatus: "herdr_unavailable"` clears previously cached panes; closed pane on a reconnected host disappears on next live refresh.
  - Remote `--local --format json` domain errors parse cleanly as `PaneStatusResponse` (for `status`, including `pane_changed` with live `TerminalID` and `pane_not_found`) and `PaneReadResponse` (for `read`, including `read_denied` and `pane_changed`) without being misclassified as SSH transport errors.
  - Argument validation rejects shell metacharacters in `pane_id`, `session`, or `expect_terminal_id`.
- **Surface wiring (`cmd/axis/terminal_test.go`, `internal/agent/tools_terminals_test.go`, `internal/agent/scope_cluster_test.go`, `internal/mcp/terminals_test.go`):** verifies default-deny missing-policy and omitted-key behavior end-to-end across CLI, `axis agent`, and `internal/mcp`, plus `--node` optional with `--local`, `Untrusted: true`, scope gating (`clusterTool` vs `observeTool`, updating `TestClusterScopeAdvertisesOnlyClusterReads`), and MCP `ReadOnlyHint` annotations + updated count tests.
- **Two-host pilot acceptance (manual after implementation):** Verify one recognized agent, one plain shell, and one unrecognized TUI across two enrolled hosts (`node-1`, `node-2`) with explicit `terminals.yaml` opt-in; ask *"What's running, what's blocked, and where is the latest handoff?"*; disconnect `node-2` and repeat; measure full SSH round-trip latency and time to usable partial results on the real fleet, and confirm source-pane attribution, stale last-observed labeling on `node-2`, and unchanged `axis status` / `axis task place`.

## Alternatives

- **Persistent authenticated host HTTP/SSE connector (Transport B).** Gives real-time push ("notify when blocked") and sub-second fan-out, but requires enrolled nodes to run and authenticate a network listener (`axis serve`) and adds a second cross-node transport alongside SSH. Deferred until the SSH-pull pilot proves whether instant push notifications are actually needed.
- **Opt-in `recent-unwrapped` in v1 with snapshot preflight.** Joins soft-wrapped lines, but a client-side snapshot preflight cannot guarantee passivity at read time if a pane resizes or becomes a recognized idle agent between calls. Deferred until Herdr offers a server-side passive guarantee or a future feature explicitly permits viewport interaction.
- **Default-allow reads without `terminals.yaml`.** Lower initial setup friction, but silently opens terminal content on every enrolled host the moment the binary upgrades. Rejected in favor of explicit host-local opt-in (`allow_list: true` / `allow_read: true`).
- **Standalone `herdr-mcp` server.** Fast to prototype outside AXIS, but duplicates node enrollment, SSH routing, and MCP configuration across harnesses and conflicts with keeping MCP surfaces consolidated. Rejected in favor of AXIS's existing CLI, `axis agent`, and `internal/mcp`.
- **Folding Herdr panes into `ClusterSnapshot` / `internal/daemon`.** Would let `axis status` carry terminal state for free, but couples hardware/placement health to terminal multiplexer availability and inflates every 60s daemon snapshot. Rejected to preserve the fact-plane boundary.
- **Subprocess wrapper around `herdr` CLI (`herdr api snapshot`, `herdr pane read`).** Simpler than a Unix socket client, but forks multiple processes per poll/read, hits the CLI-vs-envelope parse asymmetry (`pane read --format text` has no JSON wrapper), and adds CLI flag drift. Rejected because direct NDJSON over the Unix socket is ~1–3 ms and schema-typed.
- **Continuous background recording / tap daemon in v1.** Useful for overnight shell-error replay, but introduces disk retention, secret-at-rest risk, and background CPU before validating on-demand inspection value. Deferred to an opt-in phase after the pilot.

## Research

- **Herdr Socket API, Socket Paths & Agent Automation** ([socket-api](https://herdr.dev/tui/docs/socket-api/#event-subscriptions), [socket-paths](https://herdr.dev/tui/docs/socket-api/#socket-paths), [reading-panes](https://herdr.dev/tui/docs/socket-api/#reading-panes), [agent-automation](https://herdr.dev/tui/docs/agent-automation/#alternate-screen-history-reads)): Documents Unix socket paths (`HERDR_SOCKET_PATH`, `HERDR_SESSION`, `HERDR_CONFIG_PATH`), passive `visible` reads, and the caveat that `recent` reads extending beyond viewport rows on idle recognized agents can drive application-owned history scrolling.
- **Installed Herdr local socket verification (2026-12-05, Herdr `0.9.5`, protocol `22`, schema version `1` — local Unix socket timings only; full SSH round-trip and partial-result latencies are measured in the two-host pilot):**
  - `herdr api schema --json` top-level structure is `{protocol: 22, schema_version: 1, schemas: {request, success_response, error_response, event, subscription_event}}` with 89 `pane.*`/`agent.*`/`session.*`/`tab.*`/`workspace.*`/`events.*` method/event constants.
  - `session.snapshot` exposes `version`, `protocol`, `workspaces`, `tabs`, `panes`, `layouts`, `agents`, and focus IDs (no server boot UUID); every `PaneInfo` carries a per-PTY `terminal_id` (`term_<hex>`) that survives client reconnects and changes on pane recreation or server restart, while `stat(herdr.sock)` exposes `(dev, ino, ctime)`.
  - Binary string inspection confirmed `HERDR_SOCKET_PATH`, `HERDR_SESSION`, and `HERDR_CONFIG_PATH` environment variable support in Herdr `0.9.5`.
  - Local Unix-socket NDJSON timings on a 12-pane session: warm `session.snapshot` **1.0 ms** (cold **28.2 ms**, 15,656 B), 12 sequential `pane.process_info` calls **9.2 ms** (**0.77 ms/pane**, total snapshot + 12 `process_info` = **10.2 ms**, ~39 ms projected for 50 panes), and `pane.read(visible, lines=40)` **2.5 ms** (4,562 B, wrapped in `result.read`, with `revision: 0` even when `session.snapshot` reported `revision: 808`).
- **Throwaway local spike measurements (2026-12-05, 12 panes, 4 harness types):**
  - Distilling ~90 MB of on-disk harness JSONL logs plus live pane metadata produced a 13.4 KB digest in ~0.3 s locally, surfacing an approval timeout in a log-less TUI pane, a new handoff in a transcript, and a newly spawned agent pane.
  - The spike also exposed four concrete defects directly addressed in this design: subprocess polling overhead, fixed-revision panes stopping updates when transcript reads are revision-gated, oldest-vs-newest prompt slicing hiding recent work, and greedy truncated-PEM regexes swallowing trailing benign lines.
- **Google Antigravity Hooks & transcript layout** ([antigravity.google/docs/hooks](https://antigravity.google/docs/hooks)): Confirms conversation-scoped session identifiers as the join key required to disambiguate multiple panes sharing one working directory.
  - **Two-host live pilot verification (2026-12-06, Herdr `0.9.5` on two enrolled Linux hosts plus one unreachable peer):**
    - Host A (local, 13 live panes across `claude`, `codex`, `grok`, `omp`, `agy`, `hermes`, and an unrecognized TUI): missing `terminals.yaml` returned `host_status: "disabled"` / `error_code: "disabled"` with 0 panes; opt-in `list --local` completed in **20 ms**; live `read --local --source auto` resolved transcripts on all 5 harnesses (**19–43 ms**, 1.7–6.2 KiB JSON) and fell back cleanly to passive `visible` on `hermes` and the unrecognized TUI (**11–12 ms**); stale `--expect-terminal-id` returned `error_code: "pane_changed"` with zero content. Pilot testing also caught and fixed `agy`'s live `USER_INPUT`/`PLANNER_RESPONSE` + `created_at` JSONL record schema.
    - Host B (remote over SSH, 11 live panes): default-deny SSH `list` completed in **23 ms**; opt-in SSH `list` completed in **35 ms**; opt-in SSH `read` (10.7 KiB excerpt trimmed cleanly inside the 16 KiB cap) completed in **153 ms** — well inside the 5 s / 8 s per-host deadlines.
    - Offline/rolling-upgrade checks: unreachable enrolled peer timed out cleanly at **5,011 ms** (`host_status: "unreachable"`, `stale: true`); peer running an older `axis` binary without `terminal` returned `error_code: "remote_exec_failed"` in **199 ms**; `axis status` and `axis task place` were unchanged.
- **Optimization chosen:** Direct NDJSON over the local Unix socket (~10–20 ms local inventory + liveness, ~11–43 ms per local read, zero subprocess forks) combined with SSH fan-out bounded to concurrency 4 and 5 s/8 s per-host deadlines (35 ms remote SSH list and 153 ms remote SSH read observed in the two-host pilot), keeping idle-host overhead at zero when no terminal query is issued.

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

- Does Herdr 0.9.5 also drive application-owned history scrolling on `recent_unwrapped` reads exceeding `viewport_rows` when a recognized agent pane is `blocked` or `unknown`, not only `idle`/`done`? Became part of the design in 5deb98ca: §5.2 applied a fail-closed guard across all recognized agent panes, and the subsequent revision removed `recent-unwrapped` from v1 entirely in favor of passive `visible` only.
- What are the exact allowed harness store roots, session-ID filename patterns, and JSONL turn schemas for `claude`, `codex`, `grok`, and `omp`? Became part of the design in 5deb98ca: §5.1 pins the exact allowlisted roots, filename patterns, and turn schemas for `claude`, `codex`, `grok`, `omp`, and `agy`.
- Does sequential `pane.process_info` probing fit inside the 5 s per-host deadline on multi-pane hosts, and does a per-pane failure degrade only that pane's `LiveProcs`? Verified: live probe on a 12-pane local Herdr 0.9.5 session measured `session.snapshot` at 1.0 ms and 12 sequential `pane.process_info` calls at 9.2 ms (0.77 ms/pane, total 10.2 ms; ~39 ms projected for 50 panes), and §3 + §8 in 5deb98ca specify per-pane `LiveProcs: nil` degradation on `pane_not_found`.

Kind: spec
Reviewer: fresh-context subagent (Antigravity CLI, given only docs/superpowers/review-prompt.md and its five inputs; re-review after operator revise pass)
Model: Google Gemini (same vendor family as the author; fresh top-tier session)
Base: 86227a8e2b89ff2f76d93121a70ff701f396e42f
Head: 42ae0a60fff7d64c9ce818515277d5c0bdf5861b
Date: 2026-12-05
Verdict: approve-with-changes

1. Major: missing JSON response schema for `axis terminal status` and contradictory `pane_changed` contract between `status` and `read`. Fixed in 4c7ddfe6: §2 defines `PaneStatusResponse` (`Node`, `Session`, `PaneID`, `TerminalID`, `HostStatus`, `ObservedAt`, `Stale`, `Pane *PaneSummary`, `ErrorCode`, `Error`), §4 maps `list`/`status`/`read` to `HostInventory`/`PaneStatusResponse`/`PaneReadResponse` under `--local --format json`, and §8 adds remote `status` domain-error and `pane_changed` tests.

2. Major: unspecified host policy evaluation order allowed a `deny_list` existence oracle on `pane_changed` and left `allow_list: false` + `allow_read: true` undefined. Fixed in 4c7ddfe6: §6 defines the strict 6-step host check order (`terminals.yaml` validation -> host-level opt-in requiring `allow_list == true` for all ops and `allow_list && allow_read` for reads before dialing Herdr -> Herdr snapshot -> `deny_list` returning `pane_not_found` with empty `TerminalID` -> `--expect-terminal-id` `pane_changed` -> `deny_read`), with unit tests in §8 for `deny_list` + stale `--expect-terminal-id` and `allow_read: true` with omitted `allow_list`.

3. Minor: socket resolution Step 2/4 bypassed `sessions.<name>.socket_path`, omitted `default_session`/`sessions` key validation and invalid `HERDR_SESSION` handling, and limited macOS fallback to the default socket only. Fixed in 4c7ddfe6: §3 unifies Steps 1, 2, and 4 through `resolveSessionSocket(name)`, validates `default_session` and `sessions` map keys (`policy_error`), rejects invalid `HERDR_SESSION` (`invalid_request`), and applies the macOS fallback to `<config-dir>` for both default and named sessions.

4. Minor: freshness cache eviction rule omitted connected `HostStatus == "herdr_unavailable"`. Fixed in 4c7ddfe6: §4 clears cached panes on connected `disabled`, `herdr_unavailable`, and `policy_error` (preserving cached panes only on transport `unreachable`), with test coverage in §8.

5. Minor: `--since` filtering was undefined for `nil`-timestamp turns such as Grok assistant replies. Fixed in 4c7ddfe6: §5.1 carries forward the preceding timestamped turn's timestamp for `--since` eligibility on subsequent untimestamped turns while excluding leading untimestamped turns, with a Grok `--since` test case in §8.

6. Minor: existing `internal/agent/scope_cluster_test.go` (`TestClusterScopeAdvertisesOnlyClusterReads`) hardcodes the 5-tool cluster scope list and was omitted from the §7/§8 update checklist. Fixed in 4c7ddfe6: §7 and §8 list `internal/agent/scope_cluster_test.go` alongside the MCP count tests.

Questions:

- Can `PaneSummary.TabName` (`TabInfo.label`) carry operator-entered or agent-set sensitive text that should also pass through the host-local redactor alongside `Title`, `CWD`, and `ForegroundCWD`? Became part of the design in 4c7ddfe6: §6 and §8 include `TabName` in the host-local metadata redaction pass.
- Do multi-host SSH fan-out latencies (including `axis` binary resolution fallback and per-pane `pane.process_info` calls) stay comfortably inside the 5 s (`list`/`status`) and 8 s (`read`) per-host deadlines on real enrolled hosts? Open: full multi-host SSH round-trip and partial-result latencies require the two-host pilot acceptance run (§8) and were not probed during the offline spec review.

Kind: diff
Reviewer: fresh-context subagent 1 (Antigravity CLI, given only docs/superpowers/review-prompt.md and its five inputs)
Model: Google Gemini (same vendor family as the author; fresh top-tier session)
Base: 86227a8e2b89ff2f76d93121a70ff701f396e42f
Head: 14c091ae971398cce2e179d5ff990b6b4ad559a9
Date: 2026-12-06
Verdict: approve-with-changes

1. Major: truncated-tail PEM redactor (`internal/terminals/redact.go:31`) leaked the entire visible private-key body when the final base64 line immediately before `-----END ... PRIVATE KEY-----` was shorter than 16 characters. Fixed in d1b80aa6: `redactRules[2]` now allows an optional short final base64 line (`[A-Za-z0-9+/=]{1,76}`) after 16+-char base64 lines (as well as a standalone padded base64 line), with short-final-line regression cases in `internal/terminals/policy_redact_test.go`.

2. Major: freshness cache keying (`internal/terminals/cache.go:108`) keyed by remote-resolved `live.Session` instead of requested session, losing cached panes on unreachable/`--cached-only` queries for hosts using `default_session`/`HERDR_SESSION` and leaving phantom panes after host opt-out (`allow_list: false`) or `policy_error`. Fixed in d1b80aa6: `Cache.ReconcileLive` and `Cache.ListCached` key by `(node, requestedSession)` while also indexing resolved default-session entries and evicting all session entries for the node on `HostStatusDisabled`, `ErrCodePolicyError`, or `NodeIdentity` mismatch, with lifecycle regression coverage in `internal/terminals/coordinator_test.go`.

3. Major: `--source transcript` on a live pane without an unambiguous transcript returned `ErrorCode: "pane_not_found"` with a non-empty `TerminalID` (`internal/terminals/local.go:443-451`). Fixed in d1b80aa6: added `ErrCodeTranscriptUnavailable = "transcript_unavailable"` in `internal/terminals/types.go`, returned it for live panes whose transcript cannot be resolved under `--source transcript` (reserving `pane_not_found` for absent or `deny_list`-filtered panes), updated the spec, and added a regression test in `internal/terminals/identity_test.go`.

4. Major: post-connect SSH `Run` deadline timeouts (`context.DeadlineExceeded`) were misclassified as `HostStatusError`/`remote_exec_failed` instead of `HostStatusUnreachable`, discarding cached panes (`internal/terminals/coordinator.go:302-308`). Fixed in d1b80aa6: `runRemote` now classifies `context.DeadlineExceeded` and network timeouts on `Run` as `unreachable = true`, preserving cached panes with `HostStatus: "unreachable"` and `Stale: true`, verified in `internal/terminals/coordinator_test.go`.

5. Minor: standalone 3-segment JWTs without a `Bearer ` prefix were not redacted (`internal/terminals/redact.go:51-55`). Fixed in d1b80aa6: added a standalone 3-segment JWT redaction rule (`[REDACTED:jwt]`) and test case in `internal/terminals/policy_redact_test.go`.

6. Minor: `--local --format json` exited non-zero with plain text on invalid CLI flags instead of emitting `invalid_request` JSON with exit 0 (`cmd/axis/terminal.go`, `internal/terminals/coordinator.go`). Fixed in d1b80aa6: `--local` routes validation through `LocalService` (and `--local --format json` serializes `invalid_request` JSON with exit 0 across `list`, `status`, and `read`, including invalid `--since`), covered in `cmd/axis/terminal_test.go`.

7. Minor: `HostPolicy.Validate` accepted an empty-string key `""` under `sessions:` (`internal/terminals/policy.go:98-101`). Fixed in d1b80aa6: `HostPolicy.Validate` explicitly rejects `name == ""`, covered by `TestPolicyRejectsEmptySessionMapKey`.

Questions:

- Do live Herdr 0.9.5 wire responses for `pane.process_info`, `session.snapshot`, and `pane.read` match the Go struct tags in `internal/terminals/herdr.go` across all 5 harnesses (`claude`, `codex`, `grok`, `omp`, `agy`), and do real two-host SSH latencies fit within the 5 s/8 s deadlines? Verified: live two-host Herdr 0.9.5 pilot verified all Go struct tags across all 5 harnesses plus plain shells/TUIs (20 ms local list, 35 ms remote SSH list, 153 ms remote SSH read, well within 5 s/8 s deadlines) and caught `agy`'s `USER_INPUT`/`PLANNER_RESPONSE` + `created_at` transcript schema, fixed with a regression test.
- Commit `c04a7035` placed `axis_terminal_list`, `axis_terminal_status`, and `axis_terminal_read` in `deferredBuiltin` (`internal/agent/scope.go:133-146`); should Spec §7 record this intentional deferral departure per AGENTS.md §8 step 5? Became part of the spec in d1b80aa6: §7 now explicitly documents `deferredBuiltin` registration for `observe`/`edit`/`exec` prompt-budget preservation while keeping `axis_terminal_list` and `axis_terminal_status` eager in `ScopeCluster`.

Kind: diff
Reviewer: fresh-context subagent 2 (Antigravity CLI, independent session given only docs/superpowers/review-prompt.md and its five inputs)
Model: Google Gemini (same vendor family as the author; fresh top-tier session)
Base: 86227a8e2b89ff2f76d93121a70ff701f396e42f
Head: 14c091ae971398cce2e179d5ff990b6b4ad559a9
Date: 2026-12-06
Verdict: approve-with-changes

1. Major: truncated-tail PEM redaction (`internal/terminals/redact.go:31`) leaked the private-key body when the final base64 line was shorter than 16 characters. Fixed in d1b80aa6: updated `redactRules[2]` to capture shorter padded/unpadded final base64 lines before `-----END ... PRIVATE KEY-----` with regression tests in `internal/terminals/policy_redact_test.go`.

2. Major: freshness cache keyed by remote-resolved `Session` instead of requested session (`internal/terminals/cache.go:108,120-139,150-168`), breaking unreachable fallback, `--cached-only`, and opt-out eviction when a host configures `default_session`. Fixed in d1b80aa6: keyed cache entries by requested session, preserved resolved `Session` inside stored entries, and evicted all session entries for the host on `HostStatusDisabled` / `ErrCodePolicyError`, verified in `internal/terminals/coordinator_test.go`.

3. Major: `Service.remoteRead` could exceed the hard 16 KiB (`16384` bytes) serialized JSON cap after rewriting `resp.Node` to a longer enrolled node name or on oversized `remote_exec_failed` stderr (`internal/terminals/coordinator.go:519-549`). Fixed in d1b80aa6: `remoteRead` now calls `EnforceSerializedCap(&r, MaxSerializedBytes)` after setting `r.Node = node.Name` across all return paths, and `EnforceSerializedCap` trims oversized `Error`/`TranscriptNote` strings if content trimming alone is insufficient, verified in `internal/terminals/coordinator_test.go`.

4. Major: `Service.runRemote` misclassified post-connect SSH `Run` deadline timeouts as `HostStatusError` (`remote_exec_failed`) instead of `HostStatusUnreachable`, discarding cached panes (`internal/terminals/coordinator.go:296-309`). Fixed in d1b80aa6: `runRemote` classifies `context.DeadlineExceeded` and network timeouts on `Run` as `unreachable = true`, verified in `internal/terminals/coordinator_test.go`.

5. Minor: `LocalService.Read` returned `ErrorCode: "pane_not_found"` for an existing pane when `--source transcript` could not resolve a transcript (`internal/terminals/local.go:443-451`). Fixed in d1b80aa6: added and returned `ErrCodeTranscriptUnavailable = "transcript_unavailable"`, verified in `internal/terminals/identity_test.go`.

6. Minor: `axis terminal ... --local --format json` exited non-zero with usage text on invalid CLI arguments instead of serializing `ErrorCode: "invalid_request"` JSON with exit 0 (`cmd/axis/terminal.go`, `internal/terminals/coordinator.go`). Fixed in d1b80aa6: set `SilenceUsage: true` on `terminalCmd`, routed `--local` validation through `LocalService`, and emitted exit-0 `invalid_request` JSON under `--local --format json`, verified in `cmd/axis/terminal_test.go`.

7. Minor: `LocalService.Read` assigned `buffered.TranscriptNote = tr.Note` without passing it through `Redact` (`internal/terminals/local.go:437`, `internal/terminals/transcript.go:108`). Fixed in d1b80aa6: `LocalService.Read` passes `tr.Note` through `Redact` before assigning `buffered.TranscriptNote` and `transcript.go` no longer echoes raw untrusted `ref.Value` into `tr.Note`, verified in `internal/terminals/identity_test.go`.

8. Minor: `docs/current-state.md`, `docs/lifecycle.md`, and `hack/lifecycle-check.go` omitted `axis terminal` and `internal/terminals`. Fixed in d1b80aa6: added `axis terminal` and `internal/terminals` (`experimental`) to `docs/current-state.md`, `docs/lifecycle.md`, and `hack/lifecycle-check.go`, and added `EXPERIMENTAL` to `internal/terminals/doc.go`.

Questions:

- Do live Herdr 0.9.5 `session.snapshot`, `pane.process_info`, and `pane.read` wire payloads match every struct field in `internal/terminals/herdr.go` and stay within the 5 s / 8 s per-host deadlines over real multi-host SSH? Verified: live two-host Herdr 0.9.5 pilot confirmed wire decoding across all 5 harnesses and measured 35 ms SSH `list` (11 panes) and 153 ms SSH `read`, well within 5 s / 8 s deadlines (also fixing `agy`'s `USER_INPUT`/`PLANNER_RESPONSE` + `created_at` parser).
- Commit `c04a7035` added `axis_terminal_list`, `axis_terminal_status`, and `axis_terminal_read` to `deferredBuiltin` (`internal/agent/scope.go:133-146`), which was not mentioned in Spec §7; is this deferral behavior intended and documented? Became part of the spec in d1b80aa6: §7 now records the intentional `deferredBuiltin` registration for `observe`/`edit`/`exec` scopes alongside eager `ScopeCluster` advertising for `axis_terminal_list` and `axis_terminal_status`.
