# Machine Output Contract

Successful automation JSON for the commands below writes exactly one JSON
document to stdout. Human prose is never appended after the document.
Diagnostics for a failed query go to stderr and the process exits non-zero.

The v1 envelope is:

```json
{
  "schema_version": "axis.output/v1",
  "command": "daemon status",
  "ok": true,
  "status": "fresh",
  "data": {},
  "warnings": []
}
```

- `schema_version` identifies the outer contract independently of the AXIS
  release version.
- `command` identifies the producing command.
- `ok` reports whether the result is healthy enough for normal automation use.
- `status` is one of `fresh`, `stale`, `degraded`, `unavailable`, or
  `incompatible`.
- `data` is the command-specific payload (see migration matrix).
- `warnings` is always an array of `{kind,message}` objects, including when it
  is empty. Snapshot `Node` fields are dropped when mapped into the envelope.

## Adopters

| Command | `--format json` | Notes |
| --- | --- | --- |
| `axis daemon status` | `axis.output/v1`; `data` = daemon metadata | Pre-existing. Daemon metadata inside `data` includes `publication_id` whenever the cache is ready; it identifies the snapshot publication and matches `publication.id` from `/snapshot`. |
| `axis status` | `axis.output/v1`; `data` = prior `{source,age,snapshot}` | YAML stays unwrapped |
| `axis task place` | `axis.output/v1`; `data` = prior `{source,age,decision}` | No-fit: envelope written then exit **3** (breaking vs prior JSON exit 0) |
| `axis task context` | `axis.output/v1`; `data` = prior `ContextOutput` | Prefer `--cached` when the daemon is up |

## `axis agent -p --format json`

A piped agent run writes one `axis.output/v1` document to stdout when it
finishes, including when it fails before the agent starts. The streamed
assistant text, the model picker, tool badges, denial notices and the token
summary go to stderr. `command` is `agent`, `status` is the
run's outcome, and `ok` is true only for `answered`.

```json
{
  "schema_version": "axis.output/v1",
  "command": "agent",
  "ok": false,
  "status": "turn_ceiling",
  "data": {
    "outcome": "turn_ceiling",
    "state": "failed",
    "reason": "turn_ceiling",
    "exit_code": 8,
    "turns": 2,
    "max_turns": 2,
    "final_text": "",
    "pending_approvals": [],
    "usage": {"tokens_in": 200, "tokens_out": 10, "estimated": false},
    "elapsed_ms": 9
  },
  "warnings": []
}
```

| `outcome` | exit code | meaning |
|---|---|---|
| `answered` | 0 | the model ended a round with no tool calls |
| `turn_ceiling` | 8 | the loop used every `--max-turns` round without a final answer |
| `needs_input` | 9 | at least one step needed an approval a piped run cannot give, or a tool the `--autonomy` mode hides |
| `failed` | 4 | the run returned an error, or the deadline or a signal ended it before an answer, including during its last round's tools; `data.error` says which |
| `failed` | 1 or 2 | the agent never started (bad flags, unknown role, config or backend startup); `turns` is 0 |

- `state` is the shared run-state word, the A2A and MCP terminal task state
  in MCP's spelling: `completed`, `failed` or `cancelled`. Every value is
  terminal. `reason` keeps what `state` alone loses and is absent otherwise.
  `outcome`, `status`, `ok` and the exit code are unchanged.

  | `outcome` | `state` | `reason` |
  |---|---|---|
  | `answered` | `completed` | absent |
  | `turn_ceiling` | `failed` | `turn_ceiling` |
  | `needs_input` | `failed` | `needs_input` |
  | `failed` | `failed`, or `cancelled` when the run's context was cancelled (a signal) | absent |

- An error wins over the other outcomes, and `needs_input` wins over
  `turn_ceiling` and `answered`: the model may have answered around the denied
  step, and a rerun with approval may do more.
