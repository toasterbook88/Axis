# Follow observed model windows and cap incompletely observed routes

Date 2026-12-08. Base 6a77a490. This amends the [request budgeting design](2026-11-05-agent-context-budget-design.md). Historical reviews there apply to the earlier behavior.

## Problem

An agent started with a local llama.cpp model whose properties report 131072 tokens and no token flag still uses the default 32768-token ceiling. Main already propagates the catalog window into the budget but always takes the smaller of the catalog and the fixed default. Configured OpenAI-compatible targets can have a window the catalog never observed. An explicit higher token setting can likewise exceed a small deployment behind an incompletely observed alias. On such a route, cap even an explicit setting at the fallback or a smaller known limit.

## Non-goals

The change does not choose a route, place or load a model, send a generation probe, change approvals, or add a flag, config field, log field or persistent cache. An explicit flag remains the maximum; a partially observed configured route can lower it below that setting. The tool-result byte cap, reply reserve, context-overflow learning and model's final authority stay in force. The entry cap starts from the normalized flag value, or 32768 when omitted. Store the conversation's entry cap separately from its mutable history size so that append, replace and resume have the same per-result limit as tool registration. Setting a new history cap applies to retained messages on subsequent operations; it cannot recover history compacted before the binding, including a resumed transcript loaded before deferred console model discovery. An active binding is a sample at selection time; background polling and revalidation between selections are out of scope.

## Design

Determine whether the operator supplied `--max-tokens` from Cobra's changed bit, including an explicit value equal to the default. Explicit zero or negative values retain the existing normalized ceiling of 32768. Plain, piped and console startup use that distinction. The standalone TUI has no token flag, so it follows the selected window. Children inherit the parent's bound budget. An integer overflow in a token-to-character conversion must not disable trimming.

Keep observed minimum and incomplete evidence distinct internally. For a routed model, eligible means **all rows whose model_name exactly equals the requested name**. A missing api_base, missing or invalid positive n_ctx, unreadable response, or otherwise unprobeable eligible deployment makes the observation incomplete. No matching rows provide no window evidence. Do not include differently named or tag-equivalent deployments, even if a different router operation uses such a fallback. Preserve the forwarded model identity as well as the api_base, using the router's existing deployment parser. Duplicate model/address pairs share one request. When a shared api_base represents distinct forwarded models or the forwarded identity cannot establish a unique backend, an unqualified /props does not prove the window of each model. Count those entries as unknown; llama.cpp already offers model-qualified properties. Using those requests, which may autoload models, is deferred. Distinguish exact alias matching for this calculation from the diagnostic router's existing tag-insensitive fallback. One bound direct endpoint or one eligible deployment gives its observed window. Multiple complete deployments give their minimum regardless of the order of the rows. That minimum describes only the exact requested model group. Cross-group failover may reach a smaller backend; the existing overflow-learning path handles a provider rejection. An incomplete routed lookup applies the 32768 fallback cap and any smaller positive observed value. A positive catalog window further caps the result. When the routing lookup itself is unavailable, use the same conservative fallback. This cap also applies when an exact group has no rows, a configured hub belongs to a peer, or its deployments use an unsupported or cloud protocol. It avoids the first oversized request that overflow learning could only detect afterward. The fallback is a policy limit and must never be recorded as an observed n_ctx. A snapshot value alone only lowers a budget. The current collector scans the first textual n_ctx, and any fixes to future collection do not certify stored snapshots. For a direct or non-probed target with no freshly proven runtime value, start with the caller's ordinary limit (32768 when omitted) and clamp to a smaller catalog value. This keeps a larger explicit limit on an unmeasured direct target when the catalog permits it. For a partially observed hub, the fallback cap applies to explicit limits as well as the default. Never describe a catalog-only or partially observed limit as a complete runtime measurement. An explicit flag is always a ceiling; clamp it to any smaller effective limit. With no flag, a complete positive observation may raise the default. Continue applying the learned overflow bound. Conversation retention follows the chosen startup or switched budget when the flag is omitted.

