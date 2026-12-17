# Bounded local file reads for small agent windows

Base: 16ff13daa820921b52abff28ef2c8a8604876487

## Problem

The local read_file tool accepts only a path. A five-line question can put an entire file
in protected recent history. In a synthetic observe session with the existing 13,642-byte
instructions fixture, a 32,768-token caller limit and an 8,192-token target, a 205-line
file (68 bytes per line) took the estimate from 6,275 to 9,760 tokens even when the call
supplied max_lines=5. A short follow-up still took 9,766. Only 7,168 tokens were usable.

## Non-goals

No remote reads, changes to permissions, history rewriting, new UI, tokenizer or retries.
This limits the contribution of new successful local reads. Other tools, a full fixed
prompt, changing turn context, model switches or a newly discovered smaller window can
still exceed the estimate. Existing overflow handling and compaction stay in place.

## Design

- Add optional positive integers start_line (one-based, default 1) and max_lines (default
  through EOF) to local read_file. Null means omitted. Reject invalid numbers, including
  zero. Keep path validation, scope, cancellation and deferred tool_call dispatch.
- Read text with LF boundaries, retaining CRLF and the final unterminated line. Bound
  skipping to 1 MiB before the requested start, and bound the selected input to 32,000
  bytes plus lookahead. Report an unreachable start or a skip beyond the limit clearly.
  Check cancellation before opening and between bounded reads while skipping and selecting.
  Reopen the current file per call. No snapshot across pages.
- Leave a complete file that fits unchanged, including an empty file. For a partial file
  return a short leading range label, the next start_line when more follows or EOF when
  the range ends there, and only the selected text. When the next raw byte offset exceeds
  1 MiB, state that more data lies beyond the skip limit and omit the continuation. A next
  offset of exactly 1 MiB remains usable. Prefer whole lines. If even the first
  line is too large, identify a partial line and include a UTF-8 safe prefix without
  claiming the remainder was read or offering a line that skips unread text. Count bytes
  after replacing invalid UTF-8. Include labels in both the 32,000-byte result ceiling
  and the registry's conversation entry cap. Keep operator feedback free of file text
  and avoid counting a label as a source line.
- In the agent loop after appending the assistant calls and before dispatch, estimate the
  pending request with the same turn context, tool schemas and current budget state,
  including any learning from the preceding request. For batches that may read a file,
  share half the remaining estimated bytes evenly across all live calls. With usable U,
  estimate E, factor k and N calls, cap each local read at floor(2 × max(0,U−E) / k / N)
  bytes in addition to the ceilings above. Pass the cap per batch through context, never
  mutable registry state. If fewer than 128 bytes remain per call, return a short error
  suggesting a fresh context. Other tools keep their existing limits. A standalone registry
  has no round estimate and uses the fixed ceilings only.

## Alternatives

A line limit alone leaves long lines and path-only callers exposed. Shrinking every recent
result on the wire can hide unrelated evidence. Reserving half the available space gives
a short follow-up room even if the next prompt carries a little more turn context.

## Research

The [entry cap](2026-11-04-agent-tool-result-cap-design.md) limits each stored result by
caller budget. The [request budget](2026-11-05-agent-context-budget-design.md) measures the
effective window including tools and instructions and protects the newest four messages.
Reuse its estimate and measure the actual outgoing requests in the synthetic case above.
Skip by scanning a bounded prefix, avoiding an allocation proportional to file size.

## Tests

Cover path-only and explicit five-line reads of the 205-line fixture and a follow-up with
a scripted backend. Inspect requests, tool IDs, retained question, excerpt, continuation
and estimates. Check ranges, EOF, empty files, long and invalid text, UTF-8 boundaries,
skip and result limits, bad arguments, traversal, deferred dispatch, parallel shares,
learned limits and no room. Test cancellation before opening and while skipping, raw
offsets at and just above 1 MiB, and direct and deferred summaries for no leaked file text
or extra source line. Run the agent race suite and repository checks.

## Review

Kind: spec
Reviewer: fresh-context Codex subagent
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: 0b854906fdd361e423a9a0282cd72c449b5729c5
Date: 2026-12-16
Verdict: approve-with-changes

1. The next page could exceed the skip limit. Fixed in 0895a0da by distinguishing
   an unreachable continuation from EOF and testing the raw offset boundary.
2. Cancellation and completion summaries needed explicit checks. Fixed in 0895a0da
   with executor cancellation points and direct and deferred feedback tests.

Note: A separate clone reproduced the 13,940-byte result and over-budget follow-up.

Kind: diff
Reviewer: fresh-context Codex subagent A
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: e331e1c2dff010dc01d8b3337ca174542f75cc74
Date: 2026-12-16
Verdict: approve-with-changes

1. A complete file starting with the label prefix appeared to be an excerpt.
   Fixed in 421706e5 with a neutral byte count and direct and deferred regression tests.

Note: Checked all ten files, agent race tests, two parallel calls, file feedback and
local repository gates in a separate clone. Publication checking was unavailable in
this review.

Kind: diff
Reviewer: fresh-context Codex subagent B
Model: OpenAI GPT
Base: 16ff13daa820921b52abff28ef2c8a8604876487
Head: e331e1c2dff010dc01d8b3337ca174542f75cc74
Date: 2026-12-16
Verdict: approve-with-changes

1. A continuation label could displace an entire suffix that fits with the shorter
   EOF label. Fixed in 421706e5 by testing the complete suffix first and adding
   regression cases at 128, 2,048 and 32,000 bytes.

Note: Checked all ten files, agent race tests, request estimates, repository gates
and exact-fit suffixes in a separate clone.
