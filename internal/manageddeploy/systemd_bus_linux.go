//go:build linux

package manageddeploy

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	systemdName           = "org.freedesktop.systemd1"
	systemdManager        = systemdName + ".Manager"
	systemdPath           = "/org/freedesktop/systemd1"
	systemdJobPrefix      = systemdPath + "/job/"
	systemdUnitPathPrefix = systemdPath + "/unit/"
	systemdProperties     = "org.freedesktop.DBus.Properties"
)

type linuxSystemdPeer struct {
	conn   *dbus.Conn
	socket *net.UnixConn
	pid    int
	pidfd  int
}

type linuxSystemdManager struct {
	*linuxSystemdPeer
	system      *linuxSystemdPeer
	uid         uint32
	start       string
	boot        string
	programPath string
	program     os.FileInfo
}

func (s *LinuxSystemdObserver) openManager(ctx context.Context) (*linuxSystemdManager, error) {
	uid := s.history.target.UID
	endpoint := s.runtimeDir + "/systemd/private"
	systemScope := s.history.target.Supervisor == models.SupervisorSystemdSystem
	if systemScope {
		endpoint, uid = linuxSystemdPrivateSocket, 0
	}
	peer, err := openLinuxSystemdPeer(ctx, endpoint, uid)
	if err != nil {
		return nil, err
	}
	manager := &linuxSystemdManager{linuxSystemdPeer: peer, uid: uid}
	verified := false
	defer func() {
		if !verified {
			manager.close()
		}
	}()
	manager.start, err = manager.processStart()
	if err != nil {
		return nil, fmt.Errorf("%w: systemd manager ownership: %w", ErrLaunchState, err)
	}
	manager.boot, err = readLinuxBootID()
	if err != nil {
		return nil, fmt.Errorf("%w: systemd manager boot identity: %w", ErrLaunchState, err)
	}
	if s.payloadGID != 0 {
		manager.programPath, manager.program, err = readSystemdManagerProgram(manager.pid)
		if err != nil {
			return nil, fmt.Errorf("%w: verify the manager executable: %w", ErrLaunchState, err)
		}
	}
	if s.payloadGID != 0 && !systemScope {
		manager.system, err = openLinuxSystemdPeer(ctx, linuxSystemdPrivateSocket, 0)
		if err != nil {
			return nil, fmt.Errorf("%w: connect to the system manager: %w", ErrLaunchState, err)
		}
		if err := manager.system.authenticate(ctx); err != nil {
			return nil, err
		}
	}
	if err := manager.check(ctx); err != nil {
		return nil, err
	}
	// Corroborate the unprivileged peer before exchanging any D-Bus messages
	// with it. A matching socket owner or delegated cgroup is insufficient.
	if err := peer.authenticate(ctx); err != nil {
		return nil, err
	}
	verified = true
	return manager, nil
}

func (m *linuxSystemdManager) processStart() (string, error) {
	if m.pid == 1 {
		return linuxSystemManagerIdentity()
	}
	return linuxUserManagerIdentity(m.pid, m.uid)
}

func openLinuxSystemdPeer(ctx context.Context, endpoint string, uid uint32) (*linuxSystemdPeer, error) {
	dir, err := openProtectedPath(path.Dir(endpoint), uid, true)
	if err != nil {
		return nil, fmt.Errorf("%w: private systemd socket directory: %w", ErrLaunchState, err)
	}
	_ = dir.Close()
	info, err := os.Lstat(endpoint)
	if err != nil || !ownedSocket(info, uid) || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%w: exclusive systemd manager socket is unavailable", ErrLaunchState)
	}
	dialer := net.Dialer{Timeout: 2 * time.Second}
	raw, err := dialer.DialContext(ctx, "unix", endpoint)
	if err != nil {
		return nil, fmt.Errorf("%w: connect to systemd manager: %w", ErrLaunchState, err)
	}
	peer := &linuxSystemdPeer{socket: raw.(*net.UnixConn), pidfd: -1}
	verified := false
	defer func() {
		if !verified {
			peer.close()
		}
	}()
	cred, err := unixPeerCredentials(peer.socket)
	if err != nil || cred.Uid != uid || cred.Pid < 1 ||
		(uid == 0 && cred.Pid != 1) || (uid != 0 && cred.Pid == 1) {
		return nil, fmt.Errorf("%w: peer credentials do not identify the expected manager", ErrLaunchState)
	}
	peer.pid = int(cred.Pid)
	peer.pidfd, err = unixPeerPIDFD(peer.socket)
	if err != nil || !livePeerPIDFD(peer.pidfd) {
		return nil, fmt.Errorf("%w: cannot pin the systemd manager process", ErrLaunchState)
	}
	verified = true
	return peer, nil
}

