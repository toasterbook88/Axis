# MCP lease duration cap

## Problem

`triangle_request_lease` accepts `duration_seconds` up to the `time.Duration` overflow bound, about 292 years ([triangle](../../../internal/mcp/triangle.go), `triangleRequestLeaseTool`). The prepared HTTP path bounds an explicit TTL at 24 hours: `maxLeaseTTL` in [lease operations](../../../internal/reservation/lease_operations.go) and `ttl_seconds` at most 86400 in [lease intent](../../../internal/api/lease_intent.go) and [reservation replay](../../../internal/api/reservation_replay.go). The two surfaces therefore accept different ranges for the same field.

That is a mismatch in accepted range, not lifetime parity. HTTP leases can live without any hard expiry today:

- A prepared lease with `ttl_seconds` 0 has no hard expiry ([reservations](../../reservations.md), "Omitted or zero lease TTL means no hard expiry"). Prepared leases exist only on an isolated issuer store.
- The standard daemon's `POST /v2/reservations` goes through `ReserveHTTP`, which calls `legacyGrant(req, "http", 0)` ([lease identity](../../../internal/reservation/lease_identity.go)). It writes the same ledger file MCP uses, and its entries carry no `ExpiresAt`.

A heartbeat refreshes `LastHeartbeat` but never moves `ExpiresAt` ([ledger](../../../internal/reservation/ledger.go), `Heartbeat`). So for a lease that keeps being heartbeated, the requested duration is the only hard end. The MCP heartbeat tool's description says the opposite: "extends TTL only". The runbooks say the same ("TTL refresh"). An agent that follows that text and requests a long duration is relying on behavior that does not exist.

The uncapped MCP range predates #748. On main before it, MCP read the field with `req.GetInt` and no upper bound. #748 added exact decoding and the overflow check. A review bot raised the cap on #748, and it was declined there because adding it changes documented tool behavior (thread `discussion_r4971569266`).

## Non-goals

- **HTTP leases without `ExpiresAt` stay unbounded.** That covers the standard POST and prepared `ttl_seconds` 0. A heartbeating holder can still keep capacity through them indefinitely. Bounding every lease lifetime on the ledger changes the HTTP contract and needs its own spec.
- **No lease renewal or extension.** A holder that needs more than 24 hours requests a new lease. This has an accepted cost: with `MaxOvercommitRatio` 1.0, a lease that uses most of a node's headroom cannot overlap its successor. The holder must release first and can lose the capacity to another requester.
- No change to prepared leases, managed holds, the heartbeat stale windows, or heartbeat behavior itself. Only its description is corrected.
- No new configuration key, and no change to the MCP default of 120 s when the field is omitted or zero.
- No migration. Reload does not revalidate a stored `ExpiresAt`, so leases already granted keep it.

## Design

1. **One exported constant.** Rename the unexported `maxLeaseTTL` to `reservation.MaxLeaseTTL` (24 h). Derive every bound from it: the MCP check, its error text and the schema maximum. The two `86400` literals in `internal/api` (`LeaseTerms.valid()` and the replay `ttl_seconds` check) switch to `int64(reservation.MaxLeaseTTL / time.Second)`.
2. **Ledger check for ordinary grants.** In `reserve()`'s ordinary-grant block (no managed admission), after `ExpiresAt` is final (`now + ttl` for a relative TTL, or the caller's value), refuse `!req.ExpiresAt.IsZero() && req.ExpiresAt.Sub(now) > MaxLeaseTTL`. This happens before any state change.
   - It covers both entry points: `ReserveFromSnapshot` with a TTL, and `ReserveContext` or `ReserveFromSnapshot` with a caller-set `ExpiresAt`.
   - Zero-expiry HTTP leases are untouched, per the non-goal.
   - Current callers stay within the bound: guarded execution uses 5 min, prepared grants at most 24 h, and the MCP default 120 s.
   - Also keep the cheap early refusal in `ReserveFromSnapshot`'s TTL branch: `ttl > MaxLeaseTTL` fails before the ledger is loaded.
3. **MCP boundary.** In `triangleRequestLeaseTool`, replace the overflow bound with `durationSeconds < 0 || durationSeconds > maxSeconds`, where `maxSeconds` is derived from `MaxLeaseTTL`. Return `duration_seconds must be between 0 and 86400`, with the number derived, not typed.
   - This runs before snapshot observation, so a bad request costs no discovery.
   - Exact decoding is unchanged: a JSON number that overflows int64 still fails first with `invalid lease field: duration_seconds`.
   - `null` is still refused, and zero still means 120.
4. **Schema and descriptions.** The pinned mcp-go v1.9.0 provides `mcpproto.Min` and `mcpproto.Max` for `WithInteger`. Add `Min(0)` and `Max(maxSeconds)` to `duration_seconds`. Do not use `Min(1)`, because 0 is the documented default.
   - The server does not enable input-schema validation, so the bound is advisory to clients and the handler check stays authoritative.
   - New `duration_seconds` description: "Optional lease duration in seconds, 0–86400 (24 h). 0 or omitted gives the 120 s default. Heartbeats do not extend it; request a new lease for longer work."
   - New `triangle_heartbeat_lease` description: "Refresh liveness for an active lease. Does not extend its expiry. Loads the ledger without reclaiming stale or expired siblings."
