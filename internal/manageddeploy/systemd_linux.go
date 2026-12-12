//go:build linux

package manageddeploy

import (
	"context"
	"fmt"
	"os"
	"path"
	"strings"
	"syscall"

	"github.com/toasterbook88/axis/internal/facts"
)

// LinuxSystemdObserver reads the dedicated target account's local user
// manager. It corroborates each running service with kernel process evidence.
type LinuxSystemdObserver struct {
	history    *NativeStartHistory
	runtimeDir string
	payloadGID uint32
}

// NewProtectedLinuxSystemdObserver keeps the protected owner separate from
// the unprivileged payload and authenticates the target's private manager.
func NewProtectedLinuxSystemdObserver(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error) {
	if history == nil || history.target.Supervisor != "systemd-user" || os.Geteuid() != 0 || payloadGID == 0 || history.target.UID == 0 {
		return nil, fmt.Errorf("%w: protected owner and unprivileged payload credentials are required", ErrLaunchState)
	}
	return openLinuxSystemdObserver(history, payloadGID)
}

func openLinuxSystemdObserver(history *NativeStartHistory, payloadGID uint32) (*LinuxSystemdObserver, error) {
	runtimeDir := fmt.Sprintf("/run/user/%d", history.target.UID)
	if err := checkPrivateOwner(runtimeDir, history.target.UID, true, false); err != nil {
		return nil, fmt.Errorf("%w: user manager runtime directory: %w", ErrLaunchState, err)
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
	invocation, err := linuxInvocation(ctx, key, before, dispatch.Manifest, dispatch.PublisherUID, manager.pid)
	if err != nil {
		return SupervisorState{}, fmt.Errorf("%w: process corroboration: %w", ErrLaunchState, err)
	}
	after, err := manager.unitState(ctx, key.Unit)
	if err != nil {
		return SupervisorState{}, err
	}
	if after != before {
		return SupervisorState{}, fmt.Errorf("%w: systemd unit changed during the ownership read", ErrLaunchState)
	}
	if record.Activation != nil && !record.Activation.matchesInvocation(*invocation) {
		return SupervisorState{}, fmt.Errorf("%w: observed process differs from the activated child", ErrLaunchState)
	}
	return SupervisorState{Invocation: invocation}, nil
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
	return s.load == "loaded" && s.transient &&
		s.mainPID > 1 && s.execStarted > 0 && validHexID(s.invocation) &&
		strings.HasPrefix(s.cgroup, base) && path.Clean(s.cgroup) == s.cgroup && path.Base(s.cgroup) == key.Unit
}

func validHexID(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == "" && strings.Trim(s, "0") != ""
}
