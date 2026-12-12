# Managed gateway owner transport

## Problem

The managed controller depends on two gateway interfaces:

- `PrepareGatewayOwner` (`HoldPrepare`, `FinishPrepare`) in `internal/manageddeploy/prepare_grant.go`
- `GatewayAdmission` (`CheckManagedRoutes`) in `internal/manageddeploy/prepare.go`

Only test fixtures implement them. The prepare grant spec requires independently authenticated grants and closures from the same authority as the effective gateway writer. It leaves the transport out of scope. Without a transport, the protected service cannot be composed and no managed deployment can reach a real gateway.

Today a `PrepareGrantIntent` carries IDs, the target, aliases, a generation and the decision digest, but no signature. The owner could not tell a real intent from a fabricated one, which would let any caller hold or permanently abort any alias namespace.

## Non-goals

- **The gateway-side owner service.** It runs beside the gateway database, is backed by the canonical alias registry, and is private to the operator. This spec defines the wire contract and the guarantees it must meet.
- **Service composition, configuration keys and enrollment.** The protected service supplies the endpoint, the owner key and the HTTP client. That composition belongs to the production reachability work. Enrolling the operator key at the owner is in the same scope.
- **Route mutation, capacity and native-dispatch grants.** Each needs its own stage.
- **Transport confidentiality.** Requests and responses carry no secrets.
- **Caller identity.** The owner authorizes each hold and finish by the operator-signed decision carried in the request, not by who sent it. Cluster services are deliberately unauthenticated by operator policy, so this design adds no caller credential.
  - **Fabricated intents.** A caller without a real signed decision cannot hold, abort or close any intent. A caller with one can name only that decision's single intent. Owner guarantee 2 recomputes the intent ID and requires the enrolled generation, so a copied decision cannot mint a second intent.
  - **Denial with a copied decision.** A party that holds a real signed decision, for example one that observed it over plain HTTP, can abort that intent before the target holds it. It can also close a held grant with an outcome the target did not commit. Either way it denies that one deployment. It cannot make AXIS progress:
    - the target's hold or finish is refused;
    - the prepare stays unavailable to capacity, launch and migration.
  - **Extent of the denial.** If the forged outcome equals the abort the target itself records at expiry (`expired`), the target closes cleanly at expiry. Otherwise, because a recorded outcome is terminal (owner guarantee 4), the target's finish is refused for good, its prepare grant record stays unclosed, and that deployment ID is wedged on the target: every later decision for the same deployment ID conflicts, and the wedge does not end at expiry. The owner has already closed the intent, so no alias stays held. The unclosed record also blocks the replacement-store migration for that whole target, because migration refuses a journal with any unclosed prepare grant. Until an operator-authorized reconciliation exists, that target cannot migrate. A separately operator-signed reconciliation that closes the stranded record locally is the planned recovery; it is a follow-up and needs the operator's design decision.
  - **Recovery.** The operator signs a new decision with a new operation ID and a new deployment ID. An owner returning its recorded outcome for the target to adopt was considered and not adopted: the target would then journal an outcome that no party it trusts produced.
  - **The alternative not adopted.** A target-held close token would prevent this denial, but it would be a caller credential.
  - **Route checks.** `routes/check` is read-only and needs no authorization.

## Design

### Interface change

The owner methods gain the signed decision:

```go
type SignedDecision struct {
	Decision  []byte `json:"decision"`
	Signature []byte `json:"signature"`
}

HoldPrepare(context.Context, SignedDecision, PrepareGrantIntent) (PrepareGrant, error)
FinishPrepare(context.Context, SignedDecision, PrepareGrantIntent, PrepareOutcome) (PrepareClosure, error)
```

`prepareUnderGrant` passes the decision and signature of the journaled `Request`. That request was already verified on entry, and it is the same one on recovery. The plan is not sent.

### The client

Add `GatewayOwnerClient` in `internal/manageddeploy`. It implements both interfaces.

`NewGatewayOwnerClient(endpoint, gatewayID string, owner ed25519.PublicKey, client *http.Client)` refuses each of the following:
- an endpoint that is not an absolute `http` or `https` URL;
- an endpoint with user information, a query or a fragment;
- an endpoint whose path is neither empty nor `/`;
- an endpoint with no hostname;
- an endpoint with an empty, zero or out-of-range port;
- a `gatewayID` that fails `validID`;
- a key that is not `ed25519.PublicKeySize` bytes;
- a nil client.