5. **Docs.** State the 24 h maximum and the request-a-new-lease rule where MCP clients read about leases:
   - `docs/runbooks/external-agent-substrate.md`, the doc AGENTS.md names for MCP clients
   - `docs/runbooks/mcp-network-tools.md`
   - the lease paragraph in `docs/reservations.md`

   Replace "TTL refresh" in both runbooks with "liveness refresh; does not extend expiry".

The anonymous-intent hash (`legacyGrant`) includes the duration, so durations that remain valid keep their replay identity.

## Alternatives

- **Clamp to 86400 instead of rejecting.** A clamp is silent: the caller believes it holds a longer lease than the ledger records. The HTTP path rejects, and these surfaces prefer an explicit refusal to a changed intent.
- **Cap only in the MCP tool.** Smaller, but `ReserveContext` and a caller-set `ExpiresAt` would remain open. A check in `reserve()` closes every ordinary entry point for one comparison.
- **Leave it uncapped and rely on heartbeat staleness.** Staleness only bounds a holder that stopped heartbeating. It does not bound one that keeps heartbeating, and the TTL exists for that case.
- **A renewable TTL: heartbeat extends `ExpiresAt` by up to the cap, with an absolute maximum.** This is the Consul and Kubernetes shape, and it removes the handover gap. Deferred: it changes heartbeat semantics on every surface, needs a new absolute-lifetime field, and needs its own spec. A capped non-renewable TTL is also the conservative choice here, because each re-request passes fresh observation and admission instead of carrying an old grant forward.
- **A ledger-wide cap that also bounds zero-expiry HTTP leases.** This is the complete fix for unbounded lifetimes. It changes the documented HTTP contract ("zero means no hard expiry"), so it is a separate spec.
- **A configurable cap.** It adds a config key (a §8 feature on its own) and a policy question with no current user.

## Research

- **Consul sessions** take a `TTL` between 10s and 86400s. A session is invalidated unless renewed before the TTL expires, renewal "extends the expiration by the TTL", and the docs advise against TTLs above an hour ([Consul session API](https://developer.hashicorp.com/consul/api-docs/session)). That 24 h figure bounds the interval between renewals, not the total lifetime. It matches AXIS's heartbeat stale window, not `ExpiresAt`.
- **Kubernetes `Lease`** measures `leaseDurationSeconds` from the last `renewTime`, so it too bounds the renewal interval ([Kubernetes Leases](https://kubernetes.io/docs/concepts/architecture/leases/)).
- **Vault's explicit max TTL** is the precedent for an absolute cap: it "becomes a hard limit on the token's lifetime", and renewals cannot pass it ([Vault tokens](https://developer.hashicorp.com/vault/docs/concepts/tokens#explicit-max-ttls)). This design is that shape without renewal, which is listed under Alternatives.
- **In this repo**, the prepared path already bounds an explicit TTL at 24 h in three places (one constant and two literals). This design makes them one constant and applies it to MCP and to every ordinary grant that sets an expiry.

Optimization: none applies. This is a validation change with no hot path, and the added cost is one comparison per grant.

## Verification

- **MCP accepted values:**
  - 86400 is accepted and stored with `ExpiresAt` 24 h after admission.
  - 0 or an omitted field still gives 120 s.
- **MCP refused values:**
  - 86401 and 9223372037 return `duration_seconds must be between 0 and 86400`.
  - 9223372036854775810 still returns `invalid lease field: duration_seconds`.
  - Negative values, `null` and non-integers are still refused.
  - In every refusal, the ledger file is byte-identical afterwards.
- **No discovery on refusal:** stub discovery and assert it is never called for 86401.
- **Ledger:**
  - `ReserveFromSnapshot` with `ttl = MaxLeaseTTL + time.Second` errors without loading or changing the ledger, and `ttl = MaxLeaseTTL` succeeds.
  - `ReserveContext` with a caller `ExpiresAt` of `now + MaxLeaseTTL + 1s` is refused with the ledger unchanged.
  - The same call with `now + MaxLeaseTTL` succeeds.
  - A zero `ExpiresAt` (the HTTP legacy grant) still succeeds.
- **Heartbeat:** request a lease and heartbeat it, then assert `expires_at` is unchanged.
- **Schema:** through `ListTools()`, assert that `triangle_request_lease`'s `duration_seconds` has minimum 0, maximum 86400 and the new description. Assert that `triangle_heartbeat_lease` has the corrected description.
- **API literals:** `LeaseTerms.valid()` and the replay check still accept 86400 and refuse 86401 after switching to the constant.
- **Existing tests:** the duration-aware replay test still passes for valid durations.
- **Docs:** `rg -n 'TTL refresh|extends TTL' docs internal` returns nothing. No doc gate checks this text, so the grep is the check.
- `make ci-preflight`.

## Review
