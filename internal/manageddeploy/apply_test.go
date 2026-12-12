package manageddeploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestApplyRefusesBeforeCapacityOrLaunch(t *testing.T) {
	for _, tc := range []struct {
		name       string
		want       error
		wantRoutes int
	}{
		{name: "altered plan", want: ErrApproval},
		{name: "wrong local target", want: ErrLaunchInputs},
		{name: "changed ledger", want: reservation.ErrManagedHold},
		{name: "invalid generation", want: ErrConflict},
		{name: "gateway denied", want: ErrGateway, wantRoutes: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(persist.AxisHomeEnv, t.TempDir())
			fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
			inputs := fixtureLaunchInputs(fixture.target)
			routes := 0
			p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
				routes++
				return errors.New("route epoch cannot be compared")
			}))
			if tc.name == "invalid generation" {
				fixture.decision.ExpectedGeneration = new(uint64(1))
			}
			req := fixture.sign(t)
			if tc.name == "altered plan" {
				req.Plan = append(req.Plan, ' ')
			}
			if tc.name == "wrong local target" {
				inputs.localIdentity = func(context.Context) *models.NodeIdentity { return nil }
			}
			ledger, _ := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
			capacity := capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
				t.Fatal("failed request reached capacity admission")
				return reservation.ManagedObservation{}, nil
			})
			applier, err := NewApplier(p, ledger, capacity, &testSupervisor{state: SupervisorState{NeverAccepted: true}}, inputs)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "changed ledger" {
				t.Setenv(persist.AxisHomeEnv, t.TempDir())
			}
			if receipt, err := applier.Apply(t.Context(), req); !errors.Is(err, tc.want) || receipt.Stage != "" || routes != tc.wantRoutes {
				t.Fatalf("unexpected result %+v, %v, route checks %d", receipt, err, routes)
			}
			assertNoClaim(t, p)
		})
	}
}

func TestApplyPreservesExpiredPreparedGenerationAfterCapacityDenial(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	request := fixture.sign(t)
	ledger, _ := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	checks := 0
	capacity := capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		checks++
		return reservation.ManagedObservation{}, errors.New("capacity authority refused")
	})
	apply, err := NewApplier(p, ledger, capacity, &testSupervisor{state: SupervisorState{NeverAccepted: true}}, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	first, err := apply.Apply(t.Context(), request)
	if !errors.Is(err, reservation.ErrManagedHold) || first.Stage != ApplyPrepared || first.ReservationID != "" || first.Invocation != nil {
		t.Fatalf("capacity refusal did not preserve only preparation: %+v, %v", first, err)
	}
	fixture.now = fixture.decision.ExpiresAt.Add(time.Second)
	retry, err := apply.Apply(t.Context(), request)
	if !errors.Is(err, ErrExpired) || retry.Stage != ApplyPrepared || *retry.Prepared != *first.Prepared || checks != 1 {
		t.Fatalf("expired operation escaped the generation fence: %+v, %v, %d checks", retry, err, checks)
	}
	fixture.decision.OperationID = "next-operation"
	fixture.decision.IssuedAt, fixture.decision.ExpiresAt = fixture.now, fixture.now.Add(time.Minute)
	if receipt, err := apply.Apply(t.Context(), fixture.sign(t)); !errors.Is(err, ErrConflict) || receipt.Stage != "" || checks != 1 {
		t.Fatalf("new approval bypassed a fenced generation: %+v, %v, %d checks", receipt, err, checks)
	}
	if entries, err := reservation.ReadDiskEntries(); err != nil || len(entries) != 0 {
		t.Fatalf("rejected requests persisted a hold: %+v, %v", entries, err)
	}
}

