# Operator-signed prepare reconciliation

## Problem

Some prepare grant records can never finish their path through the managed deployment flow. They block a deployment ID and the target's migration to the replacement store forever. Two shapes reach that state today.

**Unclosed records.** The closure never arrives:

- A party holding a copy of a real signed decision closes the intent at the owner with an outcome the target would not send. Here that means any abort other than `expired`. The gateway owner transport spec (2026-12-09-managed-gateway-owner-transport-design.md) notes that a forged `expired` abort matches what the target records itself, so that record closes cleanly at expiry. The owner's recorded outcome is terminal, so the target's own finish is refused for good. `TestThirdPartyConflictingOutcomeWedgesOnlyThatDeployment` forges a `stale-plan` abort in two cases: before the hold, and after the target's hold, when the target has already committed a success operation.
- The target is re-enrolled at a later generation while one of its intents is open. The target recomputes the intent at the new generation and conflicts before any finish.

**Closed but never started.** The record closes with a success outcome, but its operation never starts:

- Its decision expires before capacity and launch. After that, `checkFresh` (`prepare.go`), called by capacity and launch, refuses the operation. Capacity is the first refusal.
- The target is re-enrolled after the closure and before the start. `requirePrepareClosure` refuses a closure from another generation, so the operation can never reach capacity or launch.

The consequences:

- `recordPrepareIntent` refuses every later intent for the deployment ID of an unclosed record. The existing check on `Operations` refuses a deployment ID that has a committed operation.
- `replacementStore.project` returns `ErrJournal` for the whole target journal when any prepare grant lacks a closure. It returns `ErrLaunchPending` when any committed operation has not started. Neither shape can ever clear on its own, so the target can never migrate.

No AXIS path recovers from either shape. The only recovery today is hand-editing the journal, which bypasses every check this package exists to make.

## Non-goals

- **Closing the intent at the owner.** The owner has already recorded a terminal outcome, its hold has lapsed, or it holds a commit closure. Reconciliation is local to the target journal and sends nothing to the owner.
- **Reviving the prepare.** A reconciled record never authorizes capacity, launch or migration of its operation. Recovery of the deployment is always a new decision with a new operation ID. It can reuse the deployment ID only when no operation was committed under it; see Effects.
- **A caller credential.** The authority is the operator's existing signing key, under a new domain prefix. No token is added. This keeps the operator's policy for cluster services.
- **An operator surface.** A CLI command or HTTP route that carries the signed document to the target belongs to the composition work, like the rest of the managed deployment surface.
- **Operations with effects.** A record whose operation has a reservation, a reservation intent, a launch intent or a started invocation is never reconciled. Releasing a reservation or stopping a launch is a different problem with its own ledger and supervisor state.
- **Closed abort records.** They already free their deployment ID and pass migration, so they are never reconciled.

## Design

### The signed document

The operator signs a reconciliation document with the same Ed25519 operator key that signs decisions, under a distinct prefix:

```
ReconciliationSigningInput(document) = "axis.prepare-reconciliation/v1\x00" + document
```

The prefix differs from every domain the operator key signs: `SigningInput`'s `axis.engine-approval/v1` and `ReplacementSigningInput`'s `axis.engine-replacement/v1`. A signature from either domain can never verify as a reconciliation, and a reconciliation signature can never verify as either of those documents. The owner signs with a different key, so that domain is not part of this check.

The document is strict JSON, decoded with `persist.DecodeStrictJSON`:

```go
type PrepareReconciliation struct {
	Schema         string    `json:"schema"` // "axis.prepare-reconciliation/v1"
	Target         Target    `json:"target"`
	GatewayID      string    `json:"gateway_id"`
	OperationID    string    `json:"operation_id"`
	IntentID       string    `json:"intent_id"`
	DecisionSHA256 string    `json:"decision_sha256"`
	Reason         string    `json:"reason"` // see below
	IssuedAt       time.Time `json:"issued_at"`
}

type SignedReconciliation struct {
	Document  []byte `json:"document"`
	Signature []byte `json:"signature"`
}
```

`Reason` is one of `conflicting-owner-outcome`, `re-enrolled` or `expired-unstarted`. It records the operator's diagnosis. It does not change what the target checks.

