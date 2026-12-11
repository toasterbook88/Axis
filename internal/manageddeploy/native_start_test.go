package manageddeploy

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

func TestNativeHistoryAcceptsOnlyExactDispatchDuringControllerFence(t *testing.T) {
	fixture, preparer, request := reservedLaunch(t, models.AcceleratorCUDA)
	historyPath := filepath.Join(protectedTemp(t), "native-starts.json")
	provisionTestHistory(t, historyPath, fixture.target)
	history, err := NewNativeStartHistory(historyPath, fixture.target)
	if err != nil {
		t.Fatal(err)
	}
	inputs := fixtureLaunchInputs(fixture.target)
	var initial LaunchDispatch
	var queues int
	sup := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	enqueue := func(_ context.Context, d LaunchDispatch) error {
		queues++
		got, err := history.lookup(d.Key)
		if err != nil || got == nil {
			t.Fatalf("native queue ran before acceptance committed: %v", err)
		}
		sup.state = SupervisorState{Invocation: fixtureInvocation(d, d.Manifest)}
		return nil
	}
	sup.start = func(ctx context.Context, d LaunchDispatch) error {
		initial = d
		changed := d
		changed.DispatchBefore = changed.DispatchBefore.Add(1)
		if err := history.AcceptStart(ctx, changed, enqueue); !errors.Is(err, ErrLaunchState) || queues != 0 {
			t.Fatalf("native owner accepted changed dispatch: %v, queues %d", err, queues)
		}
		unsigned := d
		unsigned.withFence = nil
		if err := history.AcceptStart(ctx, unsigned, enqueue); !errors.Is(err, ErrLaunchState) || queues != 0 {
			t.Fatalf("native owner accepted a caller-supplied dispatch: %v, queues %d", err, queues)
		}
		return history.AcceptStart(ctx, d, enqueue)
	}
	if result, err := preparer.Start(t.Context(), request, sup, inputs); err != nil || result == nil || queues != 1 {
		t.Fatalf("verified native dispatch was not accepted: %+v, %v, queues %d", result, err, queues)
	}
	if err := history.AcceptStart(t.Context(), initial, enqueue); !errors.Is(err, ErrLaunchState) || queues != 1 {
		t.Fatalf("consumed controller fence survived operation exit: %v, queues %d", err, queues)
	}
}

func provisionTestHistory(t *testing.T, file string, target Target) {
	t.Helper()
	data, err := json.Marshal(nativeStartFile{Schema: nativeStartSchema, Target: target, Effects: make(map[string]nativeStartRecord)})
	if err != nil {
		t.Fatal(err)
	}
	if err := persist.WritePrivateFileAtomic(file, data); err != nil {
		t.Fatal(err)
	}
}