func (p *linuxSystemdPeer) authenticate(ctx context.Context) error {
	deadline := time.Now().Add(5 * time.Second)
	if earlier, ok := ctx.Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	if err := p.socket.SetDeadline(deadline); err != nil {
		return fmt.Errorf("%w: bound systemd connection: %w", ErrLaunchState, err)
	}
	conn, err := dbus.NewConn(p.socket, dbus.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("%w: initialize systemd peer: %w", ErrLaunchState, err)
	}
	p.conn = conn
	// A direct systemd peer uses EXTERNAL authentication and never requires a
	// bus Hello or address lookup.
	if err := conn.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(os.Geteuid()))}); err != nil {
		return fmt.Errorf("%w: authenticate systemd peer: %w", ErrLaunchState, err)
	}
	// Ensure the peer has received BEGIN before sending a method. A systemd
	// private listener can otherwise buffer the first method during auth and
	// wait indefinitely for more socket input.
	drainCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := waitSystemdAuthConsumed(drainCtx, p.socket); err != nil {
		return fmt.Errorf("%w: finish systemd peer authentication: %w", ErrLaunchState, err)
	}
	if err := p.socket.SetDeadline(time.Time{}); err != nil {
		return fmt.Errorf("%w: reset systemd socket deadline: %w", ErrLaunchState, err)
	}
	return nil
}

