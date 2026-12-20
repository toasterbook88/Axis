# Reservation Semantics

> Operator-facing guide to how AXIS tracks intent to consume RAM on cluster nodes.

## 1. What a reservation is

A **reservation** is an explicit declaration of intent to use a specific amount of RAM (and optionally VRAM) on a named node. It does **not** start a process, allocate kernel memory, or change cgroup limits. It is purely bookkeeping so that placement and status queries can report accurate allocatable headroom.

Reservations are created before execution and removed after execution finishes, succeeds, or fails. While a reservation is alive, the reserved RAM is subtracted from the node's reported allocatable capacity.

## 2. How reservations are created

### `axis task run`
When you run a task via the CLI, the execution path (`internal/execution/guarded.go`) automatically reserves RAM before starting the process:

1. Placement selects a node and estimates required RAM (`ReservationMBForRequirements`).
2. The runner calls `ledger.Reserve(entry)` with:
   - `ID`: execution ID
   - `Node`: chosen node name
   - `RAMMB`: estimated reservation
   - `OwnerExecID`, `OwnerPID`, `OwnerSurface`, `OwnerOrigin`: provenance
3. The process starts.
4. A `defer` ensures `ledger.Release(execID)` is called when the process exits.

### HTTP API
`POST /v2/reservations` creates a manual ledger entry after validating its node and positive RAM request. The authenticated API also supports listing reservations, fetching or deleting an entry by ID, and posting heartbeats to `/v2/reservations/{id}/heartbeat`.

### Single-use IDs and lost replies

Keep the original physical ID for release and heartbeat. Each ordinary
grant spends its ID permanently within that store, across expiry, release,
reclamation and restart. HTTP and `triangle_request_lease` still accept an
omitted ID. An identical anonymous request counts as the same intent,
including its requested duration. A second intentional grant needs a fresh
explicit ID or a fresh preparation. Never create one just to retry a timeout.

After losing a reply, inspect the original ID or listing first. Standalone
MCP provides `inspect_reservation` and `list_reservations`. A missing entry
cannot establish whether an earlier grant committed. Resolve uncertain
outcomes and outstanding deliveries before authorizing new work.

### Listing after a rename

The optional exact `node` filter on MCP `list_reservations` follows the same
charge owner as its whole-ledger summary. If a unique physical target moves
from `alpha` to `beta`, filtering by `beta` finds the hold. The entry still
records `alpha`, as does `inspect_reservation`. A legacy hold without a target
stays with the original name. Neither read reclaims expired entries.

With `--cached`, the reader asks the configured daemon for identity evidence.
Otherwise it uses an existing snapshot in this session or, on a session miss,
the local daemon snapshot file. Listing never starts discovery. The snapshot
and owner observation must both be current (under 90 seconds old). Missing,
ambiguous, isolated or outdated evidence leaves the charge under its recorded
name. An empty filtered result alone cannot prove that a hold was released.

### Isolated issuer trial

Only a separately provisioned local issuer with an authenticated HTTP
operator supports the following POST actions on `/v2/reservations`. The
standard daemon and standalone MCP do not provide prepared grants.

| Action | Request fields besides `action` | Result |
|---|---|---|
| `prepare` | `node`, `ram_mb`, optional `id` as a reference, `description`, `ttl_seconds` (0–86400) | Save both `operation_id` and `lease_id` before sending a grant. No charge yet. |
| `grant` | Both IDs only | One attempt using the prepared terms. A duplicate or unknown operation returns 409. |
| `cancel` | Both IDs only | Retire an unused preparation. |
| `status` | `lease_id`, optionally `operation_id` | Read pending work by pair or the current commitment by physical ID, including after restart. |

Preparations expire after 30 seconds and disappear on restart. Each issuer
holds at most 256 requests of up to 8 KiB each. Omitted or zero lease TTL
means no hard expiry. The lease clock starts at admission. Status can report
`prepared`, `in_progress`, `active`, `stale`, `expired` or
`reconciliation_required`. Inactive isolated charges remain reserved until
explicitly released. No status authorizes execution or an automatic retry.
All access is scoped to one trusted operator for the entire store.
Within one issuer process a reversed clock cannot undo an observed deadline.
Restart clears that in-memory time bound. A trustworthy clock is required
across restart. On a clock correction, reconcile outstanding leases before
resuming work.

### Local recovery trial

Run `go run ./hack/reservation-recovery` to exercise a synthetic grant and a
read-only lookup from a new client. The example creates and discards its own
isolated store and journal. It accepts no endpoint, opens no listener and
does not use the daemon. Automatic grant retries are disabled.

