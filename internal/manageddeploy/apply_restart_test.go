package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// The child gets verification material and an observation from the fixture
// supervisor. Its only record of the approved operation is on disk.
type restartFixture struct {
	JournalDir    string
	Target        Target
	PublicKey     ed25519.PublicKey
	Policy        AdmissionPolicy
	Request       Request
	Observed      Invocation
	ExpiresAt     time.Time
	ReservationID string
}

func TestApplyAfterControllerProcessRestart(t *testing.T) {
	const inputEnv = "AXIS_TEST_CONTROLLER_RESTART_INPUT"
	if path := os.Getenv(inputEnv); path != "" {
		checkRestartedController(t, path)
		return
	}
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	req := fixture.sign(t)
	ledger, capacity := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	supervisor := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	var observed *Invocation
	supervisor.start = func(_ context.Context, dispatch LaunchDispatch) error {
		observed = fixtureInvocation(dispatch, dispatch.Manifest)
		return errors.New("controller lost the supervisor reply")
	}
	apply, err := NewApplier(p, ledger, capacity, supervisor, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	partial, err := apply.Apply(t.Context(), req)
	if !errors.Is(err, ErrLaunchState) || partial.Stage != ApplyReserved || observed == nil {
		t.Fatalf("missing interrupted start: %+v, %v", partial, err)
	}
	input := restartFixture{JournalDir: fixture.dir, Target: fixture.target, PublicKey: fixture.operator.Public().(ed25519.PublicKey),
		Policy: fixture.policy, Request: req, Observed: *observed, ExpiresAt: fixture.decision.ExpiresAt, ReservationID: partial.ReservationID}
	path := filepath.Join(t.TempDir(), "restart.json")
	if err := os.WriteFile(path, marshal(t, input), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestApplyAfterControllerProcessRestart$", "-test.v")
	cmd.Env = append(os.Environ(), inputEnv+"="+path)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restarted controller: %v\n%s", err, output)
	}
	journal, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	record := journal.Operations[fixture.decision.OperationID]
	if record.Started == nil || !sameInvocation(record.Started, observed) || record.ReservationID != partial.ReservationID {
		t.Fatalf("child did not persist the recovered invocation and hold: %+v", record)
	}
}

func checkRestartedController(t *testing.T, path string) {
	t.Helper()
	var input restartFixture
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &input); err != nil {
		t.Fatal(err)
	}
	p, err := NewPreparer(input.JournalDir, reservation.Path(), input.Target, fixtureGateway, input.PublicKey,
		routeCheck(func(context.Context, RouteScope) error { t.Fatal("replay attempted new route admission"); return nil }), input.Policy)
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return input.ExpiresAt.Add(time.Second) }
	supervisor := &testSupervisor{state: SupervisorState{Invocation: &input.Observed},
		start: func(context.Context, LaunchDispatch) error { t.Fatal("replay dispatched another start"); return nil }}
	capacity := capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		t.Fatal("replay requested another capacity grant")
		return reservation.ManagedObservation{}, nil
	})
	apply, err := NewApplier(p, reservation.NewLedger(reservation.DefaultLimits(), nil), capacity, supervisor, fixtureLaunchInputs(input.Target))
	if err != nil {
		t.Fatal(err)
	}
	got, err := apply.Apply(t.Context(), input.Request)
	if err != nil || got.Stage != ApplyStarted || got.Invocation == nil || !sameInvocation(got.Invocation, &input.Observed) || got.ReservationID != input.ReservationID {
		t.Fatalf("replay: %+v, %v", got, err)
	}
	replacement := input.Observed
	replacement.InvocationID = "replacement-invocation"
	supervisor.state.Invocation = &replacement
	got, err = apply.Apply(t.Context(), input.Request)
	if !errors.Is(err, ErrLaunchState) || got.Invocation != nil || got.Stage != ApplyReserved || got.ReservationID != input.ReservationID {
		t.Fatalf("replacement observation: %+v, %v", got, err)
	}
	entries, err := reservation.ReadDiskEntries()
	if err != nil || len(entries) != 1 || entries[0].ID != input.ReservationID {
		t.Fatalf("persisted holds: %+v, %v", entries, err)
	}
}