Resolve at every startup and binding (including selecting the very same alias). No process-wide positive or negative cache. A configured local OpenAI-compatible target first inspects its active endpoint's `/model/info`. A valid hub response takes precedence over any gateway-level `/props`. Only a configured endpoint that doesn't implement the hub API (404 or 405) may then supply a direct `/props` observation. After that direct probe fails, it uses the ordinary direct-target policy. For base URLs ending in /v1, remove exactly that final path segment and append /props to the remaining prefix. Thus root, /v1 and /service/v1 produce /props, /props and /service/props respectively. The same prefix rule produces /model/info. Other failures leave routing unknown. Local direct llama.cpp targets use `default_generation_settings.n_ctx` at their selected endpoint; training context length is excluded. For a direct target on a peer, including an SSH-forwarded endpoint, use only the catalog cap. Native Ollama, Apple FM, and other non-probed backends (including configured MLX) retain catalog-only budgets. Direct vLLM has no fresh growth path in this change. An OpenAI-compatible endpoint must expose a typed llama.cpp properties response to establish a larger window. Only inspect deployment addresses from a hub proven local by the same host rules as route diagnostics. Relative-to-hub addresses cannot establish windows from another machine. Use the model endpoint actually bound to the chat backend; if the configured hub identity or endpoint has changed, do not use evidence from the new address for the old connection. Hub authentication uses only its configured endpoint, including scheme, host, port and path prefix. Upstream requests carry no hub credentials. Disable metadata redirects, including a change of port on the same host. Cap response size and bound total probe time for one selection. On cancellation or an incomplete probe use the same incomplete-evidence policy. The whole resolution gets at most two seconds, including the hub request and all deployments. Probe distinct endpoints in stable order so mere row reordering cannot change which endpoints get a chance within that deadline. Prepare the routed choice, backend and metadata before committing an operator selection under the launcher lock. Only install that prepared binding and its tunnel at commit. Avoid waiting for probes under either the agent backend mutex or the launcher model-selection lock. Pass the startup context to its probes, use the fixed deadline for selection paths without a cancellable caller, and use the existing generation check before applying deferred startup results. Keep a child's flag ceiling immutable and obtain its effective retention and request limits from the same locked generation as its backend. Initial console resume follows the budget available at the moment it loads; later rebind only changes future operations. The existing /context output and footer display the usable budget after reply reserve. Neither labels its source. The flag help and release notes explain how incomplete evidence affects this number. The feature does not re-order console startup or reload earlier history. Switching the backend clears its learned window and updates its budget atomically with its identity. The next startup or model selection picks up changes behind an unchanged alias. A previously captured round keeps its own backend and budget.

## Alternatives

Keeping 32768 everywhere wastes observed capacity on direct and fully known routes. A throwaway first-deployment prototype gave 131072 then 8192 when two fixtures for the same alias exchanged their order. A permanent endpoint-plus-alias cache in that prototype also retained obsolete windows. These are rejected designs. A hub model-info input maximum alone is insufficient because configuration can describe a model's training capacity rather than its active serving window. Using the largest can exceed another eligible deployment. Ignoring an unavailable deployment can promote a partially observed alias above its default. Caching the first positive answer by alias requires an invalidation signal that the hub does not expose. Probing every request adds latency and metadata traffic to each generation; selecting or rebinding a target is the chosen refresh boundary.

## Research

The existing catalog reads llama.cpp's reported serving configuration, which is distinct from its training window. The router already reads deployment records when verifying upstream availability. The change only needs read-only metadata from those surfaces. The two protocol shapes appear in the [llama.cpp server properties example](https://github.com/ggml-org/llama.cpp/blob/master/tools/server/README.md) and the [upstream LiteLLM model-info response report](https://github.com/BerriAI/litellm/issues/51810). The [LiteLLM routing documentation](https://docs.litellm.ai/docs/routing) describes model group deployments. The fixture replay supplies two model-info entries for the same alias, each pointing to an HTTP server returning its own default_generation_settings.n_ctx, then reverses the array. There is no claimed throughput improvement. Record the number of metadata requests per distinct endpoint and verify the total deadline with deterministic fixtures.

## Validation

