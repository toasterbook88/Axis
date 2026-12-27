# AXIS Current State

This document is the fastest way to understand what AXIS actually is today.

When this file disagrees with older design docs, trust the live code first, then this file, then the older phase/spec material.

Truth rule: no generated output may present itself as cluster truth unless it is backed by a real snapshot or live probe.

## Generated Facts

Refresh this section with `./hack/refresh-current-state.sh`.

<!-- BEGIN GENERATED CURRENT STATE FACTS -->
- Repo version: `0.36.0`
<!-- END GENERATED CURRENT STATE FACTS -->

## Bounded one-shot evidence

In this source tree, `axis agent -p --evidence-stdin` accepts a JSON question, chunks and optional semantic indices and keep count. The agent combines local BM25 with supplied rankings. Selected excerpts follow the usual inference route and may reach remote models and session logs. See the [input contract](superpowers/specs/2026-12-20-evidence-input-design.md).

## Executive Summary

AXIS is no longer just a read-only Phase 1 fact collector.

The live repo currently contains:

- MCP `list_reservations` uses the same [charge ownership](reservations.md#listing-after-a-rename) for its node filter and global summary. Each entry retains the name recorded at grant time.

- At startup or model selection, `axis agent` and `axis tui` can use a directly observed local serving window or the smallest observed window of an exact model group. An incomplete group is capped at 32768 tokens or a smaller known limit. An explicit `--max-tokens` remains a ceiling. Cross-group fallback can reach a smaller backend and uses the existing provider overflow handling.

- Explicit `axis agent --model` and `axis tui --model` requests that no enabled local catalog entry has (a disabled or cloud entry with that name does not stop it) and that this machine's Ollama does not have can use positively observed configured inference backends without adding a role. Only the requested model is considered; gateway IDs match exactly, endpoint proof uses the viewer-selected URL, and implicit/default, cloud and interactive selection keep their existing precedence. No backend configuration or model lifecycle changes occur.
- A `cluster` agent autonomy mode (`--autonomy cluster`, `/autonomy cluster`) that exposes only `axis_status`, `axis_facts`, `axis_models`, `axis_place` and `axis_reservations`; workspace, git, MCP, `todo` and granted extra tools are hidden and refused at dispatch
- `axis ai route` / MCP `inference_route_explain` upstream checks: for a LiteLLM-style hub on this machine, a listed model must also have an upstream (`/model/info` `api_base`) that answers `GET <api_base>/models` within 2 s and, when its list can say, names the model the hub forwards to it (llama-server and TGI lists cannot), or the hub is skipped (with `--allow-unlisted` an upstream that only fails the name check keeps the hub selectable at confidence 0.55); checks are reported in `upstreams`, and peer hubs or hubs without `/model/info` are reported as not checked
- `axis doctor` Linux service restart-loop check (read-only `systemctl show`, more than 20 restarts and looping now), host-wide daemon counting for the mesh port check, warnings for system units that start an axis daemon outside the user service, and a read-only boot-start check for the installed user service (Linux lingering, macOS automatic login), also printed by `axis daemon service install`; `sudo axis update` restarts the invoking user's service and never starts a root daemon
- Task-attributed VRAM in task history and execution observations (GPU processes in the task's process tree only; 0 means not observed)
- HTTP API request IDs (`X-Request-ID`, accepted or generated, echoed and logged per request), daemon refresh-failure warnings, and a warning when `ssh -G` fails; the API refuses a TCP listener without a token
- Explicit Cortex service addressing through `AXIS_CORTEX_URL`, independent of SSH node identity, with optional `AXIS_CORTEX_QDRANT_URL` for counts. Status exposes the probed endpoint and marks unobserved memory counts with `memories_unknown`; invalid nonempty overrides fail closed. An unset override preserves legacy node-derived addressing
- Session-scoped per-tool agent approvals, shared with sub-agents (an answer to a child's prompt applies to the whole session); external MCP tools display NOT RATED. Private approval events carry the tool-call ID and decision, which can come from the configured autonomy policy
- Streamed OpenAI-style usage requests with a compatibility retry for rejected stream options; usage on choice-bearing chunks is retained and counted once per reply. Private `turn.finished` records include `usage_reported`, with absent counts remaining unknown
- Cache-friendly agent request context: session-start cluster/Git observations accompany the newest user message, today's local date is refreshed per request, and empty user/tool content is normalized for servers that reject it. These changes neither refresh the session-start observations nor guarantee backend cache reuse
- Local `read_file` accepts optional one-based `start_line` and positive `max_lines`. The agent shares half the estimated remaining context across the batch for these reads. Excerpts identify the lines returned and where to continue. A partial long line or a continuation beyond the 1 MiB scan limit is marked explicitly.
- Deferred external MCP schemas in non-cluster agent scopes, discovered with `tool_search` and invoked through existing safety gates with `tool_call`. Built-in tools remain eager by default, except the sub-agent tools (`spawn_subagent`, `check_task`, `list_background_tasks`) and the remote reads (`remote_read_file`, `remote_grep`, `remote_list`), which are deferred in observe, edit and exec. `axis agent --eager-tools` limits eager schemas to permitted names in its allowlist; `--no-defer-tools` takes precedence and sends all permitted schemas eagerly. `/tools` lists both eager and deferred tools. `axis tui` uses default deferral without exposing these flags

- Private bounded `axis agent` session logs: prompts, answers, tool trajectories, reported token usage and outcomes remain local with credential masking, 30-day/1 GiB retention and explicit truncation/omission evidence (`docs/runbooks/agent-session-logs.md`).
- Cluster fact collection for local and remote nodes, including a bounded on-disk weight inventory (`DiskWeights`) distinct from resident/loaded models; Core AI (`.aimodel`) and Core ML (`.mlpackage`, `.mlmodelc`) bundles are recorded whole with kind `unknown` and are never treated as runnable weights by model planning, model resolution, or task context
- Local hardware reports through `axis facts --hardware` (shortcut `-hw`, also under `axis node facts`) on Linux and macOS: component specifications, sampled CPU/disk/network activity, memory and sensor readings, source/time/unit metadata, and explicit unavailable readings. `--watch` retains inventory and refreshes load; JSON emits one report per line and YAML emits separate documents. Hardware collection skips cluster configuration and inference discovery, excludes unique device identifiers, and never invokes sudo. Linux uses procfs/sysfs plus optional hardware utilities; macOS uses native profiler, sysctl, top, and I/O Registry sources. Coverage depends on permissions and device support
- macOS hardware storage reports distinguish `profiler parent` containment from a volume's backing `parent`; backing remains unavailable without explicit captured device identity, and nested provider descriptions keep meaningful names and selected metadata
- Cluster snapshot assembly and advisory placement
- A full-screen `axis tui` workspace that hosts the `axis agent` console in embedded mode (same in-process agent, startup path, approvals and slash commands; transcript drawn in-frame and scrollable) beside a cluster sidebar read from the cached snapshot, with a `ctrl+o` command palette and `ctrl+x` leader keys; `axis tui --dashboard` opens only the dashboard
- The `axis tui` dashboard fits any terminal size (responsive columns, scrolling table, help overlay, ASCII fallback), badges snapshot source and age, shows only observed values (link class, reserved RAM, warnings, partial-probe reasons, node errors), and whose placement wizard uses the exact displayed snapshot, exposes source/freshness, inferred requirements, deterministic rank order, and an explicit advisory/no-execution boundary; missing snapshots render operator-controlled setup and retry steps
- An agentic tool-calling assistant (`axis agent`) that consumes the fact plane (`axis chat` was removed). Default cluster context is the local daemon/disk cache (`LoadCached`); `--live` is an explicit discovery sweep. Cache reads are badged (age, stale, vantage). The transcript console is the default interactive surface on a TTY (approval overlay: `y` yes, `n` no; Enter does not approve); use `--plain` for the legacy line reader, or `--console` to force the console
- A local HTTP API with task execution
- A daemon-backed cached snapshot seam (`axis daemon start` / `axis daemon restart`; `axis serve` remains an alias-style entry for the HTTP API with background refresh)
- Native per-user daemon service install/status/uninstall for launchd and
  systemd, with managed-file ownership checks
- Cache-first `axis status` / `axis cluster status` / `axis task place` / `axis placement explain` inside the 5-minute daemon publication window (`--live` forces a sweep; source and age are always printed)
- Generic local and gateway inference placement derives hardware and context requirements. Explicit Ollama workloads retain their Ollama tool requirement.
- `axis task context` still opts into the daemon cache with `--cached`
- Explicit cached context reads via `axis task context --cached`
- Explicit cache refresh via `axis daemon refresh`
- Explicit cache invalidation via `axis daemon invalidate`
- Content-aware `nodes.yaml`, semantic `state.json`, and `skills.json` watch refreshes in the daemon cache, plus explicit execution-state and long-lived UDP beacon refresh triggers, with refresh-trigger metadata surfaced through daemon health/status
- Validated `nodes.yaml` reloads atomically add, update, and remove configured mesh peers while preserving unrelated learned peers. Invalid or unreadable versions retain the last valid mesh membership and are retried. Mesh transport, enablement, shared-secret, and local-identity changes require a daemon restart.
- Lock-free snapshot publications remain immutable when discovery adds or clears warnings; mutable daemon state uses a separate snapshot copy.
- Cache invalidation fences collections already in flight and serializes persisted snapshot writes, so an older collection cannot restore invalidated memory or disk cache state. A subsequent collection may publish normally; snapshot and metadata reads remain lock-free.
- Typed discovery freshness metadata on live and cached snapshots (`source`, expected/observed window, additive beacon count, completion state, warning)
- Publication evidence on live and daemon-cached snapshots: unique publication ID, assembly source/time, projected cache age, facts observation time/discovery digest, ledger digest/count, and state digest/schema/update time
- A CLI task execution path (`axis task run`)
- A read-only diagnostics + advisory lease MCP server for cluster state, with a per-session cache (`SessionCache`) with a 30s TTL to prevent redundant live discoveries
- In-process snapshot-change hooks on the daemon supporting subscriber callbacks with lock-free dispatch and panic recovery
- Persistent local state in `~/.axis/state.json` and `~/.axis/skills.json`
- Owner-only runtime persistence (`0700` directories, `0600` files), including
  permission tightening for legacy append/lock files when reused
- Recoverable persistence for corrupt local state/skills files via quarantine + warning
- UDP beacon-based node discovery inside the live snapshot pipeline
- Per-run execution context files instead of shared temp-path injection
- Stateful placement ranking with reservation subtraction, GPU capability scoring (VRAM/vendor/backend match), and full multi-tool enforcement
- Live and cached read paths that both overlay reservations before placement/context generation
- Reachable routes stay visible when capacity is unavailable. Partial observations and conflicting names or stable IDs contribute no RAM or GPUs to cluster totals. Task placement and new snapshot-backed reservations exclude those rows. A node's `capacity_conflict` explains an identity exclusion. Existing charges follow the sole verified owner or stay with the original name until identity recovers.
- Direct core observations expire at 90 seconds. Shorter lease windows also apply to the underlying measurement. Missing or future source times cannot authorize ordinary snapshot-backed grants. A node's `capacity_unavailable` explains a source exclusion. Direct runtime findings carry `runtime_evidence` and expire at 120 seconds. Refreshing a cache entry does not extend either deadline.
- An internal isolated issuer supports disposable ordinary RAM trials with a prequalified private store. Recovery keeps charges until explicit release and requires a new observation before granting. No CLI or service enables this mode. It does not qualify a managed or mixed-writer deployment.
- Automatic grant retries remain disabled. A package-private [local pilot](reservations.md#local-recovery-trial) tests at most one same-pair resend during the original call. Restart recovery only observes the issuer.
- Only that trial offers prepared HTTP grants and read-only status by physical lease ID after restart. Ordinary IDs are single-use. Preserve the standalone `ledger.json.lock` with its ledger. Both histories stop at 65,536 fingerprints. See [reservation recovery](reservations.md#single-use-ids-and-lost-replies) before handling a lost reply.
- Placement and guarded execution share the reservation budget: an explicit
  `memory_request_mb`, or minimum RAM plus 1024MB. Nodes whose observed
  reservable pool cannot cover existing reservations plus the request are
  excluded before ranking, with the same reasons in placement and explanation
  output. This read-only check does not acquire a lease or replace execution's
  live-memory, liveness, configuration, and ledger checks.
- Observed stable node identity when the host exposes it (`machine-id` on Linux, platform UUID on macOS), with locality preferring explicit identity before hostname/address fallback
- `axis init` automatically seeds that observed local stable identity into new configurations
- `axis init --generate`: a read-only report that proposes `nodes.yaml` additions from `tailscale status --json` (ready-to-paste YAML, offline, skipped and not-seen lists; proposed hostnames checked through `ssh -G` and DNS); it never writes `nodes.yaml` (`docs/superpowers/specs/2026-10-31-nodes-yaml-generate-design.md`)
- Optional `nodes.yaml` `stable_id` seeds and identity-aware UDP beacon dedupe so configured nodes survive hostname/IP drift without overriding observed truth
- Real load-average data in facts, snapshots, and execution context
- TurboQuant-aware backend grading (`mlx`, `llama.cpp`) with detected vs probe-verified states and long-context placement hints
- TurboQuant-aware execution hints: `task run` and `/run` now export `AXIS_TURBOQUANT_*` env vars, with additive `llama.cpp` flag injection only after probe-visible `--ctx-size` support
- Probe-verified Apple Foundation Models capability on eligible local and remote Apple Silicon hosts running macOS 26 or later, read without generating (`SystemLanguageModel` availability with its reason, `contextSize`, and on macOS 27 the variant and capabilities, plus Private Cloud Compute availability, `contextSize`, capabilities, and quota; a probe timeout is unknown, not unavailable), surfaced in node facts/snapshots and as an `apple-foundation-models` tool, with actual model execution available only through the explicit guarded execution path
- Additive unified-memory and runtime-pressure metadata in facts (`memory_topology`, `memory_class`, `pressure_source`, `pressure_stall_10`) when the host exposes it
- Resident-model truth in node facts via `resident_models`, populated from Ollama `/api/ps` and process/endpoint observations for llama.cpp and MLX; a keyed llama.cpp server can expose public health without model-name or context metadata
- Model catalog through `axis model catalog`, `GET /v2/models`, and the MCP `model_catalog` tool: one entry per model per node, residents merged with installed Ollama models, each with state (`loaded` from a load signal: Ollama `/api/ps`, a llama.cpp process's `-m` plus a 200 from its public `/health`, or Apple `SystemLanguageModel.availability == .available`; for compatibility, an Ollama or llama.cpp resident with no collector state — from an older collector, or a llama.cpp host without `curl` — is also shown as `loaded` from the running process alone; `loading` on llama.cpp `/health` 503; `listed` when a server names a model without a load signal, including the MLX server's command-line model; `down` when the process is seen but its endpoint is silent; `installed` otherwise), the served context where the runtime states it (llama.cpp `/props` `n_ctx`, Apple `contextSize`), locality (on-node, cloud-proxy, or unknown), and capabilities as the node itself reported them; nodes the snapshot could not observe are listed with their reason. Model servers the dedicated probes do not cover (vLLM, LM Studio, a proxy, a second Ollama) come from a bounded loopback-listener sweep (`local_endpoints` in node facts: default allowlist of model ports/processes plus ports declared in the swept node's `ai.yaml`, at most 32 ports and 8 s, Ollama `/api/tags` or OpenAI-compatible `/v1/models`; port 3000 is denied unless explicitly included, and `AXIS_ENDPOINT_SWEEP=full|off` selects broad or disabled mode; reserved non-HTTP service ports such as SSH, SMB and databases are never dialed and are listed as `skipped_reserved`, OS ephemeral-range listeners without a model-server process name are counted in `skipped_ephemeral`, non-allowlisted listeners are counted without listing port numbers, and explicitly excluded ports are reported; a whole-sweep result is cached on the swept node for 15 minutes by default and invalidated when its port/inode set changes, while negative per-port results remain cached for up to 24 h): an endpoint that names models is confirmed and its models are `listed`, never `loaded`, with locality unknown unless the listener's process name matches the engine it claims; listeners that need auth, name no model, or mirror the node's own Ollama stay candidates that the catalog never reads. `axis agent` `/models` and startup selection read the same catalog, resolve a route only for the model selected (listed address, node name, then an SSH tunnel), and check that an implicit startup default answers before using it
- Canonical read-only model-instance inventory through `axis model list` and `axis model inspect <instance-id>`. These commands read the bound daemon publication by default and require `--live` for a fresh cluster collection; output preserves source, publication ID, snapshot/node observation times, node status, and warnings rather than inventing process ownership or endpoint data
- Linux `axis model apply` submits the exact plan, signed decision and detached signature to the protected local target controller when provisioned. On a partial result the CLI reports the last stage it can match to the submitted decision. For a started result it also checks the native invocation, executable, artifact, arguments and device environment against the plan. Readiness and routing require separate evidence. Standard AXIS installation does not activate this controller. It needs a qualified gateway adapter and canonical reservation writer set. The target journal can retain a first-create canary intent, prepared receipt and confirmed gateway closure. That path requires a separately enrolled gateway authority and a provisioned permanent store lock.
- Linux `axis model managed-serve` is the hidden root-only command that composes that controller (`--config`, optional `--check`). `--check` validates the configuration and builds the controller through the applier, and opens no socket. Production activation is blocked on the ledger writer set. `BindManagedLedger` admits one ledger and one lock, and the site must separately qualify all writers and exclude out-of-band writes. The Linux daemon unit sets `PATH` and does not set `AXIS_HOME`, so the user daemon writes its ledger in that user's home while the managed lock is mode `0600` in a directory group and other cannot write. A root service and that user daemon cannot share one ledger. Until a separate spec for that writer set is implemented and qualified, `axis model managed-serve` must not be enabled on any real node. The only run is the disposable-VM qualification, where every writer is the service.
- File-based `axis model plan` excludes Ollama inventory from native candidates. A resolved path earns locality only on an exact match. An explicit model spec can disambiguate formats at the same path. For different file sizes in the same format, use a distinct path or select a target explicitly. Give a file path without directory suffixes, `..` components or leading or trailing whitespace. Before launching `llama-server`, `axis model start` checks for a regular file and the four GGUF magic bytes on the target. This check cannot detect a truncated payload.
- Resident memory facts preserve their measurement domains: llama.cpp model-file stat is `weight_size_mb`, MLX process RSS is `size_ram_mb`, and `size_vram_mb` is populated only from runtime-reported accelerator memory. A supervised `llama-server` remains discoverable from its running process even when its absolute executable path is outside the collector's login `PATH`
- Pressure-aware heavy-task filtering that avoids nodes under critical Linux PSI / Darwin VM pressure signals
- Storage class detection (nvme/ssd/hdd) with HDD penalty for heavy inference tasks
- Battery and thermal probing: nodes below 20% battery or under serious/critical thermal throttle are disqualified for heavy inference
- Network topology enrichment: interface name, CIDR subnet (including remote Darwin IPv4 netmasks and IPv6 prefix lengths), and heuristic speed class (wireguard, tailscale, netbird, thunderbolt, wifi, gigabit, etc.)
- Snapshot vantage metadata naming the collecting host, cloned through reservation overlays. `axis summary` renders vantage-labeled reachability (`vantage → node` network class and SSH handshake duration) and does not draw node-to-node edges from subnet equality
- Exact-scope execution observations in persisted local state, separate from failure memory, with mandatory wall time and best-effort RAM/VRAM peaks when directly observed; when a non-empty model name is known, observation scopes are keyed per model so different models on the same node accumulate independent empirical histories, and when no model name is known they intentionally fall back to the legacy non-model key for backward compatibility
- Hard empirical filter in placement: nodes whose freshly-observed `ObservedRSSMB` exceeds current allocatable RAM are excluded from `FilterCandidates` before ranking begins
- Text `axis status` names the collection observer. Compare trusted same-roster exports from `axis status --cached-only --format json` with `axis status --cached-only --peer-status peer.json` (up to eight files, no watch). Both observers need stable IDs. Rows match by configured name only. A disagreement means complete and unreachable observations within five minutes, possibly at different times. It establishes neither path failure nor downtime. Missing, stale, future or partial observations count as unknown. Treat exported files as private inventory.
- `axis status` renders a RESIDENT MODELS table showing which models are live on each node, grouped by runtime (ollama, llama.cpp, mlx, apple-foundation-models), with stable canonical ordering and `+N more` truncation for wide lists
- `axis doctor` "Disk space" check, from the daemon snapshot it already loads: warns for each node whose root volume has under 10% free (the kubelet's default eviction threshold), "critically low" under 3%, judged so that the collectors' whole-GiB rounding cannot raise a false warning; names nodes without disk facts; advisory only, so it never changes the exit code, `--strict` included
- `axis doctor` probes local AI backends (llama-server and MLX) and configured `~/.axis/ai.yaml` HTTP backends as advisory checks; skipped ai.yaml probes (overall budget spent) warn without a repair Fix; probe errors surface stderr for actionability without blocking core SSH/config checks
- Doctor's HTTP MCP probes resolve and validate the exact addresses they dial under the endpoint context, preventing DNS rebinding and including DNS in the five-second timeout. Explicit internal-host allowlists remain supported. Probes connect directly rather than through environment proxies, preserve the configured Host/TLS identity and headers, and follow only same-origin redirects with a ten-redirect limit; their results establish listener reachability, not MCP protocol readiness
- Explicit llama-server start rejects any observed resident GPU occupancy with a `gpu_occupied` receipt before launching. The argv does not isolate devices, so `--main-gpu` cannot bypass that refusal, even when another GPU appears unused. This conservative policy also refuses sharing that might fit in VRAM. Missing GPU-index observations do not establish occupancy; CPU models on distinct ports remain permitted
- `axis doctor` reports daemon ownership observationally: duplicate daemons serving one address (`fail`), a daemon running a deleted executable inode (`fail`), a daemon not started by its own systemd service, judged from its cgroup (`warn`, Linux), socket state at `api.DefaultAddr()` — live, stale file, non-socket squatter, missing, and whether the `<addr>.lock` guard is held — and mesh UDP port contention (`warn`). Doctor never kills a process, unlinks a socket, or takes the ownership lock
- Tombstone immune system: task+node crash history with exponential back-off (24h–7d), automatic placement exclusion, and manual override via ClearTombstone
- Real Git-aware task routing via tool inference, built-in scripts, and repo-analysis workflows
- Protected `main` requires an up-to-date branch, resolved conversations and three checks as of 2026-12-26 (`Test & Build`, `Independent gates`, `govulncheck`). Merges use squash only. GitHub requires zero approving reviews. Agents still need maintainer authorization for the specific PR. Check the [live requirements](runbooks/workflows-and-grok-gate.md#operator-helper-local-not-a-check) before merging.
- Lightweight security automation via Dependabot, `govulncheck`, `SECURITY.md`, and enabled GitHub private vulnerability reporting / automated security fixes
- Shell-quoting-safe remote cleanup traps: variable assignment pattern (`_axis_ctx=QUOTED; trap 'rm -f "$_axis_ctx"' EXIT`) eliminates nested quoting interaction; adversarial test suite covers spaces, quotes, dollar signs, backticks, semicolons
- `ExitCodeError` type for Cobra `RunE` handlers: exit codes propagate through Cobra without calling `os.Exit` directly; `SilenceErrors`/`SilenceUsage` on root command prevents double-printing
- `axis serve` starts `internal/mesh/` watching when discovery is enabled (the default). Only current configured routes can receive gossip. A failed reload suspends sends until validation succeeds. Learned peers remain visible through `axis mesh`, daemon `/mesh`, and API `/v2/mesh`.
- The `internal/reservation/` ledger backs guarded execution, snapshot overlays, `axis reservations`, agent inspection, and API `/v2/reservations`. New ordinary reservations accept RAM only. Omit `vram_mb` or set it to zero. Existing VRAM charges remain accounted for. Managed claims still require device evidence. The MCP lease tool observes capacity before locking and checks its age again at admission.
- `internal/capability/` is live as a record only: `axis capability` keeps an evidence-backed level (`unproven`, `advisory`, `supervised`, `trusted`) per capability in a hash-chained journal under `~/.axis/capability/`; only passes from Axis's own checkers (`axis capability check`: `facts.hardware` and `facts.gpu`, on this machine or with `--node`/`--all-nodes` against the published snapshot through AXIS SSH) count toward promotion, every failure counts (only checker failures can be critical), promotion needs the streak to cover `min_span` (default 6h) with no machine whose last check failed, stops at an operator-set ceiling (an operator can resolve one machine's open failure with `axis capability resolve`), and `axis capability verify` replays the journal against the state; no AXIS surface reads a level to allow or refuse an action
- `internal/safety/structured.go` is included in default builds and used by both `safety.Check` and guarded execution; learned approvals remain disabled
- `internal/api/v2.go` serves active read, reservation, and mesh routes; the sole remaining v2 stub observed is `GET /v2/history` → 501 (“execution history wiring pending”)
- `IMPROVEMENTS.md` is historical scaffolding notes (many items now live); trust this file and live code over its 501 table
- `STRUCTURE.md` documents package layout; some “NEW/scaffolded” markers lag live wiring
- Unified MCP client (`axis mcp client`) with per-server connection caching, retry, batch execution, interactive REPL, placement-aware auto-routing, and progress notifications
- `axis agent` asks before every external MCP tool call, in every autonomy mode and with `--auto-approve`, unless `nodes.yaml` lists that tool by exact name under `mcp_servers.<server>.auto_approve_tools`; a server's tool names, descriptions and annotations never grant auto-approval
- `axis agent` offers `consult_model` in observe, edit, and exec when it installed a seat resolver; a registry with no resolver, including a child agent, does not advertise it, and installing the resolver refreshes the stored tool list. One call asks one configured model, by the same id or name `/model` already lists, and returns that text. The driver model stays in place. The seat receives no tools. A seat on another node is reached through the listed address, the node name, or an SSH tunnel that closes when the consult ends, and the driver's tunnel is untouched. The first call asks the operator, including under edit, full, and `--auto-approve`; an always answer covers later calls that see it, and two calls dispatched together may both ask. A call waiting for the same seat returns `context.Canceled` when its context ends. Cluster scope does not offer the tool. An unknown, disabled, empty, or ambiguous seat is an error that names the seat and does not tell the driver to pull a model. A reached Ollama seat does not start the daemon. A seat error that contains pull or `ollama serve` is reported as not answering and does not contain that text. The driver client still auto-starts
- Under `--autonomy full`, `axis agent` still asks before a shell command or `axis_run_task` that a specific safety rule flags (safety rules marked `AskAlways`: git push, curl/wget uploads, service start/stop, `ollama run`/`pull`, SSH with host-key checking off, git or file changes inside `node_modules`); they score 75, and guarded-execution results carry `dumb_score` 75 and the rule's reason in `block_reason` (not blocked) for them; the MCP `verify_execution_safety` `matched_rule` names that rule. Git rules see the subcommand after git's global options (`git -C <repo> push` asks). Unknown commands keep auto-approving, and command wrappers (`env`, `sh -c`, …) are not looked through
- `axis model dependencies <id> [--format json]` finds exact references in local AI roles and wire or runtime bindings, including disabled routes. It reports field names and lines. Unreadable or unsupported input is unobserved. This scan excludes agent defaults, other applications and active use and cannot authorize retirement.
- `axis model compare FILE` [compares placements offline](runbooks/model-comparison.md) using an explicit workload, candidate profiles, observations and optional timing samples. Group results are benchmark-only.
- `axis model plan --intent <file>` selects an engine profile from approved workload evidence, a current daemon publication, and persisted reservations. The [engine intent runbook](runbooks/engine-intent.md) documents inputs and outcomes.
- `axis model launch-manifest --plan <file> --target <file>` prints the managed launch manifest and its digests for operator review. It reads the two files only: no process, state, daemon or gateway. See the [engine intent runbook](runbooks/engine-intent.md).
- `axis model managed-guard -- <activation-socket> <effect-id>` is a hidden Linux child command that systemd runs inside a managed unit. It skips ordinary AXIS startup, asks the activation broker to authorize one scheduled effect, and then executes the approved engine. Operators do not run it.
- `axis agent -p --gateway https://models.example.com --model <id> "instruction"` lists advertised aliases and sends one completion through the explicit HTTPS gateway. It uses the system trust store and optional `AXIS_GATEWAY_API_KEY`. It skips cluster and agent setup, including tools and history. See [machine output](machine-output.md) for its output and exit codes.
- `axis agent -p` reports how a run ended through its exit code: `0` answered, `8` stopped at the `--max-turns` ceiling without a final answer, `9` needs input (a step needed an approval a piped run cannot give, whether or not the model went on to answer), `4` failed. `--format json` (with `-p` only) writes one `axis.output/v1` document to stdout and sends the streamed text to stderr; see `docs/machine-output.md`. A positional one-shot without `-p` keeps its output contract and exits the same way for an answer (`0`), the ceiling (`8`) and a failure (`4`); it asks on stdin, so it never exits `9`
- `axis agent` can delegate to sub-agents in observe, edit and exec (not cluster): `spawn_subagent`, `check_task` and `list_background_tasks` load through `tool_search`, as do the bounded remote reads `remote_read_file`, `remote_grep` and `remote_list`, so an observe session can read files on any node in `nodes.yaml`. A child gets the session's scope at spawn and never more, follows the operator down when `/autonomy` is lowered, and asks through the root's single approval prompt; an async child cannot ask and reports what needs approval instead. Its node is set by the parent, named in the brief, or suggested by placement for a workload-shaped brief, and every spawn returns a receipt line naming the node, the rule that picked it, scope, depth, `max_turns` and the outcome. Depth is capped at 2 and six sub-agents run at once per session. A child's own async tasks fold into its answer. Ending the session (`-p`, a one-shot, the REPL, the console or `axis tui`) cancels running sub-agents and prints one line on stderr naming them; their tasks end `cancelled`
- Interactive console prompts with a deadline reserve 40% of the remaining time at entry, capped at two minutes. After at least one tool round, the next round in that interval or the last allowed round requests a concise answer without tools. It limits tool results on that request to at most 24 KiB in total. A running batch may still exhaust the deadline. Plain and one-shot modes keep their existing behavior.
- Interactive `axis agent` and `axis tui` show counts of successful and failed tool calls when the runner returns a deadline error after observing tool results. The counts include forwarded child calls. They describe progress only. The console preserves partial text and does not retry the turn.
- `axis agent` appends private, bounded daily JSONL session logs beneath `~/.axis/logs` for interactive and one-shot runs. Logging failures do not fail a turn, and one-shot runs do not overwrite `agent-history.json`; only the interactive REPL/console saves the resume file. See `docs/runbooks/agent-session-logs.md` for captured fields, redaction, retention and storage limits.

The core observation pipeline is reasonably clean. The execution and chat surfaces are where most of the risk now lives.

For local llama-server instances, readiness and query access are separate.
The CLI checks process ownership and public health for readiness. It binds
authenticated queries to a single configured local backend. See
[direct llama-server queries](runbooks/ai-config.md#direct-llama-server-queries).

## Command Surface

Top-level commands currently registered in the binary:

| Command | Purpose | Notes |
| --- | --- | --- |
| `axis` (no arguments) | Open the agent on an interactive terminal | Uses the start screen and bounded background startup with default flags; piped and non-TTY invocations print help. `axis tui` opens the full-screen workspace |
| `axis version` | Print version | Shows the compiled AXIS version plus commit, build date, go version, and platform |
| `axis facts` | Collect local facts | Human text by default; `--format json\|yaml` for machines |
| `axis status` | Collect cluster snapshot | Cache-first inside the 5-minute daemon publication window; prints source and age; `--live` sweeps; `--format json` emits `axis.output/v1` with prior `{source,age,snapshot}` under `data`; YAML stays unwrapped; `--cached-only` fails closed when missing or stale |
| `axis task place` | Advisory placement | Cache-first inside the 5-minute window; prints source and age; `--live` sweeps; `--objective capacity\|spread\|headroom\|fastest` (default capacity); `--os` and `--arch` are hard filters; `--format json` emits `axis.output/v1` with prior decision payload under `data` (no-fit exits 3 after writing the body) |
| `axis placement explain` | Detailed placement breakdown | Cache-first inside the 5-minute window; prints source and age; `--live` sweeps; `--objective capacity\|spread\|headroom\|fastest` (default capacity); `--os` and `--arch` are hard filters; JSON wraps in `explanation` and includes source and age |
| `axis profile match` | Workload class inference | Shows which workload class and requirements an intent maps to; no cluster snapshot needed; `--format text\|json\|yaml` |
| `axis task context` | Emit compact context block | Helper for external agents; live-sweeps unless `--cached` / `--cached-only` (no `--live`); `--format json` emits `axis.output/v1`; see `docs/runbooks/external-agent-substrate.md` |
| `axis task run` | Execute on selected node | TTY-aware confirmation prompt; safety-blocked shows `SAFETY BLOCKED`; `--script` or `--exec` required |
| `axis tui` | Full-screen agent workspace and cluster dashboard | Agent is the `axis agent` console embedded (advisory); sidebar and dashboard read the daemon-cache-first snapshot with source and age badges; values the snapshot lacks render as "not observed"; placement preview scores the displayed snapshot and remains advisory |
| `axis daemon start` | Start daemon HTTP API | Alias for `axis serve`; `--addr` and `--refresh` flags |
| `axis daemon invalidate` | Clear local daemon cache | Explicit operator-controlled cache invalidation |
| `axis daemon refresh` | Refresh local daemon cache now | Explicit operator-controlled cache refresh |
| `axis daemon status` | Inspect daemon freshness | Emits one `axis.output/v1` JSON envelope with structured state and warnings |
| `axis daemon restart` | Restart daemon | Replace the local listener as an unmanaged recovery/development process |
| `axis daemon service install\|status\|uninstall` | Manage daemon persistence | Supervise the user daemon through launchd or systemd without overwriting foreign service files |
| `axis chat` | Removed | Prints `use: axis agent` |
| `axis agent` | Agentic tool-calling assistant | Scoped tools with guarded `run_shell` / `axis_run_task`; external MCP schemas deferred by default through `tool_search` / `tool_call`; `--eager-tools` selects eager permitted tools; `--no-defer-tools` makes all permitted tools eager; injects nearest `AXIS_AGENT.md` (preferred) or `AGENTS.md` into the system prompt; `--auto-approve` for safe commands; `--system` appends to system prompt |
| `axis llm` | Removed | Prints `use: axis ai route` |
| `axis model catalog` | Every observed model per node | Loaded and installed, state/locality/capabilities, unobserved nodes named; daemon cache by default, `--live` explicit; text, JSON, and YAML output |
| `axis model list\|inspect` | Inspect resident model instances | Daemon cache by default; `--live` explicitly performs a fresh cluster collection; text, JSON, and YAML output |
| `axis model start\|stop` | Manage llama-server, Ollama, and MLX | `axis model start <model>` picks one complete node that already has the runtime and prints that choice. Explicit llama-server start still requires a node, a port, and a weight path on an observed local volume. MLX start still requires a node, a port, and a local model directory. A pinned Ollama load or unload still requires a node and a model name. For MLX, "started" means the server process is running and `/v1/models` responds; upstream mlx-lm loads weights on demand, so HTTP readiness does not guarantee weights are fully loaded |
| `axis model managed-serve` | Hidden Linux root service for the protected target controller | Refuses a caller whose effective uid is not 0. `--check` validates configuration and composition and opens no socket. Production activation is blocked until one qualified ledger writer set exists: the Linux daemon unit sets no `AXIS_HOME`, so a root service and the user daemon cannot share one ledger. The only authorized run is the disposable-VM qualification, where every writer is the service. It must not be enabled on any real node before that qualification. |
| `axis cluster` | Fleet snapshot | `status` (cache-first for 5 minutes; `--live` sweeps), `summary` |
| `axis node` | This machine | `facts` (localhost). Root `axis facts` still works |

| `axis cortex` | Optional MCP client for a coordination service | Subcommands: `events`, `recall`, `status`; dials `AXIS_CORTEX_URL` or a role: cortex node |
| `axis mcp serve` | Start MCP server (read-only diagnostics + advisory leases) | `stdio` (default) or Streamable HTTP (`/mcp` via `--transport http`, which requires `--token-env` even on loopback; a non-loopback bind also requires `--allow-insecure-http` because the listener is cleartext); `--cache-addr` defaults to the local daemon address (`api.DefaultAddr()`, the `~/.axis/axis.sock` Unix socket) and accepts an explicit Unix socket path or `host:port`, matching `axis daemon` and `axis status` |
| `axis mcp client` | Unified MCP client | Subcommands: `list`, `tools`, `call`, `resources`, `read`, `prompts`, `get-prompt`, `search`, `batch`, `interactive`. Per-connection caching (60s TTL), retry with exponential backoff, placement-aware `--auto-route`, progress notifications, and REPL with 10 commands |
| `axis serve` | Start local HTTP API | Includes execution surface |
| `axis update` | Self-update binary | `--check` compares CLI, daemon, file and shadow revisions. The default selects the running install, `--path` selects one and `--all` includes known shadows. Verify clean tagged builds, platform, package ownership and archive checksum before replacement. Protect unverified builds. Automatic restart requires a clean tagged daemon, a replaced executable and verified listener ownership. Check the new process and readiness before reporting success. See [update limits](../README.md#update-roll-back-uninstall). |
| `axis context show\|clear` | Inspect or clear placement memory | Uses persisted state |
| `axis scripts list` | List built-in scripts | Registry includes destructive scripts |
| `axis skills` | Show learned skills | Uses persisted skill store |
| `axis doctor` | Validate config, SSH, daemon health/ownership, and AI backends | Checks config, TCP probes per node, daemon status; reports daemon process count, executable liveness, whether a service supervises the daemon, socket ownership, mesh UDP contention, and whether the user service starts at boot or only at login; probes llama-server, MLX, and configured ai.yaml HTTP backends as advisory checks; `--strict` promotes daemon failure to core |
| `axis completion` | Generate shell completions | bash/zsh/fish/powershell |
| `axis terminal` | Read-only cross-machine Herdr terminal awareness | Subcommands: `list`, `status`, `read`; SSH pull over existing transport (`--local` for direct Unix socket); default-deny host opt-in via `~/.axis/terminals.yaml` and independent `~/.axis/terminals-cache.json` |

## Package Map

| Package | Role | Current Maturity |
| --- | --- | --- |
| `internal/ui` | Terminal output: colors, tables, spinners, errors, help templates | Well-tested; auto-disables on non-TTY or `NO_COLOR` |
| `internal/buildinfo` | Version, commit, date, go version for ldflags injection | Small, stable |
| `cmd/axis` | CLI entrypoint and command wiring | Broad surface area, mixed behavior, low command-level coverage |
| `internal/config` | Load and validate `~/.axis/nodes.yaml` | Small, stable, and now rejects unknown YAML fields so config typos fail fast |
| `internal/facts` | Local/remote hardware + tool collection | Local RAM/disk parsing is less brittle now; remote collection is still round-trip heavy, and both local and remote paths can now probe-verify Apple Foundation Models on eligible Macs in addition to TurboQuant/backend metadata |
| `internal/discovery` | Fan-out discovery and UDP beacons | Node ordering is stabilized, live discovery now emits typed freshness metadata for the bounded beacon window, and the daemon cache has a long-lived beacon watcher for event-driven refreshes |
| `internal/snapshot` | Build `ClusterSnapshot` | Best-tested package in the repo |
| `internal/publication` | Build snapshot publication evidence | Internal-only helper that fingerprints the pre-overlay facts, frozen ledger entry set, and state input without claiming cross-store transactional coherence |
| `internal/repairs` | Emit authority maintenance receipts | Internal-only structured slog helper; receipts are emitted only after state or ledger cleanup persists and never drive reconciliation |
| `internal/daemon` | Background snapshot refresh and cache metadata | Small, explicit seam; now powers cached reads, invalidate, reservation-aware snapshot views, trigger-aware refresh metadata, and cached discovery-freshness exposure for config/state/skills, execution events, and long-lived discovery beacons |
| `internal/models` | Shared types and locality helpers | Types are fine; locality now prefers observed stable identity, then hostname/address matches, over logical names |
| `internal/modelinventory` | Canonical resident-model inventory projection | Internal-only deterministic projection of snapshot resident facts; preserves authority metadata and makes no process-ownership or endpoint claims |
| `internal/placement` | Requirement inference, filter, rank, select | High unit coverage; default `capacity` ranking (allocatable-RAM-first), explicit `spread` (resulting reservation-share stddev), explicit `headroom` (`post_placement_ram`), explicit `fastest` (fresh successful exact-scope wall time on every feasible node, else a stated degradation to `capacity`), and `--os`/`--arch` feasibility filters, fresh exact-scope empirical preferences (keyed per model name), hard `ObservedRSSMB` pre-filter, resident-model locality, reservations, GPU preference, multi-tool requirements, TurboQuant-aware long-context hints, unified-memory bonuses, critical-pressure heavy-task filtering, and verified Apple Foundation Models qualification across local and remote nodes (with local node preference) are now live |
| `internal/state` | Persist placement memory | Explicit acquire/release is live and tested; state now also stores exact-scope execution observations separately from failure memory |
| `internal/knowledge` | Build execution context blob | Load-aware, nil-safe, and now heavily covered |
| `internal/scripts` | Built-in task scripts | Useful; `jq` prerequisites are now modeled explicitly, but broader shell assumptions are still under-modeled |
| Git-oriented execution surfaces | Repo analysis, status, and review helpers | Promising lane; useful already, but should become more explicit and first-class |
| `internal/skills` | Learned skills/failures | Persists state, now recovers from corrupt JSON, but semantic validation is still light |
| `internal/safety` | Execution blocker + structured command analysis | Heuristic blocker and structured evaluator are both live on the guarded-execution path (`safety.Check` → `NewEvaluator`/`Evaluate`); learned approvals remain disabled |
| `internal/transport` | SSH execution layer | Respects OpenSSH-resolved identities and known_hosts paths; refuses hosts whose SSH config sets `ProxyJump` or `ProxyCommand` (typed error, no dial; `docs/superpowers/specs/2026-11-01-ssh-proxy-directives-design.md`); reads the system-wide `ssh_config` when `$HOME` is the `/etc/passwd` home and passes `-F ~/.ssh/config` otherwise or after a failed run (`docs/superpowers/specs/2026-11-01-ssh-config-system-file-design.md`); `ProxyCommand` is refused because it would run a command to carry the connection, while `Match exec` is not refused: `ssh -G` runs those commands while resolving, as the operator's own `ssh` does, from the user file with or without `-F` and from the system file whenever it is read (since `dda57670`; observed with OpenSSH 9.6p1); successful multipath routes are revalidated from a bounded process cache, with aggregate reuse/fan-out/failure counters exposed in daemon metadata |
| `internal/api` | Local HTTP API and execution surface | High-risk surface, now above the v1 coverage gate with injectable execution seams |
| `internal/mcp` | MCP diagnostics and advisory leases | 24 read-only diagnostics share the live runtime path; 3 advisory lease primitives remain subordinate to observed state |
| `internal/mcpclient` | Unified MCP client library | Connection pooling, per-server caching (60s TTL), retry with exponential backoff, progress notifications, placement-aware routing, batch execution, and metrics collection; powers `axis mcp client` |
| `internal/persist` | Corrupt-file recovery helpers | Small helper package used for quarantine + warning recovery |
| `internal/runtimectx` | Unified live runtime loader | Centralizes config + discovery + overlay + warning assembly for live reads |
| `internal/chat` | Structured /api/chat client | Rolling context window, system prompt builder, model catalog |
| `internal/agent` | Tool-calling agent loop | Read-only tools (status, facts, place) + safety-gated shell with adversarial tests |
| `internal/mesh` | Gossip peer discovery | Live optional daemon path started by `axis serve`; HMAC-SHA256 auth, 5-state lifecycle, `axis mesh` / `axis daemon mesh` diagnostics, and HTTP `/mesh` / `/v2/mesh` exposure |
| `internal/reservation` | Double-entry reservation ledger | Live authority for guarded execution reserve/release, snapshot overlays, `axis reservations` list/inspect/release/doctor, and the `/v2/reservations` CRUD/heartbeat API |
| `internal/workload` | Workload profile matching | Powers `axis profile match`; deterministic class inference for 8 workload classes |
| `internal/llmrouter` | Hybrid AI model routing | Powers `axis ai backends|roles|route`; local/cloud provider registry with semantic reflex classification |
| `internal/cortex` | Optional MCP client for a coordination service | Powers `axis cortex`; FastMCP 3.x Streamable HTTP; no server in-tree |
| `internal/terminals` | Read-only cross-machine Herdr terminal awareness | Experimental Layer 2 service over local Herdr Unix sockets and existing SSH transport; default-deny `~/.axis/terminals.yaml` opt-in, best-effort redaction, post-read identity recheck, and node-bound `~/.axis/terminals-cache.json` isolated from `ClusterSnapshot` |

## Verification Snapshot

Refresh this section with `./hack/refresh-current-state.sh`.

<!-- BEGIN GENERATED CURRENT STATE VERIFICATION -->
- `make test` -> passes
- `make test-race` -> passes
- `go build -buildvcs=false ./...` -> passes
- `make coverage` -> passes
  - Coverage gates:
    - `./hack/coverage-check.sh`
    - `coverage gate passed: internal/knowledge 100.0% >= 90.0%`
    - `coverage gate passed: internal/api 79.4% >= 65.0%`
    - `coverage gate passed: internal/mcp 83.4% >= 70.0%`
    - `coverage gate passed: internal/ui 91.7% >= 80.0%`
    - `coverage gate passed: total 79.9% >= 65.0%`
<!-- END GENERATED CURRENT STATE VERIFICATION -->

## Degraded-State Matrix

These are the operator-facing degraded-state contracts currently locked in by tests:

| Condition | CLI contract | API contract | MCP contract | Recovery action |
| --- | --- | --- | --- | --- |
| Corrupt `~/.axis/state.json` | `axis context show` warns on stderr and still emits valid JSON | live reads continue; state warning is included in snapshot warnings | `placement_decision` prepends a state warning to reasoning | file is quarantined to `.corrupt-*`; empty in-memory state becomes authoritative until next write |
| Corrupt `~/.axis/skills.json` | `axis skills` warns on stderr and still emits valid JSON | live reads continue; skills warning is included in snapshot warnings | `placement_decision` prepends a skills warning to reasoning | file is quarantined to `.corrupt-*`; empty in-memory skills store becomes authoritative until next write |

The key point is that local persistence is treated as recoverable operator memory, not hard cluster truth.

## Reality Check

Areas where the live repo has moved past the older docs/specs:

- The repo has a local HTTP server and execution surface
- The repo persists state and learned skills to disk
- The repo includes task execution, not just advisory placement
- The repo includes UDP discovery and MCP diagnostics
- The repo now includes an explicit daemon-backed snapshot cache, not just ad hoc live discovery
- Cached reads, cache refresh, and cache invalidation are explicit operator actions, not hidden behavior
- Placement now subtracts reserved RAM during ranking, prefers GPU nodes after pressure, and enforces full script toolchains
- Live status/placement/context reads now use the same reservation overlay model as cached reads
- Corrupt local state/skills files are now quarantined and surfaced as warnings instead of collapsing read surfaces
- Execution context now carries real load averages rather than placeholder zeros
- Long-context task hints can now prefer graded TurboQuant-capable backends without changing the default placement contract for ordinary tasks
- Execution paths can now carry TurboQuant hints into local and remote commands, and can add an observed-state-gated ephemeral Nix helper wrapper when the selected node proves it has `nix` plus a trusted package mapping
- Facts and placement now carry additive unified-memory and runtime-pressure metadata instead of relying only on coarse free-RAM pressure guesses
- Live and cached snapshot-bearing surfaces now expose the same typed discovery-freshness contract instead of relying only on free-form warnings
- Placement now consumes fresh exact-scope empirical history and truth-backed resident-model locality as additive preferences instead of relying only on static heuristics
- Guarded runs are recorded under the scope placement looks up for the same description, so multi-tool classes such as `go-build` now reach the empirical tie-break and the observed-RSS exclusion under the default objective too; the completion time `fastest` uses is the last guarded run of the same workload class, not an average
- Empirical observation scopes are now keyed per model name so different models on the same node do not contaminate each other's observed RSS history
- Placement hard-filters nodes before ranking when a fresh empirical `ObservedRSSMB` observation exceeds the node's current allocatable RAM, making the empirical arc load-bearing rather than advisory
- Resident-model facts now include llama-server and MLX in addition to Ollama, making the resident-model view multiruntime
- `axis status` now surfaces a live RESIDENT MODELS table so operators can see at a glance which models are running where and under which runtime
- `axis doctor` now probes local AI backends and reports their state as advisory checks alongside the existing SSH/config/daemon checks
- `axis placement explain` provides a detailed placement breakdown showing eligible and excluded nodes, distinct from the simpler `task place` output
- `axis profile match` shows workload class matching and requirement inference without needing a cluster snapshot
- `axis task run` now has a TTY-aware confirmation prompt and uses `SAFETY BLOCKED` instead of the earlier `BULLSHIT BLOCKED` banner
- `axis daemon start` is an alias for `axis serve`, making daemon lifecycle more discoverable
- Git-aware workflows are already a meaningful part of AXIS behavior, not just incidental tool detection

That does not mean the execution model is fully hardened yet. It means the codebase should now be understood as a hybrid of observability, advisory placement, and early execution tooling.

## RAM Sharing Intent

The intended purpose of AXIS RAM balancing is cluster-level memory sharing.

AXIS should treat node RAM as a resource the cluster tries to balance across
machines, not just as a local anti-overcommit guard.

In practical terms:

- `RAMFreeMB` is the live observed memory on a node
- AXIS now derives a shared reservable pool as `min(RAMFreeMB, RAMTotalMB - 1024MB system reserve)`
- persisted reserved memory is a soft claim against that node's contribution to
  the shared cluster memory pool
- late placement ties now break toward the node holding a smaller share of the
  current cluster reservation pool
- explicit placement objectives: `spread` ranks feasible nodes by resulting
  cluster reservation-share stddev (`reservation_skew`); `headroom` ranks by
  allocatable RAM remaining after placement (`post_placement_ram`); `fastest` ranks by
  fresh successful exact-scope wall time (`predicted_completion_time`) and degrades
  the whole set to `capacity`, stating why, when any feasible node lacks one or the workload is unclassified; default
  remains `capacity` (`allocatable_ram`); spread deliberately ignores locality, model
  warmth and pressure ranking; `/v2/batch/place` reserves each placement before the next
- placement should use those soft claims to spread memory pressure across the
  cluster instead of repeatedly selecting the same node

## Current Weak Spots

- Placement state accounting now subtracts reserved RAM correctly and releases on completion, but the broader RAM-sharing model is still heuristic
- The current balancing model now has an explicit reservable/allocatable system-reserve floor, a cluster-reservation-share tie-break, explicit per-exec reservation heartbeats, owner-PID reclaim for local AXIS processes, persisted local caller provenance across guarded execution surfaces, runtime-derived local execution-origin identity (node / hostname / stable ID when observable), signed forwarded upstream origin acceptance on trusted HTTP execution boundaries, and exact-scope empirical observations, but it still lacks multi-hop or cross-cluster exec identity beyond a single AXIS token trust domain
- TurboQuant grading is still heuristic today; AXIS now distinguishes detected vs probe-verified backend responses, but it still does not verify kernel correctness or backend feature parity
- TurboQuant execution injection is intentionally narrow today: env hints everywhere, direct flag injection only for probe-verified `llama-cli` / `llama-server` command lines that expose `--ctx-size`
- Execution confirmation and reservation caps are now explicit across CLI and HTTP, but the UX and error contracts still differ between surfaces
- Chat now uses structured `/api/chat` with a rolling context window and cluster-aware system prompt, but output remains advisory
- Agent tool-calling loop has safety gates and adversarial error recovery, but is still subordinate to observed state
- Locality and discovery can now use optional stable IDs, but those IDs are still operator-seeded hints until a live probe confirms observed identity
- Network `speed_class` remains heuristic metadata today, not measured throughput or latency
- UDP discovery now has both a long-lived daemon watcher for beacon-triggered cache refreshes and a typed freshness contract for the ad hoc live-discovery accumulation window, but broader runtime hardening is still needed
- Safety blocking is substring-based and can both over-block and under-block
- Built-in script prerequisites now model `jq` explicitly, but broader shell assumptions are still under-modeled
- Git-aware workflows exist, but there is no dedicated doctrine/runbook/test layer for “AXIS as a Git expert” yet
- degraded-state contracts are now stronger, but concurrency around simultaneous first-read / first-write recovery is still only indirectly exercised
- The daemon cache still relies on a timer for full probe freshness, but config/state/skills changes, explicit execution events, and long-lived UDP beacon changes now trigger immediate refreshes and surface their trigger explicitly; heartbeat-only `state.json` writes are filtered out so guarded-run liveness does not cause cache-refresh churn
- `axis task run`, HTTP `/run`, and approved `axis agent` shell execution (`run_shell` local pin, `run_on_node` requested-node pin, and remote `run_background` via the same RunOnNode runner) now share the same guarded execution path and persist both internal caller provenance and runtime-derived local origin identity; both `axis task run` and `axis agent` prefer the local daemon/API `/run` client when available (without a daemon, the agent observes live before a command whose cached node observation has expired), and the streamed NDJSON contract preserves ready-time placement output, explicit state changes, and live stdout/stderr across that hop, but broader runtime identity is still limited to one AXIS token trust domain rather than a richer distributed or multi-hop model. Wiring is enforced by contract tests on `buildAgentSessionConfig` (RunShell/RunOnNode/SystemExtra cannot be dropped silently); `/model` refreshes guarded runners so OwnerLabel provenance tracks the live model.
- The streamed `/run` contract now carries explicit execution state-change events (`execution-reserved`, `execution-finished`) in addition to ready/output/final-result events, cross-boundary callers can replay those into their existing callback hooks instead of losing reservation/finish semantics at the daemon/API seam, and early runtime/load failures now stay inside that same final-result stream contract instead of falling back to buffered JSON
- Local daemon `/run` callers now share one execution transport path, and that path no longer inherits the short snapshot/meta HTTP timeout, so long-running daemon-hop executions are bounded by caller context instead of a fixed 5-second client timeout
- `axis status`, `axis task place`, and `axis task context` now overlay local reservation state on live reads and can surface typed discovery freshness plus publication component evidence in machine-readable output. Daemon metadata and snapshot payloads carry the same publication ID; cached clients reject missing or mismatched IDs and preserve snapshot-native freshness instead of backfilling it from a separate metadata response.
- `axis status`, `axis cluster status`, `axis task place`, and `axis placement explain` are cache-first when the daemon publication is inside the 5-minute stale threshold (`defaultStaleThreshold`). Each command prints the publication source and age. A missing or older publication falls back to one live sweep with one warning and is not presented as a fresh cache hit. `--live` forces a sweep. `--cached-only` still fails closed when the cache is missing or stale. `--cached` remains accepted and does not widen that window.
- Daemon freshness policy: 7 refresh triggers (startup, interval, manual, config-change, state-change, skills-change, beacon-change) plus execution events; staleness threshold is configurable (default 5 min, exposed via `stale_threshold_sec` in metadata). The four commands above use that default window automatically. Other read surfaces still require an explicit `--cached` unless they already document their own cache-first default (`axis agent`, `axis model list` / `inspect`).
- State maintenance and ledger startup/explicit reconciliation emit typed structured receipts only after the cleaned authority has been persisted successfully; these logs are advisory and are never replayed into state

## Recommended Next Sequence

V1 hardening is now mostly about durability, not feature growth:

1. Keep this file, `README.md`, `SECURITY.md`, and the CI/release/security workflows current as the orientation layer.
2. Keep Dependabot and `govulncheck` green so the protected-merge path stays actionable instead of noisy.
3. The July 2026 A1 and C2 defects are closed in this tree. Ollama discovery uses `pgrep -x ollama`, then a bracketed `[o]llama serve` fallback, and keeps a single numeric PID, so the probe does not match its own shell or word-split a multi-line PID list. An unmatched workload description is class `unknown` with a note and no confidence field. C4 was `axis doctor` rendering the false A1 running fact while `axis ai backends` probed HTTP directly; it has no separate defect once A1 is closed. Confirm that agreement on a host where an Ollama server is actually running. Pairwise topology rendering (C1) is replaced by vantage-labeled reachability.
4. Continue the placement feasibility/objective contract (B2/B3/B4): OS and architecture filters are live (`--os`, `--arch`; `amd64`/`x86_64` and `arm64`/`aarch64` compare equal). `spread` and `headroom` (`post_placement_ram`) are live. The empirical tier of `fastest` is live; its probe estimate is not. Remaining objectives are `local` and `preserve`, before expanding workload taxonomy.
5. Push resident-model VRAM peak probes where truth-backed process metrics are available; the multi-runtime resident-model view (Ollama + llama-server + MLX) is now live.
6. Refine reservation accounting into a clearer cluster RAM balancing model.
7. Add more SSH/integration coverage around the transport layer and end-to-end execution paths.

## Decommissioned

- `cmd/axis/discover.go` — removed. Use `axis status` for discovery-backed cluster views.
- Config is strictly validated; unknown keys in `~/.axis/nodes.yaml` now cause immediate failure.

### Runtime network guard candidate

`axis network audit` and read-only MCP `axis_network_audit` observe local TCP bindings; neither proves remote reachability. `axis network plan` records explicit operator-selected target IPs, independent SSH peers, health URLs and fresh baselines. Digest-approved `apply` installs one owned runtime-only nftables guard with independent systemd rollback. `verify --keep --confirm SHA256` retains it only after current loopback, peer/control, health and exact-rule checks. Failed or inconclusive checks trigger owned rollback. User receipts under private AXIS_HOME/network-guards are reports, not privileged ownership evidence. This source candidate has not been installed or exercised against live firewall/services. See [network guard runbook](runbooks/network-guard.md).
