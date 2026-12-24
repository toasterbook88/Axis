# AXIS Release Notes

**Canonical reference:** [`CHANGELOG.md`](../CHANGELOG.md)

**GitHub Releases:** https://github.com/toasterbook88/axis/releases

This document provides user-friendly summaries of recent AXIS releases, highlighting key features, bug fixes, and upgrade considerations.

---

## v0.28.0 and later

Per-release notes for v0.28.0 to v0.36.0 are in [`CHANGELOG.md`](../CHANGELOG.md).
The highlights below shipped after v0.27.0.

### Agent budgets follow the selected model window

Omitting `--max-tokens` lets `axis agent` use the serving window reported by a local llama.cpp endpoint. For a configured hub on this machine, the smallest observed deployment in the exact model group controls the budget. An incomplete group is capped at 32768 tokens or a smaller known limit, even with a larger explicit flag. Selecting the model again refreshes the observation. `/context` and the console footer show the usable budget after reserving room for the reply.

### `axis agent` can delegate to sub-agents again

`spawn_subagent`, `check_task` and `list_background_tasks` were hidden in every
mode. They are now deferred tools in observe, edit and exec, reached through
`tool_search` and `tool_call`, and stay hidden in cluster. A child runs at the
session's scope at spawn and never higher; lowering `/autonomy` narrows running
children, and raising it restores them only up to their spawn scope. Children
share the session's approvals and its one prompt, so an answer given to a
child applies to the whole session and "never" blocks the root too. An async
child cannot ask and refuses a call that would need the operator. Depth is
capped at 2, and at most six sub-agents run at once per session.

The bounded remote reads `remote_read_file`, `remote_grep` and `remote_list`
were hidden in every mode too. They are now deferred tools in observe, edit and
exec and stay hidden in cluster, so an observe session can read files on any
node listed in `nodes.yaml`.

### Every spawn returns a receipt line

A `spawn_subagent` result starts with one line such as
`sub-agent bg-2 async | node: worker (named in brief) | scope: observe | depth: 1 | max_turns: 6`,
and an ended child's line adds `| outcome: answered 3/6`. The node comes from the
first rule that applies: set by the parent, no node-scoped tools at the
child's scope, named in the brief, suggested by placement for a brief that
matches a workload profile, or none. A `target_node` that is not in the cluster
config is refused. Under `--verbose` the plain REPL and one-shot runs also print
the receipt when a child starts (on stderr under `-p`, where a sync child's tool
badges carry `[depth N]`); the console shows it as a transcript notice.

### Background tasks can end `cancelled`

A background task or async sub-agent that was cancelled now ends in the
`cancelled` state instead of `failed`. Ending the session (`-p`, a one-shot
prompt, the REPL or the console) cancels running sub-agents, waits up to 3 s,
and prints one stderr line naming the tasks it cancelled and, separately, any
still stopping whose results are dropped.

## v0.27.0 upgrade guide

