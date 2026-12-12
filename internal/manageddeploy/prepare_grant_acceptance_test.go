package manageddeploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// An unacknowledged prepare record (the owner never answered the grant
// request) cannot reach capacity, the native launch fence or migration.
func TestUnacknowledgedPrepareRecordIsBarredDownstream(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	owner := grantingOwner()
	owner.hold = func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
		return PrepareGrant{}, errors.New("grant reply lost")
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatalf("unanswered grant: %v", err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	record, ok := state.PrepareGrants[f.decision.OperationID]
	if !ok || record.Outcome != nil || record.Closure != nil {
		t.Fatalf("expected a durable unacknowledged record: %+v", record)
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); !errors.Is(err, ErrGateway) {
		t.Fatalf("unacknowledged record accepted as closed: %v", err)
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); !errors.Is(err, ErrGateway) {
		t.Fatalf("capacity admitted an unacknowledged record: %v", err)
	}
	if err := p.checkNativeFence(t.Context(), LaunchKey{OperationID: f.decision.OperationID}, LaunchInputs{}); !errors.Is(err, ErrGateway) {
		t.Fatalf("native fence admitted an unacknowledged record: %v", err)
	}
	history := provisionMigrationHistory(t, f.target)
	if err := p.MigrateReplacementStores(t.Context(), history, replacementEnrollmentFunc(allowReplacementEnrollment)); !errors.Is(err, ErrJournal) {
		t.Fatalf("migration accepted an unacknowledged record: %v", err)
	}
}

// A second operation for a deployment that already holds a prepare record is
// refused before the owner is asked for a grant.
func TestPrepareGrantRefusesCompetingOperation(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	owner := grantingOwner()
	held := 0
	hold := owner.hold
	owner.hold = func(ctx context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		held++
		return hold(ctx, i)
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), f.sign(t)); err != nil || held != 1 {
		t.Fatalf("first operation: %v, holds %d", err, held)
	}
	f.decision.OperationID = "competing-operation"
	if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrConflict) || held != 1 {
		t.Fatalf("competing operation: %v, holds %d", err, held)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := state.PrepareGrants["competing-operation"]; exists {
		t.Fatal("competing operation left a prepare record")
	}
}

// A route vector that mixes never-created and present aliases is refused
// before any intent is recorded or the owner is called.
func TestPrepareGrantRefusesMixedAliasVector(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	f.decision.Routes.Before = []RouteVersion{
		{Alias: "example-first", State: "never-created", Epoch: new(uint64)},
		{Alias: "example-second", State: "present", Epoch: new(uint64(1)), Owner: "example-owner"},
	}
	owner := &prepareOwnerFixture{
		hold: func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
			t.Fatal("owner called for a mixed alias vector")
			return PrepareGrant{}, nil
		},
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrApproval) {
		t.Fatalf("mixed alias vector: %v, want ErrApproval", err)
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.PrepareGrants) != 0 || len(state.Operations) != 0 {
		t.Fatalf("mixed alias vector left journal state: %+v", state)
	}
}

func provisionMigrationHistory(t *testing.T, target Target) string {
	t.Helper()
	history := filepath.Join(protectedTemp(t), "history.json")
	provisionTestHistory(t, history, target)
	lock, err := persist.OpenPrivateFile(history+".lock", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	return history
}

// Each deployment check stands on its own: an open (unacknowledged) prepare
// record with no operation, and a legacy operation with no prepare record,
// each refuse a competing operation before the owner is called.
func TestPrepareGrantRefusesCompetingOperationAgainstEachPriorShape(t *testing.T) {
	t.Run("open prepare record", func(t *testing.T) {
		f := newFixture(t, models.AcceleratorMetal)
		held := 0
		owner := grantingOwner()
		owner.hold = func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
			held++
			return PrepareGrant{}, errors.New("grant reply lost")
		}
		p := grantPreparerAt(t, f, owner, 3)
		if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrGateway) || held != 1 {
			t.Fatalf("first operation: %v, holds %d", err, held)
		}
		f.decision.OperationID = "competing-operation"
		if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrConflict) || held != 1 {
			t.Fatalf("competing operation against an open record: %v, holds %d", err, held)
		}
	})
	t.Run("legacy operation", func(t *testing.T) {
		f := newFixture(t, models.AcceleratorMetal)
		legacy := f.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
		if _, err := legacy.Prepare(t.Context(), f.sign(t)); err != nil {
			t.Fatal(err)
		}
		owner := &prepareOwnerFixture{hold: func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
			t.Fatal("owner called for a deployment that already has an operation")
			return PrepareGrant{}, nil
		}}
		p := grantPreparerAt(t, f, owner, 3)
		f.decision.OperationID = "competing-operation"
		if _, err := p.Prepare(t.Context(), f.sign(t)); !errors.Is(err, ErrConflict) {
			t.Fatalf("competing operation against a legacy operation: %v", err)
		}
	})
}

