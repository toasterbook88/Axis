//go:build linux

package manageddeploy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/toasterbook88/axis/internal/persist"
)

// LinuxGuardProgram is provisioned by the protected owner. Arguments are
// derived from the accepted effect and the installed guard protocol.
type LinuxGuardProgram struct {
	Path      string
	SHA256    string
	arguments func(LaunchKey) []string
}

// LinuxActivationBroker owns the root-controlled Unix listener and the one
// method by which a native child can consume an accepted start.
type LinuxActivationBroker struct {
	listener *net.UnixListener
	path     string
	bound    unix.Stat_t
	preparer *Preparer
	observer *LinuxSystemdObserver
	guard    LinuxGuardProgram
	inputs   LaunchInputs
}

type activationRequest struct {
	EffectID string `json:"effect_id"`
}

type activationResponse struct {
	Grant *ActivationGrant `json:"grant,omitempty"`
}

func NewLinuxActivationBroker(socketPath string, preparer *Preparer, observer *LinuxSystemdObserver,
	guard LinuxGuardProgram, inputs LaunchInputs) (*LinuxActivationBroker, error) {
	if preparer == nil || observer == nil || observer.payloadGID == 0 || os.Geteuid() != 0 ||
		preparer.target != observer.history.target || !validDigest(guard.SHA256) || guard.arguments == nil {
		return nil, ErrChildActivation
	}
	if err := requireRootSocketParent(socketPath); err != nil {
		return nil, err
	}
	file, err := openProtectedPath(guard.Path, 0, false)
	if err != nil {
		return nil, fmt.Errorf("%w: installed guard: %w", ErrChildActivation, err)
	}
	_ = file.Close()
	listener, bound, err := bindActivationSocket(socketPath, 0)
	if err != nil {
		return nil, err
	}
	broker := &LinuxActivationBroker{listener: listener, path: socketPath, bound: bound, preparer: preparer, observer: observer, guard: guard, inputs: inputs}
	if err := os.Chown(socketPath, 0, int(observer.payloadGID)); err != nil {
		_ = broker.Close()
		return nil, err
	}
	if err := os.Chmod(socketPath, 0o660); err != nil {
		_ = broker.Close()
		return nil, err
	}
	return broker, nil
}

func (b *LinuxActivationBroker) Close() error {
	return closeActivationSocket(b.listener, b.path, b.bound)
}

// bindActivationSocket clears a stale socket owned by owner, binds path, and
// records the bound inode. The listener does not unlink on Close: the path is
// removed by closeActivationSocket only while it is still this socket, so a
// broker that closes after a successor bound does not orphan it.
func bindActivationSocket(path string, owner uint32) (*net.UnixListener, unix.Stat_t, error) {
	var bound unix.Stat_t
	if err := removeStaleSocket(path, owner); err != nil {
		return nil, bound, err
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, bound, err
	}
	listener.SetUnlinkOnClose(false)
	if err := unix.Lstat(path, &bound); err != nil {
		_ = listener.Close()
		return nil, bound, err
	}
	return listener, bound, nil
}

func closeActivationSocket(listener *net.UnixListener, path string, bound unix.Stat_t) error {
	err := listener.Close()
	unlinkIfSameSocket(path, bound)
	return err
}

// unlinkIfSameSocket removes path only while it still names the socket
// recorded in bound.
func unlinkIfSameSocket(path string, bound unix.Stat_t) {
	var now unix.Stat_t
	if unix.Lstat(path, &now) == nil && now.Dev == bound.Dev && now.Ino == bound.Ino {
		_ = unix.Unlink(path)
	}
}

// Broker windows. Waiting for a guard does not spend its request budget, which
// matches the guard's own 30-second client timeout. Tests shorten both.
var (
	brokerAcceptWindow  = 2 * time.Minute
	brokerRequestBudget = 30 * time.Second
)

