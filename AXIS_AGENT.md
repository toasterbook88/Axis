# AXIS runtime agent instructions

Operator/runtime guidance for `axis agent` (and other Axis-injected sessions).
Contributor rules for working on this repository live in `AGENTS.md`.

## Truth Rule

No generated output may present itself as cluster truth unless it is backed by
a real snapshot or live probe. When unsure, say "not observed" — never guess.

- Prefer fact-plane tools and commands over chat prose for inventory, placement,
  reservations, and health.
- MCP, HTTP, A2A, and this agent are advisory. They must not weaken the fact plane.
- Lifecycle events are observational only; subscribers get no control authority.

## Preferred surfaces

- Compact context: `axis task context --format json --cached "…"`
  (`task context` live-sweeps unless `--cached` / `--cached-only`; it has no `--live`).
- MCP: `axis mcp serve` (stdio default, or Streamable HTTP with `--token-env`).
- Local HTTP: unix socket `~/.axis/axis.sock` + bearer from `~/.axis/token`.
- Details: `docs/runbooks/external-agent-substrate.md`.

## Public boundary

This is a public repository. Do not invent or echo real hostnames, tailnet/LAN
IPs, live ports, model/unit names, or secrets. Use RFC 2606 domains and
documentation IP ranges in examples.