// Replacing the journal directory with a restored copy is refused on reopen,
// even when the copy keeps the original lock inode (the lock file is moved,
// not copied), so the directory identity alone carries the check.
func TestPrepareGrantRefusesReplacedDirectoryAfterReopen(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	owner := &prepareOwnerFixture{hold: func(context.Context, PrepareGrantIntent) (PrepareGrant, error) { return PrepareGrant{}, ErrGateway }}
	p := grantPreparer(t, f, owner)
	req := f.sign(t)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrGateway) {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	archived := f.dir + "-archived"
	if err := os.Rename(f.dir, archived); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.path, journal, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(archived, filepath.Base(p.path)+".lock"), p.path+".lock"); err != nil {
		t.Fatal(err)
	}
	p = grantPreparer(t, f, owner)
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) {
		t.Fatalf("reopened a replaced journal directory: %v", err)
	}
}

// The closure write is renamed into place but its directory sync fails. The
// visible closure grants nothing downstream until a sync succeeds; after that
// the same record serves capacity and an exact replay without a second
// owner call.
func TestPrepareClosureSyncFailureAfterRenameBlocksUntilResync(t *testing.T) {
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	failing, armed, finished := false, false, 0
	original := syncBoundDirectory
	syncBoundDirectory = func(dir *os.File) error {
		if armed {
			armed, failing = false, true
		}
		if failing {
			return errors.New("injected directory sync failure")
		}
		return original(dir)
	}
	t.Cleanup(func() { syncBoundDirectory = original })
	owner := grantingOwner()
	finish := owner.finish
	owner.finish = func(ctx context.Context, i PrepareGrantIntent, r PrepareOutcome) (PrepareClosure, error) {
		finished++
		armed = true
		return finish(ctx, i, r)
	}
	p := grantPreparerAt(t, f, owner, 3)
	if _, err := p.Prepare(t.Context(), req); err == nil {
		t.Fatal("closure write reported success after its directory sync failed")
	}
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if record := state.PrepareGrants[f.decision.OperationID]; record.Closure == nil {
		t.Fatal("expected the renamed closure to be visible")
	}
	if err := p.requirePrepareClosure(state, f.decision.OperationID); err == nil {
		t.Fatal("unsynced closure accepted downstream")
	}
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, refusingAuthority(t)); err == nil {
		t.Fatal("capacity admitted an unsynced closure")
	}
	failing = false
	if err := p.requirePrepareClosure(state, f.decision.OperationID); err != nil {
		t.Fatalf("closure refused after re-sync: %v", err)
	}
	got, err := p.Prepare(t.Context(), req)
	if err != nil || got.Generation != 1 || finished != 1 {
		t.Fatalf("replay after re-sync: %+v %v, finishes %d", got, err, finished)
	}
}