Use protocol fixtures through the normal startup and model-bind paths. Cover a single window, both orders of 131072 and 8192, both orders for one failed deployment plus each of those windows, absent api_base, no matching exact name, unknown-only, direct endpoint, and a smaller catalog cap. Check status and resizing for a larger and smaller window, known to unknown, explicit 32768, and an explicit lower ceiling. For an unchanged alias, change its reported window and replace an eligible deployment between binds. Test missing config, remote-hub addressing, endpoint mismatch, bounded/cancelled probes, credential separation, oversized window arithmetic, and detached generation behavior. Add fixtures for conflicting forwarded model names at a shared URL, exact vs tag-alias duplicates, and malformed catalog-only evidence. Verify that a large multibyte tool result is capped to the same bytes before and after increasing and decreasing history limits, in parent and child conversations. Test explicit zero and a negative value with a large observation. With --max-tokens=65536 and a 131072 catalog value, an unobserved direct target keeps 65536 while a hub with one 131072 deployment and a missing api_base yields 32768. Also test a hub returning HTTP 500. A 401 or 500 listing response must keep the fallback even if the gateway advertises 131072 at /props. Test prefix handling for root, /v1 and /service/v1, generation-consistent child inheritance when switching, and a delayed console binding on resumed history. Block a fixture probe during /model <name>. Assert deferred startup can check its generation during the probe and that only the prepared operator binding commits after the probe completes. Run the affected package suites and focused race tests.

## Review

Kind: spec
Reviewer: independent specification reviewer
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 80a6fa18b6f5b996c88b9a187dfe4cdc5d9e16fe
Date: 2026-12-08
Verdict: revise

1. Major: distinguish forwarded models behind a shared endpoint. Fixed in 6b101bbb.
2. Major: a catalog snapshot cannot establish a larger window by itself. Fixed in 6b101bbb.
3. Minor: test that tool registration and conversation truncation agree after switches. Fixed in 6b101bbb.

Kind: spec
Reviewer: independent specification reviewer
Model: Anthropic Claude Opus 5.5
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 80a6fa18b6f5b996c88b9a187dfe4cdc5d9e16fe
Date: 2026-12-08
Verdict: revise

1. Major: explain the fallback cap on explicit flags. Fixed in 6b101bbb.
2. Major: specify resume ordering, tool entry caps and retained history after a bind. Fixed in 6b101bbb.
3. Minor: define the metadata URL under a path prefix. Fixed in 6b101bbb.
4. Minor: correct the baseline problem statement. Fixed in 6b101bbb.
5. Minor: cover child inheritance and failed hub listing in validation. Fixed in 6b101bbb.

Questions:
- Does the metadata endpoint retain the API version segment? Verified: the design uses the documented server-level properties endpoint and preserves its mounting prefix.
- Is model-info configuration sufficient evidence of a served window? Verified: the research and alternatives sections distinguish per-deployment input configuration from runtime serving properties.
- Can an unqualified observation identify differently named models at a shared address? Verified: the design counts that address as unknown.
- What bounds a selection? Verified: the design specifies a shared two-second deadline.
- Can model-switch metadata use a caller context? Verified: startup has a caller context and ordinary REPL selection uses the fixed deadline.
- Does redirect handling include port changes? Verified: all metadata redirects are disabled by the design.
- What happens after both the direct listing and properties are unavailable? Verified: a 404 or 405 at the listing permits the direct-target policy, including retaining an explicit larger ceiling.

Kind: spec
Reviewer: independent revised specification reviewer
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 6b101bbb0991ad2c7f5888e1102bcc0c6907f6ea
Date: 2026-12-08
Verdict: approve-with-changes

1. Minor: pair the 65536 explicit ceiling test for an unmeasured direct binding and an incompletely measured hub. Fixed in dd014495.

Kind: spec
Reviewer: independent specification reviewer
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: a394d7d24e1a00965d5c2f2ad0e3151de29126ee
Date: 2026-12-08
Verdict: revise

1. Major: qualify the coverage of the minimum on cross-group fallback. Fixed in dd014495.
2. Minor: define nonpositive explicit values using existing normalization. Fixed in dd014495.
3. Minor: describe existing model-qualified properties and the decision to defer them. Fixed in dd014495.

Kind: spec
Reviewer: independent revised specification reviewer
Model: Anthropic Claude Opus 5.5
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: a394d7d24e1a00965d5c2f2ad0e3151de29126ee
Date: 2026-12-08
Verdict: revise

1. Major: explain why the fallback caps explicit flags and how remote and absent groups are treated. Fixed in d98ffe7.
2. Minor: scope growth to backends exposing verified llama.cpp properties. Fixed in d98ffe7.
3. Minor: specify the model selection preparation/commit boundary and exercise its lock. Fixed in d98ffe7 and c698424.
4. Minor: label the source in the budget display. Declined: the agreed scope keeps the existing output. The context-display fixture at c698424 verifies the usable budget across known and unknown bindings, and the flag help and release notes explain the fallback.