[v0.27.0](https://github.com/toasterbook88/axis/releases/tag/v0.27.0) was published
from commit `bdcab229`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.26.0 are listed in the [changelog](../CHANGELOG.md#v0270-2026-11-19).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### `axis agent --model` can use a model only a backend serves

`axis agent --model M` and `axis tui --model M` used to refuse a model that a
configured `ai.yaml` backend serves but no role names ("not in the model catalog
or on local Ollama"), although `axis ai route --model M` resolved it. When no
enabled local catalog entry has M and this machine's Ollama does not have it,
the enabled backends are now probed in file order, and the first whose fresh
listing names exactly M (or `M:latest` for an untagged Ollama name) is used. The
choice is shaped like a role entry: the backend's credential, its local or
remote security class, and its node. A copy on local Ollama still wins, `--role`
stays pinned to its preferences, and implicit, cloud and interactive `/model`
selection are unchanged. A disabled or cloud catalog entry with the same name no
longer stops the lookup, so a model whose role points at an unreachable backend
can start on another backend that lists it.

### `axis ai route` checks that the server behind a hub has the model

For a LiteLLM-style hub on this machine, `axis ai route` and MCP
`inference_route_explain` already asked each server behind the model whether it
answers. They now also read its model list and compare it with the name the hub
forwards (`litellm_params.model` without its provider prefix, or given by
`custom_llm_provider`). A server that is up but does not list that name does not
serve it:

- strict routing, the default, skips the hub, and exit 7 ends with
  "(listed, but no upstream serves it)";
- `--allow-unlisted` (`allow_unlisted` over MCP) keeps the hub selectable at
  confidence 0.55;
- each check in `upstreams` reports `model` and `unlisted`.

Lists that cannot say give no verdict, as before: an empty or unparseable list,
a 401/403, llama-server and TGI, which serve names they do not list. A hub that
was reported healthy while every chat to an alias failed with 404 and then 429
is now reported as not serving it. `axis agent --model` resolves strictly; for a
server that serves a name it does not list, add a role that names the model.

### Also in this release

- Design specs for confining auto-approved `run_shell` under `--autonomy full`
  (#660) and for a rendered fleet config with drift checks (#667). Neither is
  implemented yet.

## v0.26.0 upgrade guide

[v0.26.0](https://github.com/toasterbook88/axis/releases/tag/v0.26.0) was published
from commit `d62e1230`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.25.0 are listed in the [changelog](../CHANGELOG.md#v0260-2026-11-18).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### `axis agent` defers external MCP tool schemas

`axis agent` no longer sends every permitted external MCP tool schema on every
round. The system prompt lists those tools in a catalog bounded to 2400 bytes,
and the model reaches them through two bridge tools: `tool_search` returns a
tool's schema and `tool_call` invokes it. A bridged call passes the same scope,
safety and confirmation checks as a direct one. Built-in tools stay eager.
`--eager-tools` names the permitted tools to keep eager, built-in or external,
and defers every other permitted tool; `--no-defer-tools` restores sending
every permitted schema on every round. Cluster scope has no bridge tools.

### `spawn_subagent` needs a delegation brief

A call to `spawn_subagent` must carry `objective`, `output_format`, `sources`
and `boundary` alongside `prompt`. A call with any of them missing or blank is
refused before a child starts, with an error naming the missing fields. The
four fields are carried into the child's system prompt. A prompt or script that
told a model to spawn with only `prompt` now needs the brief.

### `axis model start` refuses while a GPU holds a resident model

`axis model start` refuses a llama-server launch when the snapshot shows a
resident model on any GPU of the target machine; the operation receipt records
the disposition `gpu_occupied`. `--main-gpu` chooses where the main layers go
but does not isolate a device, so a different `--main-gpu` no longer gets past
the check. A resident model with no observed GPU index, such as a CPU-only
model on its own port, does not establish GPU occupancy. Stop the resident
model first, or use `axis model evict`.

### GPU facts never list an `nvidia-smi` failure message

On a machine where `nvidia-smi` is installed but the NVIDIA driver is not
loaded, the failure message (which names NVIDIA) no longer becomes a CUDA GPU
in the snapshot. Remote collection and the fact bundle take only `nvidia-smi`
data rows and fall back to `lspci` only when none were printed. Remote GPUs are
read over SSH by the machine that collects them, so updating the daemon's host
corrects every machine it collects.

### `axis doctor` HTTP MCP probes connect directly

HTTP MCP probes resolve and validate the exact addresses they dial within the
endpoint's time budget, and ignore environment proxies, so neither a proxy nor
a second DNS answer can send a probe somewhere unchecked. An endpoint that is
reachable only through a proxy now shows an advisory probe failure. The probes
establish that a listener answers, not that it speaks MCP.

### New: `axis capability`

`axis capability` keeps a record of how often AXIS's own facts prove true. It
lives under `~/.axis/capability/`: `journal.jsonl` is the hash-chained record,
and `state.json` and `transitions.jsonl` are derived from it. `axis capability
check facts.hardware` and `check facts.gpu` compare what AXIS reports with an
independent probe. With no node flag, a check runs the AXIS fact collector on
this machine and reads the hardware through system calls. With `--node` (named
machines) or `--all-nodes` (every machine in the snapshot), it reads AXIS's
published snapshot for each machine and probes that machine over AXIS's SSH.
Promotion thresholds can be set per capability in `~/.axis/capabilities.yaml`,
and `axis capability ceiling` sets the highest level a capability may reach
(advisory by default). Nothing writes the record until a capability command
runs, and no AXIS surface reads a level to allow or refuse an action.

### Also in this release

- Cancelling a cloud consult no longer waits on runtime credential resolution.
- For source builds: the API reservation tests no longer write the developer's
  real `~/.axis/ledger.json`, and the test suite passes when run twice in one
  process.

## v0.25.0 upgrade guide

[v0.25.0](https://github.com/toasterbook88/axis/releases/tag/v0.25.0) was published
from commit `8578cb2a`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.24.2 are listed in the [changelog](../CHANGELOG.md#v0250-2026-11-16).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### Cloud agent streams use an idle guard

Cloud agent streams no longer abort at a fixed 120 seconds. `CloudBackend`
follows the command's `--timeout` and context, and uses a 120-second *idle*
guard: a healthy stream that is slow keeps going, and a stalled one fails fast
with `stream idle timeout`. Reasoning deltas from OpenAI-compatible and
Anthropic endpoints now appear as thinking in the console instead of being
dropped, thinking spans across rounds accumulate their durations, and
compaction asks for a non-thinking summary where the server supports it.

### `axis agent` can consult a second model

`consult_model` asks one other configured model from the `/model` list a single
question and returns its text; the driver model, backend, and tool list stay in
place. The consulted seat receives one user message and no tools. The first call
asks the operator in every mode, not only in ask mode. The tool is hidden in
cluster scope and in child agents. A remote seat is reached through the same
address, node-name, and SSH-tunnel fallback as `/model`, and that tunnel closes
when the call ends.

### Desk leases fail closed before discovery

`axis agent --desk-lease` now refuses before cluster discovery when the caller's
lease is missing, unloaded, ended, asleep, busy, or stale. The command exits
non-zero with the refusal name instead of running without a lease.

### A2A refuses a caller-reported terminal state

A2A `message:send` rejects `completed`, `failed`, `rejected`, and `approved`
states reported by the caller with 400 and stores nothing, so a task's terminal
state stays the executor's to report. An empty sub-agent answer is now an error
instead of a synthesized success sentence.

### `axis doctor` warns when the daemon has no service

On Linux, `axis doctor` reports a running daemon that its own service did not
start, by reading the daemon's systemd cgroup. A daemon started in a login
session, another scope, or an unrelated service will not restart after a crash
or start after a reboot. The check passes for a daemon in a service whose name
contains `axis`, and reports nothing when the cgroup is unreadable or hidden by
a container. It is read-only.

### `axis update` writes the new binary durably

`axis update` fsyncs the new binary before renaming it over the old one, then
fsyncs the directory, so a crash or power loss right after an update leaves the
old binary or the complete new one, never a truncated file. An interrupted
update's temp file is now named `axis.tmp-*`.

### Also in this release

- Builds use Go 1.26.11, which fixes the `net/http` standard-library
  vulnerability GO-2026-6859 (CVE-2026-97054).
- `axis version` compares CLI and daemon commits by prefix, so a release
  binary's seven-character commit no longer produces a false `differs` warning
  against a local build of the same revision.
- AI backend probes get one timeout each and are marked `Skipped` when the
  caller's overall budget is spent, so a slow earlier backend cannot cancel
  later ones. `axis doctor` warns for a skipped backend without offering a
  repair.
- The off-box address refusal now names the token it protects: the local API
  token (`~/.axis/token`, or `AXIS_API_TOKEN`), not a "cluster token".

## v0.24.0 upgrade guide

[v0.24.0](https://github.com/toasterbook88/axis/releases/tag/v0.24.0) was published
from commit `16eeb3b`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.23.0 are listed in the [changelog](../CHANGELOG.md#v0240-2026-11-08).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### The mouse wheel scrolls the conversation

In `axis tui`, the mouse wheel scrolls the in-frame chat three lines at a
time. It used to arrive as up and down keys and walk the input history.
`↑` / `↓` still recall history. While the dashboard, command palette, model
picker, or pager is open, the wheel moves that list instead. `axis agent`
on its own and `axis tui --dashboard` do not enable the mouse, so the
terminal's own scrollback is unchanged there.

### Requests fit the model's context window

`axis agent` sizes every request to the smallest of `--max-tokens`, the
served window the catalog reports, and a window learned from an overflow
error, minus a reply reserve of up to 4,096 tokens. Tool definitions and
per-turn context now count, so the usable budget shown by `/context` and
the footer is lower than `--max-tokens`. Before sending, compaction runs
and old tool results are trimmed. A request that still cannot fit is sent
with a one-time warning. If a server rejects it as too long, the agent
learns that window and retries once when the rebuilt request should fit.
The native Ollama client cannot detect an overflow and only gets the
proactive budget.

### Full autonomy asks when a specific rule matches

`--autonomy full` used to approve every "ask" verdict. Commands a specific
safety rule flags now score 75, and full autonomy asks at 75, for
`run_shell`, `run_on_node`, `fleet_exec`, `run_background`, and
`axis_run_task`. That includes git push, curl and wget uploads, service
start and stop, `ollama run` and `ollama pull`, SSH with host-key checking
off, and git or file changes inside `node_modules`. Commands no rule
recognizes still auto-approve. A specific rule wins over the
unknown-command rule across `&&` segments, so `git push > /dev/null` asks
too. Wrappers (`env`, `sh -c`, `xargs`), globs, and variables are still
not inspected. Default and edit modes also ask for the two new rules.

### Safety matches tabs and any letter case

The safety evaluator splits command words on spaces and tabs, and matches
program names without regard to case. A tab between words, or `Rm -rf dir`,
used to miss every program and argument rule. Those commands now get the
same verdict as the plain spelling. Other Unicode spaces stay part of the
word.

### MCP HTTP redirects stay on the same origin

An MCP server configured over HTTP can no longer redirect `axis` to
another host or scheme. A redirect is followed only when the scheme and
host stay the same. A server that depended on a cross-origin redirect
will fail that call instead of sending its token to the new target.

### The console shows one live phase

While a turn runs, the ephemeral region shows the streaming answer, one
in-flight tool, or a single `thinking`, `working`, or `cancelling` line.
Terminals with Unicode off draw the footer in ASCII.

---

## v0.23.0 upgrade guide

[v0.23.0](https://github.com/toasterbook88/axis/releases/tag/v0.23.0) was published
from commit `3abc279`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.22.0 are listed in the [changelog](../CHANGELOG.md#v0230-2026-11-05).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### SSH proxy directives are refused

AXIS no longer dials a host directly when its SSH config sets `ProxyJump` or
`ProxyCommand`; it refuses that host and tries the next dial fallback.
`ssh -G` now also reads the system-wide `ssh_config` when `$HOME` is your
`/etc/passwd` home. A rule such as `Host *` with `ProxyJump` that used to be
ignored now blocks every node it matches. Add `ProxyJump none` (or
`ProxyCommand none`) in a more specific `Host` block for nodes AXIS should
reach directly, placed before the wildcard block: OpenSSH uses the first value
it finds, so an override after `Host *` has no effect. `axis doctor` names the
directive and the fix.

### Leases follow `system_reserve_mb` everywhere

`axis task run`, the agent's execution path and the MCP lease tool now hold
back each node's configured `system_reserve_mb`, as the daemon already did.
A node with a reserve above the 1024 MB default can admit less than before.

### `nodes.yaml` edits reach the running mesh

The daemon now adds, updates and removes configured mesh peers when
`nodes.yaml` changes, without a restart. An invalid or unreadable file keeps
the last valid membership and invalidates the cached snapshot until a fresh
collection succeeds, so `axis status --cached-only` can report "snapshot cache
not ready" briefly after a rejected edit.

### Agent changes

- One-shot runs (`axis agent "…"` or `-p`) no longer overwrite
  `agent-history.json`. They are recorded in the daily session log; only the
  interactive REPL and console save the resume file.
- Denied commands stay denied with `> /dev/null`. Under `--autonomy full`, a
  recursive `rm` or a `sudo` command followed by `> /dev/null` used to run
  without asking; it is now denied. A plain null redirect still prompts.
- Tool results over `--max-tokens` bytes are truncated in the agent
  conversation (floor 2,048; 32 KiB with no budget), including on resume and
  rollback. Output that fit before can now be cut, for example `read_file`
  output over 16,384 bytes at `--max-tokens 16384`. A cut result says how many
  bytes it had.
- `latency_ms` for tools excludes time spent waiting for approval.

### `axis tui` opens the agent workspace

`axis tui` now opens the `axis agent` conversation with a cluster sidebar.
`axis tui --dashboard` opens only the dashboard; `F2` switches between them.
See `docs/runbooks/tui.md`.

### New, opt-in

- `axis init --generate` reports `nodes.yaml` additions from Tailscale without
  writing anything; `--format json` gives the same report for agents.

---

## v0.22.0 upgrade guide

[v0.22.0](https://github.com/toasterbook88/axis/releases/tag/v0.22.0) was published
from commit `1493da2`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.21.0 are listed in the [changelog](../CHANGELOG.md#v0220-2026-10-28).
There is no required YAML migration. These changes can alter what an existing
setup sees.

### External MCP tools ask in every mode

An MCP tool that is not listed by exact name under
`mcp_servers.<server>.auto_approve_tools` in `nodes.yaml` now prompts in
`edit`, `full` and with `--auto-approve`, as it already did in default mode.
To keep a tool running without a prompt, list it there. `full` mode is now
"all but safety-blocked and unlisted MCP".

### `--auto-approve` works in the console again

The console dropped `--auto-approve` at startup, so default mode asked about
every tool. Built-in tools that score below 70 now run without a prompt again
when the flag is set.

### `axis ai route` can now refuse a listed model

For a LiteLLM-style hub on the same machine, a route now also needs the server
behind the model to answer. A model whose upstream is down is skipped; with no
other backend, `axis ai route` exits 7 (`ExitErrModelUnlisted`) with
"(listed, but no upstream answers)" where it used to report the model healthy.
Scripts that read the exit code or JSON see this as "not available", which is
what a request to that model would have found. The `upstreams` field lists
each check. Hubs on another node and hubs without `/model/info` behave as
before and say "upstream not checked".

### The HTTP API needs a token on TCP

`ServeWithContext` refuses a TCP address when the API token is empty.
`axis serve` always loads or generates a token, so normal installs are not
affected; only code that served TCP with an empty token is.

### New, opt-in

- `axis agent --autonomy cluster` (or `/autonomy cluster`) answers cluster
  questions with only the AXIS cluster tools; workspace, git and MCP tools are
  hidden.
- `--objective spread` on `axis task place` and `axis placement explain` (and
  the matching HTTP, MCP and agent fields) ranks by reservation balance.
  `capacity` stays the default.

### New warnings

- `axis doctor` on Linux warns about services in a restart loop now. Its fix
  line names the unit's journal.
- `axis doctor` counts every axis daemon on the host for the mesh port check
  and warns about system units that start an axis daemon outside the user
  service. A root daemon left by an earlier `sudo axis update` shows up here;
  stop it by hand. `sudo axis update` no longer starts one.

### VRAM observations

Task history and execution observations now record only GPU memory used by the
task's own processes. Earlier records hold 0 (an ordering bug meant VRAM was
never stored), and 0 still means "not observed" when per-process accounting is
unavailable.

---

## v0.21.0 upgrade guide

[v0.21.0](https://github.com/toasterbook88/axis/releases/tag/v0.21.0) was published
from commit `b15785c`. [GitHub Releases](https://github.com/toasterbook88/axis/releases)
is the authority for available downloads. Changes since
v0.20.0 are listed in the [changelog](../CHANGELOG.md#v0210-2026-10-23).
There is no required YAML migration.

### Cortex: select the service independently of SSH

`AXIS_CORTEX_URL` overrides node-derived Cortex addressing for `status`, `recall`
and `events`, without requiring `nodes.yaml`. For example:

```sh
AXIS_CORTEX_URL=https://cortex.example.test/mcp axis cortex status
AXIS_CORTEX_URL=https://cortex.example.test/mcp axis cortex recall "release procedure"
```

These are documentation endpoints; substitute the service you administer. A URL
with no path, or only `/`, gets `/mcp`. Only HTTP(S) is accepted. Invalid nonempty
values, including whitespace-only values, fail rather than silently choosing a
node. Credentials, query strings and fragments are rejected in the URL; keep
using `AXIS_CORTEX_SECRET` or `~/.axis/cortex.token` for authentication. HTTPS
uses the system trust store, and existing timeouts and cancellation still bound
requests. An unset or empty override preserves node selection and its legacy
`http://<hostname>:8200/mcp` address.

Installing the executable does not set this environment variable for a shell,
agent process or daemon service. Set it in each intended execution context and
verify that context. Do not change a node's SSH identity to repair a service URL.
A successful tools listing proves MCP reachability, not recall quality or the
health of every operation; check native `axis cortex status` and a representative
read-only `axis cortex recall` separately.

With an explicit MCP endpoint, the optional `AXIS_CORTEX_QDRANT_URL` supplies a
Qdrant REST base URL for counting `cortex_memories` points. If it is unset, the
count is unknown. Failed requests and missing/null `points_count` also produce
`memories_unknown: true`, on both explicit and legacy paths; text shows unknown.
JSON retains `memories: 0` in that case, which must not be interpreted as an
observed empty store. A successfully observed numeric zero remains known.
The additive JSON fields are `endpoint` and `memories_unknown` (the latter is
omitted when false). A healthy MCP status can coexist with an unknown count.

### Agent safety and conversation recovery

Choosing **always** in a tool approval now approves that tool for the session,
including inherited sub-agent approvals. Other tools still follow their own
approval policy; **never** blocks previously approved tools too. Safety-blocked
commands continue to require confirmation. External MCP tools display
**NOT RATED** with an explanation, because their annotations are not a risk
assessment or authorization. Private `approval` events include the call ID and
decision; the decision can come from an autonomy policy, not only a human click.

Empty tool output is stored as `(tool returned no output)`. Empty user/tool
messages in existing or resumed history receive placeholders when requests are
built, preventing empty-content rejection from breaking every later turn.
Assistant messages containing only tool calls retain their valid representation.

The session-start cluster summary and Git context travel with the newest user
message instead of changing the stable system prefix. They remain session-start
observations; this change performs no fresh fleet or Git collection. Today's
local date is refreshed on each request. Cache reuse and latency depend on the
backend and workload; measure server-reported reuse before claiming a speedup.

### Streaming usage and private log readers

OpenAI-style streamed requests ask for `stream_options.include_usage`. A 4xx
rejection naming that option is retried once without it, and that backend stops
sending the option. Other errors retain their failure behavior. Usage is read
from chunks with choices as well as empty-choice chunks; the final usage report
is counted once per reply rather than added repeatedly.

Each new private `turn.finished` record has `usage_reported`. True means nonzero
reported usage reached the agent. False means absent counters are unknown cost;
the current integer interface also maps an explicit zero/zero report to false.
Older log records lack the field, so consumers must treat absence as unknown.
Backend-internal estimates do not become observed log usage.

Private session logging and the bare `axis` terminal entry point were introduced
in v0.20.0 and remain in effect: bare `axis` on a TTY opens the agent console,
`axis tui` opens the dashboard, `axis agent --plain` selects the line reader,
and a non-TTY bare invocation prints help. Logs remain local and unencrypted,
with owner-only directories/files, credential-pattern masking and bounded
retention (8 MiB segments, current day plus 29 preceding days, 1 GiB per log
directory). Masking cannot recognize every secret. Keep logs private and inspect
truncation and omission markers; see the [logging runbook](runbooks/agent-session-logs.md).
Hardware facts and macOS storage representation are unchanged in this release.

### Installation and verification boundary

AXIS source builds remain on **Go 1.26.10**. The pinned GoReleaser validator uses
its separate compatible toolchain; it does not change the AXIS build compiler.
Before tagging, release preparation must be merged, and both the clean release
preflight and the nonpublishing cross-platform workflow must pass on that exact
merged SHA. Native macOS console acceptance is separate from cross-compilation.

When a download is published and installation is approved, verify the executable
path and `axis version --local`, inspect shadows with `axis doctor`, then compare
the daemon commit and readiness in its actual service context. Installation and
service restart are separate actions; `axis update --no-restart` avoids its
automatic daemon restart. Preserve the replaced binary and metadata for rollback.
A binary rollback does not rewind configuration, history or logs.

---

## v0.20.0 upgrade guide

[v0.20.0](https://github.com/toasterbook88/axis/releases/tag/v0.20.0) was published
from commit `951550e`. GitHub Releases is the authority for available downloads. The [versioned changelog](../CHANGELOG.md#v0200-2026-10-22)
lists every change group since v0.19.6. There is no required configuration migration.

### Terminal entry point and agent functions

Bare `axis` on an interactive terminal now opens the transcript agent console,
with a start screen and background startup work. Use **`axis tui`** to keep opening
the cluster dashboard, **`axis --help`** for help, and **`axis agent --plain`** for
the line-oriented agent. Bare `axis` without a TTY still prints help, preserving
scripts that request it. Update terminal aliases or launchers that relied on
bare `axis` opening the dashboard.

The start screen can appear before a model is ready. Model availability still
comes from observed/configured backends; the screen does not start a model or
prove backend health. Use `/model` to select a configured choice. Escape cancels
an active turn; `/exit` and `/quit` close the console even while startup is pending.
A backend change takes effect at a model-round boundary, preserving the matching
security classification for that round's context and request.

Per-turn evidence and snapshot context now accompany the newest user request,
leaving a stable system/tool prefix eligible for prompt-cache reuse. Backend
cache reuse and timings depend on the server and workload. Updated cached
snapshot age does not mean a fresh fleet probe; `--live` explicitly requests one.
External MCP tools require approval unless their exact names are allowlisted.

### Private session logging: new local data

CLI agent sessions (console, plain and one-shot modes) now write development
trajectories beneath `~/.axis/logs`, or `AXIS_HOME/logs` when a state root is
selected. Prompts, answers, tool arguments/results, timing, outcomes, reported
usage and build/provider/model attribution may contain sensitive project data.
Logging is automatic for CLI sessions; this release adds no CLI opt-out flag.
Embedded callers log only when supplying `Config.SessionLog`.

* Directories are `0700`; segments and lock files are `0600`. This is local
  access control, **not encryption**. Legacy persisted stores are tightened when
  opened/replaced; workflows reading another account's files may need adjustment.
* Credential-shaped content is masked before serialization, but arbitrary secrets
  cannot always be recognized. Do not commit or upload runtime logs by default.
  No transcript is automatically sent to Cortex, HTTP, MCP or lifecycle events.
* Logger-owned segments retain the current day plus 29 preceding local calendar
  days and at most **1 GiB per log directory**. They rotate at **8 MiB**;
  prompts/answers cap at 256 KiB, tools at 16 KiB, and encoded records at 1 MiB.
  Age/byte cleanup runs on append, not while idle, and does not prune unrelated
  task logs or history. Multiple state roots each have their own budget.
* Logging is best effort: failures warn and later successful records report
  omissions. Truncation, retention and crashes can make a trajectory incomplete.
  Missing backend usage is unknown cost, not a measured zero.

Review state-directory placement, backups and disk budget before using the agent
with confidential material. The [logging runbook](runbooks/agent-session-logs.md)
documents captured fields, masking limits, locking and recovery behavior.

### Hardware facts and storage interpretation

```sh
axis facts
axis facts -hw
axis facts --hardware --format json
axis facts --hardware --watch --interval 2s
axis facts --help
```

Ordinary text facts are grouped for scanning. Hardware reports add CPU, memory,
GPU, storage, network, system/firmware, sensors and attached devices on Linux and
macOS. Each reading includes its source, observation time and status; rates carry
sampling windows. `--watch` keeps inventory and refreshes measurements, emitting
JSON lines or separate YAML documents. Availability depends on tools, device
support and permissions; AXIS never invokes sudo to fill gaps.

Consume `status` and `reason` before interpreting a value. A SMART permission
failure is **unknown health**, not a failing disk. Unsupported telemetry stays
unavailable, and Intel/NVIDIA GPUs do not acquire AMD-only sysfs readings.

On macOS, `profiler parent` records provider JSON containment. A nested
`physical_drive` object is a **provider description**, not proof of a distinct
physical disk. Its name comes from `device_name` or `media_name`, with an explicit
fallback and selected provider metadata retained. A volume's `parent` is observed
only when the capture supplies an explicit backing BSD identity; otherwise the
reading is unavailable with a reason. Do not infer APFS/physical topology from
profiler nesting. Non-storage `parent` output retains its existing meaning.

### Other compatibility and reliability changes

* Empty CLI JSON lists are arrays (`[]`), so consumers should no longer require
  `null` for an empty result.
* Discovery deadlines, scoped/cached endpoint sweeps and public-health-only probes
  for keyed llama.cpp servers reduce wasted work. Cached candidates are not proof
  that a model is loaded; Ollama residents now use `/api/ps` evidence.
* Placement excludes unreservable nodes before ranking. A failed placed node or
  inference liveness check fails closed; execution does not silently switch nodes.
  Existing dispatch-time safety and reservation checks remain authoritative.
* Go source builds use **Go 1.26.10**. The local release validator alone uses
  Go 1.27.0 because pinned GoReleaser v2.18.0 requires it; the validator compiler
  does not change AXIS binaries or the application's vulnerability-scan target.

### Release and upgrade checkpoints

Release preparation updates the version, summary goldens and repository facts.
The release playbook requires a clean release preflight and the nonpublishing
cross-platform workflow on the exact merged SHA before tagging. Native macOS
console checks complement cross-compilation; they are separate evidence.

Use the normal verified installer or updater for v0.20.0. Verify
`axis version --local` and check `axis doctor` for shadowed copies. Upgrading a
running daemon and approving an installation remain separate operational steps;
this guide does not claim either has happened. `axis update` can restart a managed
daemon unless `--no-restart` is selected.

---

## v0.14.14 (2026-08-15)

**Release commit:** `aa49620`  
**GitHub Release:** https://github.com/toasterbook88/axis/releases/tag/v0.14.14

### 🚀 Features

#### CLI Noun Registry (#301)
- Reorganized CLI under noun-first command structure (`axis node`, `axis cluster`, `axis daemon`, `axis task`, `axis reservations`, `axis ai`)
- Added `axis cluster umbrella` and path-first help
- Consistent `/exit` behavior in agent slash help

#### Agent Model Configuration (#300)
- Support startup model selection semantics
- Default model resolution respects local/peer locality
- Truncate `AGENTS.md` instructions on UTF-8 boundary after trim

#### Backend Locality & Advertise URL (#298, #299)
- `axis ai backends` displays locality: `here` (local process), `peer` (other cluster node), `cloud` (external endpoint)
- Probing uses `advertise_url` when configured for reverse-proxied backends
- Fixed API key resolution to be name-authoritative

### 🐛 Bug Fixes

#### Multipath SSH Path Decisions (#297)
- Validate SSH path choices before execution
- Better error handling for unreachable mesh nodes

#### Fact Collection Reliability (#296)
- Fish-safe bash launcher for remote discovery scripts
- Fix awk dependency ordering in NixOS hardware probes

### ⚠️ Upgrade Notes

- Command aliases preserved for backward compatibility
- Recommended: use noun-first command structure (`axis cluster status` instead of legacy forms)

---

## v0.14.13 (2026-08-14)

**Release commit:** `a0114d6`  
**GitHub Release:** https://github.com/toasterbook88/axis/releases/tag/v0.14.13

### 🚀 Features

#### Storage Volume Inventory (#288)
- Facts collector now inventories all mounted volumes (local + network)
- Classifies volume types: root, local, network, temporary
- Zero-cost inspection (does not stat remote NFS/CIFS shares)

#### Network Volume Owner Join (#291)
- Automatically joins network mounts to owning cluster nodes
- Supports CIFS (`//user@host/share`), NFS (`ip:/export`), mDNS
- Sets `owner` + `owner_mount` fields
- Ambiguous hosts remain unresolved

#### Linux Block Bus Observation (#290)
- Observe rotational, removable, USB link speed from sysfs
- Path inference as fallback
- Network volumes not probed

#### Model Lifecycle Commands (#292)
New `axis model start` and `axis model stop` commands:
- `axis model start --node <name> --weights <path> --port <num>`
- `axis model stop --node <name> --port <num>`
- Weights must be on named local volume
- llama-server only, listens on 127.0.0.1
- No Traefik integration, no harness writes

#### Darwin Volume Observation (#293)
- Observe bus/class from `diskutil info`
- Protocol, Solid State, Removable Media, Device/Link Speed
- Network volumes not probed

#### Remote Linux Block Facts (#294)
- Bundle `sysfs_block_b64` for remote nodes
- Multi-probe fallback for non-sysfs platforms
- Applies to named local volumes only

### 🔧 Maintenance

#### Public Boundary Enforcement (#289)
- `hack/verify-public-boundary.sh` rejects non-documentation IPv4 literals
- Wired into `verify-doc-facts.sh`
- Uses RFC 5737 addresses in fixtures and worklog

### ⚠️ Upgrade Notes

- Storage facts now include all volumes, not just root
- Network volume sizes remain 0 (share not stat'd)
- Model lifecycle commands require `--node`, `--weights`, `--port`

---

## v0.14.12 (2026-08-14)

**Release commit:** `98d6b5c`  
**GitHub Release:** https://github.com/toasterbook88/axis/releases/tag/v0.14.12

### 🚀 Features

#### In-Session Commands (#286)
New REPL commands for `axis agent`:
- `/facts` — Print local resident hardware table
- `/cluster` — Print cluster node table from session snapshot
- Session header shows: `[model:] [endpoint:] [status: probed|stale]`

#### Advertise URL for Backends (#285)
- Optional `advertise_url` in `~/.axis/ai.yaml`
- Supports reverse-proxied backend names
- Non-local catalog choices use `advertise_url` for probing
- Same-box callers keep `base_url`

### 🐛 Bug Fixes

#### Hardware Validation Script Order (#284)
- Install awk/rg/jq **before** running tests
- NixOS hardware discovery scripts can now parse ports correctly

### ⚠️ Upgrade Notes

- Use `/facts` and `/cluster` in agent sessions instead of live collects
- Configure `advertise_url` for reverse-proxied backends

---

## v0.14.11 (2026-08-14)

**Release commit:** `f7f1ea3`  
**GitHub Release:** https://github.com/toasterbook88/axis/releases/tag/v0.14.11

### 🚀 Features

#### Native Daemon Service (#281)
Per-user service management:
- `axis daemon service install` — Provisions launchd (macOS) or systemd (Linux)
- `axis daemon service status` — Inspect service state
- `axis daemon service uninstall` — Remove service

**Features:**
- Foreign-file refusal (won't overwrite non-AXIS files)
- Direct argv execution (no shell wrapper)
- Seeds config from observed stable local identity
- Documents privacy, paths, and unmanaged-listener recovery

#### Multipath Telemetry (#278)
- Monotonic process-lifetime route reuse counters
- Exposed via daemon metadata/status JSON
- No persistent latency observations (no durable vantage-point identity)

### 🐛 Bug Fixes

#### Daemon Status JSON Envelope (#280)
- `axis daemon status` emits exactly one `axis.output/v1` JSON envelope
- Classifies outcomes: fresh, stale, degraded, unavailable, incompatible
- Diagnostics kept off stdout

#### Runtime State Permissions (#279)
- All runtime state is owner-only (0700 dirs, 0600 files)
- Centralized across legacy append, lock, config, event, ledger, task-log paths
- Removed readline's duplicate permissive prompt-history files

#### API Request Boundaries (#277)
- 15-second request-body reads
- 60-second idle keep-alives
- 5-second header limit
- Response writes unbounded (for streamed `/run` output)
- Legacy daemon HTTP server removed

### 🔧 Maintenance

#### Claude Workflow Hardening (#276)
- Reject prompts from untrusted author associations
- Remove issue-assignment replay
- Bound concurrency/runtime
- Prevent checkout credential persistence
- Pin checkout and Claude Code Action to immutable commits
- Fail-closed regression coverage in required CI

#### Repository Truth Separation (#275)
- Separate repository and release truth validation
- Publishing a release cannot stale `main`
- Committed current-state facts are repository-derived
- Centralized source/tag equality validation
- Hermetic Go runner shared with NixOS hardware job

#### CI Self-Approval Removal (#282)
- Removed Dependabot self-approve step
- Incompatible with read-only Actions defaults
- Auto-merge via `gh pr merge --auto --squash` preserved

### ⚠️ Upgrade Notes

- Use `axis daemon service install` instead of manual `axis daemon start`
- Daemon status output is now JSON-envelope only
- All runtime files tightened to owner-only permissions

---

## v0.14.10 (2026-08-04)

**Release commit:** `075334d`  
**GitHub Release:** https://github.com/toasterbook88/axis/releases/tag/v0.14.10

### 🚀 Features

#### System-Level Install (#271)
- Default install target: `/usr/local/bin` (was `$HOME/.local/bin`)
- Every node resolves same absolute path
- Downloaded binary staged inside destination, executed, version-checked, then renamed
- Checksum-valid but unusable artifacts can't destroy working installs
- Existing entry classified first: package-manager symlinks, unresolvable symlinks, non-regular entries refused
- Non-AXIS file requires `AXIS_FORCE_REPLACE=1`
- Path resolution fails closed on `..`, inaccessible ancestors, unresolvable symlinks

**New environment variables:**
- `AXIS_REQUIRE_PINNED` — Require specific version
- `AXIS_DRY_RUN` — Download but don't install
- `AXIS_RELEASE_BASE_URL` — Custom release base URL
- `AXIS_FORCE_REPLACE` — Allow replacing non-AXIS files

#### Duplicate Binary Detection (#271)
- `axis doctor` reports duplicate `axis` binaries on host
- Reuses shadow enumeration from `axis update`

### 🐛 Bug Fixes

#### Update Preflight (#271)
- Preflight target writability before downloading
- Privileged destinations fail immediately with elevation command
- No more multi-megabyte downloads that fail at final rename

#### Test Isolation (#270)
- Two `cmd/axis` tests now set `HOME` and `AXIS_HOME` themselves
- Bare `go test ./...` no longer reads operator's store

### 🔧 Maintenance

#### Fleet Test Containment (#272)
- New `internal/fleettest` package
- Write-containment guard for tests executing against real nodes
- Build-tagged two-node facts smoke (`make test-fleet`)
- Not imported by `cmd/`, never enters shipped binary

### ⚠️ Upgrade Notes

**Install path changed:** `/usr/local/bin` by default

```bash
# Old user-local install (still works)
AXIS_INSTALL_DIR=$HOME/.local/bin ./install.sh

# New system install (recommended)
./install.sh

# Set in config.yaml if using custom path
terminal:
  env:
    PATH: /usr/local/bin:$PATH
```

---

## Older Releases

For releases prior to v0.14.10, see:
- **CHANGELOG:** [`CHANGELOG.md`](../CHANGELOG.md) — Complete version history
- **GitHub Releases:** https://github.com/toasterbook88/axis/releases

---

## Release Cadence

AXIS follows a rapid release cadence with:
- **Patch releases** (v0.14.x) — Bug fixes, minor improvements
- **Minor releases** (v0.15.0, v0.16.0) — New features, backward-compatible changes
- **Major releases** (v1.0.0) — Breaking changes (none planned yet)

**Release notes are published** for every successful release. Every pushed tag,
including a failed publication such as v0.14.9, retains a CHANGELOG entry so the
repository's tag history remains explicit.

---

## Reporting Issues

- **GitHub Issues:** https://github.com/toasterbook88/axis/issues
- **Security vulnerabilities:** Use GitHub private vulnerability reporting (do not open public issue)

When reporting:
1. Include `axis version` output
2. Attach `axis doctor` results
3. Provide `axis cluster status --format json`
4. Include relevant logs from `~/.axis/logs/`
