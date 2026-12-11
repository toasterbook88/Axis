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

type capacityProbe func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error)

func (probe capacityProbe) AdmissionForClaim(ctx context.Context, path string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
	return probe(ctx, path, claim)
}

func TestHistoricalUserScopeReplaysWithoutNewClaimsOrHolds(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	current := newFixture(t, models.AcceleratorCUDA)
	manifest := fixtureManifest(t, current)
	target := current.target
	target.Supervisor, target.GID, target.SupplementaryGroupsSHA256 = "systemd-user", 0, ""
	legacy := newTargetFixture(t, models.AcceleratorCUDA, fixtureTime, target, manifest.Artifact, manifest.Engine)
	gatewayCalls := 0
	preparer := legacy.open(t, routeCheck(func(context.Context, RouteScope) error {
		gatewayCalls++
		return nil
	}))
	preparer.allowUserSystemdFixture = false
	req := legacy.sign(t)
	if _, err := preparer.Prepare(t.Context(), req); !errors.Is(err, ErrApproval) || gatewayCalls != 0 {
		t.Fatalf("historical request reached new route or journal admission: %v, %d calls", err, gatewayCalls)
	}
	assertNoClaim(t, preparer)

	preparer.allowUserSystemdFixture = true
	prior, err := preparer.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	preparer.allowUserSystemdFixture = false
	if receipt, err := preparer.Prepare(t.Context(), req); err != nil || receipt != prior || gatewayCalls != 1 {
		t.Fatalf("existing historical receipt did not replay: %+v, %v, %d route calls", receipt, err, gatewayCalls)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	probe := capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		t.Fatal("historical user scope reached ledger admission")
		return reservation.ManagedObservation{}, nil
	})
	if _, err := preparer.ReserveCapacity(t.Context(), req, ledger, probe); !errors.Is(err, ErrApproval) || gatewayCalls != 1 {
		t.Fatalf("historical receipt was eligible for a new capacity hold: %v, %d route calls", err, gatewayCalls)
	}
}

func TestReserveCapacityPersistsIntentAndConfirmsExactHold(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	req := fixture.sign(t)
	var blockedRoute bool
	var gatewayCalls, authorityCalls int
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
		gatewayCalls++
		if blockedRoute {
			return errors.New("route changed since preparation")
		}
		return nil
	}))
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	ledger.SetNodeLimits([]models.NodeFacts{{Name: "example-node", Status: models.StatusComplete,
		Identity: &models.NodeIdentity{StableID: fixture.target.NodeID}, ReservationTargetID: fixture.target.NodeID,
		Resources: &models.Resources{RAMTotalMB: 8192}}})
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}
	authority := capacityProbe(func(_ context.Context, path string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		authorityCalls++
		state, err := p.readJournal()
		if err != nil {
			t.Fatal(err)
		}
		op := state.Operations[fixture.decision.OperationID]
		if op.ReservationIntentID != claim.Owner.ReservationID() || op.ReservationID != "" ||
			claim.TargetStableID != fixture.target.NodeID || claim.Owner.DecisionSHA256 != digest(req.Decision) ||
			claim.RAMMB != 2048 || claim.VRAMMB != 1024 || !claim.DispatchBefore.Equal(fixture.decision.ExpiresAt) || path != reservation.Path() {
			t.Fatalf("reserve reached the ledger without exact intent: %+v %+v", claim, op)
		}
		if authorityCalls == 1 {
			return reservation.ManagedObservation{}, errors.New("capacity authority temporarily unavailable")
		}
		return reservation.ManagedObservation{TargetStableID: claim.TargetStableID, DeviceFingerprint: claim.DeviceFingerprint,
			MemoryTopology: models.MemoryTopologyStandard, RAMTotalMB: 8192, RAMFreeMB: 6000,
			VRAMTotalMB: 4096, VRAMFreeMB: 4096, ObservedAt: time.Now().UTC(), MaxAge: time.Second}, nil
	})
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); !errors.Is(err, ErrConflict) {
		t.Fatalf("unprepared operation: %v", err)
	}
	if _, err := p.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	blockedRoute = true
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); !errors.Is(err, ErrGateway) || authorityCalls != 0 {
		t.Fatalf("changed route permitted capacity grant: %v, %d authority calls", err, authorityCalls)
	}
	blockedRoute = false
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); !errors.Is(err, reservation.ErrManagedHold) {
		t.Fatalf("capacity authority failure: %v", err)
	}
	if pending, err := reservation.ReadDiskEntries(); err != nil || len(pending) != 0 {
		t.Fatalf("failed authority dispatched capacity: %v, %v", pending, err)
	}
	held, err := p.ReserveCapacity(t.Context(), req, ledger, authority)
	if err != nil || held.Managed.Owner.Generation != 1 || authorityCalls != 2 || gatewayCalls != 4 {
		t.Fatalf("reserve retry: %+v, %v (gateway %d, capacity %d)", held, err, gatewayCalls, authorityCalls)
	}
	// Reproduce a crash after the capacity write but before the operation
	// journal could record the result.
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	record := state.Operations[fixture.decision.OperationID]
	record.ReservationID = ""
	state.Operations[fixture.decision.OperationID] = record
	if err := p.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	fixture.now = fixture.decision.ExpiresAt.Add(time.Second)
	blockedRoute = true
	got, err := p.ReserveCapacity(t.Context(), req, ledger, authority)
	if err != nil || got.ID != held.ID || authorityCalls != 2 || gatewayCalls != 4 {
		t.Fatalf("committed but unconfirmed capacity replay after expiration and route drift: %+v, %v", got, err)
	}
	state, err = p.readJournal()
	if err != nil || state.Operations[fixture.decision.OperationID].ReservationID != held.ID {
		t.Fatalf("reconciliation did not durably record existing hold: %v", err)
	}
	if err := os.Rename(reservation.Path(), reservation.Path()+".fixture"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); !errors.Is(err, ErrJournal) || authorityCalls != 2 {
		t.Fatalf("missing confirmed hold was recreated: %v, calls %d", err, authorityCalls)
	}
}
