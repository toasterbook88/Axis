# AXIS Documentation

## Start Here

- [Current State](current-state.md) — current orientation doc for the live repo, command surface, coverage snapshot, and known weak spots
- [Agent Worklog](agent-worklog.md) — historical coordination log and file-ownership notes; not the current queue
- [RAM Balancing Research](ram-balancing-research.md) — research-backed design note on how AXIS should model cluster RAM sharing and balancing

## Design Docs

- [Phase 1 Spec](phase1_spec.md) — detailed design for Phase 1: CLI, fact collection, and snapshot assembly
- [White Paper v1](white_paper_v1.md) — project motivation, architecture overview, and planned direction
- [Doctrine](doctrine.md) — product boundary, decision rules, and execution principles
- [Future Roadmap](future-roadmap.md) — strategic options, phased direction, and feature guardrails
- [CloudBackend Streaming & Thinking Architecture](decisions/cloud-stream-idle-and-thinking.md) — developer reference and how-to guide for stream idle timeouts, out-of-band `ThoughtWriter` / `ThoughtChunkMsg` routing, and thinking toggles
- [Apple Foundation Models Roadmap](plans/apple-foundation-models-roadmap.md) — planning only: AFM probe rigor, remote placement, guarded helper exec, ai.yaml cascade. Not shipped behavior.
- [Emergency GPU Eviction & Observability Proposal](plans/emergency-gpu-eviction-and-observability-proposal.md) — proposal. Evict and resume on the eviction branch include an observed VRAM delta and a generation and owner guard. `--drain-timeout`, Cortex, journald, and zero-bloat log rotation are not shipped.
- [Agent model consult](decisions/agent-model-consult.md) — decision. A driver keeps its tools; `consult_model` asks one other configured model for text. The tool spec is [2026-11-12-agent-model-consult-design.md](superpowers/specs/2026-11-12-agent-model-consult-design.md). A second spec review on 2026-11-13 approved the revised text. The tool is registered.
- [AXIS Engine Authority and Ollama Migration](plans/engine-authority-and-ollama-migration.md) — proposal for engine selection, managed deployment, and a gateway-first migration.

## Runbooks

- [Local Assist](runbooks/local-assist.md) — operator verification guide for the local assist surface
- [MCP Network Tools](runbooks/mcp-network-tools.md) — diagnostics and operator notes for MCP network tooling
- [Terminal Workspace](runbooks/tui.md) — `axis tui`: agent conversation, cluster sidebar, dashboard, keys, and what each view claims
- [Resident Memory Services](runbooks/resident-memory-services.md) — keep a cache or scratch store's RAM cap out of placement with `system_reserve_mb`
- [GitHub Workflows & Grok Gate](runbooks/workflows-and-grok-gate.md) — PR/CI inventory: required checks vs advisory bots (AXIS Grok gate, Copilot, Cursor); not cluster truth

## Source Of Truth

When docs disagree:

1. Live code
2. `docs/current-state.md`
3. Runbooks and `docs/decisions/`
4. Older design docs, `docs/agent-worklog.md` and the white paper

## Phase Tracking

See [phase-tracking.md](phase-tracking.md) for current status. Phases 1–7 are complete.
