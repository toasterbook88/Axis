# Reservation listing after a node rename

## Problem

A bound reservation can move to a different name in the ledger summary while
the node filter still finds it only by its recorded name. The standalone MCP
reader has no ownership index at all.

## Design

- Match Ledger.EntriesForNode by the same ChargeOwners.Node lookup as
  NodeSummaryFor. Keep the original Entry.Node in ledger records and return
  values. Never change identity, order or liveness to make a filter match.
- For MCP list_reservations use one read-only ledger and one ownership view
  for the optional exact node filter and the whole-ledger summary. Both
  filtered and unfiltered entries retain the recorded name. Explain this in
  the tool description. inspect_reservation remains an on-disk read by ID.
- Use the configured daemon snapshot fetch in cached mode. In default mode
  reuse an unexpired snapshot already in this MCP session, otherwise read
  the local daemon snapshot file. Never initiate discovery, load the general
  runtime or contact a daemon implicitly. Read before acquiring the ledger
  lock, bound the daemon request and respect caller cancellation. Missing
  or invalid evidence leaves the local ledger readable by original name.
- Check snapshot and row timestamps with the existing core freshness window
  at listing time. Reject isolated issuer snapshots. Classify the full set
  before excluding stale rows so a partial or expired duplicate cannot
  confer unique ownership. Use existing target proof and original-name
  fallback, including case normalization. Do not infer a binding from a pin
  or from the stable ID alone. Do not import capacity or snapshot balances.
- Keep LockFile and LoadReadOnly. Corrupt ledger errors still surface.
  Preserve expired entries, file bytes, schema and the existing global
  summary scope even on a filtered request.

## Non-goals

No new identity source, grant policy, persistence, CLI or HTTP change. A
standalone reader with no current observations cannot infer a rename.

## Alternatives

Loading the general runtime may reclaim stale leases. Scanning the network
on a local ledger read adds unrelated work. Rewriting the stored node loses
the historical record and can break retries.

## Research

[Unique capacity](2026-12-17-unique-capacity-design.md) defines ownership
and defers listings. [Read tools](2026-12-03-agent-substrate-near-term-design.md)
require preserving stale leases. Reuse the ledger's indexed lookup and
measure snapshot reads per list in tests. No speed claim.

## Tests

Exercise managed and ordinary reservations, name reuse, missing and
conflicting evidence, stale and future clocks, cached and standalone MCP
handlers, filtered and unfiltered results, inspection and unchanged disk
bytes. Test same-session precedence over disk, other and expired sessions,
no runtime load on a miss, isolated issuer rejection, daemon address,
request deadline, cancellation and availability of the ledger lock during
the fetch. Run hermetic tests, race checks and repository gates.

## Review

Kind: spec
Reviewer: listing_spec
Model: OpenAI GPT
Base: 19943a5edc8c94f3065be0f45f907986676ea359
Head: 54550829ba505a42dce75291afb778ca5b0f4a1d
Date: 2026-12-20
Verdict: approve-with-changes

1. Cover source selection, isolation, cancellation and lock ordering. Fixed in 1a496c1 with tests in ec32dcf.

Note: The reviewer reproduced the summary and listing mismatch in a separate clone before implementation.

Kind: diff
Reviewer: listing_diff
Model: OpenAI GPT
Base: 19943a5edc8c94f3065be0f45f907986676ea359
Head: ec32dcfaa528f78ea8d4d6a7da81c22e62ae7688
Date: 2026-12-20
Verdict: approve-with-changes

1. Record both reviews so the spec gate can verify them. Fixed in this review record.

Note: The reviewer ran both affected race suites in an independent clone and checked failures reading snapshots and the ledger, name normalization and the freshness boundary.
