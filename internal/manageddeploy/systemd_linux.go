//go:build linux

package manageddeploy

import (
	"context"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
)

// LinuxSystemdObserver corroborates native jobs with kernel process evidence.
type LinuxSystemdObserver struct {
	history    *NativeStartHistory
	runtimeDir string
	payloadGID uint32
}

// NewProtectedLinuxSystemdObserver keeps the protected owner separate from
// the unprivileged payload and authenticates the target's private manager.
func NewProtectedLinuxSystemdObserver(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error) {
	if history == nil || history.target.Supervisor != models.SupervisorSystemdSystem || !validTarget(history.target) ||
		os.Geteuid() != 0 || payloadGID != history.target.GID {
		return nil, fmt.Errorf("%w: protected system manager and approved unprivileged credentials are required", ErrLaunchState)
	}
	return openLinuxSystemdObserver(history, payloadGID)
}

func openLinuxSystemdObserver(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error) {
	runtimeDir := fmt.Sprintf("/run/user/%d", history.target.UID)
	if history.target.Supervisor == "systemd-user" {
		if err := checkPrivateOwner(runtimeDir, history.target.UID, true, false); err != nil {
			return nil, fmt.Errorf("%w: user manager runtime directory: %w", ErrLaunchState, err)
		}
	}
	return &LinuxSystemdObserver{history: history, runtimeDir: runtimeDir, payloadGID: payloadGID}, nil
}

type systemdUnitState struct {
	id, load, active, sub, cgroup, invocation string
	serviceType, notifyAccess                 string
	transient                                 bool
	job                                       uint32
	mainPID                                   int
	execStarted                               uint64
}

// Observe distinguishes an unaccepted absent effect from an accepted unit
// that is pending, exited, or unobservable. A ready state must retain the
// expected process between two native manager reads.
func (s *LinuxSystemdObserver) Observe(ctx context.Context, key LaunchKey) (SupervisorState, error) {
	return s.observe(ctx, key, nil)
}

func (s *LinuxSystemdObserver) observe(ctx context.Context, key LaunchKey, guard *LinuxGuardProgram) (SupervisorState, error) {
	target := s.history.target
	identity := facts.LocalNodeIdentity(ctx)
	if !validNativeKey(key, target) || identity == nil || identity.StableID != target.NodeID {
		return SupervisorState{}, fmt.Errorf("%w: invalid systemd scope", ErrLaunchState)
	}
	manager, err := s.openManager(ctx)
	if err != nil {
		return SupervisorState{}, err
	}
	defer manager.close()
	record, err := s.history.lookupRecord(key)
	if err != nil {
		return SupervisorState{}, err
	}
	before, err := manager.unitState(ctx, key.Unit)
	if err != nil {
		return SupervisorState{}, err
	}
	if record == nil {
		if before.load == "not-found" && before.active == "inactive" && before.sub == "dead" && before.job == 0 &&
			before.mainPID == 0 && before.invocation == "" && before.cgroup == "" && before.execStarted == 0 {
			after, err := s.history.lookup(key)
			return SupervisorState{NeverAccepted: err == nil && after == nil}, err
		}
		return SupervisorState{}, fmt.Errorf("%w: a unit exists without native acceptance", ErrLaunchState)
	}
	if record.Scheduled != nil && record.Scheduled.ManagerIdentity == manager.identity() && before.activatingFor(key, *record.Scheduled) &&
		s.history.now().Before(record.Dispatch.DispatchBefore) {
		return SupervisorState{Pending: true}, nil
	}
	if !before.runningFor(key) {
		return SupervisorState{}, nil
	}
	if s.payloadGID != 0 && record.Activation == nil {
		return SupervisorState{}, nil
	}
	dispatch := record.Dispatch
	invocation, observationErr := linuxInvocation(ctx, key, before, dispatch.Manifest, dispatch.PublisherUID, manager.pid)
	if observationErr != nil && (guard == nil || record.Activation == nil || !s.history.now().Before(dispatch.DispatchBefore) ||
		!activatedLinuxChildInFlight(ctx, manager, before, *record.Activation, dispatch.Manifest, *guard)) {
		return SupervisorState{}, fmt.Errorf("%w: process corroboration: %w", ErrLaunchState, observationErr)
	}
	after, err := manager.unitState(ctx, key.Unit)
	if err != nil {
		return SupervisorState{}, err
	}
	if after != before {
		return SupervisorState{}, fmt.Errorf("%w: systemd unit changed during the ownership read", ErrLaunchState)
	}
	if observationErr != nil {
		if !s.history.now().Before(dispatch.DispatchBefore) {
			return SupervisorState{}, fmt.Errorf("%w: process corroboration: %w", ErrLaunchState, observationErr)
		}
		return SupervisorState{Pending: true}, nil
	}
	if record.Activation != nil && !record.Activation.matchesInvocation(*invocation) {
		return SupervisorState{}, fmt.Errorf("%w: observed process differs from the activated child", ErrLaunchState)
	}
	return SupervisorState{Invocation: invocation}, nil
}