Only package tests can opt an individual call into the local retry pilot.
The pilot requires a live enable check, an explicit transport loss with no
response, and a fresh qualified preparation for the same pair. The original
can still arrive. A bare zero status or HTTP error cannot authorize another
send. The pilot exclusively creates `retry/` inside the intent and durably
writes `spend.sha256` there before handing off the identical grant once.
An incomplete record consumes the allowance. Preserve it with the journal.
After that attempt only bounded status queries may follow. Neither a shadow
decision nor a restart can initiate a grant.

The trial client needs a dedicated, persistent, owner-only journal directory
and one stable caller reference per intent. Keep that directory across
restarts. A claim is permanent even if preparation fails. The client writes
the request, store fingerprint, both handles and timing evidence before
the initial grant. A failed write stops the grant. Even a visible checksum
is insufficient without the readiness marker created after both files sync.
Recovery must sync the marker directory again and recheck the entire
intent before reporting a suggestion. A later successful sync can restore
inspection of an intact record. It never restarts the original grant.
Never clear a claim or
create a replacement to work around a missing reply.

After an ambiguous grant the client asks for the original pair's status.
Each observation can poll up to four times within one second on lost status messages or
`in_progress`. A grant conflict can still lead to a visible charge. A status
of `reconciliation_required` stops recovery on both HTTP 200 and HTTP 409.
An active charge is not proof of execution or historical attribution.

Only a fresh `prepared` response can produce a shadow suggestion. On reopen,
the caller must explicitly confirm continued authorization and independently
bound the relative wall-clock error to two seconds. The client subtracts
that margin, rejects reversed time and uses monotonic deadlines thereafter.
Without this evidence, only inspection is available. The journal retains
at most one `suggestion.json` and the latest `stop.json` per reference.
Each describes a decision at observation time. Neither triggers a write
to the issuer. Treat uncertain storage or cancellation as a stop even if
a previous suggestion exists.

### Storage requirements

Keep the private ordinary writer lock (`ledger.json.lock`) with its ledger.
It stores checksummed fingerprints of spent IDs. Never truncate, replace or
recreate it to clear a failure. A crash before the charge commits may still
consume an ID. The isolated trial stores its history in a v2 ledger and
refuses v1 stores. No history can be inferred for grants retired before
adoption. Use current writers only and exclude out-of-band replacements
or rollback. Each store accepts up to 65,536 fingerprints, one per ordinary
grant plus one per anonymous grant. At exhaustion or on invalid history,
new grants stop. Reconcile with the operator before changing stores.

## 3. How reservations expire

Reservations are liveness-sensitive. Each reservation carries a `LastHeartbeat` timestamp. The runner sends heartbeats every **15 seconds** (`executionHeartbeatInterval` in `internal/execution/guarded.go`).

If a reservation misses heartbeats for longer than the **stale window** (default **2 minutes**, `HeartbeatStaleWindow` in `internal/reservation/ledger.go`), it is considered stale and eligible for reclamation.

Reservations may also carry an optional hard `ExpiresAt`. When that time passes, the reservation is unconditionally expired regardless of heartbeats. An ordinary grant that sets one can place it at most 24 hours after admission (`MaxLeaseTTL` in `internal/reservation/lease_operations.go`). Heartbeats do not extend it; request a new lease with a fresh ID for longer work.

## 4. Reservations vs. execution

| Concern | Reservation | Execution |
|---------|-------------|-----------|
| What it is | Bookkeeping entry in the ledger | Actual OS process (local or remote) |
| Lifetime | Created before start, released after finish | Starts after reserve, ends on exit |
| Failure mode | Stale reservations are reclaimed | Crashes are recorded in the failure immune system |
| Authority | `~/.axis/ledger.json` | Observed process state + `~/.axis/state.json` |

A reservation can exist without a running process (orphan), and a process can in theory run without a reservation if the ledger is bypassed. The guarded execution path keeps the two tightly coupled.

## 5. Canonical authority: `~/.axis/ledger.json`

The **ledger** (`internal/reservation/ledger.go`) is the single source of truth for "what is reserved where." It is the only production path that writes to `~/.axis/ledger.json`.

Key properties:
- Mutex-protected in-memory map of `Entry` values.
- Atomic disk writes via `persist.WritePrivateFileAtomic`.
- Startup reconciliation pass (`Load()` calls `reclaimInMemoryLocked()`).
- One structured `maintenance receipt` log per reclaimed entry, emitted only
  after the cleaned ledger persists successfully.
- Tracks totals: `totalReserved`, `totalReleased`, `totalReclaimed`, `reserveFailures`.

## 6. Ledger vs. `state.json` (`NodeState.ReservedMB`)

AXIS maintains **two** persisted views of reservation state:

