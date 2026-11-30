# Network guard: scoped change with independently observed acceptance

Status: proposed; no feature code yet.
Base: f4846850e171a52fdfba2c88f3a520cd2378648e

## Problem

AXIS can collect facts and run supervised work, but has no typed network-hardening
workflow. A listening socket, a successful local request, a written plan, and a
successful firewall command prove different things. An agent can currently narrate
completion without testing the intended reachability and application health.

## Goals and non-goals

Implement one local Linux/systemd/nftables operation: make a selected wildcard TCP
listener loopback-only, retain it only after peer and health checks, and support exact
rollback. Add a read-only audit MCP tool. No generic automation scheduler, arbitrary
scripts, remote firewall writes, fleet policy, credential handling, service restart,
UFW enablement, persistence, or collection/index operations. Runtime-only protection
must always be labelled as such. Existing unrelated firewall rules remain unchanged.

## Operator interfaces

New `axis network` CLI group, JSON results by default:

- `audit`: read local TCP listeners using bounded `ss -H -ltn`; return addresses,
  ports, wildcard classification, probe time, OS, and explicit unknowns. Do not infer
  remote reachability or authentication from binding. Do not collect process args.
- `plan --port N --peer ALIAS --target IP --health-url URL --out FILE`: repeatable
  peers, targets and health URLs. Require at least one peer, one target and one URL.
  A target must be a non-loopback IP assigned to this machine; addresses, aliases,
  and URLs come from the operator, never source-code inventory. Read-only probes
  prove the port is locally reachable and all declared external target/peer pairs
  initially connect. Peer control TCP port defaults to22 and must differ from N.
  Health GETs must initially return2xx. Record exact observed coverage, not whole-fleet
  health. Refuse port22 in v1. Save a new owner-only plan without overwriting a file.
- `apply PLAN --confirm SHA256`: exact typed plan digest is the operator's approval
  of this specific scope. Reject unknown/trailing JSON, changed digest, foreign host,
  expired plans (15min), existing owned table/state, unsupported OS, missing privilege
  tools, or failing fresh baselines. Apply does not imply verified completion.
- `verify PLAN --keep --confirm SHA256`: run the same acceptance checks; `--keep`
  cancels independent rollback only after all pass. Without keep, report observations
  and leave rollback armed. Failed/inconclusive checks trigger immediate own-table
  rollback; report rollback failure honestly and retain timer. `--keep` cannot promote
  externally supplied observations into verification.
- `rollback PLAN --confirm SHA256`: remove only this plan's table and its rollback
  timer, after proving ownership. Never flush a ruleset or touch another plan.

The first build is a candidate binary, not automatically installed or used against
live services. Use RFC5737 addresses and generic aliases in tests/docs.

## Plan, receipt and probe contract

Versioned strict JSON plan holds creation/expiry, local hostname, effective UID,
port, targets, peers, control port, health URLs, rollback duration (300s default,
60..900s), baseline observations, and digest. Hash canonical JSON with digest blank;
recompute on every use. No shell commands, headers, credentials or arbitrary paths
inside the plan. HTTP URLs must be http/https, have no userinfo/fragment/query, and
use bounded GETs with redirects refused. Do not log response bodies. Display
runtime endpoint identities only in local output; never put inventory in source.

SSH alias must match `[A-Za-z0-9][A-Za-z0-9_.-]{0,62}` and cannot be an option.
Use the operator's SSH configuration and existing credentials. Bounded ssh with
BatchMode and host-key verification enabled runs fixed Python3 socket probes;
validated IP literals and integers are the only probe arguments, quoted correctly.
Require a separately successful TCP control connection on the same target before a
timeout/refusal counts as blocked. Failed SSH, missing Python, failed control,
unparseable output or missing address-family coverage are inconclusive, never pass.
Probe a peer identity and reject the local hostname as its own independent peer.

