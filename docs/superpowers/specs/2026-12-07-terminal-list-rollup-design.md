# Terminal list summaries for the CLI, agent and MCP

## Problem

At base `6a77a490`, fleet-wide agent and MCP list calls serialize the full host inventories. Clients must add up host states and panes. A question about counts therefore places pane titles, working directories and process metadata in model context even when the caller only needs a count.

## Non-goals

The change concerns already collected terminal-list metadata. Enrollment, SSH, cache policy, opt-in, pane identity checks, status and content reads keep their existing behavior. The machine-to-machine output of `terminal list --local --format json` remains a single HostInventory.

## Design

1. Summarize the host inventories returned by Service.List after filtering and cache reconciliation. Count each host in one state bucket: live, cached, disabled, unreachable, Herdr unavailable, error, or other. Count panes present in the result, including cached observations, and preserve the host's stale marker and observation timestamp so a client can distinguish cached evidence from current evidence. Count a transcript reference only when the pane has a nonempty agent-session value. An opaque ID and a path both qualify. Count read permission independently. A reference alone does not establish that a transcript is readable.
2. Produce one deterministic totals sentence and structured totals, plus one row per host with counts by agent label, transcript references and read permission. An empty agent label groups as `unlabeled`. Host rows carry typed error codes. Omit free-form error text from model-facing host rows because remote diagnostics can include paths or other incidental detail.
3. The interactive CLI text begins with the same totals sentence, then shows its existing inventory. Fleet CLI JSON gains a summary and keeps its existing host records. Agent and MCP listings intentionally change their output contract. Both return the time the list operation started (top-level `observed_at`) and the summary. Use `summary.hosts[].evidence` and the host row’s `observed_at` to determine inventory freshness. A nonblank node selector additionally returns a compact pane index with targeting identifiers, agent, agent status, read permission and transcript-reference presence. Empty results must still expose zero totals. Omit titles, working directories, process lists, free-form host diagnostics and raw session reference values from both tool forms.
4. The agent completion event and session log must quote the same totals sentence as the CLI. Add the changed tool response shape under Breaking in the changelog and update tool descriptions and docs/runbooks/mcp-network-tools.md. Document the two-step discovery path: list the fleet for counts, then name a node to obtain pane and terminal identifiers for status or read.


## Output and freshness

Host status describes the last list attempt. A host inventory is current when its status is live and its evidence is fresh. A matching cache entry with a nonzero observation time supplies last-seen evidence on a cached-only read, or when an unreachable host returns retained panes. A cache miss, a failed probe with no retained panes, and a disabled or error row have no observed inventory for this report. A failed attempt timestamp must never imply an observed inventory. When an empty historical inventory cannot be distinguished from a failed probe, report no observation. Preserve the original full inventory in CLI JSON.

Classify each host row as `current`, `last_seen` or `not_observed`. Give current and last-seen pane counts separately in structured totals and in the sentence. Identify the oldest contributing last-seen observation and the number of hosts with no observation. Keep an inclusive pane count for consumers that explicitly want all returned records. A genuinely zero-host result says “no hosts observed”. Cache lock or decode failure for a nonempty selection must return an explicit failure or preserve one typed unavailable row per selected node. Test this through Service.List with two configured nodes and corrupt cache JSON. Existing clean first-read cache misses retain one unavailable observation per selected node. Neither a cache read failure nor a partial sample establishes that the fleet is empty.

The tool response permits only `observed_at`, `summary`, and (for a selected node) `panes`. Serialize the summary sentence and totals before any host rows so larger listings retain their counts when an agent clips tool results. Test the actual conversation input with a 2048-character cap. Host rows permit node, status, evidence classification, observation time when known, stale flag, pane count, counts by agent and agent status, transcript-reference count, read-allowed count, and typed error code. The pane index permits only `pane_id`, `terminal_id`, `agent`, `agent_status`, `read_allowed` and `has_transcript_ref`. Assert allowed keys using both tool handlers. Continue to omit free-form denial and error text. Local CLI retains the detailed diagnostics.

Use “unlabeled” for list entries that lack an agent label. By-status counts, including blocked, let a caller identify the relevant host in the first fleet response. The status/read descriptions direct callers to a node-scoped list for identifiers. The runbook documents `cached_only` for a follow-up that reuses an observation. Measure both the old full-inventory and the compact fleet representation in bytes on a fixed synthetic multi-host fixture and document the reproducible command. The result measures list serialization before any downstream truncation.

## Alternatives

Asking each client to count the raw records duplicates logic and still discloses every pane's metadata. Adding a second summary tool preserves the old response shape, but leaves every existing model caller exposed to the original default payload. Keep detailed inspection in the CLI and node-specific status/read tools.

## Research

The source contract in [the original terminal-awareness design](2026-12-05-axis-terminal-awareness-design.md) describes host-level freshness, node opt-in and pane targeting. The existing list, status and read split permits a summary without a new RPC or SSH probe. The optimization is structural: a fleet tool result has one summary row per host and no pane index. Test that adding another pane of the same agent changes totals without adding an identifier or copying its title/path. No latency claim is made.

On the committed fixture of three synthetic hosts and ten panes per host, the previous full-inventory tool representation serialized to 8,028 bytes. The projected fleet representation at `6e67f4d` serialized to 1,096 bytes (86.3% smaller). Reproduce with `./hack/hermetic-go-test.sh ./internal/terminals -run TestTerminalListFleetPayloadSize -v -count=1`. Both tools use this projection. These are serialized bytes before model-context clipping.

