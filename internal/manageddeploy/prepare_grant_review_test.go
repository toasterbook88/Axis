package manageddeploy

import (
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
