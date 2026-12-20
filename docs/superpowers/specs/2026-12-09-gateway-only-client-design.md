# Gateway-only inference for AXIS clients

Draft for spec review.

Base: `5585a0a62b012aaf403901a91b4ab1601e27996c`.

## Problem

The ordinary `axis agent` startup loads cluster runtime context before choosing its backend. The explicit model lookup can find additional IDs on configured backends, but requires `ai.yaml` and can prefer a locally installed Ollama copy. The picker builds choices from node observations and configured roles. An inference-only client needs to query one trusted OpenAI-compatible gateway for its catalog and send requests there without a local engine, SSH credentials, a cluster snapshot, or an inference configuration file.

## Non-goals

- Cluster planning, execution, tools, memory, MCP, and inference routing policy remain with their existing owners. Gateway-only mode performs model listing and inference.
- The existing agent command without the gateway flag keeps current loading, roles, provider preferences and tool behavior.
- This slice does not publish deployments, prove downstream readiness from listings, supply gateway roles, implement cross-provider fallbacks, or expose gateway admin APIs. It does not add a client-side model registry or custom credential store.

## Design

Add explicit `axis agent --gateway <https-base>`. One optional `AXIS_GATEWAY_API_KEY` bearer credential applies to this explicit gateway only. Require `-p`, a nonempty positional instruction, and exactly one of `--model` or `--select`. The operator chooses the alias. The first slice makes `--select` a text-mode action with TTY stdin and stderr, even when stdout is redirected. Draw the full escaped IDs with numbers and a prompt on stderr. Keep stdout for the response. Accept an exact number from the terminal and fail before inference on cancellation, missing terminal or an invalid number. Honor cancellation while waiting without altering terminal attributes. Accept only `--gateway`, `--print`, `--format`, `--model`, `--select`, `--system`, `--timeout`, `--max-tokens`, and inherited `--no-color`. Reject every changed flag outside this allowlist before network work, including a caller-supplied value that equals its default. Future execution flags fail closed in gateway mode. Standard Cobra `--help` is an explicit informational request and performs no gateway operation. Do not silently start the ordinary agent session.

At the root `PersistentPreRunE`, detect the explicit gateway mode on the `agent` command using the parsed flag's `Changed` status. Keep `ui.Init` and skip Cortex client initialization, `nodes.yaml` loading, and webhook validation or registration. Leave root behavior unchanged for all other invocations. In the agent `RunE`, branch after input and output validation and before desk leases, console startup, cluster context, history, or tool registration. Reuse the existing OpenAI request types or transport seams where their behavior fits. The gateway adapter owns its strict single-attempt stream behavior. Do not construct the ordinary `agent.Agent`: its initializers and `Run` add local instructions, context, telemetry or tools. A single shared result/serializer seam can render the success or failure expected by `-p --format json`. The gateway branch owns exactly one machine result from startup through completion, and the ordinary deferred writer must never also emit on that branch. Text mode streams assistant text and preserves CLI diagnostic behavior. Output to an attached terminal or pipeline honors cancellation when backpressured. A cancelled command gives a writable machine output destination a short opportunity to receive its failure document. If writing output fails or remains blocked after cancellation, return I/O exit 6. No Git workdir state or repo instructions are sent. Send the user message and an explicitly requested system prompt, with no tool schemas. A tool-only response fails with a clear diagnostic and never executes a tool. Respect cancellation and the existing operator-supplied total context ceiling. Always cap it at the existing conservative unknown-window policy in this slice, which has no source of trusted per-route limits. Use the existing message-size heuristic with a fixed documented reserve for protocol overhead and at least one output token. Reject an estimated oversized input before POST. Supply the remaining budget as `max_tokens`, with a separate bounded default output maximum. Label the estimate as advisory and surface a server refusal without resubmission.

On startup, normalize the user’s explicit HTTPS origin and optional base path once, verify TLS through the system trust store, and reject user info, query strings, fragments and ambiguous path encodings. Use the same origin, auth and path prefix for `/v1/models` and `/v1/chat/completions`. Reject redirects for both requests so neither credentials nor prompts move to another origin. Resolve no environment-derived endpoint and perform no network discovery. Use a cloned transport with `Proxy=nil`. Proxy environment variables do not choose a network peer. Send gateway requests over TLS with HTTP/1.1 so ambient Go HTTP/2 frame debugging cannot log bearer headers or response bodies. Prefixes that already end in `/v1` keep it exactly once. Bound listing and inference operations by caller cancellation and configured deadlines. Issue exactly one completion POST with the documented minimal request body and no optional negotiation parameters that trigger compatibility retries. On non-200 response, report the status and an internal bounded diagnostic without echoing any response body, URI credentials, or auth header to stdout, stderr, JSON, history, or logs. Reject every redirect, including same-origin 307 and 308. For SSE, accept `finish_reason=stop` at clean EOF or `[DONE]` when no contradictory finish reason occurred, with actual assistant content. A `stop` frame can be followed by usage or an error. Read through the normal terminal marker or clean EOF so a subsequent error or a stalled connection still fails. Enforce a bounded read and the configured deadline. `length` is a failed completion with reason `output_cap`; `content_filter`, `tool_calls`, unknown terminal reasons, tool calls mixed with text, and reasoning without answer content also fail. EOF without completion, error frames and malformed frames fail after streaming any text already received. JSON retains partial text in the existing failure shape and never reports it as answered. Report `max_turns=1`, `turns=0` before any completion POST and `turns=1` once attempted. Set `usage.estimated` when trusted usage was absent; never mark estimated counts as measured.

