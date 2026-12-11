package manageddeploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

type prepareOwnerFixture struct {
	hold   func(context.Context, PrepareGrantIntent) (PrepareGrant, error)
	finish func(context.Context, PrepareGrantIntent, PrepareOutcome) (PrepareClosure, error)
	signed []SignedDecision
}

func (f *prepareOwnerFixture) HoldPrepare(ctx context.Context, s SignedDecision, i PrepareGrantIntent) (PrepareGrant, error) {
	f.signed = append(f.signed, s)
	return f.hold(ctx, i)
}
func (f *prepareOwnerFixture) FinishPrepare(ctx context.Context, s SignedDecision, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
	f.signed = append(f.signed, s)
	return f.finish(ctx, i, r)
}

func grantPreparer(t *testing.T, f *approvalFixture, owner PrepareGatewayOwner) *Preparer {
	t.Helper()
	legacy := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	lock, err := persist.OpenPrivateFile(legacy.path+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := legacy.WithPrepareGateway(owner, 3)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPrepareGrantReplaysLostOwnerReplies(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := &prepareOwnerFixture{}
	p := grantPreparer(t, f, owner)
	var intentID string
	held, finished := 0, 0
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		state, err := p.readJournal()
		if err != nil || state.PrepareGrants[i.OperationID].Intent.ID != i.ID || len(state.Operations) != 0 {
			t.Fatalf("uncommitted intent: %v", err)
		}
		held++
		if held == 1 {
			intentID = i.ID
			return PrepareGrant{}, errors.New("lost grant reply")
		}
		if i.ID != intentID {
			t.Fatalf("replayed different intent")
		}
		return PrepareGrant{IntentID: i.ID, GrantID: "the-grant"}, nil
	}
	var outcome PrepareOutcome
	owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
		state, err := p.readJournal()
		op := state.Operations[i.OperationID]
		if err != nil || op.Receipt.Generation != 1 || r.ReceiptSHA256 != prepareDigest("axis.prepare-receipt/v1", op.Receipt) {
			t.Fatalf("uncommitted receipt: %v", err)
		}
		finished++
		if finished == 1 {
			outcome = r
			return PrepareClosure{}, errors.New("lost closure reply")
		}
		if outcome != r || r.GrantID != "the-grant" {
			t.Fatalf("replayed different terminal outcome: %+v", r)
		}
		return closureFor(r), nil
	}
	if got, err := p.Prepare(t.Context(), req); got.Generation != 0 || !errors.Is(err, ErrGateway) {
		t.Fatalf("lost grant reply: %+v %v", got, err)
	}
	p = grantPreparer(t, f, owner)
	if got, err := p.Prepare(t.Context(), req); got.Generation != 0 || !errors.Is(err, ErrGateway) {
		t.Fatalf("lost closure reply: %+v %v", got, err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
		t.Fatalf("open grant available downstream: %v", err)
	}
	f.now = f.decision.ExpiresAt
	p = grantPreparer(t, f, owner)
	got, err := p.Prepare(t.Context(), req)
	if err != nil || got.Generation != 1 || held != 2 || finished != 2 {
		t.Fatalf("recovery: %+v %v %d %d", got, err, held, finished)
	}
	replay, err := p.Prepare(t.Context(), req)
	if err != nil || replay != got || finished != 2 {
		t.Fatalf("closed replay: %+v %v", replay, err)
	}
}

func TestPrepareGrantAbortsAfterFreshnessWindow(t *testing.T) {
	for _, tc := range []struct {
		name    string
		advance func(*approvalFixture)
		want    error
		reason  string
	}{
		{"expiry", func(f *approvalFixture) { f.now = f.decision.ExpiresAt }, ErrExpired, "expired"},
		{"finish window", func(f *approvalFixture) { f.now = f.decision.ExpiresAt.Add(-prepareOwnerCallTimeout / 2) }, ErrExpired, "expired"},
		{"plan age", func(f *approvalFixture) { f.now = f.now.Add(2 * time.Hour) }, ErrStalePlan, "stale-plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, models.AcceleratorMetal)
			if tc.want == ErrStalePlan {
				f.policy.MaxPlanAge = time.Hour
				f.decision.ExpiresAt = f.now.Add(4 * time.Hour)
			}
			owner := &prepareOwnerFixture{}
			p := grantPreparer(t, f, owner)
			owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
				tc.advance(f)
				return PrepareGrant{IntentID: i.ID, GrantID: "in-flight"}, nil
			}
			owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
				state, err := p.readJournal()
				if err != nil || len(state.Operations) != 0 || r.Abort != tc.reason || r.GrantID != "in-flight" || r.ReceiptSHA256 != "" {
					t.Fatalf("unexpected abort %+v %v", r, err)
				}
				return closureFor(r), nil
			}
			req := f.sign(t)
			if got, err := p.Prepare(t.Context(), req); got.Generation != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("abort: %+v %v", got, err)
			}
			f.now = f.decision.IssuedAt
			if got, err := p.Prepare(t.Context(), req); got.Generation != 0 || !errors.Is(err, tc.want) {
				t.Fatalf("closed abort replay: %+v %v", got, err)
			}
		})
	}
}