func activatedLinuxChildInFlight(ctx context.Context, manager *linuxSystemdManager, unit systemdUnitState, receipt ActivationReceipt,
	manifest LaunchManifest, guard LinuxGuardProgram) bool {
	if receipt.PID != unit.mainPID || receipt.ManagerIdentity != manager.identity() ||
		receipt.InvocationID != unit.invocation || receipt.Cgroup != unit.cgroup {
		return false
	}
	pid, err := openLinuxPID(unit.mainPID)
	if err != nil {
		return false
	}
	defer unix.Close(pid)
	stat, err := readLinuxProcessStat(pid)
	if err != nil || stat.parent != manager.pid ||
		manager.boot+"/"+stat.start+"/"+strconv.FormatUint(unit.execStarted, 10) != receipt.ProcessStart ||
		verifyManagedLinuxProcess(pid, manifest.Target, unit.cgroup) != nil {
		return false
	}
	// Choose the expected image from the process as it is now: the guard may
	// exec the engine between the first observation and this read.
	current, err := readLinuxProcessList(pid, "cmdline")
	if err != nil {
		return false
	}
	executable, digest := guard.Path, guard.SHA256
	switch {
	case slices.Equal(current, append([]string{guard.Path}, guard.arguments(receipt.Key)...)):
	case slices.Equal(current, manifest.Argv):
		executable, digest = manifest.Engine.Path, manifest.Engine.SHA256
		if env, err := readLinuxProcessList(pid, "environ"); err != nil || !matchesEnvironment(manifest, env) {
			return false
		}
	default:
		return false
	}
	file, err := verifiedRunningExecutable(ctx, pid, executable, digest)
	if err != nil {
		return false
	}
	defer file.Close()
	after, err := readLinuxProcessStat(pid)
	return err == nil && after == stat && verifyExecutableContinuity(pid, executable, file) == nil
}

func ownedSocket(info os.FileInfo, uid uint32) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid && info.Mode()&os.ModeSocket != 0
}

func (s systemdUnitState) runningFor(key LaunchKey) bool {
	return s.active == "active" && s.sub == "running" && s.job == 0 && s.ownedFor(key)
}

func (s systemdUnitState) activatingFor(key LaunchKey, job NativeJob) bool {
	return s.active == "activating" && s.sub == "start" && s.serviceType == "notify" && s.notifyAccess == "main" &&
		uint64(s.job) == job.JobID && s.invocation == job.InvocationID && s.ownedFor(key)
}

func (s systemdUnitState) ownedFor(key LaunchKey) bool {
	base := systemdUserService(key.UID) + "/"
	if key.Supervisor == models.SupervisorSystemdSystem {
		base = "/system.slice/"
		if s.cgroup != base+key.Unit {
			return false
		}
	}
	return s.load == "loaded" && s.transient &&
		s.mainPID > 1 && s.execStarted > 0 && validHexID(s.invocation) &&
		strings.HasPrefix(s.cgroup, base) && path.Clean(s.cgroup) == s.cgroup && path.Base(s.cgroup) == key.Unit
}

func validHexID(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == "" && strings.Trim(s, "0") != ""
}
