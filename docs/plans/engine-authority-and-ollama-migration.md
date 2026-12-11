# AXIS engine authority and Ollama migration

Planning proposal, 2026-12-09. The baseline is AXIS v0.32.0. The design below requires implementation and operator acceptance.

## Scope

An operator specifies a model artifact, the service it must provide, and its placement constraints. AXIS evaluates eligible engines and hardware, explains its choice, and owns the approved launch configuration for that deployment. The inference gateway owns client authentication, stable model aliases, and request routing. Clients use a trusted gateway URL and a credential reference when required. They can discover aliases through `/v1/models`.

The first migration moves an existing GGUF model behind two aliases from Ollama to a pinned `llama-server`. Preserve each alias and its request and response contract. Keep explicit Ollama lifecycle support during migration. Change generic inference placement to require capabilities derived from the stated workload. An explicit Ollama workload still requires its native runtime.

Model requests through the gateway and deployment requests are distinct operations. An inference request must never install an engine, download weights, open a listener, or switch the deployment. The operator authorizes those actions separately.

## Starting point

- [`axis model plan`](../../cmd/axis/model.go) scores nodes and can return an `axis.model-run/v1` profile. [`PlanSingleNode`](../../internal/modelplan/single_node.go) selects a node before [`NewPlanProfile`](../../internal/models/run_profile.go) builds a `llama.cpp` profile. The existing model lifecycle includes explicit Ollama and MLX paths.
- Generic local or long-context inference can add an Ollama tool requirement through [workload classification](../../internal/workload/requirements.go). Agent startup can construct a local Ollama fallback. Exercise both paths with an available OpenAI-compatible gateway and no local runtime.
- Keep node observations, such as installed weights, loaded models, and running listeners, distinct from gateway-advertised aliases and verified route health. Retain their source, timestamp, and freshness.

## Plan the engine and node together

Evaluate each `(artifact, engine build, node, device, launch profile)` candidate. Hard requirements cover verified artifact and binary identity, format and model compatibility, required API capabilities, observed accelerator support, fresh capacity, device topology, and a valid supervisor and gateway path. Refuse a candidate when a required fact is unknown. Match measured benchmarks only when the artifact, build, hardware, context, and concurrency are comparable.

Rank eligible candidates by measured service fit, available headroom and locality with a stable tie-break. Explain rejections and distinguish measured inputs from estimates. Count unified memory once. Budget weights, context and concurrent requests, KV cache, runtime buffers and the host reserve. For discrete accelerators use measured per-device VRAM. Consider multi-device or CPU offload only under an explicit policy and a measured memory and latency budget.

Keep model intent in one operator-owned registry. Reuse `axis.model-run/v1` where it is sufficient. Any extension that affects callers needs a reviewed compatibility contract. The plan should identify the approved artifact digest, engine build, node and device, effective configuration, policy revision, and source observation. Initial support should cover one `llama.cpp` configuration on Metal and one on a discrete Linux accelerator. Qualify alternative artifacts such as MLX checkpoints separately.

## Apply a reviewed plan

1. Accept only the approved plan identity. Recheck the target’s hardware, artifact, engine, route, and available capacity immediately before launch. Acquire a reservation and let the real listener bind claim its port.
2. Serialize authority for each deployment. Use an expected generation in the node-level launch operation and in the authorized gateway update. A controller lock alone cannot stop an earlier request that resumes after expiry. For the first slice use one delegated writer and an explicit compare against the current state. Treat unsupported or ambiguous ownership as a refusal.
3. Manage only services with matching owner and instance identity. Record engine and artifact identity, effective settings, supervisor identity, and port in a deployment receipt. Bind the running memory reservation to the observed service lifecycle. Recover from interruption by checking actual process, reservation, and gateway state before applying more changes.
4. Publish readiness after observing the intended process and endpoint, then proving a request through the intended gateway route. Keep the previous route generation until cutover checks pass. Rollback restores the verified prior generation and confirms a gateway request. Release the candidate reservation after its process is gone.

The first implementation should use the existing planner, reservation and lifecycle code rather than introducing a second scheduler. Use a single registry owner for each managed alias. AXIS supplies the verified upstream and its generation. The gateway owner applies the route update through its existing persistent path.

## Migration and acceptance

1. **Inventory and baseline.** Compare live aliases, deployment IDs, registry ownership, fallbacks and persistent sources. Identify native API consumers and scheduled jobs. Record current quality, latency and memory behavior for both aliases. Preserve the running registry export and a verified rollback target.
2. **Canary.** Start the same verified weights and template with a pinned `llama-server` behind a private alias. Qualify the actual context per request and supported concurrency. Use a second qualified host or an approved serial window if both engines cannot coexist in memory. Rehearse rollback.
3. **Switch aliases individually.** Move chat before the scheduled or structured-output consumer. Check reply shape, stop behavior, streaming, tool calls, schema validity, errors, latency and peak memory. A route probe must identify the candidate and detect fallback. Verify all unrelated aliases across the reload or restart used by normal operations.
4. **Retire in batches.** Move direct callers to the gateway or an approved engine. Observe at least one representative scheduled workload cycle before stopping the old runtime. Disable only verified unused services and tunnels per node, and archive rollback material. Keep unreachable nodes pending until they are checked.

The configuration goal is one shared gateway URL per client and zero local model lists for inference-only clients. The acceptance test is two clients observing the same catalog and completing a request, including one with no local inference engine, no node SSH credentials and no `ai.yaml`. Separately prove admission, refusal, apply, and rollback on both hardware classes. Tests should cover stale plans, an occupied port, resource contention, altered binary or artifact, a wrong model on a healthy port, fallback masking a failed candidate, and interrupted apply.

## Research

| Finding | Design consequence |
| --- | --- |
| LiteLLM supports both YAML and database registries. A second deployment with the same alias can join a routing group. [Model management](https://docs.litellm.ai/docs/proxy/model_management) · [Configuration](https://docs.litellm.ai/docs/proxy/configs) | Establish the owner of each deployment ID. Prove the post-change deployment set and exact upstream. Rehearse restart with both the persistent registry and runtime exports. |
| Gateway readiness tests the proxy. `llama-server` health can report weights loaded. A successful route can also involve a fallback. [Gateway health](https://docs.litellm.ai/docs/proxy/health) · [llama-server](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) | Collect proxy readiness, upstream readiness, and route-specific inference evidence separately. Record the deployment identity used and time of last proof. |
| `llama-server` exposes context and parallel controls. The total and per-slot context budgets depend on the deployed build and configuration. [Server options](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) | Query or measure the effective budget on the pinned release. Reproduce representative concurrent prompts and pressure before increasing limits. |
| `systemd` states depend on service type. Process execution provides weaker evidence than a service-specific readiness check. [systemd.service](https://www.freedesktop.org/software/systemd/man/latest/systemd.service.html) | Keep supervisor state and inference readiness as separate observations. |
| MLX LM offers a different serving path and documents basic security checks for its HTTP server. [MLX LM server guide](https://github.com/ml-explore/mlx-lm/blob/main/mlx_lm/SERVER.md) | Treat MLX as another candidate with a compatible verified checkpoint and an independently qualified route. |

A route-identity probe, restart reconciliation drill, and benchmark on each pinned engine and hardware pair are the next research gates. This proposal contains no new performance measurements.