func TestPrepareGrantRefusesSubstitutedLockAfterReopen(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	owner := &prepareOwnerFixture{hold: func(context.Context, PrepareGrantIntent) (PrepareGrant, error) { return PrepareGrant{}, ErrGateway }}
	p := grantPreparer(t, f, owner)
	req := f.sign(t)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	if err := os.Rename(p.path+".lock", filepath.Join(f.dir, "archived.lock")); err != nil {
		t.Fatal(err)
	}
	p = grantPreparer(t, f, owner)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("reopened foreign writer lock: %v", err)
	}
}

func TestPrepareGrantExpiredUnansweredIssuanceClosesExactIntent(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	var intent string
	owner := &prepareOwnerFixture{hold: func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		if intent != "" {
			t.Fatal("reissued an expired intent")
		}
		intent = i.ID
		return PrepareGrant{}, errors.New("issuer outcome unknown")
	}}
	owner.finish = func(_ context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
		if i.ID != intent || r.IntentID != intent || r.Abort != "expired" || r.GrantID != "" {
			t.Fatalf("abort did not fence the original outstanding intent: %+v", r)
		}
		return closureFor(r), nil
	}
	p := grantPreparer(t, f, owner)
	req := f.sign(t)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	f.now = f.decision.ExpiresAt
	p = grantPreparer(t, f, owner)
	if got, err := p.Prepare(t.Context(), req); got.Generation != 0 || !errors.Is(err, ErrExpired) {
		t.Fatalf("unanswered issuance: %+v %v", got, err)
	}
	assertNoClaim(t, p)
}

func TestPrepareGrantRefusesMismatchedOwnerEvidence(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	owner := &prepareOwnerFixture{
		hold: func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
			return PrepareGrant{IntentID: digest([]byte("another intent")), GrantID: "another-grant"}, nil
		},
	}
	p := grantPreparer(t, f, owner)
	if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrGateway) {
		t.Fatalf("wrong grant: %v", err)
	}
	assertNoClaim(t, p)
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		return PrepareGrant{IntentID: i.ID, GrantID: "verified-owner-grant"}, nil
	}
	owner.finish = func(_ context.Context, i PrepareGrantIntent, _ PrepareOutcome) (PrepareClosure, error) {
		return PrepareClosure{IntentID: i.ID, OutcomeSHA256: digest([]byte("other outcome"))}, nil
	}
	if got, err := p.Prepare(t.Context(), f.sign(t)); got.Generation != 0 || !errors.Is(err, ErrGateway) {
		t.Fatalf("wrong closure: %+v %v", got, err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
}