- `final_text` is the newest assistant message's text. At the ceiling it is
  what the model said beside its last tool calls, often empty. It is empty on
  `failed`.
- `pending_approvals` is always an array. Each entry has `tool`, `request`
  (the approval text, up to 400 characters), `risk_score` and `clears`, what
  lets a rerun through: `--autonomy full`; `auto_approve_tools` for an
  external MCP tool, which asks in every mode unless `nodes.yaml` lists it
  under `mcp_servers.<server>.auto_approve_tools`; `interactive approval`
  for consult_model and any command scoring 75 or more (a safety rule's ask or
  a safety-blocked override), which no flag clears; or `none` for a `run_shell`,
  `run_on_node` or `fleet_exec` command a safety rule denies outright (score
  100), which guarded execution blocks again even after an interactive
  override.
- A call to a tool the `--autonomy` mode hides (for example `run_shell` in the
  default observe mode) also lands in `pending_approvals`, with `request`
  `hidden by the current --autonomy mode` and `clears` `--autonomy full`.
- A request the model retries is listed once.
- `--max-turns` must be at least 1 with `-p`, and `--format json` cannot be
  combined with `--desk-lease`.
- A flag that does not parse (a malformed value such as `--max-turns nope`, or
  an unknown flag) still gets a `failed` document with exit code 1, when the
  arguments before `--` ask for `-p` and `--format json` (in any case, as
  `--format` accepts it).
- With no `--model` and no `agent.default_model`, the model picker opens only
  when stdin and stderr are both terminals; otherwise the model resolves as it
  does for a non-interactive run. `--select` always opens the picker.
- `usage.estimated` is true when the backend reported no usage; `tokens_in` is
  then the conversation estimate.

Other commands with `--format json` retain their command-specific payloads.
They must still keep stdout parseable and send diagnostic prose to stderr; they
do not claim the `axis.output/v1` envelope until explicitly migrated.

### Explicit gateway mode

The gateway budget is advisory. AXIS divides the combined byte length of the system message and prompt by four, rounding down. It subtracts this estimate and a 64-token protocol reserve from the smaller of `--max-tokens` and 32768. The request needs at least one remaining output token and asks for at most 4096. The server may count tokens differently and refuse the request.

Use `axis agent -p --format json --gateway https://models.example.com --model <id> "instruction"`
for one plain inference request using an exact advertised model ID. Set
`AXIS_GATEWAY_API_KEY` when the gateway requires a bearer credential. Use
`--select` with text output and a terminal on stdin and stderr to pick an ID by number. `--help` prints command help without starting a request.

Gateway mode reports one maximum turn and counts a turn when it attempts the
completion request. Pending approvals are always empty. Failed completions can
include partial `final_text`. A model output limit produces the reason
`output_cap`. Usage is estimated when the gateway supplies no token counts. A `stop` frame completes the answer at a clean stream ending. The client treats a timeout or a following stream error as failed.

| Exit | Gateway outcome |
| --- | --- |
| 0 | Completed answer |
| 1 | Invalid arguments, URL, budget or selection |
| 4 | Catalog, connection, auth, redirect or completion failure |
| 6 | Output write failure |
| 7 | Exact model ID absent from a valid catalog |

## `ok` / `status` for status and task place

Keyed by the command’s `source` string and whether the snapshot has warnings
(see `docs/superpowers/specs/2026-12-03-agent-substrate-near-term-design.md`):

| `source` | Snapshot warnings | `status` | `ok` (before task-place overlay) |
| --- | --- | --- | --- |
| `daemon-cache` / `disk-cache` / `live` / `live-runtime` | empty | `fresh` | `true` |
| same | non-empty | `degraded` | `false` |
| `live-fallback` | any | `degraded` | `false` |

For `task place`, if `decision.OK` is false, envelope `ok` becomes `false`
while freshness `status` is unchanged. Text already exited 3 on no-fit; JSON
now matches that exit code after writing the body.