func waitSystemdAuthConsumed(ctx context.Context, socket *net.UnixConn) error {
	raw, err := socket.SyscallConn()
	if err != nil {
		return err
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var queued int
		var ioctlErr error
		if err := raw.Control(func(fd uintptr) {
			queued, ioctlErr = unix.IoctlGetInt(int(fd), unix.SIOCOUTQ)
		}); err != nil {
			return err
		}
		if ioctlErr != nil || queued == 0 {
			return ioctlErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (p *linuxSystemdPeer) close() {
	if p.conn != nil {
		_ = p.conn.Close()
	} else {
		_ = p.socket.Close()
	}
	if p.pidfd >= 0 {
		_ = unix.Close(p.pidfd)
	}
}

func (m *linuxSystemdManager) close() {
	if m.system != nil {
		m.system.close()
	}
	m.linuxSystemdPeer.close()
}

func (m *linuxSystemdManager) check(ctx context.Context) error {
	if !livePeerPIDFD(m.pidfd) {
		return fmt.Errorf("%w: authenticated systemd manager exited", ErrLaunchState)
	}
	if m.system != nil {
		if err := m.system.verifyUserManager(ctx, m.uid, m.pid); err != nil {
			return err
		}
	}
	start, err := m.processStart()
	if err != nil || start != m.start || !livePeerPIDFD(m.pidfd) {
		return fmt.Errorf("%w: authenticated systemd manager identity changed", ErrLaunchState)
	}
	if m.program != nil {
		if err := m.checkProgram(); err != nil {
			return err
		}
	}
	return nil
}

func readSystemdManagerProgram(pid int) (string, os.FileInfo, error) {
	process, err := openLinuxManagerPID(pid)
	if err != nil {
		return "", nil, err
	}
	defer unix.Close(process)
	programPath, err := readLinuxLink(process, "exe")
	if err != nil || path.Base(programPath) != "systemd" {
		return "", nil, fmt.Errorf("the manager is not executing systemd")
	}
	program, err := openProtectedPath(programPath, 0, false)
	if err != nil {
		return "", nil, err
	}
	defer program.Close()
	published, err := program.Stat()
	if err != nil || published.Mode().Perm()&0o111 == 0 {
		return "", nil, fmt.Errorf("the manager does not have a protected executable")
	}
	if err := verifyExecutableContinuity(process, programPath, program); err != nil {
		return "", nil, err
	}
	return programPath, published, nil
}

func (m *linuxSystemdManager) checkProgram() error {
	programPath, program, err := readSystemdManagerProgram(m.pid)
	if err != nil || programPath != m.programPath || !os.SameFile(program, m.program) || !livePeerPIDFD(m.pidfd) {
		return fmt.Errorf("%w: authenticated systemd manager executable changed", ErrLaunchState)
	}
	return nil
}

// The root-owned connection to PID 1 independently identifies the manager
// process. Ownership of the user socket and a delegated cgroup do not suffice.
func (p *linuxSystemdPeer) verifyUserManager(ctx context.Context, uid uint32, pid int) error {
	if p.pid != 1 || !livePeerPIDFD(p.pidfd) {
		return fmt.Errorf("%w: the target requires a live PID 1 system manager", ErrLaunchState)
	}
	unit := fmt.Sprintf("user@%d.service", uid)
	state, err := p.readUnit(ctx, unit)
	if err != nil {
		return fmt.Errorf("%w: read the system manager's user service: %w", ErrLaunchState, err)
	}
	if state.load != "loaded" || state.active != "active" || state.sub != "running" ||
		state.transient || state.job != 0 || state.mainPID != pid || state.execStarted == 0 ||
		state.cgroup != systemdUserService(uid) || !livePeerPIDFD(p.pidfd) {
		return fmt.Errorf("%w: system manager does not own this PID as the active target user manager", ErrLaunchState)
	}
	return nil
}

func (m *linuxSystemdManager) identity() string {
	return m.boot + "/" + strconv.Itoa(m.pid) + "/" + m.start
}

func (m *linuxSystemdManager) unitState(ctx context.Context, unit string) (systemdUnitState, error) {
	state, err := m.readUnit(ctx, unit)
	if err != nil {
		return systemdUnitState{}, err
	}
	return state, m.check(ctx)
}

func (p *linuxSystemdPeer) call(ctx context.Context, object dbus.ObjectPath, member string, args ...any) *dbus.Call {
	if err := ctx.Err(); err != nil {
		return &dbus.Call{Err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := p.socket.SetWriteDeadline(deadline); err != nil {
		return &dbus.Call{Err: err}
	}
	return p.conn.Object(systemdName, object).CallWithContext(ctx, member, 0, args...)
}

func (p *linuxSystemdPeer) properties(ctx context.Context, object dbus.ObjectPath, kind string) (map[string]dbus.Variant, error) {
	reply := p.call(ctx, object, systemdProperties+".GetAll", systemdName+"."+kind)
	if reply.Err != nil {
		return nil, reply.Err
	}
	// Read the decoded dictionary directly. Store would rebuild the Job
	// variant from its slice representation and lose the native signature.
	if len(reply.Body) == 1 {
		if properties, ok := reply.Body[0].(map[string]dbus.Variant); ok {
			return properties, nil
		}
	}
	return nil, fmt.Errorf("invalid native systemd %s property dictionary", kind)
}

func (p *linuxSystemdPeer) readUnit(ctx context.Context, unit string) (systemdUnitState, error) {
	var objPath dbus.ObjectPath
	err := p.call(ctx, systemdPath, systemdManager+".GetUnit", unit).Store(&objPath)
	if err != nil {
		var native dbus.Error
		if errors.As(err, &native) && native.Name == systemdName+".NoSuchUnit" {
			// GetUnit looks only for a loaded object. An installed, unloaded
			// unit also occupies the name and cannot be treated as absence.
			var fileState string
			err := p.call(ctx, systemdPath, systemdManager+".GetUnitFileState", unit).Store(&fileState)
			if err == nil {
				return systemdUnitState{}, fmt.Errorf("%w: native systemd unit is already configured", ErrLaunchState)
			}
			var fileError dbus.Error
			if !errors.As(err, &fileError) || fileError.Name != "org.freedesktop.DBus.Error.FileNotFound" {
				return systemdUnitState{}, fmt.Errorf("%w: inspect native systemd unit definition: %w", ErrLaunchState, err)
			}
			return systemdUnitState{id: unit, load: "not-found", active: "inactive", sub: "dead"}, nil
		}
		return systemdUnitState{}, fmt.Errorf("%w: find native systemd unit: %w", ErrLaunchState, err)
	}
	if !strings.HasPrefix(string(objPath), systemdUnitPathPrefix) {
		return systemdUnitState{}, fmt.Errorf("%w: invalid native systemd unit object", ErrLaunchState)
	}
	common, err := p.properties(ctx, objPath, "Unit")
	if err != nil {
		return systemdUnitState{}, fmt.Errorf("%w: inspect native systemd unit: %w", ErrLaunchState, err)
	}
	service, err := p.properties(ctx, objPath, "Service")
	if err != nil {
		return systemdUnitState{}, fmt.Errorf("%w: inspect native systemd service: %w", ErrLaunchState, err)
	}
	state, err := decodeSystemdUnit(common, service)
	if err != nil {
		return systemdUnitState{}, err
	}
	if state.id != unit {
		return systemdUnitState{}, fmt.Errorf("%w: unexpected native systemd unit identity", ErrLaunchState)
	}
	return state, nil
}

func decodeSystemdUnit(common, service map[string]dbus.Variant) (systemdUnitState, error) {
	var state systemdUnitState
	var invocation []byte
	var pid uint32
	var job struct {
		ID   uint32
		Path dbus.ObjectPath
	}
	// Check the wire signatures before Store. Store itself permits conversions
	// that would allow a wrongly typed native property to look valid.
	for _, property := range []struct {
		fields map[string]dbus.Variant
		name   string
		sig    string
		value  any
	}{
		{common, "Id", "s", &state.id},
		{common, "LoadState", "s", &state.load},
		{common, "ActiveState", "s", &state.active},
		{common, "SubState", "s", &state.sub},
		{common, "Transient", "b", &state.transient},
		{common, "Job", "(uo)", &job},
		{common, "InvocationID", "ay", &invocation},
		{service, "MainPID", "u", &pid},
		{service, "ExecMainStartTimestampMonotonic", "t", &state.execStarted},
		{service, "ControlGroup", "s", &state.cgroup},
		{service, "Type", "s", &state.serviceType},
		{service, "NotifyAccess", "s", &state.notifyAccess},
	} {
		field, ok := property.fields[property.name]
		if !ok || field.Signature().String() != property.sig {
			return state, fmt.Errorf("%w: invalid signature %q for native %s property", ErrLaunchState, field.Signature(), property.name)
		}
		if err := field.Store(property.value); err != nil {
			return state, fmt.Errorf("%w: invalid native %s property: %w", ErrLaunchState, property.name, err)
		}
	}
	if job.ID == 0 {
		if job.Path != "/" && job.Path != systemdJobPrefix+"0" {
			return state, fmt.Errorf("%w: invalid inactive job object", ErrLaunchState)
		}
	} else if job.Path != systemdJobPath(job.ID) {
		return state, fmt.Errorf("%w: native job number differs from object path", ErrLaunchState)
	}
	// The manager can expose a queued job before assigning an invocation ID.
	if pid > 1<<31-1 || len(invocation) != 0 && len(invocation) != 16 {
		return state, fmt.Errorf("%w: invalid native PID or invocation length", ErrLaunchState)
	}
	state.invocation = hex.EncodeToString(invocation)
	if state.invocation == strings.Repeat("0", 32) {
		state.invocation = ""
	}
	state.job, state.mainPID = job.ID, int(pid)
	return state, nil
}

func systemdJobPath(id uint32) dbus.ObjectPath {
	return dbus.ObjectPath(systemdJobPrefix + strconv.FormatUint(uint64(id), 10))
}