| Outcome | CLI and JSON exit code |
| --- | --- |
| Valid completed assistant answer | 0 |
| Invalid flags, URL, input ceiling or selection arguments | 1 |
| Exact ID absent from a successfully validated listing | 7 |
| Output write failure | 6 |
| Listing, TLS, auth, redirect, or completion failure | 4 |

The visible selector contains the exact nonempty IDs advertised by this gateway for this credential. Deduplicate and sort by exact ID, present escaped single-line labels with unambiguous indices, and map selection back to the separate raw ID. Preserve that exact ID in the request. Use an explicit distinction between advertised and known serving. An HTTP 200 catalog cannot establish route health. Unknown or invalid model choice returns a clear error before inference, and listing, TLS, auth or request failure ends the gateway-only operation without deriving another backend. A gateway may route to a fallback under its own policy. For the live acceptance fixture, a trusted observer pairs the actual completion with `x-litellm-model-id` when the gateway supplies that header. Without it the CLI result establishes completion only. Gateway deployment attribution stays separate from the public output schema.

## Alternatives

- Add a model role per alias in `ai.yaml`. Existing clients can use this, but the list drifts from the gateway and a clean host needs fleet/client configuration.
- Use the normal agent with a new configured backend. This still loads cluster runtime and may check local models before selecting the configured path.
- Add a wholly separate inference command. That would isolate semantics but duplicate model selection and the one-shot output contract. Explicit gateway mode gives one opt-in path through the current agent CLI.

## Research

