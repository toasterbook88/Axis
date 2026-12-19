//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

// Acceptance 8: both ServeNext loops share one preparer and start history.
// The apply listener rejects this process because its peer uid is not 0, so
// the commit attempt uses the same journal-then-history lock order an apply
// uses. That attempt and a child activation must not overlap, and the history
// must not keep an activation for a different scheduled job.
func TestManagedServeLoopsDoNotCommitConflictingState(t *testing.T) {
	fixture, preparer, request := reservedLaunch(t, models.AcceleratorCUDA)
	historyPath := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, historyPath, fixture.target)
	history, err := NewNativeStartHistory(historyPath, fixture.target)
	if err != nil {
		t.Fatal(err)
	}
	inputs := fixtureLaunchInputs(fixture.target)
	job := NativeJob{JobID: 7, InvocationID: "fixture-invocation", ManagerIdentity: "fixture-manager"}
	var dispatch LaunchDispatch
	supervisor := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	supervisor.start = func(ctx context.Context, got LaunchDispatch) error {
		dispatch = got
		if err := history.AcceptScheduledStart(ctx, got, func(context.Context, LaunchDispatch) (NativeJob, error) {
			return job, nil
		}); err != nil {
			return err
		}
		return errors.New("stop after the job is recorded")
	}
	if _, err := preparer.Start(t.Context(), request, supervisor, inputs); err == nil {
		t.Fatal("recording the scheduled job completed the launch")
	}
	if dispatch.Key.EffectID == "" {
		t.Fatal("scheduled effect was not recorded")
	}

	shortBrokerWindows(t, 20*time.Millisecond, time.Second)
	previousAccept := applyAcceptWindow
	t.Cleanup(func() { applyAcceptWindow = previousAccept })
	applyAcceptWindow = 20 * time.Millisecond

	brokerListener, brokerPath := listenTempSocket(t, "broker.sock")
	applyListener, applyPath := listenTempSocket(t, "apply.sock")
	broker := &LinuxActivationBroker{listener: brokerListener, preparer: preparer,
		observer: &LinuxSystemdObserver{history: history, payloadGID: uint32(os.Getgid())}, inputs: inputs}
	server := &LinuxApplyServer{listener: applyListener, applier: &Applier{preparer: preparer}, operationTimeout: time.Second}

	loopCtx, cancel := context.WithCancel(context.Background())
	var loops sync.WaitGroup
	loops.Add(2)
	go func() {
		defer loops.Done()
		for loopCtx.Err() == nil {
			_ = broker.ServeNext(context.Background())
		}
	}()
	go func() {
		defer loops.Done()
		for loopCtx.Err() == nil {
			_ = server.ServeNext(context.Background())
		}
	}()
	defer func() {
		cancel()
		_ = brokerListener.Close()
		_ = applyListener.Close()
		loops.Wait()
	}()

	dial := func(path string) {
		t.Helper()
		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Errorf("dial %s: %v", filepath.Base(path), err)
			return
		}
		defer conn.Close()
		time.Sleep(10 * time.Millisecond)
	}
	go dial(brokerPath)
	go dial(applyPath)

	var holders atomic.Int32
	var overlap atomic.Int32
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, activateErr := preparer.activateChild(context.Background(), history, dispatch.Key.EffectID, inputs,
			func(_ context.Context, key LaunchKey, scheduled NativeJob) (ActivationReceipt, error) {
				if holders.Add(1) != 1 {
					overlap.Add(1)
				}
				time.Sleep(30 * time.Millisecond)
				holders.Add(-1)
				return ActivationReceipt{Key: key, PID: 2, ManagerIdentity: scheduled.ManagerIdentity,
					InvocationID: scheduled.InvocationID, ProcessStart: "fixture-process-start", Cgroup: "fixture-cgroup"}, nil
			})
		if activateErr != nil {
			t.Errorf("activate child: %v", activateErr)
		}
	}()
	go func() {
		defer wg.Done()
		unlockJournal, lockErr := preparer.lockJournal(context.Background())
		if lockErr != nil {
			t.Errorf("lock journal: %v", lockErr)
			return
		}
		defer unlockJournal()
		unlockHistory, lockErr := history.lock(context.Background())
		if lockErr != nil {
			t.Errorf("lock history: %v", lockErr)
			return
		}
		defer unlockHistory()
		if holders.Add(1) != 1 {
			overlap.Add(1)
		}
		time.Sleep(30 * time.Millisecond)
		state, readErr := history.read()
		if readErr != nil {
			holders.Add(-1)
			t.Errorf("read history: %v", readErr)
			return
		}
		record := state.Effects[dispatch.Key.EffectID]
		if record.Activation == nil && record.Scheduled != nil {
			replacement := *record.Scheduled
			replacement.JobID = 8
			replacement.InvocationID = "other-invocation"
			record.Scheduled = &replacement
			state.Effects[dispatch.Key.EffectID] = record
			if writeErr := history.write(state); writeErr != nil {
				holders.Add(-1)
				t.Errorf("rewrite scheduled job: %v", writeErr)
				return
			}
		}
		holders.Add(-1)
	}()
	wg.Wait()

	if overlap.Load() != 0 {
		t.Fatalf("journal and history critical sections overlapped %d times", overlap.Load())
	}
	record, err := history.lookupRecord(dispatch.Key)
	if err != nil || record == nil || record.Scheduled == nil || record.Activation == nil {
		t.Fatalf("history record = %+v, %v", record, err)
	}
	if record.Activation.InvocationID != record.Scheduled.InvocationID ||
		record.Activation.ManagerIdentity != record.Scheduled.ManagerIdentity {
		t.Fatalf("activation %+v conflicts with scheduled job %+v", record.Activation, record.Scheduled)
	}
}

func listenTempSocket(t *testing.T, name string) (*net.UnixListener, string) {
	t.Helper()
	path := filepath.Join(protectedTemp(t), name)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener, path
}
