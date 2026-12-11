package manageddeploy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// Regressions for the independent review of 60db6373.

func grantPreparerAt(t *testing.T, f *approvalFixture, owner PrepareGatewayOwner, generation uint64) *Preparer {
	t.Helper()
	legacy := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	lock, err := persist.OpenPrivateFile(legacy.path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := legacy.WithPrepareGateway(owner, generation)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func grantingOwner() *prepareOwnerFixture {
	return &prepareOwnerFixture{
		hold: func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
			return PrepareGrant{IntentID: i.ID, GrantID: "the-grant"}, nil
		},
		finish: func(_ context.Context, _ PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
			return closureFor(r), nil
		},
	}
}

func refusingAuthority(t *testing.T) reservation.ManagedAdmission {
	return capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		t.Fatal("capacity authority reached without a current prepare closure")
		return reservation.ManagedObservation{}, nil
	})
}

// Finding 1: a closure from enrollment generation 3 must not admit capacity
// or launch after the target rebinds to generation 4.
func TestPrepareClosureFromEarlierEnrollmentIsRefusedDownstream(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := grantingOwner()
	p := grantPreparerAt(t, f, owner, 3)
	if got, err := p.Prepare(t.Context(), req); err != nil || got.Generation != 1 {
		t.Fatalf("prepare under generation 3: %+v %v", got, err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); err != nil {
		t.Fatalf("closure refused under its own generation: %v", err)
	}
	if len(owner.signed) != 2 {
		t.Fatalf("owner saw %d signed decisions, want hold and finish", len(owner.signed))
	}
	for _, s := range owner.signed {
		if !bytes.Equal(s.Decision, req.Decision) || !bytes.Equal(s.Signature, req.Signature) {
			t.Fatalf("owner call carried a decision other than the journaled request: %+v", s)
		}
	}
	rebound := grantPreparerAt(t, f, owner, 4)
	state, err = rebound.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if err := rebound.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
		t.Fatalf("generation 3 closure accepted under generation 4: %v", err)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if _, err := rebound.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); !errors.Is(err, ErrGateway) {
		t.Fatalf("direct ReserveCapacity accepted an earlier enrollment's closure: %v", err)
	}
}

// Finding 2: the activation broker's fence must refuse what gated Start
// refuses. An operation prepared without a grant is legacy work.
func TestNativeFenceRefusesLegacyOperationUnderGrants(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	legacy := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	if _, err := legacy.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	p := grantPreparerAt(t, f, grantingOwner(), 3)
	err := p.checkNativeFence(t.Context(), LaunchKey{OperationID: f.decision.OperationID}, LaunchInputs{})
	if !errors.Is(err, ErrGateway) {
		t.Fatalf("activation fence accepted a legacy operation that gated Start refuses: %v", err)
	}
}

// Finding 3: a delayed owner call is bounded, so the journal lock is
// released and another handler can proceed.
func TestDelayedOwnerCallReleasesJournalLock(t *testing.T) {
	previous := prepareOwnerCallTimeout
	prepareOwnerCallTimeout = 50 * time.Millisecond
	t.Cleanup(func() { prepareOwnerCallTimeout = previous })
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := grantingOwner()
	owner.hold = func(ctx context.Context, _ PrepareGrantIntent) (PrepareGrant, error) {
		<-ctx.Done()
		return PrepareGrant{}, ctx.Err()
	}
	p := grantPreparerAt(t, f, owner, 3)
	start := time.Now()
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("delayed issuance: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("owner call was not bounded: %v", elapsed)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	unlock, err := p.lockJournal(ctx)
	if err != nil {
		t.Fatalf("journal lock still held after a bounded owner call: %v", err)
	}
	unlock()
}

// Finding 4: an identifier that JSON would rewrite is refused before commit.
func TestMalformedUTF8GrantIDIsRefusedBeforeCommit(t *testing.T) {
	if validID("grant-\xff") {
		t.Fatal("validID accepted malformed UTF-8")
	}
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := grantingOwner()
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		return PrepareGrant{IntentID: i.ID, GrantID: "grant-\xff"}, nil
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("malformed grant id: %v", err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if record := state.PrepareGrants[f.decision.OperationID]; record.Outcome != nil {
		t.Fatalf("malformed grant id was committed: %+v", record.Outcome)
	}
}

// Transport review finding: anyone holding a signed decision can abort its
// prepare before the target does. That denies the step but must never let
// the operation progress. Recovery is a new decision.
func TestThirdPartyAbortDeniesButNeverAdvancesPrepare(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	closed := map[string]PrepareOutcome{}
	owner := &prepareOwnerFixture{}
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		if _, ok := closed[i.ID]; ok {
			return PrepareGrant{}, errors.New("owner refused: intent-closed")
		}
		return PrepareGrant{IntentID: i.ID, GrantID: "the-grant"}, nil
	}
	owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
		if prior, ok := closed[i.ID]; ok && prior != r {
			return PrepareClosure{}, errors.New("owner refused: different-outcome")
		}
		closed[i.ID] = r
		return closureFor(r), nil
	}
	// The third party rebuilds the intent from the observed request.
	intent, err := prepareIntent(req, f.decision, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.FinishPrepare(t.Context(), signedDecision(req), intent, PrepareOutcome{IntentID: intent.ID, Abort: "expired"}); err != nil {
		t.Fatal(err)
	}
	p := grantPreparerAt(t, f, owner, 3)
	if got, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) || got.Generation != 0 {
		t.Fatalf("prepare after third-party abort: %+v %v", got, err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Operations) != 0 {
		t.Fatalf("operation committed after third-party abort: %+v", state.Operations)
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
		t.Fatalf("aborted intent reachable downstream: %v", err)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); err == nil {
		t.Fatal("capacity reserved after third-party abort")
	}
	// After expiry the target records the same abort and closes cleanly.
	f.now = f.decision.ExpiresAt
	p = grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired close after third-party abort: %v", err)
	}
}

