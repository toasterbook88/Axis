package manageddeploy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const fixtureGPUUUID = "GPU-11111111-2222-3333-4444-555555555555"

type testSupervisor struct {
	state SupervisorState
	start func(context.Context, LaunchDispatch) error
}

func (s *testSupervisor) Observe(context.Context, LaunchKey) (SupervisorState, error) {
	return s.state, nil
}

func (s *testSupervisor) Start(ctx context.Context, dispatch LaunchDispatch) error {
	return s.start(ctx, dispatch)
}

func TestStartRecoversExactInvocationAfterInterruptedDispatch(t *testing.T) {
	for _, accelerator := range []models.AcceleratorType{models.AcceleratorMetal, models.AcceleratorCUDA} {
		t.Run(string(accelerator), func(t *testing.T) {
			t.Setenv("LLAMA_ARG_N_PARALLEL", "99")
			t.Setenv("CUDA_VISIBLE_DEVICES", "99")
			fixture, p, req := reservedLaunch(t, accelerator)
			manifest := fixtureManifest(t, fixture)
			inputs := fixtureLaunchInputs(fixture.target)
			sup := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
			var starts int
			sup.start = func(_ context.Context, dispatch LaunchDispatch) error {
				starts++
				state, err := p.readJournal()
				if err != nil {
					t.Fatal(err)
				}
				operation := state.Operations[fixture.decision.OperationID]
				manifestHash, err := dispatch.Manifest.Digest()
				if err != nil || manifestHash != dispatch.Key.ManifestSHA256 || dispatch.PublisherUID != inputs.PublisherUID {
					t.Fatalf("supervisor did not receive the protected build manifest: %v", err)
				}
				if operation.LaunchIntentID == "" || operation.LaunchIntentID != dispatch.Key.EffectID || operation.Started != nil ||
					dispatch.Key.ManifestSHA256 != fixture.decision.ManifestSHA256 || dispatch.Key.Generation != operation.Receipt.Generation ||
					dispatch.Key.UID != fixture.target.UID || dispatch.Key.Supervisor != fixture.target.Supervisor ||
					!slices.Equal(dispatch.Manifest.Argv, manifest.Argv) || !matchesEnvironment(manifest, dispatch.Environment) {
					t.Fatalf("dispatch did not bind the exact persisted launch intent: %+v", dispatch)
				}
				if !slices.Contains(dispatch.Manifest.Argv, "4096") || !slices.Contains(dispatch.Manifest.Argv, "--fit") ||
					(manifest.Profile.Accelerator == models.AcceleratorCUDA && !slices.Contains(dispatch.Manifest.Argv, "CUDA0")) {
					t.Fatalf("incorrect typed launch projection: %v", dispatch.Manifest.Argv)
				}
				sup.state = SupervisorState{Invocation: fixtureInvocation(dispatch, manifest)}
				return errors.New("controller lost the result after supervisor acceptance")
			}
			if _, err := p.Start(t.Context(), req, sup, inputs); !errors.Is(err, ErrLaunchState) {
				t.Fatalf("uncertain dispatch returned success: %v", err)
			}
			started := sup.state
			sup.state = SupervisorState{}
			if _, err := p.Start(t.Context(), req, sup, inputs); !errors.Is(err, ErrLaunchState) || starts != 1 {
				t.Fatalf("lost supervisor history caused a second start: %v, starts %d", err, starts)
			}
			sup.state = SupervisorState{Pending: true}
			if invocation, err := p.Start(t.Context(), req, sup, inputs); !errors.Is(err, ErrLaunchPending) || invocation != nil || starts != 1 {
				t.Fatalf("accepted pending start was misclassified or resubmitted: %+v, %v, starts %d", invocation, err, starts)
			}
			sup.state = started
			if accelerator == models.AcceleratorCUDA {
				sup.state.Invocation.Environment[2] = "CUDA_VISIBLE_DEVICES= " + fixtureGPUUUID
				if _, err := p.Start(t.Context(), req, sup, inputs); !errors.Is(err, ErrLaunchState) || starts != 1 {
					t.Fatalf("unapproved CUDA environment accepted: %v, starts %d", err, starts)
				}
				sup.state.Invocation.Environment[2] = "CUDA_VISIBLE_DEVICES=" + fixtureGPUUUID
			}
			fixture.now = fixture.decision.ExpiresAt.Add(time.Second)
			fresh := fixture.open(t, routeCheck(func(context.Context, RouteScope) error {
				t.Fatal("recovery attempted to qualify a new effect")
				return nil
			}))
			got, err := fresh.Start(t.Context(), req, sup, inputs)
			if err != nil || !sameInvocation(got, sup.state.Invocation) || starts != 1 {
				t.Fatalf("exact invocation recovery failed: %+v, %v, starts %d", got, err, starts)
			}
			state, err := fresh.readJournal()
			if err != nil || !sameInvocation(state.Operations[fixture.decision.OperationID].Started, got) {
				t.Fatalf("recovered invocation receipt was not persisted: %v", err)
			}
			sup.state.Invocation.PID++
			sup.state.Invocation.ProcessStart = "new-invocation-start"
			if _, err := fresh.Start(t.Context(), req, sup, inputs); !errors.Is(err, ErrLaunchState) || starts != 1 {
				t.Fatalf("unverified restart was adopted or dispatched: %v, starts %d", err, starts)
			}
		})
	}
}

