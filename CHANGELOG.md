## v0.38.0 (2026-12-27)

### Features

* Reuse verified last-good configured dial endpoints in memory across discovery sweeps when a node's observed `stable_id` matches its pin, dropping cached targets on any failure or identity mismatch and periodically retrying the configured order (#792).
* Add read-only `axis doctor` checks for resolved daemon service `ExecStart` mismatches, stale configured RFC1918 LAN endpoints against live node addresses, and cross-node `nodes.yaml` roster drift via `axis doctor --peer-status` (#793).

### Fixes

* Enforce context deadlines and cancellation during SSH `Client.NewSession()` across `Run`, `RunWithStdin`, and `Stream`, closing stalled clients immediately so hung remote `sshd` sessions cannot block sweeps or commands (#794).
* Give `axis doctor` a per-endpoint SSH dial budget across fallback addresses, classify SSH handshake failures with leading causes and remediation hints (`unknown host key`, `host key mismatch`, `auth rejected`), and preserve per-address errors across fallbacks (#791).

## v0.37.0 (2026-12-27)

### Features

* Verify local CLI and daemon build identities during `axis update --check` even when GitHub release checks are unavailable, harden `--all` batch path and symlink ownership checks before deduplicated writes, and verify daemon listener/PID ownership and post-restart metadata before restarting services (#788).
* Find saved role and binding references before retiring a model with `axis model` dependency checks (#785).

### Fixes

* Harden native model input resolution, YAML/UTF-8/UTF-16 document decoding, archive-header precedence, duplicate JSON inventory key rejection, and engine compatibility checks across planning and launch (#789).
* Give background and queued daemon refreshes the full collection budget instead of cutting them off at 30 seconds (#783).
* Restore `axis agent` shell execution without a running daemon, support parallel file edit locking, and restore three cluster tools (#781).
* Reject stale checks, changed revisions, and draft pull requests in the PR review workflow (#786).
* Keep reservation filters and summaries consistent after node renames (#776).

### Maintenance

* Fix operator steps in documentation for `v0.36.0` and publish updated guides (#782); make AXIS pull requests reproducible from the tested commit (#784); point the README footer at `axismcp.net` (#787); add GitHub wiki generation tooling (#779); pin `v0.36.0` release docs (#775); bump Go modules and GitHub Actions dependencies (#777, #780).

## v0.36.0 (2026-12-20)

### Read before upgrading

* Use `managed:<binding-id>` for saved models that must stay on a managed
  route. If that binding disappears, selection fails. Bare names and legacy
  catalog IDs can resolve to unmanaged models after policy removal. See the
  [routing configuration](docs/runbooks/ai-config.md) (#773).
* The model picker no longer treats stale inventory as proof that a model
  is loaded. A configured backend can still answer a live check. Multiple
  runtime ports for the same managed selector block that selection (#773).
* With `axis agent -p --evidence-stdin`, selected excerpts can reach the
  configured provider and session logs. Send only material appropriate for
  that destination (#770).

### Features

* Compare placements offline with `axis model compare FILE`. For current
  decisions, host and ledger observations must be under 90 seconds old.
  Runtime and route observations must be under 120 seconds old. Explicit
  `--as-of` replay accepts up to five minutes of history. The command
  neither reserves resources nor launches models (#772).
* Compare cached observations from different observers with
  `axis status --cached-only --peer-status peer.json` (#769).
* Rank supplied evidence locally for one-shot requests (#770), or send a
  one-shot request through an explicit HTTPS gateway with `--gateway`
  and `--model` without loading tools or session history (#771).
* Inspect tool registration sources in `/tools` (#766). Agent summaries
  show observed power and thermal readings (#759).

### Fixes

* Count successful MCP handshakes in the session banner (#758). Distinguish
  authentication responses, skipped checks and unreachable AI backends in
  text output (#762).
* Allow up to 65 seconds for an explicit daemon refresh and honor earlier
  cancellation during model operations (#765).
* Verify local llama-server identity before authenticated queries (#768).
  Preserve remote probe scripts and report incomplete discovery (#761).
* Avoid overlapping disk inventory walks (#767), detect MLX without
  importing it (#763), and limit macOS profiler retries so other readings
  can still complete (#764).

### Maintenance

* Isolate network tests to the connection under test (#760). Installation
  and security documentation tracked the previous release (#757).

## v0.35.0 (2026-12-19)

### Read before upgrading

* After upgrading, restart the AXIS daemon and every `axis mcp serve` process.
  An older daemon's cached snapshot is read as having no current tools or GPUs,
  and older processes do not record spent IDs (#748).
* Lease and reservation IDs are single-use, even after release, expiry or a
  restart. A request without an ID that is identical to an earlier one is
  refused as a duplicate, over MCP and HTTP. Send a fresh ID for new work
  (#748).
* Spent IDs are recorded in `ledger.json.lock`. Do not delete or truncate it,
  and do not let an older AXIS write the same ledger. A ledger records up to
  65,536 entries (one per grant, two without an ID), then refuses new grants
  (#748).
* Resource readings expire: capacity after 90 seconds, and tools, GPUs and
  model findings after 120 seconds. Placement, new grants, guarded runs and
  `axis model start` and `resume` do not use expired readings. A daemon refresh
  interval above 90 seconds leaves gaps with no eligible node (#748).
* Partial nodes are never selected. Previously an Ollama task could be placed
  on a partial node with Ollama installed (#746).
* `axis model start` and `resume` refuse a node whose collection was partial or
  whose identity conflicts, even when you name it (#746, #748).
* MCP lease requests longer than 24 hours are refused, and so are negative
  durations and wrongly typed fields. Heartbeats do not extend a lease
  (#748, #754).
* `AXIS_LEASE_STALENESS_THRESHOLD` above 90 seconds no longer extends how old
  a snapshot a lease can use (#748).
* `POST /v2/reservations` refuses unknown, null and duplicate fields (#748).
* Lease and reservation IDs cannot be `.` or `..`, or contain `/ \ % ? #`,
  control characters, surrounding spaces or a reserved prefix, over MCP and
  HTTP (#748).

### Features

* `--os` and `--arch` filter nodes. A node whose value differs, or was not
  observed, is excluded. Values are case-sensitive, such as `linux` or
  `darwin`. `amd64` matches `x86_64`, and `arm64` matches `aarch64` (#751).
* `--objective headroom` ranks nodes by the RAM left after placement. Every
  node is charged the same request, so it differs from the default order only
  when allocatable RAM ties, which then goes by node name (#751).
* `--objective fastest` ranks nodes by the time of the last guarded run of a
  matching task (same workload class, tool, backend and model), if that run
  succeeded within 7 days. If any eligible node has no such time, or the
  workload is unclassified, the default order applies and the output says why
  (#755).
* The same filters and objectives work with `axis task place`,
  `axis placement explain`, the MCP placement tools, the HTTP placement routes
  and the agent's `axis_place` tool (#751, #755).

### Behavior changes

* New ordinary reservations refuse a nonzero VRAM amount, because the request
  does not name a GPU (#745).
* Nodes with conflicting identities get no capacity, so AXIS does not count
  the same machine twice. Their measurements stay visible with the reason
  (#746).
* Guarded runs are recorded under the scope placement looks up. The default
  order can now use history for multi-tool tasks such as Go builds, so they may
  move to another node, or fit none if an earlier run used more RAM than is
  available (#755).

### Fixes

* A guarded task keeps its RAM reservation while it runs. Previously the
  reservation could be dropped after five minutes and the RAM granted again
  (#753).
* In the final answer round of a timed interactive turn, a well-formed
  XML-style `<tool_call>` naming a known tool is no longer shown as the answer.
  In other rounds, such a call to a directly offered tool now runs, with the
  usual approvals (#752).
* When no node has usable capacity (none is complete, current and free of
  identity conflicts), the text output of `axis task context` lists up to 10
  observed nodes and why (#746, #749).
* Gossip goes only to configured nodes that are not known to be dead, and pauses
  when the configuration changes until the new one validates (#745).

### Maintenance

* Added a disabled issuer trial and recovery checks to the reservation ledger,
  API client and daemon. No command or service turns them on (#748).
* Updated the installation and security guidance for v0.34.0 (#750).
* Added a spell-checker word list (#747).

## v0.34.0 (2026-12-17)

### Interactive agent

* Timed interactive sessions reserve a final answer after tool use. The model
  gets up to 24 KiB of tool results and cannot run more tools in that round.
  A tool or model request already in progress can still exhaust the deadline.
* When a turn returns a deadline error after tools finish, the console shows
  how many calls succeeded and how many failed. Plain and one-shot modes
  keep their existing budgets.

### Terminal interface

* The start screen adapts the AXIS globe and wordmark to the available space.
  Compact layouts prioritize the prompt and startup status over the artwork.
* The dashboard distinguishes used and available space in monochrome. The
  sidebar makes room for long node names and flags missing measurements.

### Maintenance

* Updated the installation instructions to the published v0.33.1 release.
* Removed the expired vulnerability scan exception (#743).

## v0.33.1 (2026-12-17)

### Fixes

* `axis model evict <target> --gpu N` now requires both the target and GPU to
  match. Without `--node`, eviction requires one identifiable local node.
  Conflicting identity evidence stops local execution. Specify a peer with
  `--node` to evict there (#741).
* Agent file reads use the available context and share it across a batch.
  Use `start_line` and `max_lines` to request a page. The tool reports where
  to continue or when it reaches the end of the file. A page can skip up
  to 1 MiB of input (#740).
* `axis agent -p` now reports `needs_input` when a synchronous sub-agent
  refuses a request outside its allowed scope (#737).

### Maintenance

* Updated Go dependencies and modernized Go code (#738, #739).
* Updated the installation and security guidance for v0.33.0 (#736).

## v0.33.0 (2026-12-12)

### Features

* `axis model plan --intent` selects an inference profile using verified engine
  evidence and observed host facts. Planning explains refusals and preserves
  filename and model-spec planning (#718).
* `axis network audit|plan|apply|verify|rollback` adds an operator-approved Linux
  TCP loopback guard. Rule retention requires fresh peer, control, local and
  health checks. An independent rollback remains armed until acceptance (#693).
* The Linux managed-deployment controller composes signed local apply,
  target-local capacity admission, journaled launch intents, and guarded
  systemd activation. Ordinary lifecycle commands refuse managed processes or
  unverified ownership. `axis model launch-manifest` previews the launch offline.
  The hidden `axis model managed-serve` command is for disposable-VM
  qualification. Production activation remains gated on a qualified gateway
  adapter and reservation-ledger writer set (#719–#723, #728, #729).
* The managed-deployment implementation can replace a stopped engine invocation
  within the approved configuration and capacity hold. It adds durable gateway
  prepare grants, signed gateway-owner transport, and operator-signed
  reconciliation for prepare records that cannot finish (#724–#727).

### Fixes

* Builds use Go 1.26.12, which fixes the standard-library vulnerabilities
  GO-2026-7037, GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052
  (`net/http`, `mime/multipart`). Affected: Go 1.26.11 and earlier, as
  reported by govulncheck (#730).
* Discovery beacons advertise the default-route source address, skip link-local
  addresses, skip a point-to-point prefix when a wider unicast address exists,
  and pick up an address change without a process restart (#717).
* Generic local, long-context and gateway inference can place on eligible nodes
  without Ollama. Explicit Ollama requests still require the native runtime
  (#714).
* Webhooks and MCP HTTP validate carrier-grade NAT addresses as internal.
  Placement parses bare RAM requirements and computes explained headroom from
  the same eligible nodes as ranking. The SSH connection-failure test uses
  its isolated known-hosts fixture (#716).
* Closing an agent session reports interrupted async sub-agents as cancelled
  regardless of the order in which their contexts close (#731).

### Documentation and CI

* Document the proposed engine authority and staged migration from Ollama
  (#713).
* Add an advisory job summary for failing CI gates, update pinned Actions,
  and give the slow-stream regression more scheduling margin (#707, #715,
  #732).
* Hardware Validation runs mount and ownership tests in a disposable Linux VM
  and uses disk-backed scratch space for direct-I/O receipt tests (#734).

## v0.32.0 (2026-12-09)

### Breaking

* The agent and MCP terminal list tools now return `observed_at` and `summary`.
  Consumers of the previous `hosts[].panes` payload can list a specific `node`
  for a compact `panes` index, then pass its IDs to the status or read tool.
  The fleet CLI JSON still includes the detailed `hosts` array.

### Features

* `axis agent` and `axis tui` can size the request budget from a directly observed
  local serving window, or the smallest observed window of an exact model group.
  An incomplete group is capped at 32768 tokens or a smaller known limit. An
  explicit `--max-tokens` remains a ceiling.

### Fixes

* Remote Darwin network facts preserve the subnet from a valid IPv4 netmask or IPv6 prefix length. Addresses with missing or invalid masks retain an unknown subnet.

### Maintenance

* Update the terminal UI dependencies and align install and support guidance with the published release.

## v0.31.0 (2026-12-06)

AXIS adds read-only cross-machine Herdr terminal awareness over its existing SSH transport, shared
across the CLI, `axis agent`, and the MCP server without coupling to `ClusterSnapshot` or placement,
and release tag pushes can now reuse a passing cross-platform dry run's Test Gate on the same SHA.

### Features

* `axis terminal list|status|read` inspects Herdr panes across enrolled AXIS nodes over SSH (or
  directly over the local Herdr protocol-22 Unix socket with `--local`), backed by a new
  experimental Layer 2 `internal/terminals` package isolated from `ClusterSnapshot`, `internal/facts`,
  `internal/daemon`, and `internal/placement` (#704).
* Host-local opt-in is default-deny via `~/.axis/terminals.yaml` (`allow_list`, `allow_read`,
  `deny_list`, `deny_read`, and optional session/socket overrides; multi-document YAML and unknown
  keys fail closed). Outbound metadata and content pass through host-local pattern redaction and a
  hard 16 KiB final serialized JSON cap; pane reads enforce `--expect-terminal-id` (`pane_changed`)
  with post-read buffer-and-recheck TOCTOU protection and ship strictly passive `visible` screen
  reads in v1 (#704).
* Transcript-first reads (`--source auto|transcript`) support `claude`, `codex`, `grok`, `omp`, and
  `agy` using `os.OpenRoot`-confined file handles, a 2 MiB tail-scan window, `--since` timestamp
  filtering (preserving `RFC3339Nano` precision over SSH), and newest-`limit` chronological slicing.
  Metadata-only last-seen freshness caching lives in `~/.axis/terminals-cache.json` bound to
  enrolled node identity (#704).
* `axis agent` gains `axis_terminal_list`, `axis_terminal_status`, and `axis_terminal_read`
  (registered in `deferredBuiltin` in `observe`/`edit`/`exec`, with `list`/`status` eager in
  `cluster` scope and `read` restricted to `observe+`). The MCP server adds the read-only tools
  `terminal_list`, `terminal_status`, and `terminal_read`, bringing the server to 26 tools: 23
  read-only and 3 advisory lease primitives (#704).

### Release and CI

* Release tag pushes reuse a passing `workflow_dispatch` dry run's Test Gate when the dry run is
  provably on the exact tag commit (`hack/release-dry-run-reuse.sh`, kill switch
  `AXIS_RELEASE_REUSE_DRY_RUN=off`), while always running tag-checkout `verify-repo-truth.sh` and
  `verify-doc-facts.sh` gates and enforcing workflow gating via `hack/verify-release-gating.go`
  (#703).

## v0.30.0 (2026-12-04)

`axis agent` can act as a supervisor: it delegates to reachable, scoped sub-agents placed on
cluster nodes, and every run, `-p` or child, ends in one shared state that a script or a parent
agent can read.

### Breaking

* `axis status --format json`, `axis task place --format json` and `axis task context --format
  json` write one `axis.output/v1` document; the previous payload moves under `data`. YAML status
  output stays unwrapped. A JSON consumer must read `.data` (#697).
* `axis task place --format json` exits 3 after writing the document when no node fits; it exited
  0 before (#697).
* `axis agent -p` exits 8 when the loop uses every `--max-turns` round without an answer and 9
  when a step needed an approval a piped run cannot give; both exited 0 before. A cancel or a
  deadline, including one in the last round, exits 4 (#687, #695).
* The positional one-shot `axis agent "<prompt>"` exits 8 at the ceiling and 4 on a cancel or
  deadline; it exited 0 at the ceiling before (#695).
* The MCP tool `axis_tools` returns this MCP server's own catalog (`tools` with name, description
  and annotation hints, plus `count`) instead of the HTTP `/tools` catalog (#697).
* The MCP tool `simulate_workload_plan` no longer advertises its unused `cached` argument (#697).
* A cancelled background task or async sub-agent ends `cancelled` instead of `failed` (#696).

### Features

* `axis agent` can delegate to sub-agents in observe, edit and exec (not cluster).
  `spawn_subagent`, `check_task` and `list_background_tasks` load through `tool_search`, as do the
  bounded remote reads `remote_read_file`, `remote_grep` and `remote_list`, so an observe session
  can read files on any node in `nodes.yaml`. A child runs at the session's scope at spawn and
  never higher, follows `/autonomy` down, and shares the session's approvals and its single prompt;
  an async child cannot ask and reports what needs approval instead. Depth is capped at 2 and six
  sub-agents run at once per session (#696).
* Every spawn returns a receipt line naming the child's session-unique id, node, the rule that
  chose the node (set by parent, named in the brief, or placement for a workload-shaped brief),
  scope, depth, `max_turns` and, once ended, the outcome. A `target_node` not in the cluster config
  is refused. `--verbose` prints the receipt on stderr and the console shows it as a transcript
  notice (#696).
* Ending an agent session (`-p`, a one-shot, the REPL, the console or `axis tui`) cancels running
  sub-agents, waits up to 3 s, and prints one stderr line naming the cancelled tasks and any still
  stopping. Sub-agent tool and approval records go to the root's session log with `depth` and a
  `task` spawn id (#696).
* Every `axis agent` run ends in one of the shared A2A and MCP terminal states `completed`,
  `failed` or `cancelled`, decided once from the run's own context, with a reason (`turn_ceiling`,
  `needs_input`) when the state alone loses detail. The same decision reaches the session log, the
  exit code, sub-agents (`*SubAgentError` with `State` and `Reason`, and an `Outcome:` line in
  `check_task`) and A2A, which gains an assignee-only `canceled` task state; `axis task status`,
  `delegate` and `approve` exit 4 on it (#695, #698).
* `axis agent -p --format json` writes one `axis.output/v1` document on stdout for every outcome,
  startup and flag failures included, with `outcome`, `state`, `reason`, `exit_code`, `turns`,
  `final_text`, `pending_approvals` (each naming what would let a rerun through) and usage. The
  streamed text goes to stderr (#687, #695).
* MCP adds the read-only tools `list_reservations` and `inspect_reservation`. The lease tools carry
  `destructiveHint`, and `triangle_heartbeat_lease` loads the ledger read-only so a TTL refresh no
  longer reclaims unrelated stale entries. The server registers 23 tools: 20 read-only and 3
  advisory lease primitives (#697).
* `axis agent` prefers a repo-root `AXIS_AGENT.md` over `AGENTS.md` for its runtime instructions,
  so operator guidance and contributor rules can differ (#697).

### Fixes

* `axis init --generate` and the init wizard's Tailscale scan bound `tailscale status` with a
  5-second timeout and `WaitDelay`, so a `tailscale` that leaves a child holding stdout no longer
  hangs either. A caller cancel returns `context.Canceled` unchanged (#685).
* Every remaining exec site in shipped code goes through `internal/procutil`, which sets
  `WaitDelay`: the agent's `run_shell`, guarded local execution, `transport.LocalExecutor`, fact
  probes, doctor, daemon service lookups, git helpers, MCP diagnostic commands and model locality.
  A grandchild that inherits a captured pipe can no longer hold a command past its deadline. A
  shell command that exits 0 while a background job holds the pipe counts as success, and
  `run_shell`, `RunLocalShell` and `StreamLocalShell` add a notice that its output may be
  incomplete (#694).
* SSH `Stream` returns at its deadline while a remote background child holds the channel open,
  detaches caller writers on cancel, and bounds the `SIGKILL` wait (#694).
* One invalid `mcp_servers` entry fails only that server instead of `config.Load` for every
  command; the init wizard routes such an entry to its replace prompt (#686).
* `axis doctor` probes MCP HTTP servers with the client's own headers and certificate pin, so a
  pinned or bearer-authenticated server no longer warns while the client connects, and it stops
  reading a `text/event-stream` body after the response headers instead of waiting out the
  timeout (#686).
* The release-claims gate counts an untagged `buildinfo.Version` as the pending release, so a
  release-prep PR fails on the same README drift the tag push would find (#686).
* A `run_background` task takes the session's context instead of the dispatching turn's, so it is
  not killed when that turn ends, and `Close` cancels it and reports it as `cancelled`. No model or
  operator path reaches `run_background` yet (#701).

### Documentation

* The doctrine, `AGENTS.md` and README name `axis agent` as the front door to the fact plane; the
  agent stays advisory and subordinate to Layer 1. `verify-doc-facts.sh` rejects "agentless by
  default" while a bare `axis` opens the agent (#689).
* Specs for agent run outcome states (DEA-31) and the agent peer loop (DEA-32) (#690, #688).
* A runbook for external agents (`docs/runbooks/external-agent-substrate.md`), integrator docs for
  hooks, MCP transports and local assist, and `docs/machine-output.md` for the new adopters (#697).
* A runbook for the CI workflows and the advisory AXIS Grok gate
  (`docs/runbooks/workflows-and-grok-gate.md`), linked from `AGENTS.md`, `CONTRIBUTING.md`, README
  and the docs index (#699).

### Dependencies and CI

* `github.com/mark3labs/mcp-go` 1.6.0 → 1.7.0 (#691); GitHub Actions minor updates (#692). The
  agent budget tests use a fixed-size `AGENTS.md` fixture, so editing `AGENTS.md` no longer moves
  them (#700).

## v0.29.0 (2026-11-26)

`axis mcp serve` can serve Streamable HTTP with mandatory bearer auth, and its stdio cache now dials
the daemon socket instead of a port nothing listens on.

### Breaking

* `axis mcp serve --transport http` requires `--token-env`. The bearer token is read from that
  environment variable, and an empty or whitespace-only name is refused before the listener binds —
  on loopback too, because the daemon's unix socket is mode `0600`, so a loopback TCP listener without
  a token would hand the tools to every local account (#678).
* A non-loopback `--addr` additionally requires `--allow-insecure-http`. The listener is plain HTTP, so
  the token travels in cleartext; front it with a TLS proxy or keep the loopback default (#678).

### Features

* `axis mcp serve --transport http` serves MCP over Streamable HTTP at `/mcp`, bound to
  `127.0.0.1:42426` by default. Idle sessions are reaped after 15 minutes and shutdown stops the
  sweeper, so an abandoned session no longer accumulates (#678).
* MCP client connections accept `tls_cert_fingerprint` (sha256 of the origin leaf DER, pinned with a
  constant-time compare), `bearer_token_env` and `bearer_token_file` for secret headers, and hold
  redirects to the origin's scheme and host — the mitigation named by GO-2026-6911 (#678).
* An HTTPS proxy whose certificate is not the origin's is verified with `x509.Verify` against the
  system roots, with the host compared in canonical form, instead of being trusted or rejected
  outright (#678).

### Fixes

* `axis mcp serve --cached` defaults `--cache-addr` to `api.DefaultAddr()`, the local daemon's unix
  socket, instead of the hardcoded `127.0.0.1:42425` that no daemon listens on — so the cache works
  again on a healthy daemon (#681).
* MCP tool results that carry only `structuredContent` are rendered instead of printing nothing:
  mcp-go 1.6 accepts that shape, and both the CLI and the agent bridge walked only content blocks
  (#682).

### Documentation

* `docs/current-state.md` records the `axis mcp serve` transports, the cache-address default, and the
  HTTP auth requirements; the TLS-pinning / Streamable-HTTP design note is updated to match (#678).

## v0.28.0 (2026-11-20)

`axis doctor` warns when a node's root volume is nearly full.

### Features

* `axis doctor` adds a "Disk space" check, from the daemon snapshot it already
  loads: a node warns when less than 10% of its root volume is free (the
  kubelet's default eviction threshold) and is "critically low" below 3%,
  judged so that the collectors' whole-GiB rounding cannot raise a false
  warning. Low nodes are listed lowest share first; nodes without disk facts,
  including unreachable or errored ones, are named. The check only warns, so
  doctor's exit code is unchanged, `--strict` included (#675).

### Documentation

* README names v0.27.1 (#674).

## v0.27.1 (2026-11-20)

`axis capability` refuses journal entries from checkers Axis does not have, and
checks of a named machine no longer run locally because its name shares this
machine's first label.

### Fixes

* `axis capability`: a journal entry that claims to come from Axis's own
  checker must name one of them (`facts.hardware` or `facts.gpu`, with or
  without `--node`). An entry appended by hand under an invented checker name
  used to count once the state caught up, and `verify` still passed; journal
  validation and `RecordCheck` now reject it, and existing records stay valid.
  The spec and the `verify` help now say that one appended well-formed entry
  is enough to forge a record, which stays outside what `verify` can detect
  (#671).
* `axis capability check --node`: a node counted as this machine when its name
  or hostname shared only the first label, so `alpha.remote.example` was
  probed locally from a machine named `alpha`. Matching now follows the rule
  `axis ai route` uses: a bare name matches the short hostname, a qualified
  one only the full hostname (#671).

### Documentation

* README, `SECURITY.md` and the release notes name v0.27.0, with a v0.27.0
  upgrade guide; `CONTRIBUTING.md` no longer asks for generated facts that
  compare the version with the previous tag, which the repo-truth gate
  forbids (#670).

### Tests

* The agent approval-wait test sleeps long enough to pass on a busy
  race-detector runner, and a fake-clock test covers overlapping waits without
  sleeping (#672).

## v0.27.0 (2026-11-19)

`axis agent --model` can use a model that a configured backend serves but no
role names, and `axis ai route` no longer calls a hub healthy when the server
behind the model is up but does not have it.

### Features

* `axis agent --model` and `axis tui --model` use a configured `ai.yaml`
  backend for an explicitly named model that no enabled local catalog entry
  has and this machine's Ollama does not have. The first backend, in file
  order, whose fresh probe lists exactly that model is used, shaped like a role
  entry (credential binding, security class, node). A copy on local Ollama
  still wins, `--role` stays pinned to its preferences, and implicit, cloud and
  interactive selection are unchanged. `axis agent --model` previously refused
  such a model that `axis ai route --model` resolved (#666).
* `axis ai route` and MCP `inference_route_explain` read the model list of each
  server behind a LiteLLM-style hub and compare it with the name the hub
  forwards (`litellm_params.model` without its provider prefix, or by
  `custom_llm_provider`). A non-empty list without that name means the server
  does not serve it: strict mode skips the hub ("listed, but no upstream
  serves it"), and `--allow-unlisted` keeps it selectable at confidence 0.55.
  Lists that cannot say give no verdict: empty or unparseable bodies, 401/403,
  llama-server and TGI. Checks report `model` and `unlisted` (#668).

### Documentation

* README, `SECURITY.md` and the release notes name v0.26.0, with a v0.26.0
  upgrade guide (#665).
* Design specs for confining auto-approved `run_shell` under
  `--autonomy full` (#660) and for a rendered fleet config with drift checks
  (#667); neither is implemented in this release.

## v0.26.0 (2026-11-18)

`axis capability` records how often AXIS's own facts prove true; `axis agent`
defers external MCP tool schemas behind `tool_search` and `tool_call` and asks
for a delegation brief before it spawns a child; GPU facts no longer read an
`nvidia-smi` failure message as a GPU.

### Features

* `axis capability` keeps an append-only, hash-chained record of how often
  AXIS's facts prove true. Built-in checkers (`facts.hardware`, `facts.gpu`)
  compare what AXIS reports with an independent probe: the local fact collector
  on this machine, or the published snapshot with `--node` / `--all-nodes`. A
  level rises one step at a time, only on checker
  passes over a minimum span with no open failure on any machine, and any
  counted failure lowers it at once. `record`, `ceiling`, `resolve`, `verify`
  and `export` complete the command. The record is advisory: no AXIS surface
  reads a level to allow or refuse an action (#659).
* `axis agent` defers permitted external MCP tool schemas behind `tool_search`
  and `tool_call` by default. Built-in tools stay eager, and `--eager-tools`
  names the tools to keep eager. The system-prompt catalog is bounded to 2400
  bytes (#649).
* `spawn_subagent` requires a delegation brief (`objective`, `output_format`,
  `sources`, `boundary`) alongside `prompt`, and carries it into the child's
  system prompt (#648).

### Fixes

* GPU facts never read an `nvidia-smi` failure message as a GPU. On a machine
  whose NVIDIA driver was not loaded, the message (which names NVIDIA) became a
  CUDA GPU in the snapshot. Remote collection and the fact bundle now take only
  `nvidia-smi` data rows and fall back to `lspci` only when none were printed
  (#658).
* `axis model start` refuses to launch on a GPU that already holds a resident
  model; a different `--main-gpu` no longer bypasses the check (#656).
* `axis doctor` HTTP MCP probes resolve and validate the exact addresses they
  dial within the endpoint's time budget, race checked addresses across address
  families, and ignore environment proxies, so neither a proxy nor a second DNS
  answer can send a probe somewhere unchecked (#656).
* Cancelling a cloud consult no longer waits on runtime credential resolution
  (#654).

### Documentation

* README, `SECURITY.md` and the release notes name v0.25.0.
  `hack/verify-release-claims.sh`, run by `verify-doc-facts.sh`, fails when
  they pin a release older than the newest tag or the one before it (#657).
* Agent instructions say which persisted stores are quarantined when corrupt,
  and the repository's Claude Code settings deny more commands that discard
  local work (#655).

### Tests

* The router's dead-upstream fixture keeps its port until the test ends, so a
  later test server can no longer take it and answer as healthy (#662).
* Agent, command and API tests pass when run twice in one process and no longer
  fail on a slow race-detector runner; the reservation tests no longer write
  the developer's real `~/.axis/ledger.json` (#663).

## v0.25.0 (2026-11-16)

`axis agent` can consult a second model and cloud streams fail fast when idle;
desk leases fail closed, and A2A refuses synthesized terminal reports.

### Documentation

* Clarify that `axis cortex` / `internal/cortex` is an optional MCP *client*
  only: Axis does not ship or run a Cortex server. Help text and package docs
  no longer describe the service as living on a particular host.
  `hack/verify-public-boundary.sh` fails on phrasing that reclaims a host-bound
  Cortex server in the public tree.

### Fixes

* `axis version` compares the daemon and CLI commits by prefix, so a release
  binary's seven-character short commit and a local build's eight-character one
  no longer produce a false "differs" warning for the same revision (#641).
* `ProbeAllBackendsForNodes` gives each backend its own probe timeout and marks
  backends `Skipped` when the caller's overall budget is already spent, so a
  slow earlier backend cannot cancel later probes or look like an observed
  failure. `axis doctor` AI Config rows for skipped backends warn without a
  repair Fix.
* Tool version parsing no longer keeps a trailing `)` or a distro package
  suffix when a clean version is also on the line. `gcc (Ubuntu 11.4.0-1ubuntu1~22.04) 11.4.0`
  now reports `11.4.0`, not `11.4.0-1ubuntu1~22.04)`.
* Builds use Go 1.26.11, which fixes the `net/http` standard-library
  vulnerability GO-2026-6859 (CVE-2026-97054). Affected: Go 1.26.0-1.26.10
  and 1.27.0-1.27.3, as reported by govulncheck.
* The off-box address refusal now names the token it protects: the local API
  token (`~/.axis/token`, or `AXIS_API_TOKEN` when set), not a "cluster token".
  `axis task delegate --addr` uses the same shared check as the other
  daemon-facing commands, so its refusal now starts with
  `--addr: refusing off-box daemon address`. Behaviour is unchanged. The A2A
  runbook's `axis version` and `axis update` paragraph now matches the current
  commands (daemon line, restart after update).
* `axis update` now writes the new binary durably: it fsyncs the file before
  renaming it over the old one and fsyncs the directory after, so a crash or
  power loss right after an update leaves the old binary or the complete new
  one, never a truncated file. It uses the same atomic write as AXIS state
  files; an interrupted update's temp file is now named `axis.tmp-*` instead
  of `.axis-update-*`.

### Features

* `axis doctor` warns when a running daemon was not started by its own
  service (check "Daemon supervision", Linux). It reads the daemon's systemd
  cgroup: a daemon in a login session, another scope or an unrelated service
  will not restart after a crash or start after a reboot. It passes for a
  daemon in a service whose name contains `axis`, and reports nothing when the
  cgroup is unreadable or hidden by a container. Read-only.
* Cloud agent streams no longer abort at a fixed 120 seconds. `CloudBackend`
  follows the command's `--timeout`/context and uses a 120-second idle guard:
  a healthy slow stream keeps going, and a stalled one fails fast with
  `stream idle timeout`. Separate reasoning deltas from OpenAI-compatible and
  Anthropic endpoints appear as thinking in the console instead of being
  dropped, thinking spans across rounds accumulate their durations, and
  compaction asks for a non-thinking summary where the server supports it
  (#643).
* `axis agent` gains `consult_model`: one call asks another configured model
  from the `/model` list for text and returns it, while the driver model,
  backend, and tool list stay in place. The seat receives one user message and
  no tools; the first call asks the operator in every mode; the tool is hidden
  in cluster scope and in child agents; a remote seat is reached through the
  same address, node-name, and SSH-tunnel fallback as `/model`, and that tunnel
  closes when the call ends (#651).
* `axis agent --desk-lease` fails closed before cluster discovery when the
  caller's lease is missing, unloaded, ended, asleep, busy, or stale, exiting
  non-zero with that refusal name (#640).
* A2A `message:send` refuses a caller-reported terminal state (`completed`,
  `failed`, `rejected`, `approved`) with 400 and stores nothing, and an empty
  sub-agent answer is an error instead of a synthesized success sentence
  (#646).

## v0.24.2 (2026-11-10)

The daemon reloads `~/.axis/token` without a restart, and a broken token file
is now an error instead of a hang.

### Features

* **Behaviour change:** the daemon now reloads `~/.axis/token` without a
  restart. A rewritten token takes effect within 500 ms, or at once when a
  client presents it after an atomic replace, and the old token is rejected
  from then on (no grace window). A missing, empty, invalid, non-regular or
  oversized (over 4 KiB) file keeps the last good token and logs one warning.
* **Behaviour change:** if `~/.axis/token` is not a regular file (after
  following symlinks), is over 4 KiB, or cannot be read, `axis serve` and
  clients now fail with an error instead of hanging (FIFO), exhausting memory
  (`/dev/zero`) or trimming an oversized file. The path is never regenerated
  or replaced in that case.
* The API's empty-token rule is decided once at startup: requests pass
  through without a token only on a Unix socket that was started without one
  (unchanged). Any other empty token, including a token source that turns
  empty after startup, gets 401. `AXIS_API_TOKEN` is still
  read once at startup.

## v0.24.1 (2026-11-09)

`axis doctor` and `axis daemon service install` say whether the AXIS user
service starts at boot or only at login. After `axis update`, the restart check
expects the release that was just installed. A `nodes.yaml` edit that needs a
daemon restart is logged once and shown in `axis daemon status` and
`axis doctor`. Publication and available downloads are tracked on GitHub
Releases.

### Features

* `axis doctor` and `axis daemon service install` report whether the AXIS user
  service starts at boot or only at login: Linux checks lingering for the user
  (and prints `loginctl enable-linger $USER` when it is off), macOS checks that
  automatic login is set for this user. The check only reads state.

### Fixes

* **Behaviour change:** after `axis update`, the restart check now expects the
  daemon to report the release that was just installed. It compared against the
  updating binary's own (old) version, so a supervised update that restarted
  correctly waited 10 s and exited non-zero with "update succeeded but daemon
  restart failed", and an unsupervised update left the old daemon running and
  reported it "already fresh". Scripts that relied on that non-zero exit now
  see 0. When the daemon is not run by a service manager and this binary was
  not among the replaced installs (`--path`, or `--all` skipping it), the
  restart is skipped with a warning instead of respawning the old binary.
  `axis daemon restart` is unchanged.

* A `nodes.yaml` edit that needs a daemon restart (gossip port, secret, mesh
  enablement or local identity) is logged once per version instead of every
  500 ms, and `axis daemon status` and `axis doctor` show it as
  `mesh_restart_required` with the reason. `axis daemon restart` now restarts
  a daemon in that state instead of reporting it "already fresh". A reload
  that applies logs how many configured peers it added, updated and removed.

### Maintenance

* The agent's background tasks (`run_background`, async sub-agents) track one
  explicit state (running, succeeded or failed) instead of two flags, so a task
  can no longer be failed but not finished. What `check_task` and
  `list_background_tasks` print is unchanged.

## v0.24.0 (2026-11-08)

The mouse wheel in `axis tui` scrolls the conversation, `axis agent` fits
each request to the model's context window, and `--autonomy full` asks before
commands a specific safety rule flags. Safety matching is case-insensitive
and splits on tabs. The console shows one live phase. MCP HTTP redirects stay
on the same origin. See the
[upgrade guide](docs/release-notes.md#v0240-upgrade-guide) for behavior that
changes for existing setups. Publication and available downloads are tracked
on GitHub Releases.

### Security

* MCP servers configured over HTTP can no longer redirect `axis` to another
  host or scheme. mcp-go's default HTTP client follows a 3xx redirect anywhere
  and attaches the configured headers and OAuth token to the new request,
  enabling SSRF and credential disclosure (GO-2026-6911; no fixed mcp-go
  release yet). `axis` now gives the streamable HTTP transport its own client
  that follows a redirect only within the server's scheme and host.

### Fixes

* **Behaviour change:** in `axis tui`, the mouse wheel scrolls the conversation
  three lines at a time. The wheel used to arrive as up and down keys and walk
  the input history, and the in-frame transcript had no mouse scroll. `↑` / `↓`
  still recall history. While the dashboard, the command palette, a model
  picker, or a pager is open, the wheel moves that list instead.

* **Behaviour change:** the safety evaluator splits command words on shell
  blanks (space and tab) and matches program names case-insensitively,
  including program-specific handling (git global options, `GIT_DIR` /
  `GIT_WORK_TREE`, service-manager options). A tab between words
  (`rm<TAB>-rf<TAB>dir`) or an uppercase program name (`Rm -rf dir`,
  which a case-insensitive filesystem runs as `rm`) used to miss every
  program and argument rule, deny rules included, and fall to the
  unknown-command rule. They now get the same verdict as the plain spelling.
  Other Unicode spaces stay part of the word, as in a shell.

* **Behaviour change:** `axis agent` fits every request to the model's context
  window. The budget is the smallest of `--max-tokens`, the served window the
  model catalog reports (llama.cpp `n_ctx`) and a window learned from an
  overflow error, minus a reply reserve of up to 4,096 tokens. The estimate
  now counts the tool definitions and per-turn context sent with the
  conversation, which were uncounted and pushed requests up to about 3,000
  tokens over a 32K window. Before sending, compaction runs and old tool
  results are trimmed until the request fits; one that cannot fit is sent with
  a one-time warning. When a server still rejects a request as too long, the
  agent learns the stated window and size, compacts, and retries once, only if
  the rebuilt request is predicted to fit. `/context` and the footer show the
  last request's size against the usable budget, so the limit shown is lower
  than `--max-tokens`. The native Ollama client cannot detect an overflow and
  gets only the proactive budget.
* **Behaviour change:** `--autonomy full` asks before commands a specific
  safety rule flags, instead of approving every "ask" verdict. Such rules
  (git push, curl/wget uploads, service start/stop, `ollama run`/`pull`, and
  two new ones: SSH with host-key checking off, and git or file changes inside
  `node_modules`) now score 75, and full autonomy asks at 75, for `run_shell`,
  `run_on_node`, `fleet_exec`, `run_background` and `axis_run_task`. Commands
  no rule recognizes, and `> /dev/null` redirects, still auto-approve. A
  specific rule now wins over the unknown-command rule across `&&` segments and
  over the null-redirect rule within one, so `git push > /dev/null` asks too.
  Git rules look past git's global options (`git -C <repo> push` asks; `git -C
  <repo> status` is now allowed like `git status` in edit mode), curl and wget
  upload options match anywhere in the command (as separate rules, so a wget
  `-T` timeout is not an upload), service managers match from the verb
  (`systemctl --host h restart x`), and `run_shell`'s `cwd` is checked, so git
  in a `node_modules` working directory asks. Command wrappers (`env`,
  `sh -c`, `xargs`, …), globs and variables are not looked
  through. The two new rules also make those commands ask in default and edit
  modes.
  `dumb_score` in guarded-execution results is 75 for these commands, and a
  `-p` run reports them as needing an interactive approval.

* **Console live turn and ASCII footer.** While a turn runs, the ephemeral
  region shows one phase: the answer as it streams, each in-flight tool (its
  name and arguments, clipped by display column to one short of the terminal
  width), or a single `thinking`, `working`, or `cancelling` line. An open
  overlay keeps the tool rows and does not add a phase word. A finished tool
  prints its duration once, under the title. Terminals where Unicode is off
  (`TERM=linux`, `TERM=dumb`, or an `LC_ALL` / `LC_CTYPE` / `LANG` of `C` or
  `POSIX`) draw the footer rule and context bar in ASCII. A Unicode terminal
  keeps the block bar.

### Maintenance

* `hack/release-preflight.sh` runs the same pinned govulncheck allow-list
  gate as the Release workflow, with Python bytecode writes disabled so
  the check leaves a clean tree. Plain text mode still exits 3 for
  GO-2026-6911; the gate accepts that advisory until 2026-12-07 because
  MCP HTTP redirects stay on the same origin, and it fails on any other
  called advisory.

## v0.23.0 (2026-11-05)

`axis init --generate`, an OpenCode-style `axis tui` workspace, stricter SSH
transport rules, and fixes to reservations, daemon snapshots and mesh reloads,
the agent's session log, safety scoring and tool-result size. See the
[upgrade guide](docs/release-notes.md#v0230-upgrade-guide) for behavior that
changes for existing setups. Publication and available downloads are tracked
on GitHub Releases.

### Features

* `axis init --generate` reports `nodes.yaml` additions from Tailscale without
  writing anything. It proposes tailnet machines that are not configured, each
  with a YAML block to paste under `nodes:`, and lists offline and skipped peers
  and configured nodes this machine does not see. Matching uses the addresses
  AXIS would dial (`ssh -G`, then DNS), never names or LAN endpoints alone; a
  proposed hostname that SSH config would redirect is withheld or flagged
  unsafe; a stopped or disconnected Tailscale exits 1 without calling any node
  missing. `--format json` gives the same report for agents. Design:
  `docs/superpowers/specs/2026-10-31-nodes-yaml-generate-design.md`.
* `axis tui` is now a full-screen workspace in the style of OpenCode: the
  `axis agent` conversation fills the main pane and a sidebar shows cluster
  health, every node's RAM use and the snapshot's alerts. The conversation is
  the same in-process agent and startup path as `axis agent` (streaming, tool
  cards, approvals, `/model`, `/skills`, `/mcp`, `@node` completion), hosted
  by a new embedded console mode that draws the transcript in-frame
  (`pgup`/`pgdown` scroll; colored bars mark operator, tool, reasoning,
  approval and error entries). `ctrl+o` opens a command palette and `ctrl+x`
  is a leader key (`d` dashboard, `p` place, `m` model, `b` sidebar, `q`
  quit). `F2` toggles the dashboard; `a` there returns to the conversation
  with `@node` prefilled. `--model` and `--autonomy` pass through to the
  agent; `axis tui --dashboard` opens only the dashboard.
  User guide: `docs/runbooks/tui.md`; design record:
  `docs/decisions/tui-agent-workspace.md` (supersedes the "`axis tui` stays
  observational" part of `agent-surface-transcript-model.md`).
* `axis tui` dashboard redesign. Every frame fits the terminal exactly at any size: the
  node table drops low-priority columns on narrow terminals and scrolls when
  there are more nodes than rows, and the inspector fills the remaining height.
  The header shows reachable/total nodes, the snapshot's age (colored as it
  goes stale), its source and the version. A summary strip shows cluster
  memory and the warning count. Gauges show percentages. `?` opens a help
  overlay. `g`/`G`, `tab`/`shift+tab` and page keys move faster. The placement
  wizard is centered. Terminals without Unicode (`TERM=linux`, a C locale) get
  a pure-ASCII frame.

### Fixes

* **Behaviour change:** SSH transport refuses a host whose SSH config sets
  `ProxyJump` or `ProxyCommand`, instead of silently dialing its `HostName`
  directly. `Connect` returns `transport.UnsupportedSSHDirectiveError`, naming
  the directive and the host, before any TCP dial, and moves on to the next
  dial fallback; a fallback with no directive still connects. A setup that
  applies a proxy directive to hosts AXIS could reach directly (for example
  `Host *` with `ProxyJump`) worked by accident and now fails until those
  hosts get `ProxyJump none` or `ProxyCommand none` in a more specific `Host`
  block placed before the wildcard one (OpenSSH uses the first value it finds).
  `axis doctor` gives that remediation, and `axis init --generate` flags
  such proposals `...; Axis transport refuses it`. A directive set only in the
  system-wide `ssh_config` is not seen when `$HOME` differs from the
  `/etc/passwd` home, when there is no `/etc/passwd` entry, or when OpenSSH
  rejects a config file's permissions. Design:
  `docs/superpowers/specs/2026-11-01-ssh-proxy-directives-design.md`.

* **Behaviour change:** `ssh -G` now reads the system-wide `ssh_config` when
  `$HOME` is this user's `/etc/passwd` home, as the operator's own `ssh`
  does. Before, AXIS passed `-F ~/.ssh/config` whenever that file existed,
  which hid the system file. So hosts matched by a `ProxyJump` or
  `ProxyCommand` in the system-wide `ssh_config` are now refused; they worked
  by accident and now fail until a more specific `Host` block in
  `~/.ssh/config` sets `ProxyJump none` or `ProxyCommand none`. With `$HOME`
  overridden, or when OpenSSH rejects a config file's permissions (a run
  without `-F` checks them), AXIS uses `-F ~/.ssh/config` as before and logs a
  warning for the second case. Design:
  `docs/superpowers/specs/2026-11-01-ssh-config-system-file-design.md`.

* `axis init`'s "Scan AXIS beacons" now listens with the discovery secret and
  UDP port of the configuration being edited. It used no secret and port 42424,
  so in a cluster where discovery is secured (the wizard always generates a
  secret) every signed beacon was rejected and the scan found nothing. A
  listener that cannot bind is now reported as "Beacon scan unavailable"
  instead of an empty result.
* Two AXIS processes granting or releasing leases at the same time no longer
  lose or overcount each other's reservations. Each ledger admitted against
  the entries it had loaded earlier (`axis task run` at start, the daemon at
  its last refresh) and then wrote its whole copy back, so a concurrent lease
  could be admitted over the node's ceiling, and a write could erase another
  process's lease or bring back one it had released. `Reserve`, `Release`,
  `Heartbeat` and `Reclaim` now re-read the ledger file under the file lock
  before changing it. Releasing a lease that another process already removed
  is no longer an error, even after a heartbeat in between. A lease whose
  write to disk fails is now refused and rolled back instead of being
  reported as granted. A ledger file with a null entry is rejected by every
  reader instead of panicking with the ledger locked.
* Leases granted outside the daemon now respect each node's
  `system_reserve_mb`. `axis task run`, the agent's execution path and the MCP
  lease tool built their reservation ledgers with node capacities only, so they
  held back the default 1024 MB instead of the configured reserve and could
  grant leases over the node's ceiling; only the daemon's ledger applied it.
  All four now share `Ledger.SetNodeLimits`. Found by Copilot's review of the
  resident memory services runbook.
* The dead-upstream check behind a LiteLLM hub (`axis ai route`, MCP
  `inference_route_explain`) no longer misjudges four shapes:
  * MCP now resolves a backend's `node:` through `nodes.yaml` as the CLI does,
    so a hub bound by its logical name is checked instead of reported healthy.
  * A hub without `node:` at a private address is no longer assumed to be on
    this machine; its upstreams are left unchecked unless the URL names this
    machine (loopback, a local address, or the exact hostname: a qualified
    name sharing only a first label does not count).
  * An `api_base` with an API prefix other than `/v1` (such as `/api`) is
    listed at `<api_base>/models` after a 404 at `/v1/models`.
  * A model with a deployment that has no `api_base` (a provider default) is
    no longer rejected because its custom deployment is down; the check
    reports "not checked" instead.
* `axis tui` no longer shows cluster state the snapshot does not contain. The
  link column names the observed network class (`relayed`, `vpn`, `unknown`,
  `not observed`) instead of calling every non-Tailscale path `LAN`. The
  Reservations tab shows the snapshot's reserved RAM instead of a hard-coded
  "No active reservations". Unreachable nodes show their error instead of
  empty gauges, and snapshot warnings and partial-probe reasons appear on the
  node they concern.
* `axis tui` no longer starts an extra 30 s refresh timer each time `r` is
  pressed. Refresh ticks from a superseded cycle are dropped.
* `axis tui` keys typed quickly (delivered as one multi-rune message, such as
  `jjG`) now each act as their own key instead of being ignored.
* `hack/verify-public-boundary.sh` no longer passes when it cannot list
  tracked files. Run outside a git work tree (for example in a `git archive`
  extract) it scanned nothing and printed "passed"; it now fails, as it does
  when git tracks no files. Regression tests cover both.
* Model matching in routing no longer treats two different tags of one model
  as the same model: a role asking for `coder:small` is no longer satisfied
  by a hub that lists only `coder:large`. A name without a tag still matches
  any tag of that name, and a registry port is not a tag. Found by the Copilot
  review of #577 after it merged (#590).
* A RAM reservation large enough to wrap the ledger's total is rejected before
  any entry changes, so it can no longer slip past the per-node capacity check.
  A failed ledger write rolls the lease back and the shell does not start
  (#607).
* `nodes.yaml` edits now reach the running mesh: configured peers are added,
  updated and removed atomically while learned peers stay. An invalid or
  unreadable version keeps the last valid membership and invalidates the
  snapshot. A collection that started before an invalidation can no longer
  publish a stale snapshot or recreate the cache file (#608).
* A published snapshot is never changed afterwards: discovery warning updates
  no longer race a reader holding an older snapshot (#609).
* Agent session log: each tool event is written once, a `shell` start record no
  longer claims success before the command runs, and a failed first model call
  after compaction drops the right prompt (#611, #610).
* **Behaviour change:** one-shot agent runs (a positional prompt or `-p`) no
  longer overwrite `agent-history.json`; they go to the daily session log. Only
  the interactive REPL and console save the resume file (#611).
* Agent tool latency in the session log no longer includes time spent waiting
  for an approval prompt, including nested subagent calls; the 600 s waits in
  the log were unanswered approval prompts, not hung MCP calls. No change to
  approval behaviour, the 600 s fail-closed deadline, or the log schema (#612).
* **Behaviour change:** a denied command stays denied when `> /dev/null` is
  appended. The null-redirect prompt rule outranked every deny rule, so under
  `--autonomy full` commands such as a recursive `rm` or a `sudo` command
  followed by `> /dev/null` ran without asking. A later deny rule that matches
  now wins; a plain null redirect still prompts. Known gap: no-space device
  redirects (`>/dev/<device>`) never matched the device rules and are unchanged
  (#613).
* **Behaviour change:** every tool result is capped when it enters the agent
  conversation, on resume (`--resume`) and on rollback, at `--max-tokens` bytes
  (about a quarter of the budget; floor 2,048; 32 KiB with no budget). One
  oversized result (e.g. `grep_search`, `git_log`, MCP, or `web_fetch` with a
  large `max_chars`) could sit in the protected recent messages and fill every
  later request. The cut keeps a UTF-8-safe prefix and ends with
  `… [truncated: tool output was N bytes; the first M are kept]`. Results that
  fit today can now be cut: below the default budget (`read_file` output over
  16,384 bytes at `--max-tokens 16384`) and, at the default, multi-byte output
  over 32,768 bytes (16,000 CJK runes of shell output). This does not address
  the logged "request exceeds the available context size" failures; that is
  later work (#614).

### Documentation

* `docs/runbooks/node-addresses-and-ssh.md`: how AXIS picks a node's dial
  address (endpoints in order, then `hostname`), what it reads from and
  refuses in SSH config, how `axis doctor` and `axis init --generate` show
  address drift, and how to repair a node (LAN endpoint first, then
  Tailscale). Linked from the operator quickstart.

* `docs/runbooks/resident-memory-services.md` explains how to keep a resident
  cache or scratch store's RAM cap out of placement with a node's
  `system_reserve_mb`, which was undocumented. The reserve is a ceiling on
  AXIS's reservations, so it must cover all non-AXIS use at its peak (other use
  plus the service's cap plus a margin), not only OS headroom. New tests pin
  that the largest accepted task leaves room for the cap, that the reserve is
  not subtracted from free RAM, that ranking ignores the reported eviction
  floor, and that `nodes.yaml`'s value reaches the facts.

### Dependencies and CI

* `go run hack/verify-import-tiers.go` fails CI when an `internal/` package
  imports a package in a higher tier of the `AGENTS.md` §4 layout. The layout
  is read from `AGENTS.md` itself, so it has one home; exceptions need a
  rationale in `hack/import-tiers-allowlist.txt`, and stale ones fail. The
  layout now matches the code: `knowledge` is Layer 5, `reservation` and
  `skills` are Layer 2, leaving three allowlisted exceptions. It replaces the
  package-inventory check in `verify-doc-facts.sh` (#585).
* `go run hack/verify-specs.go` fails CI when a feature spec in
  `docs/superpowers/specs/` does not record its reviews as `AGENTS.md` §8
  requires: required sections, one `Kind:` block per review with every field,
  findings numbered without a restart, a status on every finding and question,
  and no `revise` as the last spec or diff review. Prose reviews outside a block
  fail. Three specs written before the format are named exceptions.
  `verified: <how>` is now a question status in §8, the review prompt and the
  PR template.
* `hack/pr-review-cycle.sh` waits for requested reviews instead of only
  sleeping a fixed 2 minutes: after the 120 s floor it polls until no requested
  reviewer is pending, up to `--wait-reviews` (default 20 minutes), and exits 3
  with the pending list if one still is. A reviewer counts as pending while it
  is requested or its latest request has no later review. A failed or
  malformed read fails closed. `--allow-pending LOGIN` waives a reviewer that
  will not answer (#588). On #577 Copilot's review arrived 6.7 minutes after CI and 9
  seconds after the merge.
* `github.com/mark3labs/mcp-go` 1.4.0 → 1.5.0 (#604). CI action pins updated
  (#605, #606), and the `ssh -G` sandbox test runs under bubblewrap and fails if
  it skips (#602).

## v0.22.0 (2026-10-28)

A cluster-only agent mode, an explicit spread placement objective, model
routing that checks the server behind a listed model, restart-loop reporting in
`axis doctor`, and approval fixes for external MCP tools. See the
[upgrade guide](docs/release-notes.md#v0220-upgrade-guide) for behavior that
changes for existing setups. Publication and available downloads are tracked
on GitHub Releases.

### Features

* `axis agent --autonomy cluster` (and `/autonomy cluster`) limits the agent to
  the AXIS cluster tools: `axis_status`, `axis_facts`, `axis_models`,
  `axis_place` and `axis_reservations`. Workspace, git, MCP and `todo` tools,
  and dynamically granted extras, are hidden and refused if called. It uses the
  existing scope path; there is no new flag or second gate (#566). The session
  banner names the mode (#570).
* Placement accepts an explicit `spread` objective: `axis task place` and
  `axis placement explain` take `--objective capacity|spread`, HTTP
  `/v2/placement/dry-run` and `/v2/batch/place` take an `objective` field, and
  the MCP `placement_decision` / `simulate_workload_plan` tools and agent
  `axis_place` take an optional `objective`. Spread ranks feasible nodes by the
  resulting cluster reservation-share spread (`reservation_skew`, lower wins).
  The default `capacity` objective is unchanged (#567).
* `axis doctor` adds a Linux **Service restart loops** check. It reads restart
  counters for every loaded system and user service (read-only, 5 s per scope)
  and warns about units with more than 20 restarts that are looping now:
  restarting, failed, or active for less than five minutes. Such units are never
  `failed`, so other checks miss them. A unit that looped once and has run
  cleanly since is not flagged (#573, #575).

### Fixes

* `axis ai route` (and the MCP `inference_route_explain` tool) no longer calls a
  model healthy only because the hub lists it. For a LiteLLM-style hub on the
  same machine, it reads the model's upstream servers from the hub's
  `/model/info` and asks each for its model list (2 s, no prompt). When none
  answers, the hub is skipped like an unhealthy backend, the reasoning names the
  upstream and its error, and strict mode fails with
  "(listed, but no upstream answers)". Checks appear in the new `upstreams`
  field. Hubs on another node, or without `/model/info`, are not checked and
  say so (#577).
* External MCP tools that are not on `mcp_servers.<server>.auto_approve_tools`
  ask the operator in every autonomy mode. AXIS cannot rate them, and a score of
  zero let them run without a prompt under `edit`, `full` and `--auto-approve`
  (#560).
* `--auto-approve` stays in effect after the console installs its approval
  prompt. It was dropped at startup, so default mode asked about every tool
  (#574).
* The `run_shell` tool description no longer tells the model that destructive
  commands are blocked; it states what the safety gate does and names its known
  gaps. Wording only; the gate is unchanged (#565).
* The HTTP API refuses to start on a TCP address without an API token. A Unix
  socket is unchanged, and `axis serve` always has a token (#576).
* Task history and execution observations record task-attributed VRAM: only GPU
  memory used by processes in the task's process tree, from
  `nvidia-smi --query-compute-apps`. VRAM was stored as 0 because of an ordering
  bug, and device-wide memory would have charged resident models to every task.
  With no per-process accounting the value stays 0, meaning not observed (#561).
* `axis agent` startup keeps a probed hub role instead of taking another node's
  Ollama model when the startup model name is not a usable catalog choice; a
  notice names any remaining borrow (#558). Unnamed local startup takes the
  first usable local catalog row, in catalog order (#559).
* `sudo axis update` restarts the invoking user's AXIS-managed service (systemd
  user unit or launchd agent) instead of spawning `axis serve` as root on
  root's socket. That root daemon was unsupervised, outlived the update and
  contended with the user's daemon for the mesh gossip port. With no active
  service for the invoking user, the update now prints how to restart as that
  user and never starts a root daemon. Readiness is read from `/health`, since
  root does not hold the owner's API token (#571).
* `axis doctor` counts every axis daemon on the host for the mesh UDP port
  check, not only those on the configured socket, and lists each daemon's pid
  and address when more than one is running (#571).
* `axis doctor` and `axis daemon service install` warn about system units that
  start an axis daemon outside the AXIS-managed user service. At boot such a
  unit races the user service for the socket and mesh port, and the loser
  restarts forever (#571).

### Observability

* The daemon logs a warning with the trigger, duration and error when a
  snapshot refresh fails; success is logged at debug level (#562).
* The HTTP API accepts or generates an `X-Request-ID`, echoes it on every
  response and logs one line per request (method, path without query, status,
  duration); 5xx responses log at warning level (#563).
* Fact collection logs a warning when `ssh -G` fails and built-in SSH defaults
  are used (#564).

### Dependencies and CI

* `github.com/mark3labs/mcp-go` 1.4.0 (#568); GitHub Actions minor updates
  (#569). Restart-path tests no longer reach the real service manager (#572).
* `make lint` pins staticcheck 2026.2.2, the first release that reads the
  export data Go 1.27.2 writes. With 2025.1.1, lint failed on any machine with
  Go 1.27.2 while CI, on go.mod's Go 1.26.10, passed (#578).
* `TestA2ASlice2E2E` writes its artifact to a temporary directory; the tracked
  `artifacts/` copies are written only with `AXIS_A2A_E2E_ARTIFACTS=1`, which
  `hack/a2a-slice2-e2e.sh` sets. Running the tests no longer dirties the tree
  (#579).
* govulncheck is pinned at v1.9.0 in CI, the release workflow and
  `hack/release-preflight.sh`. v1.1.4 crashed parsing Go 1.27 source on any
  machine whose local Go is newer than go.mod's (#580).

## v0.21.0 (2026-10-23)

Explicit Cortex service addressing, tighter agent approvals, more complete
streaming usage reports and cache-friendly request context. See the
[upgrade guide](docs/release-notes.md#v0210-upgrade-guide) for configuration
and log-reader compatibility. Publication and available downloads are tracked
on GitHub Releases.

### Features

* `axis cortex` accepts `AXIS_CORTEX_URL` to address an HTTP(S) MCP service
  independently of the node's SSH identity. A URL with no path gets `/mcp`;
  invalid nonempty overrides fail instead of falling back. Embedded credentials,
  query strings and fragments are rejected. Existing authentication, TLS trust,
  timeouts and cancellation still apply (#554).
* Optional `AXIS_CORTEX_QDRANT_URL` provides a REST base URL for memory counts
  with an explicit MCP endpoint. Status prints the probed endpoint and reports
  `memories_unknown: true` when a count cannot be observed, including failure
  on the legacy node-derived path. A missing or null count is no longer
  presented as a measured zero (#554).
* Private `turn.finished` session-log records explicitly include
  `usage_reported`. False means no nonzero usage reached the agent; absent
  counters are unknown cost. An explicit zero/zero report also maps to false
  through the current count-based interface; older records omit the field
  (#555).

### Fixes

* `axis agent` asks OpenAI-style servers for token usage in streamed replies
  (`stream_options.include_usage`). Without it, OpenAI and LiteLLM send no
  usage, so session stats and the private session log had no token counts. A
  server that rejects the option is retried once without it, and the backend
  stops sending it.
* `axis agent` also reads token usage sent on a stream chunk that still
  carries a choice (`choices: [{"delta": {}}]`), as some OpenAI-compatible
  servers do, instead of only on a chunk with an empty `choices` list. That
  usage was dropped, so the session log still had no token counts and the
  session summary showed an estimate. Usage is now counted once per reply,
  from the last report.
* `axis agent` "always" approval now covers only the tool it was given for.
  It used to approve every tool for the rest of the session, so approving one
  read-only MCP query also let later MCP writes and shell, node, fleet and
  background commands run without asking (safety-blocked commands still asked).
  Sub-agents inherit the same per-tool approvals. "Never" still blocks every
  tool, including ones approved "always" earlier.
* The console approval prompt marks external MCP tools `[NOT RATED]` and says
  AXIS cannot rate them, instead of a green `[LOW RISK]` badge with
  "no gate finding" for a tool that may change shared state.
* Approval decisions are written to the private session log (`approval`
  events with the tool-call ID), so a review can tell what was approved.
* `axis agent` no longer gets stuck after a tool returns no output. An empty
  tool result was sent as an empty message; servers that reject those (LiteLLM:
  "All non-assistant messages must contain 'content'") failed the request, the
  empty message stayed in history, and every later prompt failed. Empty tool
  results are now stored as `(tool returned no output)`, and empty tool or user
  messages already in history (including resumed sessions) are filled when a
  request is built.
* `axis agent` sends today's local date with each prompt, so the model does not
  guess dates for date arguments. It goes with the user message, not the system
  prompt, so prompt-cache reuse is unchanged.

### Performance

* `axis agent` sends the session-start cluster summary (node count, free RAM)
  with the newest user message instead of in the system prompt. Free RAM differs
  every session, so the stable prefix from #539 still missed the cache between
  separate runs. Measured with a 27B local model: a short run after the first
  took 3.6 s instead of 20 s (about 1.1k prompt tokens re-read instead of 12.4k).
* `axis agent` also sends the session-start git context (branch, HEAD commit,
  clean or dirty file count) with the user message instead of in the system
  prompt. Editing one file or committing between runs changed it, so the
  system prompt still missed the cache while working in a repository.
  These measurements describe a particular backend and workload; this release
  does not guarantee cache reuse or a fixed speedup. The cluster and Git fields
  are captured at session startup, rather than refreshed by these changes.

### Maintenance

* The model-eviction freeze regression asserts the exact `800 MiB` rendering,
  preventing an unrelated `800` in the output from hiding a failure (#556).
* Installation and support documentation were aligned with the published
  v0.20.0 baseline; a source version bump does not make new downloads available
  before publication (#548).

## v0.20.0 (2026-10-22)

Twenty-one feature, fix, documentation and dependency PRs merged since v0.19.6,
plus release preparation. See [upgrade notes](docs/release-notes.md#v0200-upgrade-guide)
for the changed terminal entry point, private session logging and JSON contracts.

### Features

* **Agent front door and responsive start screen:** bare `axis` on an interactive
  terminal opens the agent console with a responsive logo, tips and startup
  status. With default flags, model probes and MCP connections run after first
  paint; the console can open with no model available. `axis tui` explicitly
  opens the dashboard; non-TTY bare invocations still print help (#537).
* **Private bounded session trajectories:** `axis agent` records prompts,
  assistant answers, tool calls/results, outcomes, reported usage and build/model
  attribution locally. Owner-only files, credential masking, bounded records,
  8 MiB rotation, 30-day/1 GiB retention and explicit omission warnings protect
  the corpus. No transcript is published to Cortex or lifecycle events. See
  [logging policy and limits](docs/runbooks/agent-session-logs.md) (#544).
* **Organized hardware facts:** `axis facts --hardware` / `-hw` and
  `axis node facts --hardware` report Linux/macOS component specifications and
  sampled load with source, time, units and explicit unavailable reasons.
  Text, JSON and YAML output and `--watch --interval` are supported; `-h` and
  `--help` remain help. The collector is read-only, never invokes sudo and
  excludes unique device identifiers (#541).

### Fixes

* **Console exit:** `/exit` and `/quit` close the session both before startup
  finishes and after readiness, rather than leaving the console open (#545).
* **Backend switching:** a model round snapshots the backend and its security
  class together, keeping evidence selection, compaction and streaming consistent
  during concurrent model changes (#540).
* **External MCP approval:** external tools require confirmation unless explicitly
  allowlisted by exact name; provider read-only annotations do not grant approval
  (#527).
* **Owner-only persistence:** AXIS-created runtime directories use `0700` and
  files use `0600`; reused legacy append/lock files and replaced atomic stores
  have permissions tightened (#526).
* **Guarded execution:** an unavailable, unconfigured or no-longer-live placed
  node fails closed instead of silently dispatching elsewhere. Local Ollama and
  llama.cpp inference endpoints receive a bounded pre-dispatch liveness check
  (#523).
* **Reservable placement:** nodes unable to cover the guarded reservation request
  are excluded before ranking; placement/explanation share reasons and execution
  retains its live checks and ledger authority (#532).
* **Bounded discovery:** per-node collection has a default 12-second budget and
  SSH dialing a default 5-second budget, with explicit configured overrides;
  canceled work stops queued and follow-up probes and cannot claim completeness
  (#524).
* **Endpoint sweep safety and cost:** reserved non-HTTP ports are skipped;
  default discovery is scoped to model-related listeners/configured ports, with
  whole-sweep caching and explicit broad/disabled modes. Candidate and cached
  evidence stay distinct from a confirmed loaded model (#528, #529).
* **Resident model truth:** Ollama residents come from `/api/ps`, including
  runtime-reported processor/memory/context fields, rather than parsing the
  human-oriented CLI table (#530).
* **Keyed llama.cpp probes:** an explicit API-key argument or `/props` 401/403
  suppresses keyed metadata requests; public health and auth provenance remain,
  without inventing a served name or context window (#535).
* **Hardware truth and robustness:** SMART permission/device-open stub JSON cannot
  become observed failing health; AMD-only sysfs probes run only for AMD GPUs;
  empty macOS BSD/interface names retain distinct IDs. Malformed/non-finite
  telemetry is rejected, counter precision and sampling windows retained,
  live links refreshed, missing devices/permission failures surfaced, and
  subprocess output/inherited-pipe waits bounded. Logical CPU labeling and
  duplicate Ollama tool output are corrected (#541).
* **macOS storage relationships:** captured provider descriptions retain selected
  metadata and meaningful names. `profiler parent` describes JSON containment;
  a volume's `parent` is unavailable unless an explicit backing identity supports
  it. Profiler nesting alone cannot establish a physical drive relationship;
  non-storage parent behavior is unchanged (#541).
* **Empty JSON collections:** list-valued CLI results serialize as `[]` instead
  of `null` (#525).

### Performance

* **Prompt-cache reuse:** per-turn evidence and snapshot context are injected
  into the newest outgoing user message rather than changing the system prompt.
  The unchanged system/tool prefix is eligible for backend cache reuse while
  request context refreshes. This does not force a live discovery sweep, guarantee
  cache residency or promise a fixed speedup (#539).

### Documentation, dependencies and release tooling

* README onboarding and theme-aware banners refreshed (#531); `AGENTS.md` is the
  canonical repository instruction file with a thin Copilot entry point (#536).
* AXIS builds use Go **1.26.10**, fixing `crypto/x509` GO-2026-6809 (#538).
  Local release preflight runs only the pinned GoReleaser validator with its
  separate Go 1.27.0 toolchain; application gates and vulnerability analysis keep
  the caller's AXIS compiler. Regression tests cover isolation and failure stops.
* `mcp-go` updated from 1.2.1 to 1.3.0 (#533); pinned GitHub Actions updated for
  Claude Code, agent-workflow setup and GoReleaser (#534).
* Hardware regressions include the fuller sanitized macOS storage capture,
  empty/colliding device IDs, partial SMART output and native-parser fuzz seeds.
  Session-log tests cover concurrency, retention, masking, permissions and
  failure recovery; console tests cover startup, switching, cancellation and exit.

## v0.19.6 (2026-10-15)

Fifteen pull requests merged on `main` since `v0.19.5`. This patch release mainly retracts the versions whose tags moved during the 2026-10-12 history rewrite, and ships the model-discovery, reservation-cleanup and agent-ergonomics work.

### Module retraction

* **`retract [v0.9.0, v0.19.5]` in `go.mod`:** the 2026-10-12 history rewrite moved every tag from v0.9.0 through v0.19.5. Those versions now fail `go install` with `GOPROXY=direct` because their checksums no longer match sum.golang.org. `go list -m -u` and `go get` now steer users to v0.19.6. Tags v0.2.0 through v0.8.0 are unaffected and are not retracted.

### Features

* **Model catalog as a fact:** consistent, honest model lists in `axis agent` (#507).
* **Probe-backed model load state** for llama.cpp, MLX and Apple Foundation Models (#509).
* **Agent autonomy and tool ergonomics:** `axis agent` prompts are aware of the active autonomy tier, and the search/listing tools gain a tree cap, grep include handling and symlink confinement (#508).
* **Model discovery:** a loopback endpoint sweep for servers the probes miss (#514); Core AI and Core ML bundles listed as unknown-kind disk weights (#516); Private Cloud Compute facts from the read-only Apple probe (#515).

### Fixed

* **Reservations:** the dead `HoldDevice` API and the `device_holds` ledger field are removed; peak observations are renamed `ObservedRSSMB`/`ObservedVRAMMB` (legacy `peak_*` state keys still load); `axis model plan` warns and skips observation-based exclusions when state fails to load instead of aborting (#506).
* **Disk-weight scan** skips iCloud placeholders and always finishes (#513).
* **Agent:** finds keys for this machine's model servers and never swaps a pinned `--model` (#517).
* **PR review gate:** rendering repaired, and the gate fails closed unless CLEAN (#510, #511); private hostnames blocked by shape, not by name (#519).

### Tests & housekeeping

* Operator-specific names and addresses replaced in fixtures and comments (#518).
* Go module minor/patch bumps (#520); GitHub Actions minor/patch bumps (#521).

## v0.19.5 (2026-10-05)

Twenty-four pull requests (#476–#493, #495, #497, #498, #500, #501, #504; #496 and #499 shipped inside #495) merged on `main` since `v0.19.4`, plus this release-prep PR (#494). This patch release ships placement hardening (required operator labels on `axis task place`, off-box bearer-token refusal across daemon endpoints), a hardened self-updater (host allowlist on every redirect, fail-closed digest verification, daemon restart after update), supervisor-aware emergency model eviction/resume, daily model-start profiling, Apple Foundation Model discovery/placement groundwork, and honest release/version plumbing.

### Features

* **Cache-first status reads:** `axis status` and the agent role read the snapshot inside the bounded 5-minute publication window without re-probing nodes (#480).
* **Agent reachability upgrades:** path resolution, multi-candidate placement, and startup auth for agent sessions (#481).
* **Supervisor-aware emergency model eviction:** stopped-model fallback can freeze or terminate supervised llama/MLX residents with identity guards on pid + start time, plus a rotating JSONL eviction telemetry lane and an RFC proposal for durable emergency placement (#487).
* **Model run profiling:** `axis model run-profile` records a daily model-start profile per backend so placement sees runtime history, with new resident-model GPU bundles (every nvidia-smi row preserved) (#489).
* **Apple Foundation Model discovery:** remote AFM probe plus inventory/placement support on Apple nodes (#484), with a planning-only roadmap (#485).
* **`axis update` restarts the daemon after a successful update:** a systemd/launchd-supervised daemon is restarted through its service manager and polled on the service's own `--addr`; `--no-restart` skips the restart. `axis version` reports the running daemon's version and commit (`--local` skips the query, `--cache-addr` targets another daemon) and warns when the daemon runs a different commit at the same version. Public `/health` adds `commit` and `started_at`; PID and executable path stay on the authenticated `/snapshot/meta` (#497).

### Fixes

* **Placement plan helpers back on the cache-first path** (#483).
* **AFM probe no longer emits helper self-test stdout in remote discovery** (#486).
* **`axis version` prints the toolchain VCS commit when ldflags are empty**, so manually-built binaries still report a revision (#488).
* **Off-box bearer-token refusal widened:** the daemon refuses to attach the cluster bearer token to out-of-band addresses on every leaked surface (snapshot/meta/refresh, guarded-exec streams, mesh/meta/refresh/restart, reservations), extending the #468 A2A-only gate cluster-wide; Gate requires `AXIS_ALLOW_OFFBOX_BEARER=1` to opt back in (#491).
* **Required node labels:** `axis task place --require-label k=v` is repeatable and must all match; labels ride discovery into the published snapshot and exclude nodes without changing rank (#491).
* **Agent endpoint health probes attach the resolved `ai.yaml` bearer** (#478).
* **Hardware-validation fixture shells keep stub binaries ahead of the inherited host `PATH`**, with `/usr/bin:/bin` appended as a fallback, so Nix-profile runners still find `awk`/`base64` (#493).
* **Self-update download hardening:** every request and redirect hop must be HTTPS to an allowlisted GitHub host (`api.github.com`, `github.com`, `objects`/`releases`/`release-assets.githubusercontent.com`), capped at 5 redirects. The archive is verified against the GitHub API sha256 digest and `checksums.txt` (both must match when both exist), and the update fails closed before anything is replaced when neither is available. Download errors redact signed query strings and name the responding host (#495, including #496 and #499).
* **`axis model stop --live`** is now a defined flag, honored on `--ollama-model` and `--node/--port` stops and refused with a clear error on generation-ID stops. A failed Ollama unload still writes a `failed` receipt with `started_at` captured before the unload attempt. MLX placement honors profile refusals (#500).
* **nvidia-smi rows with `[N/A]` memory cells are kept** when the GPU index parses, so placement no longer under-counts devices. An unparseable `memory.total` leaves `VRAMMB=0`, and `VRAMFreeMeasured` is true only when `memory.free` parses (#501).
* **Stub-first fixture `PATH` helper:** hardware-validation fixtures resolve `sh`/`sleep` from the same stub-first `PATH` list they hand the child, so the `/usr/bin:/bin` fallback works even with an empty inherited `PATH`; covered by `hack/e2e-fixture-empty-path.sh` (#498).
* **MLX lifecycle:** MLX discovery publishes each resident's `pid`, `executable`, and `process_start_token`, so MLX residents get generation IDs and generation-bound stops like llama.cpp; a server without `--port` is still discovered on 8080. The stop/probe ownership guard also accepts the macOS entry-point form (`Python …/bin/mlx_lm.server`) and only that position, so an unrelated listener whose arguments merely end in `mlx_lm.server` is refused. `axis model start` help now states that MLX "started" means the server process answers `/v1/models`, not that weights are loaded (#504).

### Docs & CI

* **PR review gate:** repair review/comment rendering, regression-test the jq filters, and fail closed unless GitHub reports a `CLEAN` merge state.
* Merge-readiness: judge a PR before declaring it review-clean (#490).
* Unicode ANSI shadow wordmark in the CLI branding (#482).
* Dependabot action-bump group for workflow dependencies (#492).
* README branding, cropped banner, and pasteable quick start (#476, #479).
* Runbook for the A2A off-box bearer gate (#477).

## v0.19.4 (2026-09-28)

Ten pull requests merged on `main` since `v0.19.3`. This patch release ships the A2A agent-card and task plane (cards, authenticated observe send/get, approval queue for exec-shaped work, delegate CLI), honest placement ranking, and related docs/deps housekeeping.

### Features

* **A2A agent cards:** each node serves `/.well-known/agent-card.json` with capability metadata (name, description, version, url, capabilities, skills). Skills derive from the schema-mask scope tier — observe / edit / exec — so a node advertises only the tier it actually serves. Wired through `api.ServeWithContext` with a nil-safe `cardFn` hook; `cmd/axis serve` builds the card from the local snapshot identity at the default observe tier (#464).
* **A2A slice 2 — authenticated task send+get (observe-only):** `POST /a2a/v1/message:send` and `GET /a2a/v1/tasks/{id}` behind the same bearer `withAuth` as `/run`. Observe skills (`axis-status`, `axis-facts`, `axis-place`, `axis-reservations`, `workspace-read`) map to read helpers only; exec-shaped / unknown / over-tier skills reject fail-closed on send. Public agent card remains outside auth with `Streaming=false`. Owner surface `a2a-task` (#465).
* **A2A slice 3 — approval queue for exec-shaped tasks:** `guarded-exec` and `workspace-write` park as `pending` on send (no timer, no batch, no auto-approve). The only promotion path is `POST /a2a/v1/tasks/{id}/approve` with `confirm=YES` and `mode` of `script` or `exec`, which runs `runLiveGuarded` once and stores `completed` or `failed`. `POST .../reject` requires a non-empty reason. Unknown skills still reject at send (#466).
* **A2A slice 4 — task delegate CLI and lifecycle client:** native Go `internal/a2a` client (Unix socket + TCP, bearer attach) with `FetchCard` / `Send` / `Get` / `Approve` / `Reject`, plus `axis task delegate|status|approve|reject` mounted under `axis task` for cross-node delegation against the slice 2/3 HTTP surface (#468).
* **Honest placement ranking metric:** surfaces the real ranking objective (`allocatable_ram`) as the placement headline across CLI, HTTP, MCP, and agent surfaces; FitScore remains diagnostic suitability only. Adds structured `PlacementRanking` (objective, source, metric, decisive criterion, tie-break) and unifies the ranker comparator + decisive-criterion walk into a single `[]comparisonStep` pipeline so explanation cannot drift from sort order (#474).

### Fixed

* **Repo-instructions walk stops at repository sentinels:** `loadRepoInstructions` no longer ascends past `.git` / `go.mod` (or above `$HOME`) looking for `AGENTS.md`, so a parent-tree or home-directory `AGENTS.md` cannot leak into the agent system prompt (#463).

### Documentation

* **Authority secrets:** documents that API token rotation requires a daemon restart (token is captured by value at route registration — deleting the file alone yields 401), and documents `AXIS_ALLOW_OFFBOX_BEARER` next to the API Tokens section (#471).

### Tests & housekeeping

* **A2A slice-2 E2E artifact** restamped against the post-slice-3 deployment tip (#467).
* Bump `github.com/mark3labs/mcp-go` 1.1.0 → 1.1.1 (#472).
* Bump GitHub Actions minor/patch group (`anthropics/claude-code-action`, `github/gh-aw-actions/setup`) (#473).

## v0.19.3 (2026-09-25)

### Fixed

* **Consolidated leading system messages for Jinja templates:** collapses contiguous leading system messages into a single system message on OpenAI-compatible, Anthropic, and Ollama streaming backends. Many model templates (notably Qwen, Mistral, and Llama standard Jinja templates) strictly reject multiple system messages with `System message must be at the beginning.`, which previously failed turns on resident models like Qwen 3.8. Anthropic backend now joins all system message segments rather than dropping preceding ones. On turn 0 failure, unresponded user turns are pruned from history.
* **Stale free-VRAM stays free in plan text:** `axis model plan` treats a positive `VRAMFreeMB` as measured even when a snapshot omits `VRAMFreeMeasured`. Fit math and the printed label both say `N MiB free`. A measured 0 stays `0 MiB free`. An unknown 0, and a negative free figure, fall back to total capacity and print `N MiB total, unmeasured`. Plan JSON gains `vram_free_measured` on each candidate; no external parser of that object is known.

## v0.19.2 (2026-09-21)

Two pull requests merged on `main` since `v0.19.1`. This patch release closes the
installer deletion defect class and hardens model-placement VRAM accounting.

### Fixed

* **Installer no longer unlinks a running binary:** `install.sh`'s legacy-path cleanup removed any superseded copy that identified as AXIS without checking whether a process was currently executing it. A systemd unit or launchd job that had already mapped the binary kept running it from the deleted inode, so the file was gone while the daemon was still serving and the next restart had no binary to start. `path_in_use()` now refuses to remove a path a running process holds — resolving `/proc/<pid>/exe` for real binaries and `/proc/<pid>/fd/*` for interpreted wrappers — and tells the operator to restart the process instead. The absolute legacy candidates are also overridable via `AXIS_LEGACY_CANDIDATES`, which `make test-install` uses to sandbox them so the suite can no longer delete the host binary on any machine with a system install (#445).
* **Free-VRAM-gated placement eligibility:** `axis model plan` gates candidate eligibility on *measured* free VRAM rather than total capacity, so a node with a saturated card no longer claims full offload or slips past the insufficient-memory check. `models.GPUInfo` gains `VRAMFreeMeasured` so a card genuinely reporting 0 MiB free is evaluated honestly instead of falling back to `TotalMB`; the best device is chosen by most free VRAM (tie-broken by total), so an idle card wins over a busier one with higher capacity (#442).
* **Gossip UDP port decoupling:** removes legacy code that copied the beacon `udp_port` onto `gossipPort` in the daemon and CLI, which produced a false beacon/gossip collision and could silently disable the mesh (#442).
* **Snapshot source in plan text:** `FormatModelPlacementPlanText` now prints `Snapshot Source: %s`, eliminating silent cache-to-live degradation on the operator CLI text surface (#442).
* **Backend referencing safety:** replaces unsafe string slicing of `DeviceName` with direct backend referencing, removing a potential slice panic in multi-device tensor-split reasoning (#442).

## v0.19.1 (2026-09-18)

One pull request merged on `main` since `v0.19.0`. This patch release brings single-device VRAM honesty to model placement, free GPU memory probing, mesh UDP isolation, doctor process enumeration resilience, and unified model snapshot acquisition.

### Features

* **Single-device VRAM honesty & multi-GPU annotations:** `axis model plan` evaluates accelerator fit against the best single device rather than summing VRAM across distinct GPUs into an imaginary shared pool. Multi-device nodes are annotated with tensor-split feasibility (`--split-mode layer`) without misrepresenting distinct devices as pooled capacity (#440).
* **Measured GPU free memory:** queries `nvidia-smi` for `memory.free` and records `VRAMFreeMB` in `models.GPUInfo`, enabling real VRAM headroom evaluation while honestly disclosing unmeasured capacity (#440).

### Fixed

* **Mesh UDP port isolation:** cleanly separates the discovery beacon listen port (`UDP :42424`) from the gossip mesh listen port (`UDP :42426`) in daemon initialization and adds `gossip_port` to discovery configuration, eliminating self-inflicted bind address collisions (#440).
* **Doctor process probe resilience:** filters `/proc/<pid>/comm` before attempting to read `/proc/<pid>/cmdline`, preventing `listDaemonProcs` and `axis doctor` from hanging on processes stuck in `exit_mm` or uninterruptible sleep `D`-state (#440).
* **Unified model command snapshot seam:** introduces `loadModelCommandSnapshot` for all `axis model` subcommands, providing cache-first snapshot loading with advisory live fallback for read-only commands (`plan`, `inspect`, `query`) and `ExitErrNoNodesFit` error classification for unresolvable specs (#440).
* **Degraded daemon cache surfacing:** `daemon.FetchSnapshot` appends a typed warning when the daemon cache is degraded (`LastError != ""`), preventing unhealthy fact plane state from rendering as green (#440).

## v0.19.0 (2026-09-18)

Thirteen pull requests merged on `main` since `v0.18.1`. This release introduces the interactive TUI front door with truthful placement preview, a resident-model and GPU/disk weight truth plane, a daemon-first diagnostic mesh facade, non-POSIX remote shell hardening, and a major 38% codebase refactoring.

### Features

* **Interactive TUI front door:** running bare `axis` on an interactive terminal opens the full-screen Bubble Tea cluster dashboard; scripted and non-TTY invocations continue printing standard help (#429).
* **Truthful TUI placement wizard:** the dashboard placement wizard scores the exact snapshot already on screen, badges observation time, shows inferred requirements and deterministic rank order, and labels `FitScore` as diagnostic rather than the ranking objective. Confirmation remains advisory and explicitly executes nothing. Snapshot failures render setup/recovery guidance and state that the TUI starts nothing until the operator chooses a command (#434).
* **AI resident-model & disk-weight truth plane:** surfaces canonical resident model discovery across llama-server and Ollama backends, integrates GPU and disk weight allocations into placement scoring, and provides deterministic hardware-fit placement planning via `axis model` and `axis ai` (#432).
* **Daemon-first diagnostic mesh facade:** `axis mesh status` and `axis mesh peers` query the daemon and `/v2/mesh` rather than opening conflicting UDP listeners; cleanly separates the discovery beacon plane (UDP 42424) from the gossip mesh plane (UDP 42426); adds `/v2/mesh?view=all` with view echoing; differentiates `daemon incompatible` from `daemon unavailable`; surfaces listener bind failures in daemon `LastError` and snapshot discovery warnings with full recovery when reconfigured (#438).

### Fixed

* **Fish shell execution safety:** remote guarded executions wrap commands with `bash -lc` to ensure POSIX-compatible execution on nodes with non-POSIX login shells such as fish (#433).
* **Daemon execution context delivery:** forwards stdin streams properly across SSH execution layers and honors explicit node pinning through the daemon `/run` API (#430).
* **Ollama process probe self-match safety:** running-state process checks exclude the probe process itself to prevent false-positive running detections (#437).
* **Agent tool call promotion:** whole-message bare JSON and Hermes tool calls are cleanly promoted to structured tool invocations (#427).
* **Agent startup model check:** live backend checks verify model availability before defaulting to implicit model tags, avoiding failures on unpulled models (#428).
* **Serve graceful drain order:** signals context cancellation prior to `WaitStopped` in `serve.go` to prevent HTTP shutdown drain timeouts (#438).

### Refactoring & Architecture

* **Decoupled package taxonomy:** cut 38% of Go LOC by breaking up god packages into focused modules (`internal/modellife`, `internal/modelplan`, `internal/modelinventory`, `internal/multipath`), strengthening layered architectural invariance (#436).
* **Agent test coverage:** added characterization tests covering deferred JSON flush paths and Hermes grammar drift (#435).
* **Dependencies:** bumped `anthropics/claude-code-action` from 1.0.216 to 1.0.222 in CI (#423).

## v0.18.1 (2026-09-15)

### Fixed
* **Console streaming panic:** interactive `axis agent` console sessions crashed with `panic: strings: illegal use of non-zero Builder copied by value` on any streamed response of two or more chunks. `Model.stream` was a `strings.Builder` value inside a value-receiver Elm loop; every Bubble Tea model copy invalidated the Builder's address self-stamp and the next write panicked. It is now a `*strings.Builder` allocated in the constructor with a lazy guard at the write site, so all Elm copies share one heap Builder. The regression test delivers its second chunk from a separate goroutine — the shape that actually triggers the copy — and was verified to panic at the pre-fix code.

## v0.18.0 (2026-09-14)

### Features
* **Console footer real usage:** when the backend has reported per-turn token usage, the statusline shows `usage: <in>/<out> · <mode>` on wide terminals. The context gauge stays occupancy (`ContextTokens` / max); session spend is not painted as window fill. Autonomy mode rides the usage segment so it stays visible after turn 1. No usage segment when the backend reported none.
* **One-shot piped execution:** `axis agent -p "prompt"` runs one instruction with a pipeline-clean output contract — the assistant's text on stdout, compact tool badges with timing receipts and a session summary on stderr, no session banner, and a fail-closed confirm (denies with a pointer to `--auto-approve`/`--autonomy full` instead of blocking). Positional one-shot without `-p` keeps the legacy behavior byte-for-byte.
* **esc esc clears the console draft:** the first idle Esc arms the gesture, the second clears — a single accidental Esc no longer wipes a draft (mirrors the ctrl+c quit gesture). Esc during a running turn still cancels it.
* **Console prompt history persists:** submitted prompts append to `~/.axis/history.jsonl` (best effort, private file) and the console re-seeds its recall ring with the last 100 entries at launch; consecutive duplicates collapse.
* **Console is the default interactive surface:** bare `axis agent` on an interactive terminal now launches the transcript console; the legacy line-at-a-time REPL moves to `--plain` (unconditional downgrade, wins over `--console`). Scripted and non-TTY runs never engage the console. `--console` is retained as a force alias and marked deprecated in help.

* **Agent cache-first startup:** `axis agent` loads cluster context from the local daemon unix socket, then disk `snapshot.json`, then a bootstrap skeleton. It does not present cache as live runtime: reads are badged with age, stale, and vantage (`unknown` if missing). `--live` is the explicit discovery sweep. Bootstrap publication source is `bootstrap`, never `live-runtime`. Minted fallback envelopes use the snapshot timestamp as `AssembledAt`, not read time.
* **Console approvals:** the console presents an ApprovalOverlay. Yes is explicit `y`. Enter does not approve. Timeout (2 minutes) and context cancel deny. (Console default: see the console-default entry below.)
* **Model cache refresh:** `axis model start` and `axis model stop` POST the existing daemon `/refresh` after a successful mutation. Refresh failure is a stderr warning; the mutation still succeeds.

### Truth plane

* Record snapshot vantage (the collecting host) at `snapshot.Build` and deep-copy it through reservation overlays. Cached reads keep the daemon host as vantage; render time does not re-infer the CLI host.
* Replace `axis summary` pairwise CIDR `CLUSTER TOPOLOGY` with a vantage-labeled `REACHABILITY` view. Routes are `vantage → node` observations (network class + SSH handshake duration). Subnet equality is not edge evidence. See `docs/decisions/topology-truth-contract.md`.

## v0.17.1 (2026-09-07)

Nine commits on `main` since `v0.17.0`. No new operator command surface. Cluster nodes pick this up with `axis update`, then `axis daemon restart && axis daemon status` where a daemon is installed.

### Dependencies

* Bump `github.com/mark3labs/mcp-go` from `0.58.0` to `1.0.0`. Live `axis mcp serve` `tools/list` remains 20 tools / 17 read-only.
* Bump `al.essio.dev/pkg/shellescape` from `1.6.0` to `1.6.1`.
* Bump the GitHub Actions minor/patch group (2 updates).

### CI & Truth Gates

* Add a fail-closed deadcode allowlist gate (`hack/verify-deadcode.sh`, pinned `golang.org/x/tools/cmd/deadcode`). Unreachable symbols not in `hack/deadcode-allowlist.txt` fail CI.
* Add `hack/verify-deadcode-tests.sh` for the gate's failure paths (tool did not run, `go:` error after stripping download progress, unallowlisted symbol) and wire both scripts into `.github/workflows/ci.yml` and `hack/ci-preflight.sh`.
* Extend `hack/verify-doc-facts.sh` with an `internal/` package inventory check against `AGENTS.md` and a 30KB `AGENTS.md` budget (margin before the 32KB agent injection cap).
* Document those gates in `AGENTS.md`.
* Raise CI coverage floors to match live package coverage: total 65%, `internal/mcp` 70%, `internal/api` 65%.

### Fixes

* **Docs:** Align `SECURITY.md` supported line with `v0.17.x`. Document structured safety as live on the guarded path and `axis chat` as removed in `docs/architecture.md` and `docs/current-state.md`.
* **Tests:** Run `TestPrepareGuardedExecutionSafetyDeny` in the default test set (drop `safety_scaffolded` tag). Isolate `hack/hermetic-go-test-tests.sh` from inherited `GOCACHE`/`GOPATH`/`GOMODCACHE`.
* **API:** Require bearer auth on `/v2/metrics` (same `withAuth` as other `/v2` reads). Default listen remains the Unix socket.

### Cleanup

* Remove unused `cmd/axis/noun_registry.go`, deprecated `Fatal()`, and unused TUI logo helpers.
* Split `axis agent` slash-verb dispatch and REPL runtime out of `agent.go`, extract startup model-resolution, and add characterization tests for the previous coverage blindspots.

## v0.17.0 (2026-09-04)

### Features

* **Model await & query:** Add `axis model await <instance-id>` for polling readiness with `--timeout` and `--interval`, and `axis model query <instance-id|model> "<prompt>"` for prompt inference against local or remote model instances via HTTP and SSH curl execution. Supports `--temperature` (with `0.0` greedy decoding support), `--max-tokens`, and a bounded 10MB remote response stream limit.
* **Model placement planning:** Add `axis model plan <spec|weights>` to perform dry-run evaluation of cluster nodes for model placement without mutating services. Introduces canonical `ModelSpec` schema (`axis.model-spec/v1`) keeping format, weight size, context overhead, runtime overhead, and accelerator compatibility separate. Evaluates candidate nodes against available RAM, VRAM, and port availability; checks resident models for port collisions; scores eligible nodes deterministically with fit labels; provides reasoning; and supports `--format text|json|yaml`, `--port`, `--cache-addr`, and `--live`.
* **Model start:** Make `axis model start` cache-first by default, eliminating the 54-second full-cluster discovery sweep while supporting `--live` for explicit discovery. Add preflight port conflict verification against resident models. Emit typed `axis.model-operation/v1` lifecycle receipts with publication binding, supporting `--format text|json|yaml` and `--cache-addr` for local daemon authority.
* **Model stop:** Add generation-bound `axis model stop <generation-id>`. Resolves the model instance and host from the local daemon cache, revalidates process ownership, PID, executable, and process start token on the host before terminating, refuses to kill if the process generation changed, and writes a typed `axis.model-operation/v1` operation receipt with snapshot publication binding.
* **Model inventory:** Add a canonical read-only model-instance schema plus `axis model list` and `axis model inspect <instance-id>`. Inventory reads are daemon-cache-first for fast operator feedback; `--live` is an explicit fresh collection with no hidden fallback. Every instance preserves the observed node status and timestamp, while the inventory carries its snapshot source, publication ID, and warnings. Instance IDs are deterministic keys for the observed node/engine/model/port slot, not fabricated process IDs.
* **Documentation & Architecture:** Refresh `AGENTS.md` and `README.md` to document the completed native model lifecycle loop (`plan` → `start` → `await` → `query` → `stop`), catalog all 46 internal packages across the 5-layer trust hierarchy, and align minimum Go version with `go.mod` (`Go 1.26.6+`).

### Breaking

* **CLI exit contracts:** `axis doctor`, `axis daemon status`, and `axis model stop` now exit **4** when they report an unhealthy or no-op result, after writing their complete diagnostic output. They previously exited 0, so shell automation could not distinguish a healthy cluster from a broken one. There is no deprecation path for an exit code: **shell consumers that treat these commands as pass/fail must branch on exit 4.**
  * `axis doctor` exits 4 when any check is `fail`, in both bare and `--strict` mode. `--strict` is unchanged in meaning: it only promotes daemon-cache unavailability from `warn` to `fail`. Warning-only runs still exit 0, and the interactive setup-wizard path is unchanged — an accepted wizard's success and its error are both passed through.
  * `axis daemon status` exits 4 for `unavailable`, `stale`, `degraded`, and `incompatible` metadata. The machine-readable envelope is still written first and is unchanged; only the exit code is new. A failure to write that envelope still outranks the health disposition.
  * `axis model stop` now reports a typed disposition — `stopped`, `not_running`, `wrong_owner`, `inspection_unavailable`, or `generation_mismatch` — and exits 4 for everything except `stopped`. A port with no listener previously printed `stopped` and exited 0. Missing `fuser`/`lsof`/`ps` is reported as `inspection_unavailable`, never as `not_running`, because the port was never observed.

### Security & Boundaries

* **Dependencies:** Update `golang.org/x/crypto` from `v0.55.0` to `v0.56.0` to clear reachable SSH denial-of-service vulnerabilities GO-2026-6354 and GO-2026-6355 across all remote fact-collection and execution paths.
* **CI & Runner Isolation:** Remove `pull_request` trigger from `.github/workflows/hardware-validation.yml` to isolate self-hosted LAN runners from untrusted PR execution before making the repository public.
* **Boundary Enforcement:** Add `hack/verify-public-boundary.sh` and wire `Public boundary guardrails` into `.github/workflows/ci.yml` to mechanically enforce RFC 2606 example domains and prevent private cluster domain patterns or non-allowlisted IPv4 literals from entering the repository.
* **Cortex Node Decoupling:** Decouple `axis cortex` and `internal/cortex/client.go` from hardcoded target hosts; target nodes now dynamically resolve via `AXIS_CORTEX_NODE` → `role: cortex` → name `cortex` → backward-compatible fallback `foundry`.

### Bug Fixes

* **Model truth:** Detect a running `llama-server` from process evidence even when its supervised absolute executable path is outside the collector's login `PATH`. Keep on-disk weight bytes, resident process RAM, and runtime-reported accelerator memory as separate facts (`weight_size_mb`, `size_ram_mb`, and `size_vram_mb`); llama.cpp model-file size and MLX RSS are no longer mislabeled as VRAM.
* **Daemon:** Make `axis daemon restart` readiness honest. Both the short-circuit and the post-restart poll now use one predicate requiring the exact current version, `Ready=true`, `Stale=false`, and an empty `LastError`; previously both checked only version and staleness, so a daemon that was not ready — or that was reporting a refresh error — was announced as "already fresh". A current-version daemon that is merely still starting gets one bounded 3-second grace period before at most one terminate/start cycle, so repeated restarts cannot churn a daemon that was about to come up. Wrong-version and stale daemons get no grace: exact version equality is an intentional split-binary guard for installations where the CLI and the supervised daemon run from different filesystem paths.

### Operational Notes

* Installed daemons on cluster nodes may need `axis daemon restart && axis daemon status` after operators self-update via `axis update` to ensure running services transition cleanly to the new release binary.

## v0.16.0 (2026-09-01)

### Features

* **Snapshot authority:** Attach a publication envelope to live and daemon-cached snapshots with a unique publication ID, assembly source/time, cache age, facts observation time and discovery digest, reservation-ledger digest/count, and state digest/schema/update time. The ledger entry set is frozen once and used for both evidence and reservation overlay so the published capacity view cannot race its own ledger fingerprint.
* **Snapshot authority:** Bind daemon metadata to its snapshot publication ID. Cached clients reject missing IDs and refresh races that return metadata and snapshots from different publications before combining either response.
* **Snapshot authority:** Keep discovery freshness native to the published snapshot. Cached clients no longer backfill a missing snapshot field from the separately fetched metadata response.
* **Authority observability:** Emit typed, structured maintenance receipts after state cleanup or ledger reconciliation successfully changes persisted records. Receipts remain advisory slog telemetry and never feed control decisions.
* **Docs:** Mechanical authority-doc regression guards in `hack/verify-doc-facts.sh`. The reservation-overlay code quoted in `docs/authority-reservation.md`, `docs/authority-transition.md`, and `docs/reservations.md` must match the live `internal/snapshotview/overlay.go` legacy-state branch (both directions: stale quotes fail, and removal of the fallback forces doc updates). New checks also pin the `docs/authority-reservation.md` §6 grep invariants mechanically: ledger `Reserve`/`Release`/`Heartbeat` callers are restricted to the documented surfaces (execution, `/v2/reservations`, MCP triangle), `RAMReservedMB` stays assignment-read-only inside `internal/snapshotview`, and a future `WatchLedger` daemon watcher cannot coexist with the doc claim that `ledger.json` is not watched.
* **Facts:** Inventory on-disk weight artifacts (`DiskWeights`) during local and remote fact collection. Catalog-first (HuggingFace hub `models--*`, ollama manifests, systemd `--model-path`/`-m`), then a bounded per-volume find of GGUF/safetensors above 20 MiB. Shards group to one tree; empty name-only directories are not weights; GGUF files must have magic `GGUF`. Scan is time-capped and may set `disk_weights_truncated`. `axis facts` prints the list. Distinct from resident (loaded) models. Remote scan skips NFS/CIFS/SSHFS and other network df sources, enforces a global 400-file cap (not per-mount), and applies an 8s wall-clock deadline. Safetensors below the size floor and Git LFS pointer files are not counted as trees.

### Bug Fixes

* **Reservations:** Treat a successfully loaded reservation ledger as authoritative even when it reports zero, so stale legacy `state.json` values cannot reintroduce reservations into snapshot views. Ledger load failures now fail runtime reads and daemon refreshes closed, preserving the last valid snapshot and the corrupt ledger for operator repair instead of silently publishing an empty authority.
* **Doctor:** Report daemon ownership instead of reachability alone. `axis doctor` now fails on more than one axis daemon serving the same API address and on a daemon whose executable inode has been deleted or replaced, and reports socket ownership at the daemon address (live listener, stale socket file, non-socket squatter, missing path, and whether the `<addr>.lock` guard is held) plus mesh UDP port contention as warnings. All probes are observational: doctor never kills a process, unlinks a socket, or takes the ownership lock.
* **Daemon:** Take exclusive ownership of the API socket. A second daemon on the same address now fails to start with a clear error instead of unlinking the live socket and silently orphaning the incumbent, which kept serving a divergent snapshot cache on an unlinked inode. Ownership combines a non-blocking advisory lock on `<addr>.lock` with a connect probe, so a socket file left by a crashed daemon is still reclaimed. TCP addresses were already exclusive.
* **Daemon:** Serve the mesh route the CLI actually requests. `axis daemon mesh` returned 404 against every deployed daemon because the CLI called `/mesh`, which only an unused internal route registration ever defined; the production mux served `/v2/mesh`. The CLI now requests `/v2/mesh`, which works against already-running daemons without a restart, and `/mesh` is registered on the production mux as an alias for older clients.
* **Execution:** Upload remote execution context with base64 rather than a POSIX heredoc, so context content equal to the heredoc delimiter can no longer terminate the document early and execute shell on the target node.

## v0.15.0 (2026-08-25)

### Features

* **Agent:** Add `fleet_exec` (parallel multi-node shell execution behind the safety gate), `remote_write_file` (base64 transport so file content cannot escape into a remote shell), `remote_tail_logs`, and async `spawn_subagent` runs that return a background task id.
* **Agent:** Add REPL slash commands `/plan`, `/todo`, `/diff`, `/undo`, `/compact`, `/autonomy`, `/export` (session worklog Markdown export), and `/fleet`, with readline completion.
* **Agent:** Raise conversation defaults to `--max-tokens 32768` and `--max-turns 25`.
* **Agent (experimental):** Add `axis agent --console`, an opt-in interactive transcript console that renders structured loop events; tool approvals are denied until an asynchronous approval overlay exists.
* **AI:** `axis ai backends` prints a viewer-relative locality column: `here` (this process), `peer` (another enrolled node), `cloud` (public URL, no node). Backend names are unchanged.

### Bug Fixes

* **Agent:** Restore the OpenAI streaming scanner error check so a truncated stream fails instead of feeding partial content to fallback tool-call extraction, and stop promoting naked JSON objects in prose to executable tool calls.
* **Agent:** Encode `remote_write_file` content as base64 so a content line equal to the heredoc delimiter can no longer execute shell on the target node.
* **Agent:** Keep surface-installed confirmation functions intact across autonomy-mode changes and serialize turn execution so an abandoned turn cannot race its replacement.
* **Reservations:** Make `reservations inspect` use the non-reconciling ledger load so inspecting a stale entry cannot delete it, and propagate text writer failures after rendering the complete detail block.
* **Reservations:** Revalidate every `reservations doctor --fix` finding against the locked, current ledger state so a heartbeat or ownership change between diagnosis and repair cannot release a revived reservation.
* **Reservations:** Make `reservations release` hold the ledger lock across its read/check/write transaction, preserve unrelated stale entries, avoid a redundant second save, and surface text or JSON writer failures instead of reporting success after dropped output.
* **Config/AI:** Reject provider priorities outside `0..100` and negative, NaN, or infinite model-cost and inference-budget values before they can distort provider ordering or bypass cost controls.
* **Config:** Reject negative or overflowing node/discovery durations and out-of-range SSH/UDP ports during `nodes.yaml` load instead of silently defaulting malformed values or failing later in socket/timer paths.
* **AI:** Reject non-positive backend and route probe budgets instead of constructing an already-expired context and reporting every configured backend as unavailable.
* **Reservations/CLI:** Make `reservations doctor --fix` remediate exactly the entries classified by the requested `--stale-window`, persist each release before reporting it fixed, and reject non-positive stale/watch/refresh durations before destructive work or ticker construction.
* **CLI:** Route non-streaming command output and diagnostics through Cobra's configured writers, including context, skills, placement, status, and summary; structured/text helpers now propagate write failures instead of reporting success after dropped output.
* **CLI:** Preserve structured output on empty AI backend/role and MCP server inventories (`[]` or `{}` instead of prose), reject structured formats for the text-only `status --watch` stream, and reject non-positive watch intervals before `time.NewTicker` can panic.
* **CLI:** Reject unknown `--format` values across every structured-output command instead of silently falling back to text, preventing successful automation runs with an unintended output contract.
* **Agent:** Surface conversation-history persistence failures in single-shot and plain-input modes instead of silently reporting an otherwise successful session while losing its history.
* **Model:** Fail closed when an observed remote node has no matching `nodes.yaml` entry instead of running the model lifecycle command on the local machine. Snapshot-confirmed local nodes remain executable without an SSH seed.
* **Model:** `axis model stop` uses `fuser` when available and falls back to `lsof` on platforms such as macOS. It remains idempotent when no process owns the port but now reports an error instead of claiming success when neither port tool exists.
* **Model:** Before killing a listener, `axis model stop` verifies every owning PID is exactly `llama-server`; a mistyped port now refuses to terminate unrelated services.
* **Model:** `axis model start` now refuses an already-occupied port before launching, then verifies the post-start listener is owned by `llama-server` before probing `/v1/models`. An existing OpenAI-compatible service or bind race can no longer make a failed launch look successful.
* **AI:** Resolve each backend's `node` as the documented `nodes.yaml` name before classifying locality or choosing between `base_url` and `advertise_url`. Logical node names no longer make an on-box backend appear to be a peer or probe its off-box URL.

### Maintenance

* **Release/CI:** Require a successful pre-tag cross-platform dry run, strict SemVer and `main` ancestry, install regressions, full-SHA Action pins, Cosign-verified GoReleaser installation, complete release-manifest/SBOM validation, and GitHub provenance attestations. Add repository-owned CI/release preflight commands and align release documentation with the guarded workflow.


## v0.14.14 (2026-08-15)

### 🚀 Features


* **CLI:** Noun registry with two tiers (operate: cluster/node/model/task/daemon/agent; inspect: doctor/mesh/ai/init/serve/update/version). `axis node facts` is this machine; `axis cluster` is `status`/`summary` only. `axis chat` and `axis llm` print a removal message. `/nodes` retires with a use-this message. `/cluster` prints `session-snapshot` and age. Leaf `--help` no longer invents subcommands. (#297)
* **CLI:** `axis summary` stays the dashboard verb (also `axis cluster summary`). Help states cache-default and `--cached=false` for a live collect. Not a flag on `status`. (#298)
* **Agent:** `nodes.yaml` key is `agent.default_model`. `chat.default_model` is still read if the new key is unset. `axis chat` is gone; this is the agent startup default. (#299)
* **AI:** `axis ai backends` probes `advertise_url` when the backend belongs to another node (same selection as the agent catalog) and prints the URL it actually probed. Off-box backends no longer report `down` while the Host is green. (#300)






## v0.14.13 (2026-08-15)

### 🚀 Features

* **Facts:** Inventory every mounted volume (root plus other local mounts), not just root + `_Ext` totals. Virtual filesystems (tmpfs, overlay, docker, snap/loop, Darwin synthetic, 0 GB images) are omitted. Local sizes come from `df -kPl` (never stats a remote server). CIFS/NFS/SMB rows come from `mount`/`/proc/mounts` with sizes left 0. Bus/class inferred from the device path only; role is `root` or `other`. `disk_total_gb` is still the root filesystem. (#288)
* **Facts:** Join network volumes to the owning cluster node from `Device` (CIFS `//user@host/share`, NFS `ip:/export`, mDNS `._smb._tcp.local`). Sets `owner` + `owner_mount`; does not copy sizes (share stays 0/0). Ambiguous hosts stay unresolved. (#289)
* **Facts:** Observe Linux block bus/class from sysfs (`rotational`, `removable`, USB `device/speed` in Mbit). Path inference remains the fallback. Network volumes are not probed. (#290)
* **Facts:** After owner join, copy the owning node's observed bus/class/removable/link_mbit onto the network row. Sizes stay 0. (#291)
* **CLI:** `axis model start --node --weights --port` and `axis model stop --node --port`. Weights must sit on a named local volume. llama-server only; listen on 127.0.0.1; port is required (no 8080 default). No Traefik, no harness writes. (#292)
* **Facts:** Observe Darwin volume bus/class from `diskutil info` (Protocol, Solid State, Removable Media, Device/Link Speed). Network volumes are not probed. (#293)
* **Facts:** Remote Linux collect (bundle `sysfs_block_b64` and the multi-probe fallback) dumps `/sys/class/block` rotational/removable/speed once and applies it to named local volumes. Does not stat network mounts. (#294)

### Maintenance
* **Docs/Tests:** Replace operator-cluster hostnames and LAN/Tailscale addresses in fixtures and worklog with RFC 5737 / symbolic names. `hack/verify-public-boundary.sh` (wired into `verify-doc-facts`) rejects non-documentation IPv4 literals in Go sources and CHANGELOG. (#289)

## v0.14.12 (2026-08-14)


### 🚀 Features
* **Agent:** In-session `/facts` and `/cluster` on `axis agent` print the local resident table (with probed ports) and the cluster node table from the **session snapshot** without a live collect. `/nodes` still does the live/daemon path. Session header adds `[model:] [endpoint:] [status: probed|stale]`. `/exec` is not shipped. (#286)
* **AI:** Optional `advertise_url` on `~/.axis/ai.yaml` backends for reverse-proxy / cluster-ingress names. Non-local catalog choices use it and probe before enabling; same-box callers keep `base_url`. `resolveNodeEndpoint` (direct IP/SSH) is unchanged. (#285)

### 🐛 Bug Fixes
* **Facts/Agent:** Parse llama-server `--port`/`-p` from argv (default 8080 only when unset) and probe **local** llama.cpp/MLX `/v1/models` the same as remotes so a dead default port is not selectable. Hardware Validation installs awk/rg/jq **before** tests so NixOS discovery scripts can parse ports. (#284)

## v0.14.11 (2026-08-14)

### 🚀 Features
* **Daemon:** Add native per-user service management — `axis daemon service install|status|uninstall` provisions a managed launchd (macOS) or systemd (Linux) user service with foreign-file refusal and direct argv execution, seeds first-time configuration from the observed stable local identity, and documents persistence ownership, paths, privacy, and unmanaged-listener recovery. (#281)
* **Multipath:** Expose monotonic process-lifetime route reuse counters (route decisions, candidate attempts, cached-path revalidations, full fan-outs, failures) through daemon metadata/status JSON, without persisting latency observations that lack a durable vantage-point identity. (#278)

### 🐛 Bug Fixes
* **CLI:** `axis daemon status` now emits exactly one versioned `axis.output/v1` JSON envelope on stdout, classifying fresh, stale, degraded, unavailable, and incompatible outcomes with typed warnings and keeping diagnostics off stdout. (#280)
* **Persistence:** Keep runtime state owner-only — centralized 0700 directories and 0600 files across legacy append, lock, config, event, ledger, and task-log paths; removed readline's duplicate permissive prompt-history files while retaining structured private chat/agent history. (#279)
* **API:** Bound daemon request lifetimes — 15-second request-body reads and 60-second idle keep-alives alongside the existing 5-second header limit, response writes left unbounded for streamed `/run` output, and the unused legacy daemon HTTP server removed. (#277)

### 🔧 Maintenance
* **CI:** Harden the Claude workflow entry points — reject prompts from untrusted author associations before the write-capable action starts, remove issue-assignment replay, bound concurrency/runtime, prevent checkout credential persistence, pin checkout and Claude Code Action to immutable commits, and add fail-closed regression coverage to required CI. (#276)
* **CI:** Separate repository and release truth so publishing a release cannot stale `main` — keep committed current-state facts repository-derived, centralize source/tag equality validation with executable regressions, run canonical hermetic Makefile gates in CI/release, and share the hermetic Go runner with the NixOS hardware job. (#275)
* **CI:** Remove the Dependabot self-approve step, incompatible with read-only Actions defaults and unnecessary since `main` requires zero approving reviews; auto-merge via `gh pr merge --auto --squash` is preserved. (#282)

## v0.14.10 (2026-08-04)

### 🚀 Features
* **Install:** `install.sh` installs to `/usr/local/bin` by default so every node resolves the same absolute path, and retires superseded user-local copies. The downloaded binary is staged inside the destination, executed and version-checked, then renamed over the canonical path, so a checksum-valid but unusable artifact can no longer destroy a working install. The existing entry is classified first: package-manager symlinks, unresolvable symlinks and non-regular entries are refused, and a non-AXIS file requires `AXIS_FORCE_REPLACE=1`. Path resolution fails closed on `..`, inaccessible ancestors and unresolvable symlinks. Adds `AXIS_REQUIRE_PINNED`, `AXIS_DRY_RUN`, `AXIS_RELEASE_BASE_URL`, and a committed regression suite (`make test-install`). (#271)
* **Doctor:** Report duplicate `axis` binaries on a host, reusing the shadow enumeration already present in `axis update`. (#271)

### 🐛 Bug Fixes
* **Update:** Preflight target writability before downloading, so a privileged destination fails immediately with the elevation command rather than at the final rename after a multi-megabyte download. (#271)
* **Tests:** Two `cmd/axis` tests relied on the caller to isolate `HOME`; they now set `HOME` and `AXIS_HOME` themselves, so a bare `go test ./...` no longer reads the operator's store. (#270)

### 🔧 Maintenance
* **Fleet tests:** Add `internal/fleettest`, a write-containment guard for tests that execute against real nodes, plus a build-tagged two-node facts smoke (`make test-fleet`). Not imported by `cmd/`, so it never enters the shipped binary. (#272)

**Upgrade note:** `install.sh` now defaults to `/usr/local/bin` rather than `$HOME/.local/bin` and removes the superseded user-local copy. Set `AXIS_INSTALL_DIR` to override, or `AXIS_KEEP_LEGACY=1` to leave existing copies in place.


## v0.14.9 (2026-08-04)

Tagged but never published. The release workflow failed its documentation gate
before GoReleaser ran, so no artifacts exist for this tag. Superseded by
v0.14.10, which carries the same changes. The entry is retained because
`hack/verify-doc-facts.sh` requires one for every git tag.

## v0.14.8 (2026-08-03)

### 🚀 Features
* **MCP:** Add read-only `verify_execution_safety` and `simulate_workload_plan` tools for structured safety inspection and ranked placement simulation. (#264)
* **Execution:** Sample best-effort peak NVIDIA VRAM during local guarded execution and record it in execution observations. (#265)
* **Facts:** Add an unwired, single-vantage `PairwiseLinkMatrix` substrate for directional probe observations; snapshot topology remains absent unless a caller explicitly builds it. (#266)

### 🐛 Bug Fixes
* **Multipath:** Bound concurrent SSH path probes, collapse redundant candidates, revalidate a short-lived successful path cache, reject unusable routes and non-SSH listeners, and preserve logical SSH identity and fallback behavior. (#267)
* **Tests/state:** Isolate the full test suite from operator `~/.axis` state and harden state, skills, reservation, and persistence update paths. (#260)

### 🔧 Maintenance
* **Truth contracts:** Reconcile current-state claims and add evidence/provenance contracts for placement, capability probes, and topology observations. (#257)
* **CI:** Bump `actions/checkout` from 7.0.0 to 7.0.1. (#258)
* **Deps:** Bump `github.com/mark3labs/mcp-go` to 0.57.0 and `github.com/mattn/go-isatty` to 0.0.24. (#259)
* **Docs:** Refresh post-v0.14.7 current-state facts; remove the short-lived OpenWiki workflow while retaining local agent-history ignores. (#255, #256, #261, #263)

## v0.14.7 (2026-07-24)

### 🚀 Features
* **AI:** Operator-local `~/.axis/ai.yaml` backends and roles with health probes and prefer-order dry-run routing (`axis ai backends|roles|route`). (#251)
* **AI:** Strict model listing on non-empty catalogs (exit code 7); MCP read-only tool `inference_route_explain`. (#252)
* **AI:** Wire roles into placement advisory reasoning and agent catalog/startup (`--role`); document `ai.yaml` vs `ai_providers` vs `chat.default_model`. (#253)

### 🔧 Maintenance
* **CI:** Bump `actions/setup-go` from 6.5.0 to 7.0.0. (#249)
* **Deps:** Bump `github.com/mattn/go-isatty` from 0.0.22 to 0.0.23. (#250)

## v0.14.6 (2026-07-17)

### 🐛 Bug Fixes
* **Transport:** Scope SSH-agent sockets to a single authentication handshake and close them on success or failure, preventing periodic cluster polling from exhausting the desktop keyring daemon's file-descriptor limit. (#245)

## v0.14.5 (2026-07-16)

### 🐛 Bug Fixes
* **CLI:** Harden `axis update`: default remains a bounded self-update of the running install; report PATH/common shadows; `--all` updates other installs only after per-target AXIS identity (`debug/buildinfo` exact module path), version (no silent downgrade; unknown version allowed only for explicit `--path`/self), package-manager path checks, and symlink-safe replace of the resolved target. `--check` reports multi-install staleness without redundant hints. (#242)

### 🔧 Maintenance
* **Release truth:** Retry the same public GitHub release endpoints without credentials when authenticated API requests are unavailable, while continuing to fail on missing or unpublished releases. (#242)

## v0.14.4 (2026-07-16)

### 🚀 Features
* **Doctor:** Skip remote SSH and shell probes for the local node (avoids false pubkey fail on self Tailscale IP). (#239)
* **Config:** `Normalize()` (StableID only); pure `Validate()`; authored `hostname` never synthesized from `endpoints[]`; `NodeConfig.IsLocal()` is the single endpoint-aware locality API. (#239)
* **Facts:** One-shot remote fact bundle (single bash session) with legacy multi-probe fallback — core + thermal/storage/tools coverage, far less sensitive to slow login shells (e.g. fish+conda). (#238)
* **Facts:** Portable bash launcher for remote probes (`command -v bash` + FHS + NixOS paths); no hard-coded `/bin/bash`. (#238)
* **Config:** `collect_timeout_sec` / `dial_timeout_sec` (defaults: collect floor 45s, dial inherits `timeout_sec`); optional `endpoints[]` for LAN+Tailscale dial targets with fallback; `SSHDialSpec()`. (#238)
* **Config:** `MembershipFingerprint()` for stable cluster membership identity (name/role/user). (#238)
* **Models:** `PartialReasons` + `FormatPartialReasons` for probe-level partial diagnostics. (#238)
* **Doctor:** Membership fingerprint in config check; mDNS `.local` seed warning; dial/collect timeout display; remote shell cost probe (slow login shell advisory). (#238)
* **Transport:** Dial fallbacks + `ConnectedHost()`; handshake bounded by dial timeout (not full collect context). (#238)
* **Agent:** Inject nearest `AGENTS.md` into the system prompt. (#237)
* **Agent:** Bind model selection to endpoint and protocol. (#235)

### 🐛 Bug Fixes
* **Daemon/mesh:** Seed peers from `PrimaryHostname()` so endpoints-only nodes stay in gossip fan-out after Hostname backfill removal. (#239)
* **Config:** Load→edit→Save preserves endpoints-only YAML (no synthetic node `hostname`); `NodeConfig.IsLocal()` used by doctor, discovery, daemon, execution, and reservations. (#239)
* **Discovery:** Use collect timeout (not short dial timeout) as the full remote fact budget so multi-probe/slow-shell nodes complete instead of silent partials. (#238)
* **Transport:** Endpoint fallback uses logical SSH alias names (preserves HostKeyAlias/IdentityFile); dial timeout caps handshake so stalled peers do not burn collect budget. (#238)
* **Facts:** Bundle path fills ThermalState/ThermalZones (placement safety), tool versions, and mapper-aware storage when needed; SSHTarget tracks connected endpoint after fallback. (#238)
* **Execution/MCP/Agent/Chat:** Propagate `endpoints[]` dial fallbacks through guarded exec, MCP, agent remote tools, and chat tunnel routing. (#238)
* **Agent:** Wire `shell` and `run_on_node` through guarded execution. (#236)

## v0.14.3 (2026-07-15)

### 🚀 Features
* **CLI:** Professionalize `axis init` onboarding — first-run vs update flows, discovery paths, validated atomic config saves with backups. (#230)

### 🐛 Bug Fixes
* **Events:** Harden event log isolation and flush; restore JSONL decoder; non-fatal init host:port duplicate handling. (#229, #230 follow-ups)
* **Static analysis:** Resolve lint/static-analysis warnings including safe JSON-RPC request ID marshaling. (#226)
* **UI:** Resolve repeating title bug in terminal select menu. (#222)

### 🔧 Maintenance
* **Release:** Harden release workflow dry-run, gate parity with CI, strict version parse, asset checksum verification. (#231)
* **Docs/agents:** Restore thin Copilot entry point; fix AGENTS.md mesh/reservation wiring claims; sync dependencies with go.mod. (#227, #228)
* **Architecture:** Invert L4→L5 dependencies in safety/execution. (#225)
* **Daemon:** Lock-free snapshot reads and hardening scaffolding. (#223)
* **Deps:** Bump go-modules minor/patch group. (#224)

## v0.14.2 (2026-07-12)

### 🚀 Features
* **Transport:** SSH multipath routing with endpoint authority. (#213)
* **Agent:** Endpoint authority and resident model picker. (#212)

### 🐛 Bug Fixes
* **Multipath:** Activate multipath routing + resident-model ports; filter Docker bridge IPs and fix `probeSSH` return. (#214, #219)
* **API:** Require bearer-token auth on `/debug/pprof` endpoints. (#216)
* **State/API:** Harden state updates and API safeguards. (#220)
* **Error handling:** Propagate errors that were silently swallowed. (#217)
* Close P0 residuals (daemon restart, PR helper, docs). (#211)

### 🔧 Maintenance
* **Refactor:** Consolidate `~/.axis` path and atomic-write duplication into `persist`. (#218)
* **Tests:** Cover previously untested internal packages. (#215)
* **Docs:** Post-release current-state facts (v0.14.1). (#210)

## v0.14.1 (2026-07-10)

### Fixes
* **Placement network class:** Classify by SSH dial target (`NodeFacts.SSHTarget`), not observed machine hostname. LAN-reached nodes no longer take a false Tailscale/VPN −20 penalty when overlay interfaces are present. Tailscale IPv6 ULA and public-dial edge cases handled. (#206)
* **make lint fail-closed:** Propagate `gofmt` process failures so a missing/crashing gofmt cannot pass CI. (#208)
* **CI:** Run push CI only on `main` (stop double Test & Build on in-repo PR pushes); invoke `make lint` in CI; remove permanently disabled Claude review workflow. (#207)

### Maintenance
* **`make install-user`:** Install to `~/.local/bin` with commit/date ldflags (matches operator `axis update` path). (#207)
* **Release truth:** Drop live `published_at` timestamps from generated `docs/current-state.md` facts; disable broken auto-refresh workflow that could not open PRs under branch protection. GitHub Releases remain authority. (#207)
* **Docs:** Honest merge-policy description; tag-only GoReleaser release process; daemon restart guidance. (#207)
* **`hack/pr-review-cycle.sh`:** Fail-closed required-check helper for the solo-operator PR loop (collection only; no auto-merge). (#208)

## v0.14.0 (2026-07-09)

### 🚀 Features

* **Agent Harness (P0–P3):** Turn `axis agent` into a distributed, cluster-native agent harness (32 tools, was 13).
  * Parallel tool dispatch within a turn (bounded worker pool); results append in tool-call order. LLM-backed context compaction at 70% of the token budget.
  * Robust editing: `multi_edit` (batch edits to one file, atomic on failure), `edit_file` `replace_all`, `undo_last`/`review_changes` via a session checkpointer.
  * In-session plan tracking (`todo`) and conversation branching (`branch_session`/`rollback_session`).
  * `symbol_search` (Go-AST-aware definition lookup + generic fallback), `web_fetch`/`web_search`.
  * Remote tool surface: `run_on_node`, `remote_read_file`, `remote_grep`, `remote_list` — the cluster as an extended workspace.
  * Cluster-aware context: a live cluster snapshot (node health, free RAM, resident models) injected into the system prompt every turn.
  * Distributed sub-agents: `spawn_subagent` delegates a focused sub-task to a child agent running its own tool loop on a target cluster node.
  * Autonomy modes (`--autonomy default/edit/full`) and multi-model routing (`--cheap-model`).
  * Background/async tasks: `run_background`/`check_task`/`list_background_tasks`.
  * Cortex as native cluster memory + coordination: when Cortex MCP tools are connected, the agent proactively recalls, remembers, locks shared files, and publishes events.
* **Placement:** Route-based network classification — a node reached over a private LAN address is classified `direct-lan` even if it also carries a Tailscale/VPN interface (previously penalized −20 for the overlay interface alone). Handles IPv4-mapped IPv6 and IPv6 ULA.

### 🔧 Maintenance

* Bump Go toolchain to 1.26.5 (fixes GO-2026-5856, Encrypted Client Hello privacy leak in crypto/tls).

## v0.13.0 (2026-07-07)

### 🚀 Features

* **Routing & Placement:**
  * Implement Intelligent Auto-Routing for `axis chat` with zero-latency SSH tunneling and `modelWarmthRank` support.
  * Implement v2 placement endpoints.
* **Execution & Safety:**
  * Add `--expose-port` flag for task execution.
  * Swap old blocker with the new Structured Safety Engine.
* **UX & Networking:**
  * Zero-config Tailscale auto-discovery for cluster setup.
  * Agent REPL UX improvements.

### 🔧 Maintenance

* Update Go dependencies.
* Safety/speed class allocations optimizations.

## v0.12.3 (2026-06-29)

### 🚀 Features

* **Network & Topology Enrichment:**
  * Wire local identity and ignore docker bridges.
  * Add secondary disk probing.
  * Measure explicit network `speed_class` via sysfs to improve deterministic classification across hosts.

### 🐛 Bug Fixes

* **Parser & Facts Refinement:**
  * Normalize timestamps to UTC to resolve cross-timezone issues.
  * Add execution timeout to the local `df` command and fix trailing space parsing for mount points.
  * Optimize `shellSplit` allocations and improve word tracking logic in the structured safety parser.

### 🔧 Maintenance

* Dependency bumps: `github.com/mark3labs/mcp-go` (v0.55.1), `actions/checkout` (v7.0.0), `actions/setup-go` (v6.5.0).
* Documentation: sanitize local paths in `session-handoff.md` and reconcile stale facts.

## v0.12.2 (2026-06-19)

### 🚀 Features

* **Distributed Model Planner (PR #175):**
  * Snapshot-backed multi-node pipeline and single-node advisory placement planner.
  * Support for exact layer memory mapping, context window cache scaling, and freshness validation.
* **Interactive CLI UI:**
  * Added interactive selection dropdown UI, live remote Ollama probing, `/mcp` diagnostics, and active SSH verification during initialization.

### 🐛 Bug Fixes

* **Planner Tie-Breaker Logic:**
  * Fixed `betterLink` selection logic bug where alphabetical sorting on identical link qualities incorrectly overrode downstream candidate memory checks (`betterCandidate`).
* **Test Stability:**
  * Resolved an asynchronous race condition in the MCP lifecycle event test suite (`TestLifecycleEventTools`).

## v0.12.1 (2026-06-18)

### 🔒 Security

* `axis agent` now classifies LLM backends as local or remote and restricts untrusted evidence for remote backends.
  * Added `BackendSecurityClass` to `agent.Config` and `Agent`; constructor code paths must declare locality explicitly.
  * Remote backends receive only structured skill metadata (ID, success count, timestamps, preferred node, node success counts); free-form descriptions, decision summaries, and raw commands are excluded.
  * Local backends continue to receive descriptions and decision summaries; raw command text is redacted by default and only included when `--allow-raw-command-evidence` is set.

### 🔧 Internal

* Encapsulated `ToolContext` in `internal/agent`: the current runtime view is stored in an unexported `atomic.Pointer` and reloaded atomically via `NewToolContext`, `Current`, and `ReloadCurrent`. Incomplete reloads preserve the previous view.
* Hardened `axis llm configure` and `axis llm select` key/config file transactions:
  * Symlink rejection via `os.Lstat`.
  * `O_CREATE|O_EXCL` temporary files with `fsync`, atomic rename, and parent-directory `fsync`.
  * Advisory file locking on `nodes.yaml.lock` and SHA-256 hash check to detect concurrent modification.
  * `llm configure` rolls back only a newly created key file when YAML validation fails; pre-existing keys survive.
  * Inferred cloud provider `kind` is persisted into `nodes.yaml` AST automatically.
* Fixed portability and resource-handling issues from PR 173 review:
  * Replaced direct `syscall.Flock` with portable `internal/lockutil` package.
  * Closed temporary files before removal to support Windows cleanup.
  * Always close HTTP response bodies and defer context cancellation in the `/reservations` slash handler.
  * Rewrote command redaction with a single-pass parser and optimized payload truncation.
  * Added a nil guard for runtime snapshots during guarded execution preparation.

## v0.12.0 (2026-06-17)

### 🚀 Features

* **Cloud LLMs + premium terminal UI/UX (#171):** Support cloud LLM backends with local capability checks and a premium terminal UI/UX.
* **Reservations doctor (#169):** `axis reservations doctor` diagnoses reservation inconsistencies, stale leases, and memory leaks.
* **Pressure-aware lease-based cluster RAM balancer (#166):** Scheduler shifts from instantaneous free memory to allocatable headroom, leased soft-claims, and Linux kernel PSI.
* **Cluster topology, interactive LLM select, nested parent reservations (#165).**
* **Git-aware interactive preflight checks for dirty trees (#164).**
* **Dynamic local-port forwarding over SSH for remote tasks (#163).**

### 🔧 Maintenance

* Make stash preflight test hermetic; refresh docs (#168).
* Make LLM select command tests hermetic (#167).
* Bump go-modules-minor-patch group with 2 updates (#170).

## v0.11.0 (2026-06-10)

### 🚀 Features

* **Structured AXIS lifecycle events + flock rotation (#160).**
* **Git Intelligence for workspace context (#156).**
* **`axis init` CLI command, mesh gossip peer diagnostics, and topology (#161).**
* **Generic SSH connection latency and path classification (#159).**
* **Per-session MCP cache and daemon snapshot hook deadlock fix (#153).**
* **Ollama warmth lifetime scoring as a bounded placement tiebreaker (#151).**

### 🐛 Bug Fixes

* Print CLI execution errors to stderr before exiting (#157).
* Resolve daemon data race and wire MCP snapshot cache invalidation (#155).

### 📚 Documentation

* MCP defense-in-depth paragraph and assertion test (#150).
* Update agent worklog (#158).

### 🔧 Maintenance

* Bump Go toolchain 1.26.3 → 1.26.4 (#154).
* Bump actions/checkout 6.0.2 → 6.0.3 (#152).

## v0.10.9 (2026-06-01)

### 🚀 Features

* **Phase 1 advisory leases and structured safety evaluator (#144):** Adds the Triangle advisory lease MCP tools (`triangle_request_lease`, `triangle_release_lease`, `triangle_heartbeat_lease`) and the structured safety evaluator.
* **Per-node configurable system RAM reserve (#147).**

### 🐛 Bug Fixes

* Resolve PR #145 post-merge bugs in api/v2 and mcp (#146).
* Make `TestLocalCollectorCollectsFacts` hermetic (#148).
* Correct release badge to track tag pushes (#143).

### 🔧 Maintenance

* Add safety benchmarks and enable structured evaluator tests (#145).
* Version bump to v0.10.9 (#149).

## v0.10.8 (2026-05-29)

### 🚀 Features

* **Unified MCP client (#140):** prompts, caching, retry, batch, REPL, metrics, and auto-routing.
* **Execution observations in `axis task run` + `axis observations` CLI (#139).**

### 🔧 Maintenance

* Bump `github.com/mark3labs/mcp-go` 0.54.0 → 0.54.1 (#141).
* Release v0.10.8 (#142).

## v0.10.7 (2026-05-22)

### 🚀 Features

* New `axis daemon mesh` subcommand for operator mesh introspection.
  * Queries the daemon's `/mesh` endpoint and displays active gossip peers in a table.
  * Shows peer name, hostname, state, source, and relative last-seen time.
  * Handles empty peer lists and "mesh not available" gracefully.

### 🔧 Internal

* Added `Mesh() *mesh.Mesh` to the `daemon.SnapshotCache` interface and implemented it on `*Daemon`.
* Added `/mesh` handler to the daemon router (`internal/daemon/handlers.go`).
* Added `MarshalJSON`/`UnmarshalJSON` to `mesh.PeerState` so the API serializes states as human-readable strings (`"discovered"`, `"verified"`, `"trusted"`, `"suspect"`, `"dead"`).
* Refactored daemon HTTP request creation into shared `newDaemonRequest` helper with consistent auth handling.

## v0.10.6 (2026-05-22)

### 🚀 Features

* Surface hidden hardware facts in `axis facts` and `axis status`:
  * `axis status` table expanded with **STORAGE** and **GPU** columns.
  * `axis facts` now shows storage class, GPU details (vendor, VRAM, capabilities), thermal state, power source, battery level, load averages, memory topology, and network addresses with interface/speed class.
  * Refactored GPU name formatting into shared `formatGPUBaseName` helper to ensure consistent vendor redundancy handling and "unknown" filtering across commands.

## v0.10.5 (2026-05-22)

### 🚀 Features

* `axis chat` and `axis agent` UX improvements:
  * Signal context wiring (Ctrl+C interrupts all modes: single-shot, resume, REPL).
  * `--verbose` flag prints model auto-detection, turn progress, and tool parameters.
  * `--dry-run` flag on `axis agent` skips tool execution while preserving reasoning loop.
  * Cobra output compliance (`--no-color`, redirection) across all chat/agent handlers.
* Placement explain now displays **headroom** (allocatable minus reserved) per candidate.
* New Copilot CLI skill: `.github/copilot/skills/pr-review-responder.yml` — codifies the PR lifecycle workflow (prepare → push → monitor → fix → respond → verify).

### 🔧 Maintenance

* Upgrade `golang.org/x/crypto` v0.51.0 → v0.52.0 to resolve `govulncheck` findings (GO-2026-5013 through GO-2026-5021).

### 📚 Documentation

* Refresh `docs/current-state.md` for v0.10.5 release.

## v0.10.4 (2026-05-20)

### 🔧 Maintenance

* Extend resident-model VRAM probes to llama-server and MLX backends. `LlamaServerDiscoveryScript` now stats the model file to compute `size_vram_mb`; `MLXDiscoveryScript` now queries process RSS to compute `size_vram_mb`. Previously only Ollama populated this field.

### 📊 Observability

* `axis summary` now displays allocatable RAM alongside reserved RAM, making the cluster RAM accounting model explicit to operators. Uses `snap.Summary.TotalAllocatableMB` computed by the reservation overlay.
* `axis status` table now shows **allocatable RAM** as the primary metric (replacing raw "RAM FREE"). When a node carries active reservations, the reserved amount is shown in parentheses (e.g. `6144 MB (1024 reserved)`). Falls back to raw free RAM when the reservation overlay has not been applied.

### 🔧 API & Doctor

* `POST /v2/reservations` now returns `405 Method Not Allowed` instead of `501 Not Implemented`, making the read-only API contract explicit per `docs/decisions/v2-reservations-endpoint.md`.
* `axis doctor` now probes the **Ollama** local AI backend alongside llama-server and MLX, ensuring parity with the primary inference backend used throughout the project.

## v0.10.3 (2026-05-18)

### 🐛 Bug Fixes

* Prefer tool-capable models when auto-selecting for `axis agent` — prevents 400 Bad Request when the alphabetically first installed model (e.g. `gemma3n:e2b`) does not support Ollama tool calling. Falls back to known tool-capable families (llama3.1, qwen3.5, qwen3, etc.) and skips embedding/vision variants (PR #127).

### 🔧 Maintenance

* Extract `state.Maintain()` from `state.Load()` — eliminates repair-on-read side effect, making `Load()` idempotent and preventing silent `state.json` rewrites on every CLI invocation (PR #126).
* Update summary golden files to reflect version bump.

### 📚 Documentation

* Add `docs/roadmap-status.md` — final status of all 53 v9 roadmap items (48 done, 5 Phase G items blocked by evidence discipline).

## v0.10.2 (2026-05-17)

### 🚀 Features

* Daemon health endpoints (`axis daemon status`) with reservation count and last-refresh timestamp.
* Placement ranking 54% faster for 50-node clusters via unified memory caching.

### 📚 Documentation

* Refresh `docs/current-state.md` for v0.10.2 release.

## v0.10.1 (2026-05-06)

### 🚀 Features

* Integrated reservation-ledger-wiring enhancements:
  * Power source detection (AC/battery) for better placement decisions
  * Thermal state monitoring to avoid throttled nodes
  * Thermal zones enumeration for detailed thermal monitoring

### 📚 Documentation

* fac90d9: chore: refresh current-state.md for v0.10.0 release

### 🐛 Bug Fixes

* None in this release

### 🔧 Maintenance

* Version bump to 0.10.1

## v0.10.0 — Operator-honest groundwork: shell safety, reservation ledger, mesh scaffolding

**Shell quoting vulnerability fix (PR #96)**

Remote cleanup traps in `runRemote` used `trap 'rm -f QUOTED_PATH' EXIT`, which
created a nested quoting interaction: `shellescape.Quote` wraps paths in single
quotes, and a single-quoted path containing a single quote produces an unparseable
trap body. Replaced with variable assignment pattern
`_axis_ctx=QUOTED; trap 'rm -f "$_axis_ctx"' EXIT`, which eliminates the nesting
entirely. The heredoc delimiter changed from `EOF` to `AXIS_EOF`. An adversarial
test suite covers paths with spaces, single quotes, dollar signs, backticks,
and semicolons.

**Cobra error handling overhaul (PR #96)**

`os.Exit` and `Fatal` calls in Cobra `RunE` handlers skip Cobra's cleanup. Added
`ExitCodeError` type carrying both an exit code and a user-facing message, with
`errors.As`-based unwrapping. Root command now uses `SilenceErrors`/`SilenceUsage`
to prevent double-printing. All `RunE` handlers in placement, task, agent, and
chat commands converted. `Fatal()` marked as deprecated.

**v0.10.0 groundwork (PRs #94, #95)**

* `POST /v2/batch/place` returns `501 Not Implemented` instead of synthetic `200 OK`
* Reservation accounting fails closed when node capacity is unknown
* Structured safety learned approvals deliberately disabled (program-name-only too broad)
* Mesh gossip remains internal scaffolding; HMAC present, replay protection not enforced
* Dashboard/rendering helpers present but not registered as CLI commands
* Release pipeline and GoReleaser improvements

**AX-005/006/007/024/025 integration (PR #93)**

* Link-local addresses tagged with `scope: "link-local"` instead of silently dropped
* SSH `IdentitiesOnly yes` from config now respected (skips agent, default keys)
* `ssh -G` passes `-F` for correct config file resolution on macOS
* Cached-reads doctrine documented: explicit, operator-facing, no hidden fallbacks
* Daemon staleness threshold configurable (default 5 min)

---

## v0.9.0 — Cortex MCP client, hybrid AI router, VRAM observation

**`axis cortex` MCP client (PR #88)**

New command connects to the AXIS Cortex cluster brain via MCP protocol, supporting
tool discovery, resource listing, and prompt execution. Aligns with FastMCP 3.x
Streamable HTTP protocol. Timeout increased to 45s for recall operations.

**Hybrid AI router (PRs #84–#87)**

Three-phase `axis llm` implementation: provider registry + config + model listing
(Phase 1), semantic reflex classification + `axis llm` command (Phase 2), cloud
provider module with OpenRouter/Groq/Anthropic support + secrets management (Phase 3).
Local model auto-selection when no model is recommended.

**Ollama VRAM observation (PR #76)**

Resident model VRAM usage surfaced in `axis status` output column. Unknown VRAM
shown explicitly rather than silently omitted.

---

## v0.8.0 — Empirical placement arc + multiruntime resident models + doctor AI checks

**Empirical placement arc (PRs #66–#71)**

The v0.8.0 release lands the full empirical placement arc. Prior releases tracked
execution observations but only used them as soft ranking bonuses. v0.8.0 makes
empirical history load-bearing:

* **Per-model observation scoping** (#69): `ObservationScope` now carries a
  `ModelName` field so different models on the same node accumulate independent
  peak-RAM histories. Observation key derivation uses SHA-256 over the base scope
  fields (node, workload class, backend, tool), conditionally extending the hash
  input with model name when known to prevent cross-model contamination while
  preserving existing keys for unscoped observations.

* **MLX resident model detection** (#70): `axis facts` and cluster snapshots now
  include models served by `mlx_lm.server` alongside the existing Ollama collector.
  MLX models are discovered via the `/v1/models` HTTP endpoint and tagged with
  `runtime: mlx`, `source: mlx-lm-api`.

* **Hard `PeakRAMMB` pre-filter** (#71): `FilterCandidates` now excludes any node
  whose freshly-observed `PeakRAMMB` exceeds the node's current allocatable RAM
  before the ranking phase begins. The filter short-circuits on stale or missing
  observations (safe default: allow). `inferenceModelName` is hoisted outside the
  per-node loop to avoid repeating model-name extraction/matching for each node.

**`axis status` resident model display (PR #72)**

`axis status` now renders a **RESIDENT MODELS** table when at least one node has
live resident models. Rows are ordered node-first, then by runtime in canonical
order (ollama → llama.cpp → mlx → apple-foundation-models), with unknown runtimes
sorted alphabetically for deterministic output. Model lists exceeding three entries
are truncated with a `+N more` suffix. Runtime labels are colour-coded (ollama:
green, llama.cpp: yellow, mlx: cyan, apple-fm: green).

**`axis doctor` AI backend health checks (PR #73)**

`axis doctor` now probes local AI backends as advisory checks:

* `llama-server` and `mlx` are probed via the same discovery scripts used by
  `axis facts`, keeping the doctor and fact-collection views consistent.
* Each probe reports installed / running / port / model-count state.
* Probe errors (e.g. `bash: command not found`) surface `stderr` for actionability
  instead of emitting an opaque exit-code message.
* Each backend gets an independent 5-second timeout derived from the command
  context, preventing a slow first probe from starving the second.
* `--strict` flag now also promotes daemon-cache failure to a core failure (existing
  behaviour documented and tested in this release).

**Earlier arc PRs in this series**

* **#66** — Exact-scope execution observations separate from failure memory
* **#67** — `freshObservation` scoping helper and ranking integration
* **#68** — TurboQuant-aware backend grading for long-context placement hints

---

## v0.7.0

See GitHub release notes: <https://github.com/toasterbook88/axis/releases/tag/v0.7.0>