It stores a shallow copy of the client with `CheckRedirect` returning `http.ErrUseLastResponse`. The caller's client is not modified.

Before sending, the client refuses any intent or scope whose `GatewayID` differs from its own. Such a call returns `ErrGateway` with no request sent.

### Requests

Each method sends one `POST` to the endpoint origin with one of these paths, with `Content-Type: application/json`:

| Method | Path | `op` | `body` |
| --- | --- | --- | --- |
| `HoldPrepare` | `/v1/prepare/hold` | `prepare.hold` | `{"signed":SignedDecision,"intent":PrepareGrantIntent}` |
| `FinishPrepare` | `/v1/prepare/finish` | `prepare.finish` | `{"signed":SignedDecision,"intent":PrepareGrantIntent,"outcome":PrepareOutcome}` |
| `CheckManagedRoutes` | `/v1/routes/check` | `routes.check` | `{"scope":RouteScope,"nonce":<32 random bytes>}` |

The request body is the `json.Marshal` encoding of:

```text
{"schema":"axis.gateway-owner-request/v1","gateway_id":<client gateway ID>,"op":<op>,"body":<body>}
```

`[]byte` fields encode as standard base64, which is Go's default.

The client computes `request_sha256 = digest(request body bytes)`. That is `sha256:` followed by 64 lowercase hex digits, the existing `digest` helper. Each call is bounded by the caller's context and by `prepareOwnerCallTimeout`, whichever ends first. Route checks run under the journal lock in capacity and launch, so they get the same bound as hold and finish. The route check nonce comes from `crypto/rand` for every call. It makes `request_sha256` unique, so a signed admission answers exactly one call.

### Responses

The response must:
- have status 200;
- be at most 64 KiB;
- decode with `persist.DecodeStrictJSON` into the fields below, all required.

| Field | Content |
| --- | --- |
| `schema` | `"axis.gateway-owner-response/v1"` |
| `request_sha256` | The exact value the client computed |
| `result` | A non-null JSON object, kept as raw bytes |
| `signature` | A base64 Ed25519 signature |

The signature must verify under the pinned owner key over these exact bytes:

```text
"axis.gateway-owner-response/v1" + "\x00" + request_sha256 + "\x00" + result
```

Here `result` is the raw bytes of the `result` member value as received, without surrounding whitespace. Those bytes must be exactly the compact Go `encoding/json` encoding of one of the shapes below, with fields in the listed order. The client decodes `result` strictly and then requires that re-encoding the decoded value reproduces the signed bytes. This makes key matching exact: Go's decoder alone folds case. A non-Go owner must reproduce Go's encoder: compact separators, `<`, `>` and `&` escaped as `\u003c`, `\u003e` and `\u0026`, U+2028 and U+2029 escaped, and other non-ASCII written as raw UTF-8. `GatewayOwnerSigningInput` is exported for Go owner implementations and tests. The shapes are:

| `op` | Accepted result |
| --- | --- |
| `prepare.hold` | `{"grant":PrepareGrant}` |
| `prepare.finish` | `{"closure":PrepareClosure}` |
| `routes.check` | `{"admitted":true,"gateway_id":<client gateway ID>,"scope_sha256":<digest of json.Marshal(RouteScope)>}` |
| any | `{"refused":<reason>}`, where the reason passes `validID` |

A signed refusal is returned as an error wrapping `ErrGateway`. Every other outcome is also an error that authorizes no progress:
- a transport error;
- a non-200 status;
- an oversize body;
- unknown, duplicate or trailing JSON;
- a schema, digest or signature mismatch;
- a missing or null result;
- a result that matches none of the shapes;
- a result that is not the exact canonical encoding of its shape.

The client keeps no state.

### Owner guarantees

These guarantees bind the private owner:

1. **Exact replay.** For `prepare.hold` and `prepare.finish`, the same request bytes get the same signed result, including a refusal. Recovery after a lost reply is a resend. An exact replay returns the recorded answer, and the checks in guarantee 2 apply only to a request's first evaluation. A hold granted before expiry and resent after it therefore returns the same grant. `routes.check` is never replayed: each call carries a fresh nonce and is evaluated against current state.
2. **Authorization by decision.** For `prepare.hold` and `prepare.finish`:
   - verify `signed.signature` over `SigningInput(decision)` with the enrolled operator key. That input is `"axis.engine-approval/v1\x00" + decision`;
   - require `intent.DecisionSHA256 == digest(decision)`;
   - require the decision's operation ID, deployment ID, target and gateway ID to equal the intent's;
   - require the envelope `gateway_id` and `intent.GatewayID` to equal the gateway this owner serves;
   - require its canary `routes.before` aliases, in order, to equal `intent.Aliases`, each with state `never-created`;
   - require `intent.Generation` to equal the generation enrolled at the owner for `intent.Target.NodeID`. It is enrolled with the operator key, in the same composition scope. Re-enrolling a target while one of its intents is open wedges that deployment ID on the target in the same way: the target recomputes the intent at the new generation and conflicts before any finish. The old hold lapses at expiry, and recovery is a new deployment ID;
   - require the intent's received encoding to be exactly Go's encoding of `PrepareGrantIntent`: the struct's field order, its key set with `omitempty` applied, and its value types. A reordered, padded or extended copy of a real intent would otherwise hash to a second valid ID;
   - recompute `intent.ID` as `prepareDigest("axis.prepare-intent/v1", intent)` over the intent with an empty `id`, and require equality;
   - for `prepare.hold`, require the owner's clock to be before the decision's `expires_at`;
   - refuse otherwise.
3. **Hold.** Compare the full alias vector atomically. Hold the namespace against every writer, revocation and overlapping grant until the intent's terminal outcome, or until the decision's `expires_at`, whichever comes first. After `expires_at` the hold lapses: it no longer fences writers or overlapping grants. The exact finish for that intent is still accepted and recorded, so the target can recover its closure after expiry as the prepare grant spec requires. Later stages recheck routes and need their own grants, so a lapsed hold authorizes nothing. The target commits a success outcome only while one bounded owner call still fits before `expires_at` (prepare grant spec), so its finish normally reaches the owner before the hold lapses. The durable write, a failed finish delivery or clock skew can consume that margin; a late finish is still recorded.
4. **Finish.** Record the exact outcome and return its closure: `intent_id` plus the `axis.prepare-outcome/v1` digest of the outcome. A recorded outcome is terminal. A later finish for the same intent with an equal outcome, whatever its request bytes, returns the same closure. A finish with a different outcome gets a signed refusal. An abort closes any grant issued for that intent. An abort that arrives before any hold permanently refuses later issuance for that intent. Abort and a delayed hold are serialized.
5. **Routes check.** Admit only if the `GatewayAdmission` success meaning in `prepare.go` holds for the exact scope against the canonical registry and the serving workers.
6. **Identifiers.** Use the AXIS strings unchanged. Do not map them to database UUIDs.

A permanent refusal of a hold leaves the prepare intent open until the decision expires. At expiry the preparer records a terminal abort, as it does for any unanswered issuance. No local progress happens in between.

## Alternatives

- **A PostgreSQL driver in AXIS.** This adds a dependency to the public repository, hands database credentials to every target and couples AXIS to a private schema. Any database writer could also fabricate grants.
- **Mutual TLS with unsigned bodies.** This authenticates the channel but leaves no durable evidence binding a grant to its request. It also needs certificate provisioning on every node.
- **Signing canonical JSON (RFC 8785).** This needs a canonicalizer on both sides. Signing the raw `result` bytes needs none.
- **Unsigned HTTP.** It fails the prepare grant spec's authentication requirement.
- **Authorizing by caller identity.** This needs credentials on every target and still would not bind a hold to an approved decision. The operator signature already does.

## Research

