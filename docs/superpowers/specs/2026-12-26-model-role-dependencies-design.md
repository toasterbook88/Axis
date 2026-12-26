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

Report a local static scope, one source named `axis`, its state (`inspected` or
`unobserved`) and a matches array. Always report `retirement_authorized: false`
in JSON and warn about the same limit in text. A report, including an incomplete
one, succeeds. Never print the ID, paths, names, raw configuration or parser
errors. Redact flag errors for this command. No network, subprocesses or writes.

Use the existing YAML node parser. Require one mapping document, reject aliases,
merge keys, duplicate keys, complex keys, nesting over 64 and malformed selector
containers. This is a structural reference scan, not full route validation.
On unsupported input discard partial matches and report unobserved. Bound reads
to 4 MiB and reject missing, unreadable, nonregular and final symlink inputs.
A FIFO must never block startup or inspection.

## Non-goals

No external application discovery in this change. No evidence of active use,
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
Check malformed and partial inputs, the size limit, symlinks, FIFOs and an
unrelated node config FIFO under a deadline, including invalid arguments.

## Review