The document names exactly one record. It carries no expiry. Reconciliation is a permanent operator decision about one record, and every binding below makes a replay a no-op. `IssuedAt` must be at or after the record's decision `ExpiresAt`, so the journal alone proves the reconciliation was issued after the window in which the target could still act on the decision.

### Eligible records

A record is eligible when all of these hold:

- its decision has expired: `IssuedAt >= decision.ExpiresAt` and, when applied, `now >= decision.ExpiresAt` by the Preparer's clock;
- it is not a closed abort;
- its operation, if one is committed, has no `ReservationID`, no `ReservationIntentID`, no `LaunchIntentID` and no `Started`.

That covers an unclosed record with or without a committed operation, and a closed success record whose operation never reserved capacity or started. `validateOutcome` already refuses a reservation or launch intent on a success outcome without a closure, so every unclosed record meets the last condition.

### Applying it

`(*Preparer).ReconcilePrepare(ctx, SignedReconciliation) error`, under the journal lock. It requires a grant-enabled Preparer, one built with `WithPrepareGateway`, because only those journals hold prepare grant records. Any other Preparer returns `ErrGateway`.

1. Verify the signature over `ReconciliationSigningInput(document)` with the Preparer's operator key. Refuse otherwise with `ErrApproval`.
2. Refuse a document longer than `maxApproval` bytes, the bound that already applies to decisions and replacement decisions, because the document is stored in the journal. Decode it strictly. Require the schema, a valid `Reason`, a non-zero `IssuedAt`, and `validID` on every ID.
3. Require `Target` and `GatewayID` to equal the Preparer's own.
4. Require a prepare grant record at `OperationID`, with `Intent.ID == IntentID` and `Intent.DecisionSHA256 == DecisionSHA256`. The intent ID already commits to the digest. The digest is repeated so the operator can see which decision a document reconciles without recomputing an intent ID.
5. If the record already carries this exact reconciliation, byte for byte, return nil (replay). If it carries a different one, refuse with `ErrConflict`. The first signed reconciliation is the record of who reconciled, why and when, and it is never replaced.
6. Require the record to be eligible. Refuse otherwise with `ErrConflict`.
7. Store the reconciliation on the record and write the journal.

The record gains one field:

```go
Reconciliation *ReconciledPrepare `json:"reconciliation,omitempty"`

type ReconciledPrepare struct {
	Document  []byte `json:"document"`
	Signature []byte `json:"signature"`
}
```

The full signed document is kept, so every later reader re-verifies it instead of trusting the journal field. `validatePrepareGrants` does that check, because it has the Preparer's operator key, target and gateway, and `validateOutcome` does not. The check requires that a reconciliation verifies, matches its record as in steps 3 and 4, and sits on a record that is eligible by the journal alone. The eligibility test uses `IssuedAt` in place of the clock.

### Effects

- **Terminal.** `prepareUnderGrant` checks for a reconciliation on the record at the request's operation ID before it compares intent IDs. A reconciled record returns `ErrGateway` with no owner call, whatever its outcome or closure says. That includes after re-enrollment, when the recomputed intent ID no longer matches. A late closure can never be written to a reconciled record. `Prepare`'s doc comment is updated so it no longer says every exact replay returns the original receipt after the approval expires. A reconciled replay returns `ErrGateway`.
- **Downstream.** `requirePrepareClosure` refuses a reconciled record with `ErrGateway`, even when it carries a success closure. Its operation can never reach capacity, launch or migration authority.
- **Deployment ID.** `recordPrepareIntent` and the per-deployment uniqueness check in `validatePrepareGrants` both treat a reconciled record like a closed abort, so the record no longer blocks a new intent for that deployment ID. Changing only `recordPrepareIntent` would write a journal that the validator then refuses, making the whole target unreadable. The existing check on `Operations` still refuses a deployment ID that has a committed operation, so a reconciled record with an operation still needs a new deployment ID.
- **Migration.** `replacementStore.project` accepts a reconciled record whether or not it has a closure. It skips a committed operation whose prepare grant is reconciled, instead of returning `ErrLaunchPending`. Eligibility guarantees that operation has no reservation and no launch, so skipping it carries no effect into the replacement store. The original controller bytes, including the reconciled record, are kept in the bootstrap as they are today. `ReadInitialApply` checks `PrepareGrants[decision.OperationID].Reconciliation` before the `Operations` lookup. A reconciled record returns `ErrGateway` whether or not an operation was committed. The lookup itself returns `ErrConflict` when the operation is absent, so a check placed after it would reject acceptance case 1 with the wrong error. No historical apply is returned for an operation that never started. Every other unstarted operation still makes `project` return `ErrLaunchPending`, as today.