// A third party holding a copied decision can close its intent with an
// outcome the target would not send: an abort before the hold, or an abort
// after the target's hold. That deployment ID is then wedged on the target
// and AXIS never advances it; recovery is a new decision with a new
// deployment ID.
func TestThirdPartyConflictingOutcomeWedgesOnlyThatDeployment(t *testing.T) {
	for _, afterHold := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-hold", true: "after-hold"}[afterHold], func(t *testing.T) {
			f := newFixture(t, models.AcceleratorMetal)
			req := f.sign(t)
			victim, err := prepareIntent(req, f.decision, 3)
			if err != nil {
				t.Fatal(err)
			}
			forged := PrepareOutcome{IntentID: victim.ID, Abort: "stale-plan"}
			closed := map[string]PrepareOutcome{}
			owner := &prepareOwnerFixture{}
			owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
				if _, ok := closed[i.ID]; ok {
					return PrepareGrant{}, errors.New("owner refused: intent-closed")
				}
				if afterHold && i.ID == victim.ID {
					forged.GrantID = "the-grant"
					closed[i.ID] = forged // the third party closes right after the hold
				}
				return PrepareGrant{IntentID: i.ID, GrantID: "the-grant"}, nil
			}
			owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
				if prior, ok := closed[i.ID]; ok && prior != r {
					return PrepareClosure{}, errors.New("owner refused: different-outcome")
				}
				closed[i.ID] = r
				return closureFor(r), nil
			}
			if !afterHold {
				if _, err := owner.FinishPrepare(t.Context(), signedDecision(req), victim, forged); err != nil {
					t.Fatal(err)
				}
			}
			p := grantPreparerAt(t, f, owner, 3)
			if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
				t.Fatalf("prepare after conflicting outcome: %v", err)
			}
			state, err := p.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
				t.Fatalf("wedged intent reachable downstream: %v", err)
			}
			ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
			if _, err := p.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); err == nil {
				t.Fatal("capacity reserved for a wedged intent")
			}

			// A new decision for the same deployment ID conflicts.
			original := f.decision
			f.decision.OperationID = "retry-operation"
			sameDeployment := f.sign(t)
			if _, err := p.Prepare(t.Context(), sameDeployment); !errors.Is(err, ErrConflict) {
				t.Fatalf("same deployment ID after wedge: %v", err)
			}
			// A new decision with a new deployment ID prepares.
			f.decision.OperationID = "recovery-operation"
			f.decision.DeploymentID = "recovery-deployment"
			recovery := f.sign(t)
			if _, err := p.Prepare(t.Context(), recovery); err != nil {
				t.Fatalf("recovery with a new deployment ID: %v", err)
			}

			// The wedge does not end at expiry.
			f.decision = original
			f.now = f.decision.ExpiresAt
			p = grantPreparerAt(t, f, owner, 3)
			if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
				t.Fatalf("wedged prepare after expiry: %v", err)
			}
		})
	}
}
