# Find saved AXIS model dependencies

## Problem

A provider can stop offering a model while saved roles or bindings still select it.
A user should be able to find those references without a second inventory or a running service.

## Design

Add read-only `axis model dependencies <id> [--format text|json]`. Inspect only
`config.DefaultAIConfigPath()` (honor `AXIS_HOME`). Bypass root integration setup.
Reject empty IDs, extra arguments and unsupported formats before reading. Compare
trimmed IDs case-sensitively, matching the trimming in `AIConfig.Normalize`.
Report each `roles.*.model`, `bindings[].wire_model` and `bindings[].runtime_model`
match in file order by fixed field label and one-based YAML line. Ignore role
names, backend labels, comments and unrelated values. Include disabled routes.

Label the scope `local_ai_roles_and_bindings` in JSON and name these fields in
text, including for zero matches. Report one source named `axis` (`inspected` or
`unobserved`) and a matches array. Always report `retirement_authorized: false`
in JSON and warn about the same limit in text. A report, including an incomplete
one, succeeds. Never print the ID, paths, names, raw configuration or parser
errors. Redact flag errors for this command. No network, subprocesses or writes.

Use the existing YAML node parser. Require one mapping document, reject aliases,
merge keys, duplicate keys, complex keys, nesting over 64 and malformed selector
containers. Decode scalar keys and selectors as YAML strings before comparison
and duplicate detection, including binary tags. Plain null selects nothing.
Quoted 'null' is a literal ID. Scan structure without full route validation.
On unsupported input discard partial matches and report unobserved. Bound reads
to 4 MiB and reject missing, unreadable, nonregular and final symlink inputs.
A FIFO must never block startup or inspection.

## Non-goals

Exclude agent defaults and external applications. No evidence of active use,
model availability, remote consumers, permission to stop or safe retirement.

## Alternatives

Text search confuses labels with model values. A separate manifest drifts.
Full semantic validation can hide the references needed to repair an invalid route.

## Research

[AI config](../../../internal/config/ai.go) defines all three selectors.
[Routing](../../../internal/llmrouter/route.go) resolves one request.
[Bounded preview](../../../internal/manageddeploy/preview.go) demonstrates safe
file reads. No performance optimization is proposed for one bounded input.

## Tests

Use isolated homes, exercise the real command tree, both formats, sorted source
positions, collisions, binding-only matches, whitespace, redaction and no hits.
Check binary keys and values, both null forms, malformed and partial inputs, the size limit, symlinks, FIFOs and an
unrelated node config FIFO under a deadline, including invalid arguments.

## Review

Kind: spec
Reviewer: rolespec
Model: OpenAI
Base: 83667c634
Head: a65c2c9a8
Date: 2026-12-26
Verdict: approve-with-changes

1. Minor. Raw YAML nodes can misidentify binary or null values. Fixed in 2328dd0d6.
2. Minor. Name the inspected selectors in both formats. Fixed in 2328dd0d6.

Note: The reviewer checked routing, normalization, encoded YAML and agent defaults with isolated probes. No questions.

Kind: diff
Reviewer: rolesdiff1
Model: OpenAI
Base: 83667c634
Head: ad9fce374
Date: 2026-12-26
Verdict: approve-with-changes

1. Minor. Show the searched fields even without matches. Fixed in 5e9112e28.

Note: The reviewer built the command, ran focused tests and traced file and network operations in isolation. No questions.

Kind: diff
Reviewer: rolesdiff2
Model: OpenAI
Base: 83667c634
Head: ad9fce374
Date: 2026-12-26
Verdict: approve-with-changes

1. Minor. List the three selector fields on empty results. Fixed in 5e9112e28.
2. Minor. Use the singular for a single match. Fixed in 5e9112e28.

Note: The reviewer ran focused tests, exercised malformed inputs and traced startup with a FIFO. Release lookup was unavailable in isolation. No questions.

Kind: diff
Reviewer: selector-review-a
Model: OpenAI
Base: 2b627d5f6
Head: 929bc1703
Date: 2026-12-26
Verdict: approve

Note: The reviewer built the command, ran focused race tests and checked file order, duplicate keys, null containers and malformed inputs. A startup trace with a separate FIFO showed no network activity or file writes. No findings or questions.

Kind: diff
Reviewer: selector-review-b
Model: OpenAI
Base: 2b627d5f6
Head: 929bc1703
Date: 2026-12-26
Verdict: approve

Note: The reviewer compared the configuration loader with the scanner, built the CLI and tested home selection, redaction and null sections. An independent trace confirmed the read-only path. No findings or questions. Both reviews excluded the live release check.
