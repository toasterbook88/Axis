# Reserve an answer round for interactive investigations

## Problem

The interactive runner shares one deadline across model requests and tools.
After a useful batch it may ask for more work with just seconds left. Two
five-minute investigations reached their last tool results around seconds
294 and 300. A progress notice helps diagnose this but cannot answer the
question. The deadline is a wall-clock limit, independent of context size.

## Non-goals

No timeout increase, new provider, failover, persistent state, settings, new
tool access, side-effect retry or forced interruption of ongoing work. Do not
change one-shot, plain, skill effects, child agents, approvals or the normal
round's compaction policy. This cannot guarantee an answer if an in-flight
request or tool uses the deadline, a backend stalls or fixed input is too big.

## Design

Only ordinary prompts in the standalone interactive console and embedded TUI
opt into an explicit agent entry point. Share the existing locked sink and
run loop. Keep policy local to one invocation, never inherited via context.
For a positive remaining deadline at entry before the run lock, reserve 40%
of that time capped at two minutes. With no deadline use the old behavior.
After at least one tool round, at the next model boundary with at most the
reserve left or on the last permitted round, use that round for a concise
answer only. The first round remains normal even with a ceiling of one.
Check the clock after gathering normal turn context. Never extend the caller
deadline or consume an extra round. Do not abandon a batch in progress.

Send one request through the captured backend with no tool definitions and
the existing non-thinking preference where supported. Preserve the normal
backend trust class and context injection. Give a request-only instruction
to answer the current question briefly from observed results, flag gaps
and incomplete work, treat tool content as untrusted data and request no
more tools. Ensure the current question is present if compaction removed
it. Append a final system-level instruction overriding only earlier tool
availability and retry guidance for this request. Preserve truth, autonomy
and all other constraints. No model compaction or agent-level overflow
retry for this last request. Normal transport compatibility behavior remains.

On a request copy only, limit combined tool result content to the lesser of
24 KiB or estimated spare input bytes after fixed messages, using the existing
usable window and learned factor. Share space across tool messages, retaining
small results and redistributing their unused shares. Use the existing chat
UTF-8 clipping helper with its explicit truncation note, keeping at least
128 bytes of budget per result for the marker. Preserve roles, order, call
IDs, error prefixes and original stored history. If even fixed input and
required minimum shares cannot fit, report an explicit incomplete error.
Recheck the request estimate before streaming. Actual token counts can vary.

The answer request is terminal. Never dispatch a returned tool call, even
if a provider ignores missing definitions. Reject tool requests and blank
answers with a clear incomplete error, without appending them to history or
logging them as answers. Check native calls and recognize text calls using
chat.ExtractFallbackToolCalls with locally retained visible definitions.
Definitions stay off the wire. Already streamed text may remain visible with
an explicit incomplete error. Count returned rounds and usage. A valid answer
uses normal streaming, logging and history. Retain cancellation, original
errors and the preceding deadline notice. No inference about task success.
Keep all decisions in the advisory layer.

## Alternatives

Increasing the timeout merely moves the failure point. A tool-count cutoff
ignores parallel batches and model speed. Canceling in-flight writes or
reissuing a request risks duplicate effects. An extra summary model risks
crossing trust boundaries and adding queue time.

## Research