// ServeNext handles one local request. The site service serializes these
// calls. The request carries an effect identifier and cannot provide its own
// credentials, invocation identity, command, or environment.
func (b *LinuxActivationBroker) ServeNext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.listener.SetDeadline(applyDeadline(ctx, brokerAcceptWindow)); err != nil {
		return err
	}
	conn, err := b.listener.AcceptUnix()
	if err != nil {
		return idleAccept(ctx, err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, brokerRequestBudget)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}
	peer, err := unixPeerCredentials(conn)
	if err != nil || peer.Uid != b.observer.history.target.UID || peer.Gid != b.observer.payloadGID || peer.Pid <= 1 {
		return ErrChildActivation
	}
	pidfd, err := unixPeerPIDFD(conn)
	if err != nil {
		return fmt.Errorf("%w: peer lifetime cannot be verified: %w", ErrChildActivation, err)
	}
	defer unix.Close(pidfd)
	var request activationRequest
	if err := readActivationFrame(conn, 1024, &request); err != nil || !validDigest(request.EffectID) {
		return ErrChildActivation
	}
	grant, err := b.preparer.activateChild(ctx, b.observer.history, request.EffectID, b.inputs,
		func(ctx context.Context, key LaunchKey, job NativeJob) (ActivationReceipt, error) {
			if !livePeerPIDFD(pidfd) {
				return ActivationReceipt{}, ErrChildActivation
			}
			receipt, err := b.observer.observeGuard(ctx, key, job, int(peer.Pid), b.guard)
			if err == nil && !livePeerPIDFD(pidfd) {
				return ActivationReceipt{}, ErrChildActivation
			}
			return receipt, err
		})
	if err != nil {
		_ = writeActivationFrame(conn, activationResponse{})
		return err
	}
	if !livePeerPIDFD(pidfd) {
		return ErrChildActivation
	}
	return writeActivationFrame(conn, activationResponse{Grant: &grant})
}

// RequestLinuxActivation obtains the one-shot launch projection from a
// kernel-authenticated root broker. It runs before sandboxed model execution.
func RequestLinuxActivation(ctx context.Context, socketPath, effectID string) (ActivationGrant, error) {
	var none ActivationGrant
	deadline, ok := ctx.Deadline()
	if !ok || !validDigest(effectID) {
		return none, ErrChildActivation
	}
	if err := requireRootSocketParent(socketPath); err != nil {
		return none, err
	}
	info, err := os.Lstat(socketPath)
	if err != nil || !ownedSocket(info, 0) {
		return none, ErrChildActivation
	}
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return none, err
	}
	defer conn.Close()
	peer, err := unixPeerCredentials(conn.(*net.UnixConn))
	if err != nil || peer.Uid != 0 {
		return none, ErrChildActivation
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return none, err
	}
	if err := writeActivationFrame(conn, activationRequest{EffectID: effectID}); err != nil {
		return none, err
	}
	var response activationResponse
	if err := readActivationFrame(conn, maxApproval, &response); err != nil || response.Grant == nil {
		return none, ErrChildActivation
	}
	grant := *response.Grant
	if grant.Receipt.PID != os.Getpid() || grant.Receipt.Key.EffectID != effectID ||
		grant.Receipt.Key.UID != uint32(os.Geteuid()) || !grant.Receipt.matches(grant.Dispatch.Key) ||
		!validNativeDispatch(grant.Dispatch, grant.Dispatch.Manifest.Target) || !time.Now().Before(grant.Dispatch.DispatchBefore) {
		return none, ErrChildActivation
	}
	return grant, nil
}

func requireRootSocketParent(socketPath string) error {
	if !cleanAbsolute(socketPath) {
		return ErrChildActivation
	}
	dir, err := openProtectedPath(filepath.Dir(socketPath), 0, true)
	if err != nil {
		return fmt.Errorf("%w: activation socket directory: %w", ErrChildActivation, err)
	}
	return dir.Close()
}

// removeStaleSocket unlinks a socket left at path by a broker that did not
// close cleanly (SIGKILL, OOM kill or a panic), so a restart can bind again.
// Only a socket owned by owner that refuses connections is removed; a live
// socket or any other file is refused. The
// parent directory is already verified as root-protected, so only root could
// have created it.
func removeStaleSocket(path string, owner uint32) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return fmt.Errorf("%w: activation socket: %w", ErrChildActivation, err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK || st.Uid != owner {
		return fmt.Errorf("%w: activation socket path holds a foreign file", ErrChildActivation)
	}
	// A socket that still accepts belongs to a running broker: refuse rather
	// than orphan it. Only a refused connection proves the socket is stale.
	conn, err := net.DialTimeout("unix", path, time.Second)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: activation socket is in use", ErrChildActivation)
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return fmt.Errorf("%w: activation socket state is unknown: %w", ErrChildActivation, err)
	}
	if err := unix.Unlink(path); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("%w: removing stale activation socket: %w", ErrChildActivation, err)
	}
	return nil
}