func TestStartRejectsHoldCopiedToAReplacementLedgerDirectory(t *testing.T) {
	fixture, preparer, req := reservedLaunch(t, models.AcceleratorCUDA)
	path := reservation.Path()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(path)
	if err := os.Rename(directory, filepath.Join(t.TempDir(), "previous")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	supervisor := &testSupervisor{state: SupervisorState{NeverAccepted: true}}
	if invocation, err := preparer.Start(t.Context(), req, supervisor, fixtureLaunchInputs(fixture.target)); !errors.Is(err, reservation.ErrManagedHold) || invocation != nil {
		t.Fatalf("a copied reservation authorized native start: %+v, %v", invocation, err)
	}
}

func TestActivateChildRejectsLedgerReplacementDuringObserve(t *testing.T) {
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
	if invocation, err := preparer.Start(t.Context(), request, supervisor, inputs); err == nil || invocation != nil {
		t.Fatalf("scheduling the job completed the launch: %+v, %v", invocation, err)
	}
	scheduled, err := history.lookupRecord(dispatch.Key)
	if err != nil || scheduled == nil || scheduled.Scheduled == nil || scheduled.Activation != nil {
		t.Fatalf("scheduled job was not durable before activation: %v", err)
	}
	path := reservation.Path()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	directory := filepath.Dir(path)
	grant, err := preparer.activateChild(t.Context(), history, dispatch.Key.EffectID, inputs,
		func(_ context.Context, key LaunchKey, scheduledJob NativeJob) (ActivationReceipt, error) {
			if err := os.Rename(directory, filepath.Join(t.TempDir(), "previous")); err != nil {
				return ActivationReceipt{}, err
			}
			if err := os.Mkdir(directory, 0o700); err != nil {
				return ActivationReceipt{}, err
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				return ActivationReceipt{}, err
			}
			if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
				return ActivationReceipt{}, err
			}
			return ActivationReceipt{Key: key, PID: 2, ManagerIdentity: scheduledJob.ManagerIdentity,
				InvocationID: scheduledJob.InvocationID, ProcessStart: "fixture-process-start", Cgroup: "fixture-cgroup"}, nil
		})
	if grant.Receipt.PID != 0 || !errors.Is(err, reservation.ErrManagedHold) {
		t.Fatalf("replacement during observation authorized child activation: %+v, %v", grant, err)
	}
	after, err := history.lookupRecord(dispatch.Key)
	if err != nil || after == nil || after.Activation != nil {
		t.Fatalf("refused activation was recorded: %+v, %v", after, err)
	}
}