## Alternatives

- **Owner-recorded outcome adoption.** The owner returns its recorded outcome, and the target journals it as its own. Declined in the transport spec: the target would journal an outcome that no party it trusts produced. It would also not help closed-but-unstarted records.
- **A target-held close token.** It would prevent the forged close in the first place, but it is a caller credential, which the operator's policy excludes. It would not help the re-enrollment or expiry shapes.
- **Hand-editing the journal.** It needs no code, but it bypasses every check, and nothing records who authorized it or why.
- **Automatic expiry.** The target discards a stranded record some time after its decision expires. That makes the stranded state invisible. It would also discard a record whose closure is merely delayed by an unreachable owner. An explicit, signed, per-record operator act keeps those cases distinct.
- **Reconciling at migration time only.** A migration flag that skips stranded records. That hides the decision inside an unrelated operation, and it leaves the deployment ID wedged for normal use.
- **Unclosed records only.** The first draft of this spec covered only unclosed records. Review showed that closed-but-unstarted records block migration the same way, and that a non-goal ruled out fixing them.

## Research

- [The Update Framework specification](https://theupdateframework.github.io/specification/latest/) (v1.0.37) separates roles by key (section 2.1) and includes the role type in the signed metadata (`_type`, section 4.2.1). A signature over one role's metadata therefore does not verify as another role's. This design keeps the one operator key and separates purposes with the domain prefix instead of a second key.
- [Kubernetes finalizers](https://kubernetes.io/docs/concepts/overview/working-with-objects/finalizers/): the documentation advises against removing a finalizer by hand to unstick a deleting object, except when the finalizer's purpose is understood and accomplished in another way. Reconciliation is that exception made explicit. The eligibility rule establishes that nothing the record guards still exists (no hold, no reservation, no launch). The operator signs that judgement per record, and the journal keeps the signed document.
- No optimization applies: reconciliation is a rare operator act on one record, under the existing journal lock.

## Acceptance

1. A record stranded by a forged `stale-plan` abort before the hold is reconciled after expiry. A new decision for the same deployment ID with a new operation ID then prepares, and the journal is re-read successfully afterwards.
2. A record stranded by a forged abort after the target's hold, with a committed success operation, is reconciled. A new decision for the same deployment ID still conflicts. A new decision with a new deployment ID prepares, and the journal is re-read successfully afterwards.
3. A closed success record whose operation never started is reconciled in two cases: after its decision expired, and after the target was re-enrolled at a later generation. `requirePrepareClosure` and capacity then refuse it, though it carries a success closure.
4. After each reconciliation, `requirePrepareClosure` and capacity refuse the reconciled operation, and `Prepare` of the original request returns `ErrGateway` without calling the owner, including on a re-enrolled target.
5. Migration, for each of the cases in items 1 to 3: with only the reconciled record present, `replacementStore.project` succeeds. The reconciled operation is absent from the bootstrap's first-invocation maps, and `ReadInitialApply` refuses its request with `ErrGateway`. With an additional new operation that is closed but unstarted and not reconciled, `project` still returns `ErrLaunchPending`.
6. Refusals, each asserted:
   - a bad signature;
   - a Preparer without prepare grants (`ErrGateway`);
   - a document longer than `maxApproval` bytes;
   - a decision signature (`axis.engine-approval/v1`) or a replacement-decision signature (`axis.engine-replacement/v1`) presented as a reconciliation, and a reconciliation signature presented as either of those documents;
   - another target or another gateway;
   - an unknown operation ID, or a mismatched intent ID or decision digest;
   - a closed abort record, for example one forged as `expired` that closed at expiry (`ErrConflict`);
   - a record whose operation has a reservation, a reservation intent, a launch intent or a started invocation (`ErrConflict`);
   - a record whose decision has not expired, by the clock or by `IssuedAt` (`ErrConflict`);
   - a second, different valid reconciliation of an already reconciled record (`ErrConflict`);
   - a malformed or unknown `Reason`;
   - unknown fields, duplicate keys or trailing data in the document.
7. Replaying the same reconciliation returns nil and leaves the journal bytes unchanged.
8. A journal whose reconciliation field was edited by hand fails `validatePrepareGrants` with `ErrJournal`. That covers a field that no longer verifies, no longer matches its record, or sits on an ineligible record.
9. The existing hermetic tests stay green.

## Review

Kind: spec
Reviewer: fresh-context subagent (spec review prompt)
Model: Anthropic Claude
Base: df5ddbf7
Head: 6529ce04ba17cd74e1ec479403125456de8bc5d7
Date: 2026-12-09
Verdict: revise

Questions:
- ReadInitialApply on a migrated reconciled operation. became: the design now refuses it with ErrGateway, and acceptance item 4 tests it.
- Step 4's redundant digest check. verified: kept as an operator-visible cross-check, and the step now says so.
- The research characterizations. open: not fetched by the reviewer.

Note: F1 (blocker) fixed: the Deployment ID effect now also changes the journal validator's per-deployment uniqueness check, and acceptance items 1, 2 and 4 re-read the journal and project with both records present. F2 (minor) fixed: the terminal check runs before the intent-ID comparison, and acceptance item 8 names ErrGateway for the re-enrolled case. F3 (minor) fixed: a different reconciliation of an already reconciled record is refused with ErrConflict and is tested in acceptance item 5. The non-goal sentence on deployment ID reuse was corrected in 490a620a. Fixes are in the commit after 490a620a.


Kind: spec
Reviewer: fresh-context subagent (spec review prompt, second spec review)
Model: Anthropic Claude
Base: df5ddbf7
Head: e99fe57a91922413494639268610973d472d6610
Date: 2026-12-09
Verdict: revise

Questions:
- Which function re-checks the signature, since validateOutcome has no operator key. verified: the design now names validatePrepareGrants.
- Whether expiry is provable from the journal alone. verified: IssuedAt must be at or after the decision's ExpiresAt, and validatePrepareGrants checks eligibility by IssuedAt.

Note: F1 (major) fixed: acceptance item 5 now projects with the reconciled record alone, and asserts that an additional unreconciled, unstarted operation still returns ErrLaunchPending. F2 (major) fixed: reconciliation now also covers a closed success record whose operation never reserved or started. That covers decisions that expired before launch, and targets re-enrolled after the closure. The Problem, Non-goals, Eligible records, Effects and acceptance item 3 describe it. F3 (minor) fixed: the Kubernetes finalizer research now states the documented caution and argues that reconciliation is its stated exception. F4 (minor) fixed: the Problem and acceptance item 1 name a forged stale-plan abort, and acceptance item 6 refuses a forged expired record that closed at expiry. Fixes are in the commit after e99fe57a.

Kind: spec
Reviewer: fresh-context subagent (spec review prompt, third spec review)
Model: Anthropic Claude
Base: df5ddbf7
Head: bdc88b38a91f1b8d51d6ead67a99f51541411122
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Are the research characterizations accurate? verified: the Kubernetes finalizers page, fetched 2026-12-09, says manual removal is only when the finalizer's purpose is understood and accomplished another way. The spec's paraphrase matches. TUF specification v1.0.37 separates roles by key (section 2.1) and includes `_type` in the signed metadata (section 4.2.1). The research sentence now says this design keeps one operator key and uses a domain prefix, which is the local mechanism.
- Should ReconcilePrepare require `p.grants != nil`? open: both preparers share the journal lock, so this is not a correctness split. The composition surface is still a non-goal, and the operator has not chosen the entry point.
- Should the signed document have a size bound like `maxApproval`? open: `maxApproval` is 64 KiB and already bounds decisions and replacement decisions. The operator has not chosen a bound for this document.
- Should the spec require updating Prepare's doc comment? verified: the Terminal effect and this resolution require the comment to say a reconciled replay returns `ErrGateway`.

Note: F1 (minor) fixed: the prefix sentence and acceptance item 6 name `axis.engine-replacement/v1` as well as `axis.engine-approval/v1`. F2 (minor) fixed: `ReadInitialApply` checks `PrepareGrants` before the `Operations` lookup, so a reconciled record with no operation returns `ErrGateway`. F3 (minor) fixed: the Problem names `checkFresh` in `prepare.go`, called by capacity and launch. Fixes are in the commit after bdc88b38.

Note: Operator decisions, 2026-12-09, closing the two questions the third spec review left open. ReconcilePrepare requires a grant-enabled Preparer and returns ErrGateway otherwise. The document is bounded by maxApproval. Both refusals are added to acceptance item 6. These answer questions the reviewers already raised and do not change the design's behavior elsewhere, so no new spec review is needed.


Kind: diff
Reviewer: fresh-context subagent A (standard review prompt)
Model: Anthropic Claude
Base: ebc323e1
Head: 976124ef
Date: 2026-12-09
Verdict: approve-with-changes

Questions:
- Is the deadcode gate's failure (82 symbols) caused by this change? verified: the reviewer got identical lists at base and head. The implementer's run at 976124ef also reports 82, and every new symbol is allowlisted with a rationale.
- Does the full make ci-preflight pass? verified: GOTOOLCHAIN=go1.26.11 make ci-preflight at 976124ef passed every test and every gate before deadcode, including coverage (total 78.3%) and public boundary. It stopped only at the 82 pre-existing deadcode symbols.
- Were the research links fetched again? open: not fetched again in this review; the first spec review recorded them as verified on 2026-12-09.

Note: F1 (minor) is fixed in b9fd4e19. The capacity refusal assertion for acceptance items 3 and 4 only checked for an error, so checkFresh's ErrExpired masked a missing reconciliation gate in capacity. The test now asserts ErrGateway, and with capacity's requirePrepareClosure call removed, TestReconciledPrepareIsTerminalAndReleasesDeployment fails.

Kind: diff
Reviewer: new session B (grok CLI, standard review prompt)
Model: xAI Grok
Base: ebc323e18e3575159cca612a5d165b67b8254f4f
Head: 976124ef4750ee782ad8be8887ef37691a5c1a8a
Date: 2026-12-09
Verdict: approve

Note: No findings and no questions. The reviewer confirmed the spec blob is unchanged between base and head (d8347d4c), and the implementer reproduced that with git rev-parse. The reviewer also ran the full manageddeploy hermetic tests at head (ok) and the deadcode gate at base and head, with the same 82 pre-existing symbols at both.

Kind: diff
Reviewer: fresh-context subagent A (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 94d3d2f0f55108469c8dc1d7e70b387d539f8218
Head: 2f99c6b5e2119c17def050616a70eeeca7ba2171 (before the rebase onto a9a08c2; the diff is unchanged)
Date: 2026-12-12
Verdict: approve

Questions:
- Should the launch-intent and started refusals be driven end to end through ReconcilePrepare? verified: a record with a launch intent needs a closure and a reservation, which already make it ineligible, so the unit table in TestReconciliationEligibility covers the expression and an end-to-end case adds little.
- Should IssuedAt have an upper bound against the clock? open: the spec does not ask for one, and the operator has not chosen a bound.
- Do the F3 allowlist lines belong in this change? verified: all 82 repeated entries already present elsewhere in the allowlist and were removed in de68aaf.

Note: The pre-review's reserve finding is fixed in 245f724: reservePrepareResolution skips reconciled records, and TestReconciledPrepareReservesNoResolutionRoom fails when the skip is removed. ReconcilePrepare already writes through writeJournal, which runs the reserve check for grant-enabled journals.

Kind: diff
Reviewer: fresh-context subagent B (standard review prompt)
Model: Anthropic Claude (same family as the author; a fresh session, not cross-family)
Base: 94d3d2f0f55108469c8dc1d7e70b387d539f8218
Head: 2f99c6b5e2119c17def050616a70eeeca7ba2171 (before the rebase onto a9a08c2; the diff is unchanged)
Date: 2026-12-12
Verdict: approve-with-changes

Questions:
- Does an unclosed record on a re-enrolled target behave like the closed one? open: the terminal check runs before the intent compare on both paths, and the reviewer's probe covered the unclosed abort at the same generation only.
- Is ErrGateway, not ErrConflict, intended for a different decision reusing a reconciled operation ID? verified: the Terminal effect says a reconciled record returns ErrGateway whatever its outcome or closure says.

Note: F1 (minor) fixed in de68aaf: TestHandEditedReconciliationFailsJournalValidation now adds a reservation intent to a reconciled operation and expects ErrJournal; it fails when checkReconciliation stops passing the operation's effects. F2 (minor) fixed in de68aaf: the 82 duplicate F3 deadcode allowlist lines are removed.
