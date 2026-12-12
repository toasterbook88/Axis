//go:build linux

package manageddeploy

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/toasterbook88/axis/internal/models"
)

// LinuxSystemdSupervisor submits only the protected guard to the authenticated
// manager. The broker authorizes the accepted child before payload exec.
type LinuxSystemdSupervisor struct {
	*LinuxSystemdObserver
	guard LinuxGuardProgram
}

func NewLinuxSystemdSupervisor(observer *LinuxSystemdObserver, guard LinuxGuardProgram) (*LinuxSystemdSupervisor, error) {
	if observer == nil || observer.payloadGID == 0 || !cleanAbsolute(guard.Path) ||
		!validDigest(guard.SHA256) || guard.arguments == nil {
		return nil, ErrLaunchState
	}
	return &LinuxSystemdSupervisor{LinuxSystemdObserver: observer, guard: guard}, nil
}

func (s *LinuxSystemdSupervisor) Start(ctx context.Context, dispatch LaunchDispatch) error {
	return s.schedule(ctx, dispatch, s.queue)
}

func (s *LinuxSystemdSupervisor) Observe(ctx context.Context, key LaunchKey) (SupervisorState, error) {
	return s.observe(ctx, key, &s.guard)
}

type systemdProperty struct {
	Name  string
	Value dbus.Variant
}

func (s *LinuxSystemdSupervisor) schedule(ctx context.Context, dispatch LaunchDispatch,
	enqueue func(context.Context, *linuxSystemdManager, LaunchDispatch) (NativeJob, error)) error {
	if dispatch.withFence == nil || !validNativeDispatch(dispatch, s.history.target) {
		return ErrLaunchState
	}
	ctx, cancel := context.WithDeadline(ctx, dispatch.DispatchBefore)
	defer cancel()
	if err := verifyPublishedGuard(ctx, s.guard); err != nil {
		return fmt.Errorf("%w: verify installed activation guard: %w", ErrLaunchState, err)
	}
	for _, path := range []string{dispatch.Manifest.Engine.Path, dispatch.Manifest.Artifact.Path} {
		file, err := openPublishedLinuxAsset(path, dispatch.PublisherUID)
		if err != nil {
			return fmt.Errorf("%w: verify protected Linux publication: %w", ErrLaunchState, err)
		}
		_ = file.Close()
	}
	manager, err := s.openManager(ctx)
	if err != nil {
		return err
	}
	defer manager.close()
	unit, err := manager.unitState(ctx, dispatch.Key.Unit)
	if err != nil {
		return err
	}
	if unit.load != "not-found" || unit.job != 0 {
		return fmt.Errorf("%w: systemd deployment unit already exists", ErrLaunchState)
	}
	return s.history.AcceptScheduledStart(ctx, dispatch, func(ctx context.Context, dispatch LaunchDispatch) (NativeJob, error) {
		return enqueue(ctx, manager, dispatch)
	})
}

func (s *LinuxSystemdSupervisor) queue(ctx context.Context, manager *linuxSystemdManager, dispatch LaunchDispatch) (NativeJob, error) {
	properties, err := s.startProperties(dispatch)
	if err != nil {
		return NativeJob{}, err
	}
	return queueSystemdStart(ctx, manager, dispatch.Key, properties)
}