func TestStartRefusesUnverifiedInputsAndExistingProcesses(t *testing.T) {
	for _, tt := range []struct {
		name   string
		modify func(*testing.T, *approvalFixture, *Preparer, LaunchManifest, *testSupervisor, *LaunchInputs)
		want   error
	}{
		{"changed artifact", func(t *testing.T, _ *approvalFixture, _ *Preparer, manifest LaunchManifest, _ *testSupervisor, _ *LaunchInputs) {
			if err := os.Chmod(manifest.Artifact.Path, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifest.Artifact.Path, make([]byte, manifest.Artifact.Bytes), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ErrLaunchInputs},
		{"symlink executable", func(t *testing.T, _ *approvalFixture, _ *Preparer, manifest LaunchManifest, _ *testSupervisor, _ *LaunchInputs) {
			if err := os.Rename(manifest.Engine.Path, manifest.Engine.Path+".fixture"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(manifest.Engine.Path+".fixture", manifest.Engine.Path); err != nil {
				t.Fatal(err)
			}
		}, ErrLaunchInputs},
		{"supervised account can replace published assets", func(_ *testing.T, f *approvalFixture, _ *Preparer, _ LaunchManifest, _ *testSupervisor, inputs *LaunchInputs) {
			inputs.PublisherUID = f.target.UID
		}, ErrLaunchInputs},
		{"ambiguous CUDA mapping", func(_ *testing.T, _ *approvalFixture, _ *Preparer, _ LaunchManifest, _ *testSupervisor, inputs *LaunchInputs) {
			inputs.CUDAUUIDs = func(context.Context) ([]string, error) { return []string{fixtureGPUUUID, fixtureGPUUUID}, nil }
		}, ErrLaunchInputs},
		{"copied journal on a different physical node", func(_ *testing.T, _ *approvalFixture, _ *Preparer, _ LaunchManifest, _ *testSupervisor, inputs *LaunchInputs) {
			inputs.localIdentity = func(context.Context) *models.NodeIdentity { return models.NewNodeIdentity("different-node", "fixture") }
		}, ErrLaunchInputs},
		{"unknown supervisor observation", func(_ *testing.T, _ *approvalFixture, _ *Preparer, _ LaunchManifest, s *testSupervisor, _ *LaunchInputs) {
			s.state = SupervisorState{}
		}, ErrLaunchState},
		{"preexisting invocation with no launch intent", func(t *testing.T, f *approvalFixture, p *Preparer, m LaunchManifest, s *testSupervisor, inputs *LaunchInputs) {
			state, err := p.readJournal()
			if err != nil {
				t.Fatal(err)
			}
			env, err := inputs.environment(t.Context(), m)
			if err != nil {
				t.Fatal(err)
			}
			dispatch := LaunchDispatch{Key: launchKey(f.decision, state.Operations[f.decision.OperationID].Receipt), Manifest: m, Environment: env}
			s.state = SupervisorState{Invocation: fixtureInvocation(dispatch, m)}
		}, ErrLaunchState},
	} {
		t.Run(tt.name, func(t *testing.T) {
			fixture, p, req := reservedLaunch(t, models.AcceleratorCUDA)
			manifest := fixtureManifest(t, fixture)
			inputs := fixtureLaunchInputs(fixture.target)
			sup := &testSupervisor{state: SupervisorState{NeverAccepted: true}, start: func(context.Context, LaunchDispatch) error {
				t.Fatal("refused launch dispatched a process")
				return nil
			}}
			tt.modify(t, fixture, p, manifest, sup, &inputs)
			if _, err := p.Start(t.Context(), req, sup, inputs); !errors.Is(err, tt.want) {
				t.Fatalf("unverified launch accepted: %v", err)
			}
			state, err := p.readJournal()
			if err != nil || state.Operations[fixture.decision.OperationID].LaunchIntentID != "" {
				t.Fatalf("refused launch left a pending effect: %v", err)
			}
		})
	}
}

func reservedLaunch(t *testing.T, accelerator models.AcceleratorType) (*approvalFixture, *Preparer, Request) {
	t.Helper()
	fixture := newFixtureAt(t, accelerator, time.Now().UTC())
	p, request := reserveFixture(t, accelerator, fixture)
	return fixture, p, request
}

func reserveFixture(t *testing.T, accelerator models.AcceleratorType, fixture *approvalFixture) (*Preparer, Request) {
	t.Helper()
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture.now = time.Now().UTC()
	req := fixture.sign(t)
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	ledger, authority := fixtureCapacity(t, fixture, accelerator)
	if _, err := p.Prepare(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReserveCapacity(t.Context(), req, ledger, authority); err != nil {
		t.Fatal(err)
	}
	return p, req
}

func fixtureCapacity(t *testing.T, fixture *approvalFixture, accelerator models.AcceleratorType) (*reservation.Ledger, capacityProbe) {
	t.Helper()
	ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
	ledger.SetNodeLimits([]models.NodeFacts{{Name: "example-node", Status: models.StatusComplete,
		CollectedAt: time.Now(),
		Identity:    &models.NodeIdentity{StableID: fixture.target.NodeID}, ReservationTargetID: fixture.target.NodeID,
		Resources: &models.Resources{RAMTotalMB: 8192}}})
	if err := ledger.Save(); err != nil {
		t.Fatal(err)
	}
	authority := capacityProbe(func(_ context.Context, _ string, claim reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		obs := reservation.ManagedObservation{TargetStableID: claim.TargetStableID, DeviceFingerprint: claim.DeviceFingerprint,
			MemoryTopology: models.MemoryTopologyUnified, RAMTotalMB: 8192, RAMFreeMB: 6000, ObservedAt: time.Now().UTC(), MaxAge: 5 * time.Second}
		if accelerator == models.AcceleratorCUDA {
			obs.MemoryTopology, obs.VRAMTotalMB, obs.VRAMFreeMB = models.MemoryTopologyStandard, 4096, 4096
		}
		return obs, nil
	})
	return ledger, authority
}

func fixtureManifest(t *testing.T, fixture *approvalFixture) LaunchManifest {
	t.Helper()
	preview, err := PreviewManifest(fixture.plan, fixture.target)
	if err != nil {
		t.Fatal(err)
	}
	return preview.Manifest
}

func fixtureLaunchInputs(target Target) LaunchInputs {
	return LaunchInputs{PublisherUID: uint32(os.Geteuid()),
		localIdentity: func(context.Context) *models.NodeIdentity { return models.NewNodeIdentity(target.NodeID, "fixture") },
		CUDAUUIDs:     func(context.Context) ([]string, error) { return []string{fixtureGPUUUID}, nil }}
}

func fixtureInvocation(dispatch LaunchDispatch, manifest LaunchManifest) *Invocation {
	return &Invocation{Key: dispatch.Key, ManagerIdentity: "manager-instance", InvocationID: "invocation-1", ProcessStart: "boot-start-token",
		Cgroup: "fixture-cgroup", PID: 404, ExecutableSHA256: manifest.Engine.SHA256, ArtifactSHA256: manifest.Artifact.SHA256,
		Argv: slices.Clone(dispatch.Manifest.Argv), Environment: slices.Clone(dispatch.Environment)}
}