Questions:
- What controls the registered tool-result byte cap? Verified: both startup paths pass the normalized caller value to the registry and conversation constructor. The window-switch test exercises their byte agreement in parent and child.
- How do non-llama compatible implementations answer model-info? Open: this change did not sample third-party deployments. Fixtures cover 401, 500, malformed bodies, and direct 404/405 handling.
- Are remote and tunneled direct targets probed? Verified: direct peers retain catalog-only limits. See TestAdvertisedDirectPeerRetainsExplicitLimit and the locality guard.
- Can router-mode llama.cpp report a model-specific window via an unqualified request? Open: no router-mode server was sampled. A conflicting identity known from the hub is classified as unknown.
- Which configured backend kinds are measured? Verified: ConfiguredContext probes llama.cpp directly and compatible hubs through exact groups, and leaves other kinds unobserved.
- What is the added latency on a healthy hub? Verified: twelve alternating repetitions of a plain piped fixture with a scripted reply measured a 27.1 ms median with a healthy loopback hub and 26.5 ms with a non-probed backend. Deployment latency was not measured.
- What establishes the meaning of the metadata fields? Verified: the llama.cpp server README documents default_generation_settings.n_ctx. LiteLLM routing describes deployment configurations, and the upstream model-info report documents the response fields. See Research.

Kind: spec
Reviewer: specification disposition reviewer
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: dd014495c5e5a85305e439061f65592f3bbbac2c
Date: 2026-12-08
Verdict: approve

Kind: diff
Reviewer: fresh-context reviewer A
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 7566fc4bf5dacb9a6597f1f93565b2aa4602b370
Date: 2026-12-08
Verdict: revise

1. Major: configured same-machine DNS aliases bypassed the hub probe. Fixed in c698424.
2. Major: a viewer-selected advertised direct address incorrectly received the hub fallback. Fixed in c698424.
3. Major: a child could copy an old model name with the new backend. Fixed in c698424.
4. Minor: ReplaceRange skipped the tool-result cap. Fixed in c698424.
5. Minor: slow key and config reads outlasted the metadata deadline. Fixed in df46f0f and c698424.

Kind: diff
Reviewer: fresh-context reviewer B
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 7566fc4bf5dacb9a6597f1f93565b2aa4602b370
Date: 2026-12-08
Verdict: revise

1. Major: same-machine DNS aliases bypassed the hub probe. Fixed in c698424.
2. Major: viewer-selected advertised addresses incorrectly looked like changed direct endpoints. Fixed in c698424.
3. Major: equivalent IPv6 literals falsely established distinct deployment addresses. Fixed in 64aab3c.
4. Major: child backend, name and budget needed a single generation. Fixed in c698424.
5. Major: resolving a cloud selection ran the runtime loader under the launcher lock. Fixed in c698424.
6. Major: configuration and credential reads needed the same deadline as HTTP metadata. Fixed in df46f0f and c698424.
7. Minor: ReplaceRange needed the same entry cap as append and resume. Fixed in c698424.
8. Minor: tests needed to detect disabled parent and child history resizing. Fixed in c698424.

Kind: spec
Reviewer: follow-up on the independent revised specification
Model: Anthropic Claude Opus 5.5
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: d98ffe79ded4f66299e96ec3dbe95f41eb788a39
Date: 2026-12-08
Verdict: approve-with-changes

1. Minor: require a blocked /model probe while deferred startup can take the selection lock. Fixed in 039f303 and 6e158c3.
2. Minor: record the prior Opus findings and the reason for retaining the existing display. Fixed in 1db8842.

Questions:
- How do non-llama implementations respond to the listing probe? Open: server-specific live behavior was outside the fixture run. Covered failure statuses are listed in the previous review.
- Does an unqualified direct router-mode endpoint identify the selected model? Open: no router-mode deployment was sampled. Model-qualified queries remain out of scope.
- What time did a healthy loopback hub add? Verified: the paired local startup fixture medians were 27.1 ms and 26.5 ms, with twelve measured runs per route.
- Are the metadata fields present in upstream references? Verified: the server README and upstream model-info report linked under Research show the two response fields.

Kind: diff
Reviewer: reviewer A checking first corrections
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: c69842424b6d2ceafa85f562d6a9011769e7d7c1
Date: 2026-12-08
Verdict: revise

1. Major: losing the configuration for a previously confirmed DNS-named hub restored a larger explicit ceiling. Fixed in 4de85d8.

Kind: diff
Reviewer: reviewer B checking the first corrections
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: c69842424b6d2ceafa85f562d6a9011769e7d7c1
Date: 2026-12-08
Verdict: revise