func (s *LinuxSystemdSupervisor) startProperties(dispatch LaunchDispatch) ([]systemdProperty, error) {
	argv := append([]string{s.guard.Path}, s.guard.arguments(dispatch.Key)...)
	// ExecStartEx disables expansion, so systemd hands the guard literal argv.
	execStart := []struct {
		Path  string
		Argv  []string
		Flags []string
	}{{s.guard.Path, argv, []string{"no-env-expand"}}}
	remaining := time.Until(dispatch.DispatchBefore).Microseconds()
	if remaining <= 0 {
		return nil, ErrExpired
	}
	properties := []systemdProperty{
		{"Type", dbus.MakeVariant("notify")},
		{"NotifyAccess", dbus.MakeVariant("main")},
		{"Restart", dbus.MakeVariant("no")},
		{"NoNewPrivileges", dbus.MakeVariant(true)},
		{"CollectMode", dbus.MakeVariant("inactive-or-failed")},
		{"TimeoutStartUSec", dbus.MakeVariant(uint64(remaining))},
		{"ExecStartEx", dbus.MakeVariant(execStart)},
	}
	target := dispatch.Manifest.Target
	if target.Supervisor == models.SupervisorSystemdSystem {
		properties = append(properties,
			systemdProperty{"User", dbus.MakeVariant(strconv.FormatUint(uint64(target.UID), 10))},
			systemdProperty{"Group", dbus.MakeVariant(strconv.FormatUint(uint64(target.GID), 10))},
			systemdProperty{"Slice", dbus.MakeVariant("system.slice")},
			systemdProperty{"PrivateMounts", dbus.MakeVariant(true)},
			systemdProperty{"ProtectControlGroups", dbus.MakeVariant(true)},
			systemdProperty{"CapabilityBoundingSet", dbus.MakeVariant(uint64(0))},
			systemdProperty{"AmbientCapabilities", dbus.MakeVariant(uint64(0))},
			systemdProperty{"InaccessiblePaths", dbus.MakeVariant(systemUnitControlPaths)},
		)
	}
	return properties, nil
}

func queueSystemdStart(ctx context.Context, manager *linuxSystemdManager, key LaunchKey, properties []systemdProperty) (NativeJob, error) {
	var auxiliary []struct {
		Name       string
		Properties []systemdProperty
	}
	var path dbus.ObjectPath
	if err := manager.check(ctx); err != nil {
		return NativeJob{}, err
	}
	if err := manager.call(ctx, systemdPath, systemdManager+".StartTransientUnit",
		key.Unit, "fail", properties, auxiliary).Store(&path); err != nil {
		return NativeJob{}, fmt.Errorf("%w: schedule guarded systemd start: %w", ErrLaunchState, err)
	}
	number, hasPrefix := strings.CutPrefix(string(path), systemdJobPrefix)
	id, err := strconv.ParseUint(number, 10, 32)
	if !hasPrefix || err != nil || id == 0 || path != systemdJobPath(uint32(id)) {
		return NativeJob{}, fmt.Errorf("%w: invalid systemd start job path", ErrLaunchState)
	}
	return waitForPendingJob(ctx, key, uint32(id), manager.identity(), func(ctx context.Context) (systemdUnitState, error) {
		return manager.unitState(ctx, key.Unit)
	})
}

// waitForPendingJob polls the unit until the submitted job has forked the
// guard. The wait follows the caller's deadline (see pendingJobContext).
func waitForPendingJob(ctx context.Context, key LaunchKey, id uint32, identity string,
	read func(context.Context) (systemdUnitState, error)) (NativeJob, error) {
	ctx, cancel := pendingJobContext(ctx)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := read(ctx)
		if err != nil {
			return NativeJob{}, err
		}
		job := NativeJob{JobID: uint64(id), InvocationID: state.invocation, ManagerIdentity: identity}
		if state.activatingFor(key, job) {
			return job, nil
		}
		if state.job != id {
			return NativeJob{}, fmt.Errorf("%w: submitted systemd job is no longer pending for the unit", ErrLaunchState)
		}
		select {
		case <-ctx.Done():
			return NativeJob{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

// defaultPendingJobWait bounds the wait for a scheduled unit to fork when the
// caller gave no deadline.
var defaultPendingJobWait = 5 * time.Second

// pendingJobContext bounds the wait for the guard to fork. The caller's
// deadline (the dispatch's DispatchBefore) wins, because native acceptance is
// already recorded: giving up early on a slow fork closes the deployment's
// only generation, while the dispatch remains valid until its deadline.
func pendingJobContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, defaultPendingJobWait)
}
