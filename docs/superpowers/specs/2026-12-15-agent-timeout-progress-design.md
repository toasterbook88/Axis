# Show tool progress when an interactive agent turn times out

## Problem

A multi-round read-only investigation can reach the turn deadline after many tools
succeeded. The console retains individual cards and streamed text, then prints an
error. The operator must scroll back and count what ran before deciding whether
to repeat a potentially expensive or side-effecting operation. A successful call
alone says nothing about whether its result answered the question.

## Non-goals

No automatic retry, new model call, timer change, log schema, history injection,
new configuration, provider switch or tool policy change. No new claim about
hardware, inferred intent, task success or the cause of a slow response. Leave
plain and one-shot modes alone. Context trimming is a separate experiment.

## Design

Keep the change in the interactive agent console shared by the TUI and standalone
console. Count successful and failed tool callbacks on the per-turn bridge in
internal/console/bridge.go. Use concurrency-safe counters, increment once per
ToolSucceeded or ToolFailed invocation, and exclude pending, output and skipped
events. No call IDs, names, arguments, result text or summaries in the counters.
Do not derive counts from retained cards, which are subject to display limits.

After the runner returns and the writer has flushed in cmd/axis/agent_console.go,
if the returned error matches context.DeadlineExceeded via errors.Is and at least
one terminal callback was observed, append the following text to the original
error using a wrapping error. Preserve errors.Is and the full original message.

    Turn incomplete. Tool calls succeeded 19, failed 0. Check tool cards before retrying.

Use actual decimal counts. This is a generic timeout notice for both stream idle
and overall deadlines. Do not infer which timer fired. Suppress the notice for
explicit cancellation (including a canceled parent context), success, unrelated
errors, and timeouts with no terminal callbacks. Keep the original completion
message type and turn ID. Never transfer counts to the next queued turn. Preserve
partial output and existing error rendering, late-message rejection and history
behavior. Do not change the error seen by the session logger. Count forwarded
child callbacks too. Coverage is limited to deadlines returned as errors.
The runner may record a failed outcome yet return nil when a deadline expires
during the final round's tools. Never infer failure from a late context check.

Only Layer 5 presents observations about this turn. Layers 1 and 2 remain the
authority for facts and snapshots, Layer 3 owns placement and Layer 4 owns
execution. No interpretation of returned data or additional execution is needed.

## Alternatives

Increasing the deadline delays feedback and leaves the same failure mode.
A generated recap competes for the same service that just timed out. Automatic
resubmission can duplicate side effects. Existing cards alone require a manual
audit. A progress line on every callback adds noise during healthy turns.

## Research

[llama.cpp server metrics](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md)
separate prompt processing, decoding and queued work. Decode speed cannot
establish how many calls completed. [Observation masking research](https://kairos.jetbrains.com/research/articles/the-complexity-trap)
and [cache-aware evaluation](https://arxiv.org/abs/2611.22238) motivate a later
comparison of bounded tool output against the unchanged baseline. These studies
do not establish a universal budget for interactive local inference.

This change targets visibility only. Two counters use constant space and zero
extra inference. Measure by replaying a synthetic sequence of 19 successful
calls followed by a timeout, asserting both counts, the original error and
exactly one runner invocation. Do not claim a throughput improvement.

## Tests

- A fake console runner issues 19 successes then a wrapped deadline, with and
  without streamed text. Assert writer flush precedes completion, preserved
  error identity and text, one notice, no extra runner call or raw tool fields.
- Mixed successes, failures, skips and pending events including concurrent
  callbacks. Check counts under the race detector. Include a failed-only turn.
- Idle timeout wrapping deadline, zero calls, cancellation, canceled context,
  unrelated error and normal answer. Ensure notices appear only where specified.
- Expired context with completed calls and a nil runner error gives no notice.
- Consecutive turns and existing queued and abandoned turn tests ensure no
  count reuse or late output. Check narrow console rendering for clipping.

## Review

Kind: spec
Reviewer: fresh-context Codex subagent
Model: OpenAI GPT
Base: 16ff13da
Head: 33c1675b
Date: 2026-12-15
Verdict: approve-with-changes

1. Deadline during the final round may leave a nil runner error. Fixed in fa47f344 by limiting the notice to returned deadline errors and requiring a nil-error regression test.

Kind: diff
Reviewer: separate fresh-context Codex subagent
Model: OpenAI GPT
Base: 16ff13da
Head: c8306b27
Date: 2026-12-15
Verdict: approve

Note: Reviewed the full diff in an isolated clone and ran targeted race tests, including repeated cancellation, late-event, queue and deadline cases. No findings or open questions. No live provider test.

Kind: diff
Reviewer: fresh-context Codex subagent integration A
Model: OpenAI GPT
Base: 0d1ebf70
Head: 3db57467
Date: 2026-12-17
Verdict: revise

1. The changelog implied that timeout notices named individual tools. Fixed in e509d09e by specifying when the console reports counts.

Kind: diff
Reviewer: fresh-context Codex subagent integration B
Model: OpenAI GPT
Base: 0d1ebf70
Head: 3db57467
Date: 2026-12-17
Verdict: revise

1. The changelog implied that timeout notices named individual tools. Fixed in e509d09e by specifying when the console reports counts.

Kind: diff
Reviewer: fresh-context Codex subagent integration A
Model: OpenAI GPT
Base: 0d1ebf70
Head: e7aedb02
Date: 2026-12-17
Verdict: approve

Note: Rechecked the large-page and missing-ID reproductions with the race detector. Direct reads, deferred EOF pages, mixed batches and repeated IDs passed.

Kind: diff
Reviewer: fresh-context Codex subagent integration B
Model: OpenAI GPT
Base: 0d1ebf70
Head: e7aedb02
Date: 2026-12-17
Verdict: approve

Note: Rechecked the mixed batch with absent IDs. The previous failure is resolved. Earlier rechecks covered the quoted-call, timeout and narrow-header cases.
