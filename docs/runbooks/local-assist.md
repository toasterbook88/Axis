# Local Assist Runbook

Use this when you want a safe local AXIS assist flow without assuming the model runtime is healthy.

## Verify

```bash
go test ./...
go run ./cmd/axis task context --cached "analyze this repo"
go run ./cmd/axis agent -p "Tell me a joke"
```

## Expected behavior

- `axis task context` emits a compact context block even if some nodes are unreachable.
  Without `--cached` / `--cached-only` it live-sweeps; prefer `--cached` when the daemon is up.
- `axis agent` is the local assist surface (`axis chat` was removed and prints `use axis agent`).
- If the configured model backend is missing or down, the agent fails closed with a clear error instead of inventing cluster facts.
- For substrate recipes (MCP / HTTP / machine JSON), see `docs/runbooks/external-agent-substrate.md`.

## Useful follow-ups

```bash
ollama list
ollama pull llama3
go run ./cmd/axis mcp serve
```