func TestApplyRejectsLedgerDriftDuringCapacityAdmission(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	qualified := reservation.Path()
	otherHome := t.TempDir()
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	ledger, trusted := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	capacity := capacityProbe(func(ctx context.Context, path string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		if path != qualified {
			t.Fatalf("qualified authority saw %q instead of %q", path, qualified)
		}
		t.Setenv(persist.AxisHomeEnv, otherHome)
		return trusted.AdmissionForClaim(ctx, path, claim)
	})
	apply, err := NewApplier(p, ledger, capacity, &testSupervisor{state: SupervisorState{NeverAccepted: true}}, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	result, err := apply.Apply(t.Context(), fixture.sign(t))
	if !errors.Is(err, reservation.ErrManagedHold) || result.Stage != ApplyPrepared || result.Invocation != nil || result.ReservationID != "" {
		t.Fatalf("unexpected apply result after ledger path drift: %+v, %v", result, err)
	}
	if entries, err := reservation.ReadDiskEntriesAt(qualified); err != nil || len(entries) != 0 {
		t.Fatalf("qualified ledger changed after drift: %+v, %v", entries, err)
	}
	if _, err := os.Stat(filepath.Join(otherHome, "ledger.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("redirected ledger was accessed as a writer: %v", err)
	}
}

func TestApplyRejectsLedgerDirectoryReplacementDuringAdmission(t *testing.T) {
	base := t.TempDir()
	canonical := filepath.Join(base, "qualified")
	archive := filepath.Join(base, "previous")
	replacement := filepath.Join(base, "replacement")
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	t.Setenv(persist.AxisHomeEnv, replacement)
	ordinary, _ := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	if _, err := ordinary.Reserve(reservation.Entry{ID: "ordinary-lease", Node: "example-node", RAMMB: 1024}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(persist.AxisHomeEnv, canonical)
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	ledger, admit := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	capacity := capacityProbe(func(ctx context.Context, path string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		observed, err := admit.AdmissionForClaim(ctx, path, claim)
		if err != nil {
			return observed, err
		}
		if err := os.Rename(canonical, archive); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(replacement, canonical); err != nil {
			t.Fatal(err)
		}
		return observed, nil
	})
	apply, err := NewApplier(p, ledger, capacity, &testSupervisor{state: SupervisorState{NeverAccepted: true}}, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := apply.Apply(t.Context(), fixture.sign(t))
	if !errors.Is(err, reservation.ErrManagedHold) || receipt.Stage != ApplyPrepared || receipt.ReservationID != "" || receipt.Invocation != nil {
		t.Fatalf("replacement did not fence the grant and launch: %+v, %v", receipt, err)
	}
	entries, err := reservation.ReadDiskEntries()
	if err != nil || len(entries) != 1 || entries[0].ID != "ordinary-lease" {
		t.Fatalf("replacement ledger lost an ordinary hold: %+v, %v", entries, err)
	}
	entries, err = reservation.ReadDiskEntriesAt(filepath.Join(archive, "ledger.json"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("archived ledger changed after the path replacement: %+v, %v", entries, err)
	}
}

func TestApplyReconcilesLostStartResponseWithoutAnotherDispatch(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	request := fixture.sign(t)
	ledger, capacity := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	supervisor := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	starts := 0
	var invocation *Invocation
	supervisor.start = func(_ context.Context, dispatch LaunchDispatch) error {
		starts++
		invocation = fixtureInvocation(dispatch, dispatch.Manifest)
		supervisor.state = SupervisorState{Pending: true}
		return errors.New("start response lost")
	}
	apply, err := NewApplier(p, ledger, capacity, supervisor, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	first, err := apply.Apply(t.Context(), request)
	if !errors.Is(err, ErrLaunchState) || !strings.Contains(err.Error(), "start response lost") || first.Stage != ApplyReserved || first.ReservationID == "" {
		t.Fatalf("lost start did not preserve the last verified stage: %+v, %v", first, err)
	}
	pending, err := apply.Apply(t.Context(), request)
	if !errors.Is(err, ErrLaunchPending) || pending.Stage != ApplyStartPending || pending.ReservationID != first.ReservationID || pending.Invocation != nil {
		t.Fatalf("pending retry returned %+v, %v", pending, err)
	}
	supervisor.state = SupervisorState{Invocation: invocation}
	fixture.now = fixture.decision.ExpiresAt.Add(time.Second)
	started, err := apply.Apply(t.Context(), request)
	if err != nil || started.Stage != ApplyStarted || started.ReservationID != first.ReservationID || !sameInvocation(started.Invocation, invocation) || starts != 1 {
		t.Fatalf("exact retry after expiry failed or repeated launch: %+v, %v, %d starts", started, err, starts)
	}
	if entries, err := reservation.ReadDiskEntries(); err != nil || len(entries) != 1 || entries[0].ID != first.ReservationID {
		t.Fatalf("apply did not preserve exactly one hold: %+v, %v", entries, err)
	}
}