func unixPeerCredentials(conn *net.UnixConn) (*unix.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var peer *unix.Ucred
	var peerErr error
	if err := raw.Control(func(fd uintptr) { peer, peerErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED) }); err != nil {
		return nil, err
	}
	if peerErr != nil || peer == nil {
		return nil, ErrChildActivation
	}
	return peer, nil
}

func unixPeerPIDFD(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, err
	}
	var fd int
	var peerErr error
	if err := raw.Control(func(sock uintptr) { fd, peerErr = unix.GetsockoptInt(int(sock), unix.SOL_SOCKET, unix.SO_PEERPIDFD) }); err != nil {
		return -1, err
	}
	if peerErr != nil {
		return -1, peerErr
	}
	unix.CloseOnExec(fd)
	return fd, nil
}

func livePeerPIDFD(fd int) bool {
	revents, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
	return err == nil && revents == 0
}

func writeActivationFrame(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) >= maxApproval {
		return ErrChildActivation
	}
	data = append(data, '\n')
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func readActivationFrame(r io.Reader, limit int, dst any) error {
	reader := bufio.NewReaderSize(r, limit)
	data, err := reader.ReadSlice('\n')
	if err != nil {
		return err
	}
	return persist.DecodeStrictJSON(data, dst)
}

func (s *LinuxSystemdObserver) observeGuard(ctx context.Context, key LaunchKey, job NativeJob, peerPID int, guard LinuxGuardProgram) (ActivationReceipt, error) {
	var none ActivationReceipt
	manager, err := s.openManager(ctx)
	if err != nil {
		return none, err
	}
	defer manager.close()
	if manager.identity() != job.ManagerIdentity {
		return none, fmt.Errorf("%w: the pending job belongs to a different manager", ErrChildActivation)
	}
	before, err := manager.unitState(ctx, key.Unit)
	if err != nil || !before.activatingFor(key, job) || before.mainPID != peerPID {
		return none, fmt.Errorf("%w: the socket peer is not the accepted unit's current main process", ErrChildActivation)
	}
	pid, err := openLinuxPID(peerPID)
	if err != nil {
		return none, err
	}
	defer unix.Close(pid)
	stat, err := readLinuxProcessStat(pid)
	if err != nil || stat.parent != manager.pid {
		return none, fmt.Errorf("%w: the child is not owned by the verified manager", ErrChildActivation)
	}
	if err := verifyManagedLinuxProcess(pid, s.history.target, before.cgroup); err != nil {
		return none, fmt.Errorf("%w: %w", ErrChildActivation, err)
	}
	args := append([]string{guard.Path}, guard.arguments(key)...)
	if actual, err := readLinuxProcessList(pid, "cmdline"); err != nil || !slices.Equal(actual, args) {
		return none, fmt.Errorf("%w: child guard arguments differ from the installed protocol", ErrChildActivation)
	}
	engine, err := verifiedRunningExecutable(ctx, pid, guard.Path, guard.SHA256)
	if err != nil {
		return none, err
	}
	defer engine.Close()
	managerStart, err := linuxManagerIdentity(manager.pid, key.UID, before.cgroup)
	if err != nil {
		return none, err
	}
	boot, err := readLinuxBootID()
	if err != nil {
		return none, err
	}
	observed, err := manager.unitState(ctx, key.Unit)
	if err != nil || observed != before {
		return none, fmt.Errorf("%w: systemd unit changed while authorizing the child", ErrChildActivation)
	}
	if after, err := readLinuxProcessStat(pid); err != nil || after != stat {
		return none, fmt.Errorf("%w: process birth changed while authorizing the child", ErrChildActivation)
	}
	if actual, err := readLinuxProcessList(pid, "cmdline"); err != nil || !slices.Equal(actual, args) {
		return none, fmt.Errorf("%w: child arguments changed while authorizing the child", ErrChildActivation)
	}
	if err := verifyExecutableContinuity(pid, guard.Path, engine); err != nil {
		return none, err
	}
	return ActivationReceipt{Key: key, PID: peerPID, ManagerIdentity: boot + "/" + strconv.Itoa(manager.pid) + "/" + managerStart,
		InvocationID: before.invocation, ProcessStart: boot + "/" + stat.start + "/" + strconv.FormatUint(before.execStarted, 10), Cgroup: before.cgroup}, nil
}
