# Follow the served context window when the token flag is omitted

Date 2026-12-08. Base 6a77a490. This amends the [request budgeting design](2026-11-05-agent-context-budget-design.md). Historical reviews there apply to the earlier behavior.

## Problem

An agent started with a 131072-token model and no token flag still uses the default 32768-token ceiling. Main already propagates the catalog window into the budget but always takes the smaller of the catalog and the fixed default. Configured OpenAI-compatible targets can have a window the catalog never observed. A local prototype probing two eligible deployments behind one model alias returned 131072 or 8192 when the same two rows were reversed. A permanent cache keyed by endpoint and alias also retains a limit after that alias is repointed.

## Non-goals

The change does not choose a route, place or load a model, send a generation probe, change approvals, or add a flag, config field, log field or persistent cache. The tool-result byte cap, reply reserve, context-overflow learning and model's final authority stay in force. An active binding is a sample at selection time; background polling and revalidation between selections are out of scope.

## Design

Determine whether the operator supplied `--max-tokens` from Cobra's changed bit, including an explicit value equal to the default. Plain, piped and console startup use that distinction. The standalone TUI has no token flag, so it follows the selected window. Children inherit the parent's bound budget. An integer overflow in a token-to-character conversion must not disable trimming.

Keep observed minimum and incomplete evidence distinct internally. For a routed model, eligible means **all rows whose model_name exactly equals the requested name**. A missing api_base, missing or invalid positive n_ctx, unreadable response, or otherwise unprobeable eligible deployment makes the observation incomplete. No matching rows provide no window evidence. Do not include differently named or tag-equivalent deployments, even if a different router operation uses such a fallback. Multiple entries at the same api_base need one probe. One bound direct endpoint or one eligible deployment gives its observed window. Multiple complete deployments give their minimum. An incomplete routed lookup applies the 32768 fallback cap and any smaller positive observed value. A positive catalog window further caps the result. When the routing lookup itself is unavailable, use the same conservative fallback. The fallback is a policy limit and must never be recorded as an observed n_ctx. For a plain direct or non-probed target, retain its positive catalog evidence, otherwise use the caller's ordinary limit (default 32768). An explicit flag is always a ceiling; clamp it to any smaller effective limit. With no flag, a complete positive observation may raise the default. Continue applying the learned overflow bound. Conversation retention follows the chosen startup or switched budget when the flag is omitted.

Resolve at every startup and binding (including selecting the very same alias). No process-wide positive or negative cache. A configured local OpenAI-compatible target first inspects its active endpoint's `/model/info`. A valid hub response takes precedence over any gateway-level `/props`. Only an endpoint that doesn't implement the hub API (404 or 405) may supply a direct `/props` observation. Other failures leave routing unknown. Direct llama.cpp targets may use `default_generation_settings.n_ctx` at their selected endpoint; training context length is excluded. Preserve already known catalog facts for other protocols and remote targets. Only inspect deployment addresses from a hub proven local by the same host rules as route diagnostics. Relative-to-hub addresses cannot establish windows from another machine. Use the model endpoint actually bound to the chat backend; if the configured hub identity or endpoint has changed, do not use evidence from the new address for the old connection. Never forward hub credentials to upstreams or follow cross-origin credential redirects. Cap response size and bound total probe time for one selection. On cancellation or an incomplete probe use the same incomplete-evidence policy. Do not issue requests under an agent backend mutex. Switching the backend clears its learned window and updates its budget atomically with its identity. The next startup or model selection picks up changes behind an unchanged alias. A previously captured round keeps its own backend and budget.

## Alternatives

Keeping 32768 everywhere wastes observed capacity on direct and fully known routes. Using the first deployment is order-dependent. Using the largest can exceed another eligible deployment. Ignoring an unavailable deployment can promote a partially observed alias above its default. Caching the first positive answer by alias requires an invalidation signal that the hub does not expose. Probing every request adds latency and metadata traffic to each generation; selecting or rebinding a target is the chosen refresh boundary.

## Research

The existing catalog reads llama.cpp's reported serving configuration, which is distinct from its training window. The router already reads deployment records when verifying upstream availability. The change only needs read-only metadata from those surfaces. See the [llama.cpp server documentation](https://github.com/ggml-org/llama.cpp/tree/master/tools/server) and [LiteLLM deployment routing documentation](https://docs.litellm.ai/docs/routing). The local two-upstream replay measured the ordering defect. There is no claimed throughput improvement. Record the number of metadata requests per distinct endpoint and verify the total deadline with deterministic fixtures.

## Validation

Use protocol fixtures through the normal startup and model-bind paths. Cover a single window, both orders of 131072 and 8192, both orders for one failed deployment plus each of those windows, absent api_base, no matching exact name, unknown-only, direct endpoint, and a smaller catalog cap. Check status and resizing for a larger and smaller window, known to unknown, explicit 32768, and an explicit lower ceiling. For an unchanged alias, change its reported window and replace an eligible deployment between binds. Test missing config, remote-hub addressing, endpoint mismatch, bounded/cancelled probes, credential separation, oversized window arithmetic, and detached generation behavior. Run the affected package suites and focused race tests.

## Review
