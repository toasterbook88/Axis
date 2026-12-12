package manageddeploy

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

// scheduledEffect drives Start through a supervisor that records native
// acceptance in h. scheduled selects whether the queue receipt is recorded.
func scheduledEffect(t *testing.T, scheduled bool) (*Preparer, *NativeStartHistory, LaunchInputs, LaunchKey) {
	t.Helper()
	fixture, p, req := reservedLaunch(t, models.AcceleratorCUDA)
	historyPath := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, historyPath, fixture.target)
	h, err := NewNativeStartHistory(historyPath, fixture.target)
	if err != nil {
		t.Fatal(err)
	}
	inputs := fixtureLaunchInputs(fixture.target)
	var key LaunchKey
	sup := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	sup.start = func(ctx context.Context, dispatch LaunchDispatch) error {
		key = dispatch.Key
		if !scheduled {
			return h.AcceptStart(ctx, dispatch, func(context.Context, LaunchDispatch) error { return nil })
		}
		return h.AcceptScheduledStart(ctx, dispatch, func(context.Context, LaunchDispatch) (NativeJob, error) {
			return NativeJob{JobID: 25, InvocationID: "invocation-1", ManagerIdentity: "manager-instance"}, nil
		})
	}
	_, _ = p.Start(t.Context(), req, sup, inputs)
	if key.EffectID == "" {
		t.Fatal("Start did not dispatch the effect")
	}
	return p, h, inputs, key
}

func childObserver(calls *int) func(context.Context, LaunchKey, NativeJob) (ActivationReceipt, error) {
	return func(_ context.Context, key LaunchKey, job NativeJob) (ActivationReceipt, error) {
		*calls++
		return ActivationReceipt{Key: key, PID: 404, ManagerIdentity: job.ManagerIdentity, InvocationID: job.InvocationID,
			ProcessStart: "boot-start-token", Cgroup: "fixture-cgroup"}, nil
	}
}

func TestActivateChildRedeemsAScheduledEffectOnce(t *testing.T) {
	p, h, inputs, key := scheduledEffect(t, true)
	var calls int
	grant, err := p.activateChild(t.Context(), h, key.EffectID, inputs, childObserver(&calls))
	if err != nil || grant.Receipt.Key != key || grant.Dispatch.Key != key {
		t.Fatalf("first activation: %+v, %v", grant, err)
	}
	if _, err := p.activateChild(t.Context(), h, key.EffectID, inputs, childObserver(&calls)); !errors.Is(err, ErrChildActivation) || calls != 1 {
		t.Fatalf("second redemption: %v, observe calls %d", err, calls)
	}
}

func TestActivateChildRefusesUnscheduledOrForeignRequests(t *testing.T) {
	p, h, inputs, key := scheduledEffect(t, false)
	var calls int
	if _, err := p.activateChild(t.Context(), h, key.EffectID, inputs, childObserver(&calls)); !errors.Is(err, ErrChildActivation) || calls != 0 {
		t.Fatalf("effect without a queue receipt: %v, observe calls %d", err, calls)
	}

	p, h, inputs, key = scheduledEffect(t, true)
	other := inputs
	other.PublisherUID++
	if _, err := p.activateChild(t.Context(), h, key.EffectID, other, childObserver(&calls)); !errors.Is(err, ErrChildActivation) || calls != 0 {
		t.Fatalf("different publisher: %v, observe calls %d", err, calls)
	}
	remapped := inputs
	remapped.CUDAUUIDs = func(context.Context) ([]string, error) {
		return []string{"GPU-99999999-2222-3333-4444-555555555555"}, nil
	}
	if _, err := p.activateChild(t.Context(), h, key.EffectID, remapped, childObserver(&calls)); err == nil || calls != 0 {
		t.Fatalf("changed device mapping: %v, observe calls %d", err, calls)
	}
	if _, err := p.activateChild(t.Context(), h, digest([]byte("unknown")), inputs, childObserver(&calls)); !errors.Is(err, ErrChildActivation) {
		t.Fatalf("unknown effect: %v", err)
	}
}

// Read-back refuses a launch receipt that contradicts the reservation or the
// deterministic launch key.
func TestReadJournalRefusesContradictorySupervisorReceipts(t *testing.T) {
	fixture, p, _ := reservedLaunch(t, models.AcceleratorCUDA)
	saved, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	id := fixture.decision.OperationID
	good := saved.Operations[id]
	if good.ReservationID == "" {
		t.Fatal("fixture has no reservation")
	}
	intent := recordKey(t, good).EffectID
	for name, corrupt := range map[string]func(*preparedRecord){
		"intent without a reservation": func(r *preparedRecord) {
			r.LaunchIntentID, r.ReservationID, r.ReservationIntentID = intent, "", ""
		},
		"intent for another key": func(r *preparedRecord) { r.LaunchIntentID = digest([]byte("other")) },
		"started without an intent": func(r *preparedRecord) {
			r.Started = &Invocation{Key: recordKey(t, *r)}
		},
		"started under another key": func(r *preparedRecord) {
			key := recordKey(t, *r)
			key.Unit = "other.service"
			r.LaunchIntentID, r.Started = intent, &Invocation{Key: key}
		},
	} {
		t.Run(name, func(t *testing.T) {
			state, err := p.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			record := good
			corrupt(&record)
			state.Operations[id] = record
			if err := persist.WritePrivateFileAtomic(p.path, marshal(t, state)); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := persist.WritePrivateFileAtomic(p.path, marshal(t, saved)); err != nil {
					t.Fatal(err)
				}
			}()
			if _, err := p.readJournal(); !errors.Is(err, ErrJournal) {
				t.Fatalf("read-back accepted %s: %v", name, err)
			}
		})
	}
}

func recordKey(t *testing.T, r preparedRecord) LaunchKey {
	t.Helper()
	var d Decision
	if err := persist.DecodeStrictJSON(r.Request.Decision, &d); err != nil {
		t.Fatal(err)
	}
	return launchKey(d, r.Receipt)
}

// Two system-scope targets that share a namespace and deployment ID but run
// as different payload accounts must not share a transient unit.
func TestSystemScopeUnitNameKeepsPayloadAccountsApart(t *testing.T) {
	d := Decision{DeploymentID: "example-deployment", Target: Target{Namespace: "example-managed", UID: 1601,
		Supervisor: models.SupervisorSystemdSystem}}
	other := d
	other.Target.UID = 1602
	if a, b := launchKey(d, Prepared{}).Unit, launchKey(other, Prepared{}).Unit; a == b {
		t.Fatalf("system-scope units collide across payload accounts: %s", a)
	}
	user, otherUser := d, other
	user.Target.Supervisor, otherUser.Target.Supervisor = "systemd-user", "systemd-user"
	if launchKey(user, Prepared{}).Domain == launchKey(otherUser, Prepared{}).Domain {
		t.Fatal("user-scope keys lost their per-account domain")
	}
}