1. Major: a missing configuration or a replacement with a different kind could lift a previously selected hub's fallback cap. Fixed in 4de85d8 and 98cf79e.
2. Major: configured direct llama.cpp targets must use machine locality independently of chat disclosure. Fixed in c54d0cf and 98cf79e.
3. Major: alternate decimal spellings of the same TCP port bypassed the shared endpoint check. Fixed in 276f13e.
4. Major: expensive machine-locality checks needed the same metadata deadline. Fixed in c54d0cf and 98cf79e.
5. Minor: a vLLM catalog target could issue a llama.cpp properties request. Fixed in 98cf79e.
6. Minor: require retention testing at initial construction, before any backend switch. Fixed in 98cf79e.
7. Minor: flag help must explain why incomplete routes can cap an explicit value. Fixed in 98cf79e.

Kind: diff
Reviewer: reviewer A checking final corrections
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 4de85d8599817b62664287f9dfd314eb4ca9e6e5
Date: 2026-12-08
Verdict: approve

Note: All five original reviewer fixtures passed under race, including configuration loss after an 8192-token DNS-named deployment was observed.

Kind: diff
Reviewer: reviewer A checking the incremental port and lock fixtures
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 039f303f65217bdd54d1c18700152a2d770df03e
Date: 2026-12-08
Verdict: revise

1. Minor: the named selection test blocked its readiness request and could pass without observing properties. Fixed in 6e158c3. The fixture blocks only its properties request and asserts a usable budget of 7168.

Kind: diff
Reviewer: reviewer A checking the integrated candidate
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 98cf79e0ed30a16d6528ce2d78de5f37d6269561
Date: 2026-12-08
Verdict: approve

Note: Independent race-enabled runs checked the named selection, backend kind, locality, and decimal port regressions.

Kind: diff
Reviewer: reviewer B checking the integrated candidate
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 98cf79e0ed30a16d6528ce2d78de5f37d6269561
Date: 2026-12-08
Verdict: revise

1. Major: a configured base and advertised URL differing only in a final /v1 lost the measured limit on the selected service. Fixed in 74813db.

Kind: diff
Reviewer: reviewer A checking versioned URL equivalence
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 74813dbcaf8767f2fdb8278d2cbfb3ec3d1e182d
Date: 2026-12-08
Verdict: revise

1. Major: grouping aliases that reach the same socket is too broad for binding authorization, because HTTP virtual hosts can report different windows. Fixed in 93f8b49. Binding preserves the original scheme and authority while normalizing the final API version path segment.

Kind: diff
Reviewer: reviewer B checking versioned URL equivalence
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 74813dbcaf8767f2fdb8278d2cbfb3ec3d1e182d
Date: 2026-12-08
Verdict: revise

1. Major: a changed HTTP virtual host could supply the bound model's window. Fixed in 93f8b49.
2. Blocker: the spec-review CI gate rejected an unformatted note and an outdated final verdict. Fixed in 8a4ebaf.

Kind: diff
Reviewer: reviewer A checking binding authority
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 93f8b49140a93176d0b7515c0760f8a49b3cf765
Date: 2026-12-08
Verdict: approve

Note: The two virtual hosts retain separate binding identities. Equivalent /service and /service/v1 still yield 7168 usable tokens. Both fixtures passed three race-enabled runs.

Kind: diff
Reviewer: reviewer B checking authority and required gates
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 93f8b49140a93176d0b7515c0760f8a49b3cf765
Date: 2026-12-08
Verdict: revise

1. Blocker: the code revision still contained the earlier incomplete review record. Fixed in 8a4ebaf. Both independent endpoint regressions passed on the reviewed code.

Kind: diff
Reviewer: reviewer A checking the documented tip
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: 8a4ebafecf753db1e24f62e1f3ba6b90be3dd962
Date: 2026-12-08
Verdict: approve

Note: A fresh checkout changed only the design document after the approved code. The required spec gate passed.

Kind: diff
Reviewer: reviewer B checking the documented tip
Model: OpenAI Codex
Base: 6a77a4900495f8c1834357f41310e63e4c136d61
Head: a8f6a1ffe217fc1f1e56ed87dfbd262b5414356d
Date: 2026-12-08
Verdict: approve

Note: A fresh clone verified both spec-gate commands, preserved the earlier findings, and confirmed that code and tests are identical to 93f8b49.
