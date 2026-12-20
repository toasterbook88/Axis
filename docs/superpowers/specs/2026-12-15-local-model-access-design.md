# Local llama-server readiness and authenticated queries

## Problem

An observed resident can serve authenticated agent traffic while the CLI times
out waiting for its protected model list and sends an anonymous chat request.
The CLI overrides the lifecycle package's health-first probe. A resident record
alone proves neither readiness nor successful inference.

## Non-goals

Keep inventory, placement, remote query, configuration schema, CLI flags
and output schemas unchanged. No new controller or deployment. Readiness
does not attest to model identity or permission to query.

## Design

- Keep the CLI's listener and llama-server process-name checks for the existing
  shell probe (await, start and resume). Check loopback /health without a key.
  Only 200 means ready. Only 404 or 405 permit a legacy /v1/models check
  requiring 200. Loading, redirects, failures and other status codes fail the
  probe. Bound each curl, bypass proxy and curl startup config, never follow
  redirects. Keep existing polling, deadlines and receipt shapes.
- For the CLI's local llama.cpp query only, after existing instance selection
  require the selected node and instance node to agree. Match a single enabled
  openai-compatible or llamacpp entry in ai.yaml explicitly bound to that node
  and the exact HTTP 127.0.0.1 origin and port, with only root or /v1 after
  the normal config loader strips all trailing slashes. Never use advertised URLs, role fallback, host
  synonyms or remote keys. No match or no key reference keeps anonymous query
  behavior. Invalid configuration, ambiguous matches and unresolved configured
  keys fail before sending a request.
- Before an authenticated request, repeat the listener and process-name guard
  on the local machine. Also require models.IsLocalHost for the observed
  hostname and any configured hostname. Reject mismatched or unverifiable
  supplied stable IDs against CurrentLocalStableID before resolving a key.
  A common short label on different qualified hosts does not suffice.
  Resolve the configured environment/file reference via
  internal/secrets. Supply a request-local bearer header only to the exact
  chat completion URL, with no redirects or proxies and the existing timeout.
  Keep the key out of shell commands, serialized inputs, errors and receipts.
  Suppress authenticated upstream error details and reject literal key echoes
  in returned text. The explicit configured endpoint is the trust boundary.
  A process name is a sanity check, not cryptographic identity or protection
  against a hostile local administrator or a listener swap.

## Alternatives

Replacing the shell probe with an HTTP-only check loses listener checks.
Forwarding credentials over SSH would broaden scope. Routing by role could
answer from a different model than the one the operator selected.

## Research

[Existing HTTP probe](../../../internal/modellife/await.go) already distinguishes
loading from ready. Retain shell execution for its ownership checks and SSH
support. [Agent backend resolution](../../../cmd/axis/inference_hint.go) allows
looser loopback matching and first-match selection, unsuitable for binding a
key to an observed port. [Secret resolution](../../../internal/secrets/secrets.go)
already implements environment then file precedence. No performance
optimization is proposed.

## Tests

Use hermetic shell doubles for missing/wrong owner, 200, loading, redirects,
legacy fallback and transport failure. Use loopback HTTP fixtures and synthetic
keys for header delivery, anonymous and disabled cases, wrong node/port/path,
ambiguous config, unavailable keys, wrong owner, redirects, cancellation and
upstream errors or echoed values. Exercise the real runner and check the query
receipt surface. Include conflicting stable identity, shared first DNS label
and real YAML normalization of repeated trailing slashes.
Preserve remote query behavior and run package and repository
checks.

## Review

Kind: spec
Reviewer: fresh-context Codex subagent
Model: OpenAI GPT
Base: 16ff13da
Head: 092a982a
Date: 2026-12-15
Verdict: approve-with-changes

1. Matching names could allow conflicting local identity evidence. Fixed in fdda9727. The implementation and regression coverage are in 48732c33.
2. Matching must account for trailing slashes removed by the loader. Fixed in fdda9727. A real YAML fixture covers this in 48732c33.

Kind: diff
Reviewer: fresh-context Codex subagent
Model: OpenAI GPT
Base: 16ff13da
Head: 48732c33
Date: 2026-12-15
Verdict: approve-with-changes

1. The spec checker required explicit non-goals, alternatives and the spec review record. Fixed in d4feb568. The reviewed implementation is unchanged.

Kind: diff
Reviewer: model_check
Model: OpenAI GPT
Base: 5585a0a62b012aaf403901a91b4ab1601e27996c
Head: 13825c71faac0951ba467fee5811fec82f5b30ee
Date: 2026-12-20
Verdict: approve

Note: A fresh review of the full diff included isolated identity, cancellation, missing config, listener and fallback HTTP cases. The tests used fixtures and no actual provider.