| File | Package | Role |
|------|---------|------|
| `~/.axis/ledger.json` | `internal/reservation/` | **Canonical authority** |
| `~/.axis/state.json` | `internal/state/` | **Legacy mirror** |

`state.json` stores `NodeState.ReservedMB`, `ActiveExecs`, `ExecReservationsMB`, `ExecHeartbeatAt`, and `ExecOwnerPID`. It was created before the ledger existed and is still loaded by the daemon refresh path, CLI reads, and API handlers. The mirror is maintained independently; it is not driven by ledger events.

## 7. Inspecting active reservations

### HTTP API (daemon must be running)
```bash
curl -H "Authorization: Bearer $AXIS_TOKEN" \
  http://localhost:8080/v2/reservations
```
Returns:
- `cluster`: per-node and cluster-wide summaries
- `reservations`: full list of `Entry` objects with IDs, nodes, RAM, heartbeats, and owners

### CLI
`axis reservations` shows the active reservation table, using the daemon API when available and falling back to the local ledger. Dedicated subcommands provide local ledger workflows:

- `axis reservations list [--format text|json|ndjson]`
- `axis reservations inspect <id> [--format text|json]`
- `axis reservations release <id> [--force] [--format text|json]`
- `axis reservations doctor [--fix] [--stale-window 2m] [--format text|json]`

Reservation-aware capacity is also visible through `axis status` and `axis task place`.

## 8. How stale reservations are reclaimed

### Ledger reclamation
- **Trigger**: every `ledger.Load()` (including daemon startup and refresh), or
  explicit `ledger.Reclaim()`.
- **Rule**: `entry.IsStale(now, 2m)` or `entry.IsExpired(now)`.
- **Scope**: Per-entry.
- **Persist?** Yes — writes cleaned set back to `ledger.json`.

### State reclamation
- **Trigger**: explicit `state.Maintain()`. Daemon refresh persists maintenance
  through `state.Update`; CLI context reads may apply it only to their in-memory view.
- **Rules**:
  1. `reclaimDeadOwnerExecutions()` — drops execs whose owner PID is no longer alive.
  2. `reclaimHeartbeatStaleExecutions()` — drops execs whose last heartbeat is older than **2 minutes**.
  3. Legacy fallback — caps `ReservedMB` after **45 minutes** if the node uses the pre-heartbeat tracking mode.
  4. `shouldDropAncientNodeState()` — drops the entire `NodeState` after **45 minutes** (no execs) or **24 hours** (legacy).
- **Scope**: Per-node `NodeState`.
- **Persist?** Only the daemon refresh path writes the cleaned state. Successful
  persisted changes emit aggregate structured maintenance receipts.

## 9. The dual-reclamation problem

Both `ledger.json` and `state.json` independently prune stale reservations, but they do so on different triggers with different rules:

| Aspect | Ledger | State |
|--------|--------|-------|
| Trigger | Every `Load()`, explicit `Reclaim()` | Explicit `Maintain()`; persisted by daemon refresh |
| Stale window | 2 minutes | 2 minutes (heartbeat mode), 45 minutes (legacy) |
| Extra checks | Hard expiry only | PID death, ancient node drop |
| Cross-checks | None — does not read `state.json` | None — does not read `ledger.json` |

This means the two files can drift:
- A reservation may be alive in the ledger but already purged from state.
- A reservation may be purged from the ledger but still counted in state.

The derived snapshot view (`internal/snapshotview/overlay.go`) resolves this at read time with precedence:

```go
reserved := int64(0)
if ledger != nil {
    reserved = ledger.NodeSummaryFor(node.Name).ReservedRAMMB
} else if st != nil && st.Nodes != nil {
    if ns, ok := st.Nodes[node.Name]; ok {
        reserved = ns.ReservedMB
    }
}
```

**A supplied ledger is authoritative, including zero.** Legacy state is consulted
only when the caller has no ledger. This prevents stale state from resurrecting a
reservation that the ledger does not contain.

A ledger is supplied to production overlays only after a successful load. If
the canonical ledger cannot be read or decoded, live runtime loading and daemon
refresh fail closed; the daemon retains its last valid snapshot, and the ledger
file remains in place for operator repair.

Both persisted reclamation paths emit advisory structured `maintenance receipt`
logs after a successful write. Failed writes emit an error and no success
receipt. `state.Load()` itself performs no ongoing cleanup; it only applies
one-time schema migrations when required.

## 10. Reservation CLI surface

The current dedicated commands are:

- `axis reservations list`
- `axis reservations inspect <id>`
- `axis reservations release <id> [--force]`
- `axis reservations doctor [--fix] [--stale-window <duration>]`

The authenticated HTTP `/v2/reservations` surface remains available for
create/list/inspect/release/heartbeat workflows.