// An owner call that ignores its deadline is abandoned at the deadline: the
// journal lock is released, and a reply that arrives later commits nothing.
func TestOwnerCallDeadlineIsEnforcedAtTheCallBoundary(t *testing.T) {
	previous := prepareOwnerCallTimeout
	prepareOwnerCallTimeout = 20 * time.Millisecond
	t.Cleanup(func() { prepareOwnerCallTimeout = previous })
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	release, returned := make(chan struct{}), make(chan struct{})
	owner := grantingOwner()
	owner.hold = func(_ context.Context, i PrepareGrantIntent) (PrepareGrant, error) {
		defer close(returned)
		<-release // ignores its context
		return PrepareGrant{IntentID: i.ID, GrantID: "late-grant"}, nil
	}
	p := grantPreparerAt(t, f, owner, 3)
	done := make(chan error, 1)
	go func() { _, err := p.Prepare(t.Context(), req); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrGateway) {
			t.Fatalf("abandoned owner call: %v, want ErrGateway", err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("Prepare waited on an owner call past its deadline")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	unlock, err := p.lockJournal(ctx)
	cancel()
	if err != nil {
		close(release)
		t.Fatalf("journal lock held after the owner deadline: %v", err)
	}
	unlock()
	close(release)
	<-returned
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if record := state.PrepareGrants[f.decision.OperationID]; record.Outcome != nil || len(state.Operations) != 0 {
		t.Fatalf("late owner reply was committed: %+v", record)
	}
}

// An intent is admitted only if the journal keeps room to resolve it. On a
// journal too full to hold the outcome, operation record and closure, the
// intent is refused before the owner is asked for a grant, so no record can
// be left that its own closure cannot finish.
func TestPrepareGrantIntentReservesRoomForItsResolution(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a journal near its 128 MiB limit")
	}
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	holds := 0
	owner := grantingOwner()
	owner.hold = func(context.Context, PrepareGrantIntent) (PrepareGrant, error) {
		holds++
		return PrepareGrant{}, errors.New("issuer outcome unknown")
	}
	p := grantPreparer(t, f, owner)
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	intent, err := prepareIntent(req, f.decision, 3)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the journal with legacy records so that the intent itself fits
	// but its resolution does not.
	projected := prepareGrantRecord{Request: req, Intent: intent, StoreIdentity: p.grants.store.owners[0].identity()}
	basePlan, baseDecision := f.plan, f.decision
	budget := maxReplacementStoreBytes - 1024
	for i := 0; ; i++ {
		id := fmt.Sprintf("legacy-%d", i)
		state.PrepareGrants = map[string]prepareGrantRecord{intent.OperationID: projected}
		room := (budget - len(marshal(t, state))) * 3 / 4
		state.PrepareGrants = nil
		if room < len(basePlan)+4096 {
			break
		}
		f.plan = append(append([]byte(nil), basePlan...), bytes.Repeat([]byte(" "), min(room-len(basePlan)-4096, maxPlanBytes-len(basePlan)))...)
		f.decision.OperationID, f.decision.DeploymentID, f.decision.PlanSHA256 = id, id, digest(f.plan)
		r := f.sign(t)
		state.Operations[id] = preparedRecord{Request: r,
			Receipt: Prepared{OperationID: id, DeploymentID: id, Generation: 1, DecisionHash: digest(r.Decision), ClaimedAt: f.now}}
	}
	f.plan, f.decision = basePlan, baseDecision
	if err := p.writeJournal(state); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Prepare(t.Context(), req); !errors.Is(err, ErrJournal) || holds != 0 {
		t.Fatalf("intent without room to resolve: %v, holds %d", err, holds)
	}
	after, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.PrepareGrants) != 0 {
		t.Fatal("an intent was recorded that its closure could not finish")
	}
}

// Capacity, Start and other journal writers cannot take the room an open
// prepare record reserved for its resolution. Only the outcome and closure
// writes, which consume that reserve, skip the check.
func TestPrepareGrantReserveBindsEveryJournalWriter(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a journal near its 128 MiB limit")
	}
	f := newFixture(t, models.AcceleratorMetal)
	req := f.sign(t)
	p := grantPreparer(t, f, grantingOwner())
	state, err := p.readJournal()
	if err != nil {
		t.Fatal(err)
	}
	intent, err := prepareIntent(req, f.decision, 3)
	if err != nil {
		t.Fatal(err)
	}
	open := prepareGrantRecord{Request: req, Intent: intent, StoreIdentity: p.grants.store.owners[0].identity()}
	basePlan, baseDecision := f.plan, f.decision
	budget := maxReplacementStoreBytes - 1024
	state.PrepareGrants = map[string]prepareGrantRecord{intent.OperationID: open}
	for i := 0; ; i++ {
		id := fmt.Sprintf("legacy-%d", i)
		room := (budget - len(marshal(t, state))) * 3 / 4
		if room < len(basePlan)+4096 {
			break
		}
		f.plan = append(append([]byte(nil), basePlan...), bytes.Repeat([]byte(" "), min(room-len(basePlan)-4096, maxPlanBytes-len(basePlan)))...)
		f.decision.OperationID, f.decision.DeploymentID, f.decision.PlanSHA256 = id, id, digest(f.plan)
		r := f.sign(t)
		state.Operations[id] = preparedRecord{Request: r,
			Receipt: Prepared{OperationID: id, DeploymentID: id, Generation: 1, DecisionHash: digest(r.Decision), ClaimedAt: f.now}}
	}
	f.plan, f.decision = basePlan, baseDecision
	if len(marshal(t, state)) > maxReplacementStoreBytes {
		t.Fatal("fixture journal exceeds the store limit")
	}
	if err := p.writeJournal(state); !errors.Is(err, ErrJournal) {
		t.Fatalf("a non-resolution write consumed the open record's reserve: %v", err)
	}
	ungated := *p
	ungated.grants = nil
	if err := ungated.writeJournal(state); !errors.Is(err, ErrJournal) {
		t.Fatalf("an ungated writer consumed the open record's reserve: %v", err)
	}
	if err := p.writePrepareResolution(state); err != nil {
		t.Fatalf("a resolution write was refused: %v", err)
	}
}