Each operation has a bounded context and bounded stdout/stderr; killed subprocesses
must not strand readers. Receipts under private AXIS_HOME/network-guards include
plan digest, timestamps, status, local/peer observations, rollback timer status and
runtime-only flag. Use restrictive permissions, reject symlinked state/plan files,
nonblocking per-port process locks and exclusive state creation. A saved receipt is
not proof of current kernel state; verify always re-reads the owned table.

States: planned, applied-pending-verification, verified-runtime, rolled-back,
rollback-failed. Only current in-process probes can set verified-runtime.

## Typed execution and ownership

All mutation descriptions pass `safety.Check`; deny is final and prompt requires
this CLI's exact digest approval. The action backend is typed; no `sh -c`, command
text from plan, generic root shell, or mutation MCP tool. Use fixed arguments to
trusted system binaries, with noninteractive sudo only for the required nft and
systemd steps. Missing cached authorization fails; do not read passwords.

Table `inet axis_guard_<port>`, one `ingress` prerouting base chain at priority-310,
and one rule: `fib daddr type local tcp dport N iifname != "lo" counter drop`.
This avoids OUTPUT/forwarded destination changes and INPUT overlay allowances.
Refuse pre-existing tables; do not adopt manually installed rules. Inspect the
installed JSON table and require the exact chain/rule shape (ignore handles and
counter values); unexpected rules mean verification fails. No claim that other
network managers cannot later change it.

Before installation, arm a uniquely named system-manager timer running only
`nft delete table inet axis_guard_<port>` after the bound duration. Confirm timer is
active before nft syntax-check/apply. On failure, remove only own resources and
record the result. The timer survives CLI exit. Use the same table/plan-specific
lock around apply/verify/rollback; stale state is reconciled with live kernel and
timer observations, never silently treated as healthy. A rollback that finds its
owned table already absent is successful, but never removes an unexpected table.

## MCP and architecture

Expose only `axis_network_audit` through MCP, with read-only annotations and bounded
context, backed by the same local audit collector. No apply/keep/rollback MCP tools.
CLI orchestration belongs in cmd/axis; typed network checks and action handling in
internal/execution (execution layer); models contain no cluster inventory. Cortex
can store operator-selected result summaries through its existing memory interface;
no automatic memory publication or Cortex code changes in v1.

## Research

Existing supervised execution: docs/future-roadmap.md, Path6; MCP remains advisory:
internal/mcp/doc.go. Existing safety.Check is authoritative; capability records are
advisory and cannot grant action permission. nftables uses atomic ruleset batches
and inet prerouting supports both IP families: https://wiki.nftables.org/wiki-nftables/index.php/Configuring_chains .
Independent rollback follows systemd-run timer semantics:
https://www.freedesktop.org/software/systemd/man/latest/systemd-run.html .
No performance optimization applies: correctness, bounded probes and exact rollback
are the acceptance criteria, not throughput.

## Alternatives

Cortex-only implementation mixes privileged host actions into memory/retrieval.
A shell script lacks a typed state and acceptance contract. A generic task scheduler
exceeds AXIS doctrine. Enabling the global nftables service risks unrelated rules.
An INPUT-only filter can be bypassed by an earlier interface allowance and misses
forwarding; this v1 deliberately restricts host-local destination traffic only.

## Test plan

Hermetic fakes for command execution, clock, identity, network and state; no test
changes real rules, services, credentials or AXIS_HOME. Cover listener parsing,
strict/digest-bound/expired/foreign plans, alias/URL validation, every baseline and
inconclusive probe path, IPv4+IPv6 coverage, overlay-injected rule detection,
exact rule ownership, live timer prerequisite, cancellation/deadline/output bounds,
concurrent operations, persistence I/O failure, rollback on failed verification,
rollback failure, and no keep before successful peer/control/local/health probes.
CLI/MCP registration/help/contracts and current-state docs/count gates updated.
Run affected packages, race checks for lifecycle/state, and full ci-preflight.
Linux integration uses disposable fixtures only when explicitly provisioned;
without them report kernel application as untested, never claim live rollout.

## Review

Pending fresh-context spec review. No feature code may start before acceptance.
