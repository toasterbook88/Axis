# MCP lease duration cap

## Problem

`triangle_request_lease` accepts `duration_seconds` up to the `time.Duration` overflow bound, about 292 years. Prepared HTTP leases are capped at 24 hours: `maxLeaseTTL` in [lease operations](../../../internal/reservation/lease_operations.go) and `LeaseTerms.valid()` (at most 86400 seconds) in [lease intent](../../../internal/api/lease_intent.go). So the same ledger grants very different maximum lifetimes depending on the surface.

The gap predates #748; on main before it, MCP read the field with `req.GetInt` and no upper bound. #748 added exact decoding and the overflow check. A review bot raised the cap on #748, and it was declined there because adding it changes documented tool behavior (thread `discussion_r4971569266`).

A heartbeat refreshes `LastHeartbeat` but never moves `ExpiresAt` ([ledger](../../../internal/reservation/ledger.go), `Heartbeat`). So `ExpiresAt` is the only hard end of a lease that keeps being heartbeated. With a 292-year TTL, a heartbeating holder never has to re-request, and capacity stays charged for as long as some process keeps calling heartbeat.

## Non-goals

- No change to HTTP, prepared leases, managed holds, or the heartbeat stale windows.
- No new configuration key for the cap; it reuses the existing 24 h constant.
- No change to the default (120 s when the field is omitted or zero).
- No lease renewal or extension feature. A holder that needs more than 24 hours requests a new lease.
- No migration of existing ledger entries. Leases already granted keep their stored `ExpiresAt`.

## Design

1. **Shared check.** In `reservation.ReserveFromSnapshot`, the explicit-TTL branch already rejects `ttl <= 0`. Also reject `ttl > maxLeaseTTL` with a clear error, before any lock or ledger load. This puts the limit at the ledger entry point, beside the HTTP prepared path that uses the same constant, so a future caller cannot bypass it. Today the MCP tool is the only caller that passes a TTL.
2. **MCP boundary.** In `triangleRequestLeaseTool`, replace the overflow bound with `durationSeconds < 0 || durationSeconds > 86400`, returning a tool error that names the limit (`duration_seconds must be between 0 and 86400`). Do this before observing the snapshot, so a bad request costs no discovery. Keep the existing exact decoding, the `null` refusal, and the default of 120 for zero.
3. **Schema.** Change the `duration_seconds` description to give the range and the default: "Optional lease duration in seconds, 1–86400 (24 h). Omit or pass 0 for the 120 s default." Also add a maximum to the input schema if the pinned mcp-go `WithInteger` options support one; otherwise the description carries it.
4. **Docs.** State the 24 h maximum where `triangle_request_lease` is documented: `docs/runbooks/mcp-network-tools.md` and the lease paragraph in `docs/reservations.md`.

The anonymous-intent hash (`legacyGrant`) includes the duration, so rejecting more values changes no replay identity for durations that remain valid.

## Alternatives

- **Clamp to 86400 instead of rejecting.** This is silent: the caller believes it holds a longer lease than the ledger records. The HTTP path rejects, and the reservation surfaces prefer an explicit refusal to a changed intent.
- **Cap only in the MCP tool.** Smaller, but leaves `ReserveFromSnapshot` open to the next caller. The shared check costs one comparison.
- **Leave it uncapped and rely on heartbeat staleness.** Staleness only bounds a holder that stopped heartbeating. It does not bound one that keeps heartbeating, which is the case the TTL exists for.
- **A configurable cap.** It adds a config key (a §8 feature on its own) and a policy question with no current user. Reusing the HTTP constant keeps one limit.

## Research

- Consul sessions take a `TTL` between 10s and 86400s and are invalidated unless renewed before it ([Consul session API](https://developer.hashicorp.com/consul/api-docs/session)). That is the same 24 h ceiling, with an explicit range rejected at the API.
- Kubernetes `Lease` objects keep durations short and depend on renewal (`leaseDurationSeconds`, `renewTime`) rather than long TTLs ([Kubernetes Leases](https://kubernetes.io/docs/concepts/architecture/leases/)).
- In this repo the HTTP prepared path already enforces the limit in two places, `maxLeaseTTL` and `LeaseTerms.valid()`. This design reuses that constant rather than inventing a new value.

Optimization: none applies. This is a validation change with no hot path; the added cost is one integer comparison per request.

## Verification

- MCP: 86400 is accepted and stored with `ExpiresAt` 24 h after admission. 86401 and the previous overflow inputs are rejected with the named error, and the ledger file is byte-identical afterwards. 0 or an omitted field still gives 120 s. Negative values, `null`, and non-integers are still rejected.
- Rejection happens before observation: stub discovery and assert it is never called for 86401.
- `ReserveFromSnapshot` with `ttl = maxLeaseTTL + time.Second` returns an error, takes no lock and leaves the ledger unchanged. `ttl = maxLeaseTTL` succeeds.
- Existing duration-aware replay test still passes for valid durations.
- `make ci-preflight`, including verify-doc-facts for the runbook change.

## Review