- [Go crypto/ed25519](https://pkg.go.dev/crypto/ed25519): `approval.go` already verifies operator decisions with it, using `SigningInput`.
- [net/http Client.CheckRedirect](https://pkg.go.dev/net/http#Client): `ErrUseLastResponse` stops redirect following.
- [RFC 8785](https://www.rfc-editor.org/rfc/rfc8785) was considered and rejected above.
- Loopback trials with LiteLLM 1.111.1 and PostgreSQL 16 tested a gateway-side owner that admits and pins reserved aliases, with immediate cutover and exact in-flight drain. They used the canonical registry functions. That evidence is private to the operator and outside this repository. It informed the design, not the acceptance.

No performance optimization applies: there is one owner call per prepare stage.

## Acceptance

An `httptest` owner with a fixture key fails the test unless each request has:
- the expected path;
- `Content-Type: application/json`;
- an envelope schema;
- a `gateway_id`;
- an `op`;
- a body shape.

The tests cover:

1. The happy path for each method.
2. Constructor refusal for each invalid input listed above, and acceptance of valid DNS, IPv4 and IPv6 endpoints with and without a port. The caller's client keeps its original `CheckRedirect`.
3. Refusal of each of the following:
   - a different key;
   - a response signed for another request;
   - a tampered result;
   - unknown fields, duplicate keys or trailing data;
   - a schema mismatch;
   - a missing or null result;
   - a result matching no shape;
   - an oversize body;
   - a non-200 status;
   - a redirect;
   - a gateway ID or scope digest mismatch;
   - a malformed refusal reason.
4. A signed refusal for each method maps to `ErrGateway`.
5. A mismatched intent or scope gateway ID is refused with no request sent.
6. Context cancellation ends a stalled call.
7. End to end: a grant-enabled `Preparer` prepares through the client against an `httptest` owner. The owner verifies the signed decision and its binding to the intent. It drops the connection on the first hold reply and on the first finish reply. Prepare recovers with one grant and one closure, and every resend is byte-identical to the first request.
8. The owner fixture refuses a hold whose signed decision does not match the intent. The fixture decodes each request body strictly per op and requires it to be compact.
9. A third party with a copied decision aborts before the target with the target's own expiry abort. The target's prepare fails with `ErrGateway`, commits no operation, and is refused by the closure check and by capacity. At expiry it closes with `ErrExpired`. A third party that instead forges a different outcome, either a `stale-plan` abort before the hold or an abort after the target's hold, leaves the target refused by the closure check and by capacity, in the window and after expiry. A new decision for the same deployment ID conflicts, and a new decision with a new deployment ID prepares.
10. Two route checks of the same scope carry different request digests, and a recorded admission replayed to a later check is refused. A stalled route check under a context with no deadline ends within the owner call bound.
11. The owner fixture refuses each of the following, and the test asserts the refusal:
    - a hold whose intent carries a generation other than the enrolled one;
    - a hold whose intent ID is not the recomputed digest;
    - a hold whose decision has expired.
12. Refusal cases include a missing `result` member, case-folded, reordered and whitespace-padded results, and empty shapes for every op.
13. The existing hermetic tests stay green.

## Review

Kind: spec
Reviewer: fresh-context subagent (spec review prompt)
Model: Anthropic Claude
Base: 841abbce
Head: 7c9494ffd9a282016c6296114e46b589063a516f
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Permanent refusal leaves the intent blocked until expiry. verified: stated under owner guarantees as intended behaviour.
- Pre-send gateway ID check. verified: added to the client design and acceptance item 5.
- Private trial evidence. open: it is outside the repository by policy and is not used for acceptance.

Note: Four findings were fixed in f469a491. F1 (major): owner calls now carry the signed decision, bound to the intent by owner guarantee 2. F2 (major): the missing owner obligations were added as guarantees 1, 4 and 5. F3 (major): exact wire bytes, op strings, body shapes, scope_sha256 and the endpoint path rule are now defined. F4 (minor): the acceptance gaps were closed.

Kind: diff
Reviewer: fresh-context subagent A (diff review prompt)
Model: Anthropic Claude
Base: 0d514f0a
Head: 84ee2281aa83f45fabfa657fbafdeb7bab5f14e5
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Substantial spec change after its review. became: a second spec review follows this diff review.
- Whitespace around the signed result bytes. verified: the spec now requires the exact compact Go encoding without surrounding whitespace, and a test refuses padded results.
- Lost reply simulated as an empty 200. verified: the end-to-end test now drops the connection.

Note: All four findings were fixed in 93c2fdb1. F1 (minor): the new symbols are allowlisted with a pointer to the spec non-goal. F2 (minor): the bad-refusal case now asserts "malformed owner refusal" and that unvalidated owner text does not reach the error. F3 (minor): results must re-encode to the signed bytes, so case-folded, reordered and padded keys are refused. F4 (minor): a grant test asserts that both owner calls carry the journaled signed decision.

Kind: diff
Reviewer: fresh-context subagent B (diff review prompt)
Model: Anthropic Claude
Base: 0d514f0a
Head: 84ee2281aa83f45fabfa657fbafdeb7bab5f14e5
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Is GatewayOwnerSigningInput meant to be exported? verified: the spec now states it is exported for Go owner implementations and tests.
- Byte-identical resends are untested. verified: the end-to-end test now asserts identical request digests across resends.

Note: All four findings were resolved in 93c2fdb1. F1 (major), third-party abort with a copied decision: the spec's caller-identity non-goal now states the denial honestly, under the operator's no-authentication policy. TestThirdPartyAbortDeniesButNeverAdvancesPrepare proves that such an abort denies the prepare but commits no operation and is refused downstream. F2 (minor): the fixture decodes bodies strictly per op, a missing result member is refused, and empty shapes are refused for finish and routes.check. F3 (minor): the exact canonical encoding is required, as in reviewer A's F3. F4 (minor): the symbols are allowlisted.

Kind: spec
Reviewer: fresh-context subagent C (spec review prompt, second spec review)
Model: Anthropic Claude
Base: 841abbce
Head: 0a0098b9f90879f83d144a16a972040913e0e273
Date: 2026-12-09
Verdict: revise

Questions:
- A non-Go owner reproducing the exact Go encoding. verified: the spec now states Go's escaping rules, and the private Python owner's results matched byte for byte in an end-to-end trial at 42532e55.
- The deadcode gate failure at Base. verified: it predates this change, and this change adds no unallowlisted symbol.

Note: F1 (major) was fixed in 42532e55. A copied decision could mint holds for intents with another generation or an arbitrary ID that the target never closes. Owner guarantee 2 now recomputes the intent ID, requires the generation enrolled for the target, and refuses holds on expired decisions. Guarantee 3 lapses a hold at the decision's expires_at, while still accepting the exact late finish. Acceptance item 10 adds tests that a minted generation, a minted ID and an expired decision are refused.

Kind: spec
Reviewer: fresh-context subagent D (spec review prompt, third spec review)
Model: Anthropic Claude
Base: 841abbce
Head: e1d85db52187c1db245fc695d428c5792d1d33ca
Date: 2026-12-09
Verdict: revise

Questions:
- Generation check on a finish after re-enrollment. verified: guarantee 2 now exempts a finish for an intent the owner already recorded, because the recorded ID binds its generation.
- Route checks under the journal lock were unbounded. verified: every owner call is now bounded by prepareOwnerCallTimeout, and a test covers a stalled route check with no caller deadline.
- Private trial evidence. open: it is outside the repository by design.

Note: F1 (major), replayable route admissions: routes.check now carries a fresh nonce per call, guarantee 1 is limited to hold and finish, and acceptance item 10 tests unique digests and refusal of a replayed admission. F3 (minor): guarantee 1 now states that an exact replay returns the recorded answer and that guarantee 2 checks apply only on first evaluation. F2 (minor) is resolved by the re-review that follows. Fixes are in the commit after e1d85db5.

Kind: spec
Reviewer: fresh-context subagent E (spec review prompt, fourth spec review)
Model: Anthropic Claude
Base: 841abbce
Head: 74cf2c46a1937d0a7a4563171ea25c8bdcebbc65
Date: 2026-12-09
Verdict: revise

Questions:
- Does a non-Go owner recompute intent IDs byte for byte? verified: the private Python owner refuses any intent whose ID differs from its recomputed digest, and the real intent is held in its end-to-end trial, so its recomputation matches Go's encoding.
- The intent wording on line 9. verified: the problem statement now lists what an intent carries and says it carries no signature.

Note: F1 (major): the copied-decision non-goal now states the real extent. A forged outcome that differs from the target's own expiry abort wedges that deployment ID on the target, including after expiry, and recovery needs a new deployment ID. Adopting an owner-recorded outcome was considered and declined. Acceptance item 9 adds both forged-outcome cases, and TestThirdPartyConflictingOutcomeWedgesOnlyThatDeployment asserts them. F2 (minor): the re-enrollment exception was removed from guarantee 2, which now states that re-enrolling with an open intent wedges that deployment ID. The private owner dropped the exception. Fixes are in the commit after 74cf2c46.

Kind: spec
Reviewer: fresh-context subagent F (spec review prompt, fifth spec review)
Model: Anthropic Claude
Base: 841abbce
Head: c2284078a8b37ef259bd51cb388ad5b039d68441
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Acceptance items 8 and 11 test a fixture, not a production owner. open: the owner is outside this repository by design; the private Python owner enforces guarantee 2 and its end-to-end trial exercises the same refusals. Shared conformance vectors are a follow-up for the composition work.
- Golden vectors for the private owner's byte compatibility. open: same follow-up.
- More than one gateway owner sharing an operator key. verified: guarantee 2 now binds requests to the owner's own gateway, so the answer no longer changes the denial bound.

Note: F1 (major) fixed: guarantee 4 now states that a recorded outcome is terminal, that an equal outcome returns the same closure whatever the request bytes, and that a different outcome is refused; the denial extent cites it. The private owner already compared outcomes, not bytes. F2 (minor) fixed: the constructor refuses an endpoint with no hostname or an empty, zero or out-of-range port, with refusal cases and an acceptance test for valid IPv4, IPv6 and DNS endpoints. F3 (minor) fixed: guarantee 2 binds the envelope and intent gateway IDs to the owner's own gateway; the private owner already checked both. Fixes are in the commit after c2284078.

Kind: diff
Reviewer: fresh-context subagent G (diff review prompt, final review A)
Model: Anthropic Claude
Base: 0d514f0a
Head: 2df35b14
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Guarantee 2 is enforced in-repo only by the fixture owner. verified: the private owner now enforces the canonical intent encoding, and its end-to-end trial refuses a reordered intent with a self-consistent ID. The trial fails with the check removed. Shared conformance vectors remain a composition follow-up.
- The full ci-preflight run. open: package, spec, lint, coverage, deadcode and boundary gates were run on 9922073d; a full preflight runs before the PR.

Note: F1 (minor) fixed in 9922073d: validPort and call are allowlisted, and the deadcode set now matches base. F2 (minor) fixed in 9922073d: the constructor list names the hostname and port refusals, and acceptance item 2 names the valid-endpoint test. The bound test now fails fast instead of hanging.

Kind: diff
Reviewer: fresh-context subagent H (diff review prompt, final review B)
Model: Anthropic Claude
Base: 0d514f0a
Head: 2df35b14
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Guarantee 2 is enforced in-repo only by the fixture owner. verified: the private owner now enforces the canonical intent encoding, and its end-to-end trial refuses a reordered intent with a self-consistent ID. The trial fails with the check removed. Shared conformance vectors remain a composition follow-up.
- The full ci-preflight run. open: package, spec, lint, coverage, deadcode and boundary gates were run on 9922073d; a full preflight runs before the PR.

Note: F1 (minor) fixed in 9922073d: validPort and call are allowlisted, and the deadcode set now matches base. F2 (minor) fixed in 9922073d: the constructor list names the hostname and port refusals, and acceptance item 2 names the valid-endpoint test. The bound test now fails fast instead of hanging.

Kind: diff
Reviewer: fresh-context subagent (wire protocol)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: cba62ed3177d5629973db85c33df9f984f88288b
Head: 96761f6722af6033f07f0758d4ded8eba56150dd (before the rebase onto 071910d; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

1. The constructor accepted an endpoint with a bare fragment delimiter. Fixed in 1c420e50248f682801733b9b2298c08d3eabdbbd.

Questions:
- Is a non-Go owner byte compatible for result encoding and intent recomputation? open: it rests on the private owner trial; shared golden vectors in the repo would establish it.

Kind: diff
Reviewer: fresh-context subagent (owner guarantees and target side)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: cba62ed3177d5629973db85c33df9f984f88288b
Head: 96761f6722af6033f07f0758d4ded8eba56150dd (before the rebase onto 071910d; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

1. No fixture test failed when the decision digest, operation or signature binding was removed. Fixed in 1c420e50248f682801733b9b2298c08d3eabdbbd.
2. The owner interface comment said the fence lasts until the finish, while both specs lapse it at expiry. Fixed in 1c420e50248f682801733b9b2298c08d3eabdbbd.
3. The guarantee 3 note overstated when the finish reaches the owner, and an earlier review note named a symbol that does not exist. Fixed in 1c420e50248f682801733b9b2298c08d3eabdbbd. The two identical earlier records G and H are left as written. Declined: the original text of record H is not available to restore.

Questions:
- Does the owner replay a hold resent after expiry? open: the target never resends a hold after expiry because the freshness check gates it, so only an owner conformance vector would establish it.
- Is the canonical intent encoding enforced in-repo? open: the fixture checks compactness and strict decoding but not field order; a decode and re-encode comparison would show it.