The ordinary runtime load is visible in `cmd/axis/agent.go`; `cmd/axis/agent_explicit_model.go` checks local Ollama before the configured backend lookup. `internal/agent/cloud_backend.go` already normalizes `/v1` and sends bearer auth, but its default client follows normal Go redirect rules. The design needs a scoped redirect policy for both metadata and completion, plus evidence that the ordinary constructor still behaves as before. `cmd/axis/desk_lease.go` provides in-repo prior art for a single POST, bounded body, status-only errors and `http.ErrUseLastResponse`, which leaves 3xx for the non-success path. Do not import the desk lease orchestration into the gateway adapter. [Go HTTP Client](https://pkg.go.dev/net/http#Client) · [LiteLLM model discovery](https://docs.litellm.ai/docs/proxy/model_discovery)

The performance constraint is one ordinary bounded listing operation per invocation, followed by the selected inference request. No latency benefit is claimed until measured against representative gateway responses. The initial integration should count gateway calls and prove zero daemon, SSH, and local Ollama probes.

## Acceptance cases

- Use an isolated empty AXIS home and one HTTPS fixture that lists two exact IDs. Inject the fixture trust root and a test dialer through an internal client seam, with no public way to relax TLS. Use the test dialer to assert that unauthorized targets were never contacted. A supplied alias and an interactive selection each produce a request to the same fixture origin with their exact alias and expected auth. The CLI returns actual response text and the correct one-shot machine outcome.
- Verify repeatable catalog ordering, omission of empty model IDs, safe rendering of untrusted IDs, correct `/v1` path normalization, clear failure on oversized or malformed list responses, and exact-ID availability checking.
- Run through the normal root CLI entry point. Empty and populated homes get the same bounded behavior with registered webhook URLs, Cortex configuration, local Ollama and a repository instruction file present as tripwires. Assert zero external DNS or network traffic outside the gateway, no fleet configuration load, and no history, telemetry, tool, agent instruction or daemon side effects. Invalid or conflicting flags take the same isolation path. Iterate parsed flag definitions and verify all changed non-allowlisted flags fail closed. Set `HTTPS_PROXY` to a tripwire endpoint and assert zero proxy connections. A fake tool request produces no tool calls. The ordinary agent path’s configured choices and root initialization remain covered independently.
- Assert exactly one `axis.output/v1` document in machine mode for successful inference, an invalid gateway URL, a model mismatch, blocked redirect, and a stream failure. Assert each documented process and JSON exit code. Use a golden fixture for `turns`, `max_turns`, and estimated usage. Keep text and JSON stdout and diagnostic stderr consistent with the one-shot CLI contract.
- Reject redirects to a second listener and same-origin 307 and 308 for both listing and completion. The second listener receives neither bearer nor prompt. Return auth failures with no retry even when a 401/403 response body names `stream_options` or contains a sentinel secret. Confirm ambient HTTP/2 frame tracing does not expose either the credential or that body. Verify zero secret leakage through text and JSON. Assert exactly one allowed completion POST. Invalid flag combinations require zero network calls.
- Exercise valid `stop`, `[DONE]`, `length`, `content_filter`, reasoning-only, unknown terminal reason, incomplete EOF, malformed frames, JSON error frames, tool-only and mixed text/tool frames. Verify that partial content is never a complete answer. Exercise low and high context ceilings and oversized instruction rejection before POST, and assert the tested output token cap.
- Exercise interactive selection with stdout redirected and TTY stderr, non-TTY refusal, cancel, signal cancellation during the wait, and long IDs containing control characters or differing only in their suffix. Check the posted ID exactly matches the selected value.
- On an inference-only client and a second peer, compare the authorized gateway model IDs and complete one synthetic request. Confirm the response deployment if the gateway supplies trustworthy correlation, and repeat the client checks after the deployment cutover. Record target-specific evidence in the private rollout plan. The clean client runs without a local model YAML, local serving engine, or SSH credentials for inference.

## Review

Kind: spec
Reviewer: Claude Code fresh-context session
Model: Claude Opus 5.5
Base: fff718f43a242533985d496109e138c6daacea33
Head: 288fec4fd51cc518a90329f640d8cad7ace1f527
Date: 2026-12-09
Verdict: approve-with-changes

1. Proxy policy and the proxy tripwire were missing. Fixed in 0d1549c30a13d34522b1321aa205cda435bdca46.
2. Stream terminal cases and output-cap behavior were incomplete. Fixed in 0d1549c30a13d34522b1321aa205cda435bdca46.
3. Conflicting flags needed a fail-closed allowlist. Fixed in 0d1549c30a13d34522b1321aa205cda435bdca46.
4. Exit statuses for input, catalog and request failures were unspecified. Fixed in 0d1549c30a13d34522b1321aa205cda435bdca46.
5. The no-redirect transport precedent was missing from research. Fixed in 0d1549c30a13d34522b1321aa205cda435bdca46.

Questions:
- How does the TLS fixture get trusted and measure unauthorized network access? Verified: the design specifies an internal test trust-root and dialer seam.
- Which response limit and machine metadata apply? Verified: the design defines the conservative cap, request count and estimated usage contract.
- Does the spec name an operator client? Verified: this revision uses a generic inference-only client. Private acceptance lives in the rollout plan.
- How is receipt evidence obtained and is max_tokens accepted by the chosen gateway? Verified: the design names x-litellm-model-id for optional attribution. The baseline synthetic peer probe used max_tokens on the intended gateway and received a response from the expected deployment. Unsupported caps on other deployments remain a terminal request failure in this slice.

Kind: spec
Reviewer: Codex fresh-context transport reviewer
Model: GPT-6.2
Base: fff718f43a242533985d496109e138c6daacea33
Head: a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02
Date: 2026-12-09
Verdict: approve

Questions:
- Do cancellation and output failures have a defined boundary? Verified: the spec documents bounded output and exit 6. The follow-up review exercised the actual executable with blocked stderr and closed stdout.

Kind: diff
Reviewer: Codex fresh-context transport reviewer
Model: GPT-6.2
Base: fff718f43a242533985d496109e138c6daacea33
Head: a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02
Date: 2026-12-09
Verdict: approve

1. The final error diagnostic could block on unread stderr after gateway cancellation. Fixed in a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02.
2. Interrupted output and broken stdout could report the wrong exit status. Fixed in a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02.

Kind: diff
Reviewer: Codex fresh-context CLI reviewer
Model: GPT-6.2
Base: fff718f43a242533985d496109e138c6daacea33
Head: a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02
Date: 2026-12-09
Verdict: approve

1. The final error diagnostic could outlive the cancelled terminal write. Fixed in a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02.
2. Request cancellation overwrote the interrupted stream writer exit status. Fixed in a5b25a6301dd1e0f4cfd1c85a7311fe4e3d55c02.

Kind: diff
Reviewer: gw1
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 08ab6db635b05262be7ce8767db488986d0f7123
Date: 2026-12-20
Verdict: revise

1. [major] Reject choice and delta errors following partial content. Fixed in 3bf9ce63.
2. [minor] Observe clients outside the gateway transport. Fixed in 3bf9ce63.

Kind: diff
Reviewer: gw2
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 08ab6db635b05262be7ce8767db488986d0f7123
Date: 2026-12-20
Verdict: revise

1. [major] Verify command isolation at process scope with a positive control. Fixed in 3bf9ce63.

Questions:
- Do the historical records cover this change? verified: two new independent reviews below cover the recovered implementation.
- Is deployment acceptance complete? open: rollout and live inference were outside the fixture-based review.

Kind: diff
Reviewer: gw1
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 3bf9ce633b1ece09b30d78bebc02030932538f15
Date: 2026-12-20
Verdict: approve

Note: Rechecked the recovered diff including the nested error regressions and process isolation evidence. Historical reviews above cover older code.

Kind: diff
Reviewer: gw2
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 3bf9ce633b1ece09b30d78bebc02030932538f15
Date: 2026-12-20
Verdict: approve

Note: Rechecked the recovered diff including the nested error regressions and process isolation evidence. Historical reviews above cover older code.