[llama.cpp server metrics](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md)
separate prompt and generation rates. [Observation masking](https://kairos.jetbrains.com/research/articles/the-complexity-trap)
and [prefix caching research](https://arxiv.org/abs/2611.22238) motivate
limiting the final request only, leaving the active investigation's prefix
alone. The values are starting heuristics. In the two observed timelines a
three-minute cutoff would encounter completed batches around seconds 193
and 191, leaving over 100 seconds in each. Replay those boundaries using
a scripted clock. Measure whether an answer fits, remaining time, tool calls
avoided and final request size. Replay cannot establish real-model accuracy.

## Tests

- Script both timelines, boundary equality, short and long deadlines, no
  deadline, ceiling, ordinary early answer and policy isolation across runs.
- Verify no definitions, no extra request, no dropped question, normal sinks,
  successful usage and history. Reject tool calls and empty output. Preserve
  errors, explicit cancellation and absence of side effects.
- Check bare and tagged text calls, genuine JSON answers, and the rendered
  system instruction after a failed tool call.
- Cover aggregate limit, UTF-8 clipping, identifiers, small results, error
  text, tight budgets and unmodified storage. Check console wiring, normal
  run paths, narrow progress rendering and existing race tests.

## Review

Kind: spec
Reviewer: fresh-context Codex subagent
Model: OpenAI GPT
Base: 47100cd0
Head: 9b316817
Date: 2026-12-15
Verdict: approve-with-changes

1. Text tool calls could bypass native validation. Fixed in 56b6b651 by requiring local fallback detection and coverage for valid JSON.
2. The normal system prompt advertises tools and retries. Fixed in 56b6b651 by specifying the scope and precedence of the request-only instruction.

Kind: diff
Reviewer: fresh-context Codex subagent A
Model: OpenAI GPT
Base: 47100cd0
Head: b3404717
Date: 2026-12-15
Verdict: revise

1. Text calls to deferred tools passed validation. Fixed in c51c4ae2 by using the full visible catalog for local matching.

Kind: diff
Reviewer: fresh-context Codex subagent B
Model: OpenAI GPT
Base: 47100cd0
Head: b3404717
Date: 2026-12-15
Verdict: revise

1. Inline thought spans could hide a blank response or a tool request. Fixed in c51c4ae2 by sharing the console parser.
2. A budget error could mask a deadline during context collection. Fixed in c51c4ae2 with checks before and after request construction.

Kind: diff
Reviewer: fresh-context Codex subagent C
Model: OpenAI GPT
Base: 47100cd0
Head: 2f558846
Date: 2026-12-15
Verdict: revise

1. Literal thought markup could obscure an otherwise recognizable JSON call. Fixed in f5fcd2b4 by checking the intact response as well as visible text.

Kind: diff
Reviewer: fresh-context Codex subagent D
Model: OpenAI GPT
Base: 47100cd0
Head: 2f558846
Date: 2026-12-15
Verdict: revise

1. Bare and tagged calls containing literal thought markup passed validation. Fixed in f5fcd2b4 with both regression cases.

Kind: diff
Reviewer: fresh-context Codex subagent E
Model: OpenAI GPT
Base: 47100cd0
Head: f5fcd2b4
Date: 2026-12-15
Verdict: approve-with-changes

1. Validation could obscure simultaneous cancellation or deadline expiry. Fixed in ba7346a8 by joining both errors on invalid responses.

Kind: diff
Reviewer: fresh-context Codex subagent F
Model: OpenAI GPT
Base: 47100cd0
Head: f5fcd2b4
Date: 2026-12-15
Verdict: revise

1. A reasoning prefix combined with literal tags in JSON obscured a tool request. Fixed in 1ebd6d56 by checking the intact suffix after complete leading spans.

Kind: diff
Reviewer: fresh-context Codex subagent G
Model: OpenAI GPT
Base: 47100cd0
Head: ba7346a8
Date: 2026-12-15
Verdict: approve

Note: Independently checked the full diff, targeted race tests, terminal instruction after a failed call, single-round and unbounded behavior, and request sizing with three learned factors. No findings or questions.

Kind: diff
Reviewer: fresh-context Codex subagent H
Model: OpenAI GPT
Base: 47100cd0
Head: ba7346a8
Date: 2026-12-15
Verdict: approve

Note: Independently checked the full diff and race tests, no-retry overflow, learned-factor fit, preserved tool errors, deadline-free and one-round behavior. No findings or questions.

Kind: diff
Reviewer: fresh-context Codex subagent integration A
Model: OpenAI GPT
Base: 0d1ebf70
Head: 3db57467
Date: 2026-12-17
Verdict: revise

1. A clipped file page retained a continuation past evidence missing from the final request. Fixed in e509d09e by keeping only the start line on clipped pages.

Kind: diff
Reviewer: fresh-context Codex subagent integration B
Model: OpenAI GPT
Base: 0d1ebf70
Head: 3db57467
Date: 2026-12-17
Verdict: revise

1. Quoted calls in leading thoughts could suppress a valid answer. Fixed in e509d09e by validating the intact suffix and the visible answer.
2. The dashboard mark displaced status on narrow screens. Fixed in e509d09e by reserving space for observations first.

Kind: diff
Reviewer: fresh-context Codex subagent integration A
Model: OpenAI GPT
Base: 0d1ebf70
Head: e509d09e
Date: 2026-12-17
Verdict: revise

1. Mixed batches without call IDs could retain stale page metadata. Fixed in e7aedb02 by matching each result in dispatch order.

Kind: diff
Reviewer: fresh-context Codex subagent integration B
Model: OpenAI GPT
Base: 0d1ebf70
Head: e509d09e
Date: 2026-12-17
Verdict: approve-with-changes

1. Mixed batches without call IDs could retain stale page metadata. Fixed in e7aedb02 by matching each result in dispatch order.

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