## Tests

Use synthetic host names. Exercise mixed host states, missing/unknown status, cached metadata and stale/error observations, zero hosts, an unlabeled pane and independent read/reference counts for both opaque IDs and paths. Check CLI text and JSON, including the local SSH wire shape. Feed a nonempty tool result to formatToolResultSummary and assert the recorded completion quotes the same sentence. Check fleet and node calls in both tool handlers, stable IDs for targeting, and absence of hidden metadata and free-form diagnostics. Verify import tiers and public-boundary checks on tracked candidate files.

## Review

Kind: spec
Reviewer: fresh-context Codex reviewer
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: d9d0d30d9c54ed46fb457e1da5d7a16375c7ba44
Date: 2026-12-07
Verdict: approve-with-changes

1. Major: the completion formatter would report an empty fleet when consuming the proposed output. Fixed in 4efe7d2.
2. Minor: a session reference may be an opaque ID or a file path. Fixed in 4efe7d2.

Note: The reviewer checked both handlers and independently reproduced the old formatter's zero result. The source declares both reference kinds.

Kind: spec
Reviewer: fresh Copilot CLI session
Model: Claude Opus 5.5
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: d9d0d30d9c54ed46fb457e1da5d7a16375c7ba44
Date: 2026-12-07
Verdict: approve-with-changes

1. Major: legacy completion events decode the old shape. Fixed in 6e67f4d.
2. Major: an inclusive pane count can conceal stale or missing observations. Fixed in 6e67f4d.
3. Minor: an omission list alone does not constrain which keys are disclosed. Fixed in 6e67f4d.
4. Minor: a fleet caller cannot identify blocked agents without additional requests. Fixed in 6e67f4d.
5. Minor: serialized output size was unmeasured. Fixed in cf6279c.
6. Minor: the CLI calls an unlabeled pane a shell. Fixed in 6e67f4d.
7. Minor: the breaking change and the node-scoped identity discovery path need documentation. Fixed in 6e67f4d.

Questions:
- Does the deferred bridge use the same formatter? Verified: the regression uses Agent.Run through the bridge and inspects the observer and persisted event.
- Does first-use cached-only return zero rows? Verified: an absent file retains a row for each selected node. An unreadable cache had instead hidden the selected nodes.
- Is default-deny remediation still exposed? Verified: the compact tool projection carries the typed code. The detailed CLI retains diagnostics and the runbook describes opt-in.
- Can the conversation clip the result? Verified: the 2048-character conversation fixture clips host rows while preserving the report and totals.

Note: The review was static. The tests and measurement above were run separately against the corrected implementation.

Kind: spec
Reviewer: fresh-context Codex reviewer
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 418ff73a1d8cdcfa09e5426d287fc7f412865bea
Date: 2026-12-07
Verdict: approve-with-changes

1. Major: cache corruption lost the selected host count. Fixed in 6e67f4d.

Note: A two-node corrupt-cache regression covers the failure at the service boundary.

Kind: diff
Reviewer: fresh-context Codex reviewer
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 0a9114b46a7e4da259cde3de642bde98c12c505c
Date: 2026-12-07
Verdict: revise

1. Major: default deferred completion logged the result length instead of pane totals. Fixed in 6e67f4d.
2. Minor: the report appeared after the host array and could be lost when the conversation clipped the response. Fixed in 6e67f4d.

Kind: diff
Reviewer: fresh-context Codex reviewer A
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 6e67f4d88f49a4094ac5212e3b19671641708d95
Date: 2026-12-07
Verdict: revise

1. Major: an empty cached host set the reported age of panes from a different host. Fixed in 177dbb2.
2. Major: the revised freshness contract needs a recorded independent spec review. Fixed in the spec review record below.
3. Minor: the payload measurement needed a reproduction command. Fixed in cf6279c.

Kind: diff
Reviewer: fresh-context Codex reviewer B
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 6e67f4d88f49a4094ac5212e3b19671641708d95
Date: 2026-12-07
Verdict: approve-with-changes

1. Major: the recorded review predated the expanded evidence contract. Fixed in the spec review record below.
2. Minor: the measurement lacked a documented reproduction command. Fixed in cf6279c.

Kind: spec
Reviewer: fresh-context Codex reviewer of the complete amended contract
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: e9e7619c1a6546fda154b3f671b13be186fdb6b5
Date: 2026-12-07
Verdict: approve-with-changes

1. Minor: the list start and the time of the last inventory observation are distinct. Fixed in 1e7c765.

Note: The reviewer exercised both tool entry points, the CLI, cache lock failure, observation timestamps, and the payload fixture.

Kind: diff
Reviewer: independent Codex reviewer A, final review
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 2512f41927fd93be1eb9f0da3b3c64fb4934b0d2
Date: 2026-12-07
Verdict: approve

Note: Replayed the earlier oldest-pane failure, both row orderings, the empty-only case, tools, cache failure and clipping. The payload measurement and both boundary checks passed. No findings or open questions.

Kind: diff
Reviewer: independent Codex reviewer B, final review
Model: OpenAI
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 2512f41927fd93be1eb9f0da3b3c64fb4934b0d2
Date: 2026-12-07
Verdict: approve

Note: Reproduced 8028 detailed bytes and 1096 projected bytes. Checked timestamp semantics, the CLI, both handlers, import tiers and the public boundary. No findings or open questions.
