# AI configuration surfaces

AXIS has three related but distinct AI configuration surfaces. Use this table
to pick the right one.

| Surface | File | Purpose | Used by |
| -------- | ---- | ------- | ------- |
| **Inference roles / backends** | `~/.axis/ai.yaml` (example: `ai.example.yaml`) | Name local/OpenAI-compatible backends and logical **roles** (`default`, `fast`, `long`, …). Health probes and prefer-order routing. | `axis ai *`, MCP `inference_route_explain`, placement/agent **hints** |
| **Cloud / hybrid providers** | `~/.axis/nodes.yaml` → `ai_providers` | Credentialed cloud providers (OpenRouter, Groq, Anthropic) and optional local entries. | `axis agent` cloud backends, `axis ai` |
| **Agent default model** | `~/.axis/nodes.yaml` → `agent.default_model` | Model name or durable managed binding ID when `--model` is omitted. `chat.default_model` is still read for one release. | `axis agent` startup (before roles) |

## Direct llama-server queries

`axis model await` checks the listener and process name, then looks for
HTTP 200 on `/health`. Only 404 and 405 trigger a compatibility check on
`/v1/models`. The probe is anonymous. A ready result alone cannot confirm
that a prompt will be accepted or identify the loaded weights.

`axis model query` targets the observed instance directly. For a local
`llama.cpp` instance, the CLI uses an existing key reference only when
one enabled `llamacpp` or `openai-compatible` backend names the selected
node explicitly and its normalized `base_url` is `http://127.0.0.1:<port>`
or that URL plus `/v1`. The loader strips trailing slashes. Host aliases,
advertised URLs and role preferences do not select credentials.

The CLI checks local host and stable identity evidence and the listener
before resolving the configured environment variable or key file. An
ambiguous match, invalid configuration or missing configured key fails the
query. Without a match or a key reference the request stays anonymous.
Remote queries never forward this local credential. No automatic retry
on a different model occurs.

## Precedence for `axis agent` model selection

When `--model` is empty (provider=auto):

1. Explicit interactive `/model` choice  
2. **`--role <name>`** from `ai.yaml` (mutually exclusive with `--model`)  
3. `agent.default_model` from `nodes.yaml` (`chat.default_model` if the new key is unset)  
4. Warm-resident preferred model from the cluster snapshot  
5. **`ai.yaml` role `default`** model (if configured)  
6. First usable local catalog entry / cloud fallback  

Unbound role catalog entries appear as `ai-role:<name>` in `/models` when `ai.yaml` is present.
They are **probed** at catalog build time: unreachable hubs are marked disabled and
will not be selected as the auto default. Security class is **local** for loopback
or private LAN base URLs, otherwise **remote** (stricter evidence redaction).

## Managed picker routes

To send a resident model through an approved OpenAI-compatible backend,
add a revision and bindings to the same `ai.yaml` on each client. Merge
the backend into the existing list. Replace the example names and URL.

```yaml
policy_revision: "1"
backends:
  - name: front
    kind: openai-compatible
    base_url: https://gateway.example.org/v1
bindings:
  - id: chat
    node: worker
    engine: llama.cpp
    runtime_model: weights
    backend: front
    wire_model: served
    transport: gateway
```

Match the runtime node, engine and model exactly. Set `wire_model` to the
exact ID returned by the backend's model list. Increment the revision on
changes. For a loopback queue use `transport: loopback`, set the backend's
serving `node`, and use a single HTTP `127.0.0.1` base URL with an explicit
port. Remote clients need SSH access to that serving node.

Use `axis agent --model managed:chat`, `/model managed:chat`, or set
`agent.default_model` to `managed:chat`. A missing binding, conflicting
runtime ports or failed verification blocks that selection without trying
a raw route. A role matching the backend and wire ID joins this choice.
A stale snapshot, stale core facts or unavailable runtime evidence leave
load unknown. The configured route can still pass live verification.

Without a policy, bare names and legacy catalog IDs retain their unmanaged
meaning. They cannot preserve managed intent across policy removal. This
client-side guard does not restrict direct runtime access by other tools.

## Precedence for placement / task place

Node selection remains the placement engine (Filter → Rank → Select).

When the task description maps to an inference role (keywords like `ollama`,
`llm inference`, `role=default`, …) **and** that role exists in `ai.yaml`,
AXIS appends **advisory** reasoning lines. Resolution is **offline**
(`SkipProbe`): no live HTTP during placement, so `inference_healthy` is not
emitted — you will see `inference_probe=skipped` instead.

```text
inference_role=default
inference_backend=local-hub
inference_model=coder:latest
inference_endpoint_class=loopback
inference_probe=skipped
…
```

These do **not** override the selected node. They tell operators which backend
to call after placement. Use `axis ai route` when you want a live probe. For a
LiteLLM hub on the same machine, the route also checks the server behind the
listed model and skips the hub when that server does not answer, or answers with
a list that does not name the model the hub forwards to it
(`docs/decisions/inference-route-strict-and-mcp.md`, items 5 and 6).
`--allow-unlisted` keeps a hub whose server only fails the name check, at
confidence 0.55. `axis agent --model` has no such flag; for a server that serves
a name it does not list, add a role that names the model.

## Operator pattern (private grids)

1. Keep GPU processes and tunnels outside AXIS (systemd / SSH).  
2. Optionally run a localhost OpenAI-compatible **hub** (e.g. LiteLLM).  
3. Point `ai.yaml` backends at `http://127.0.0.1:…` only.  
4. Never commit real hostnames, private IPs, or keys to the public repo.

## Related commands

```bash
axis ai backends
axis ai roles
axis ai route default
axis placement explain "run ollama inference on a 7b model"
axis agent --role default
axis agent --model coder:latest   # not with --role
```

See also:

- `docs/decisions/inference-roles-and-backends.md`
- `docs/decisions/inference-route-strict-and-mcp.md`
