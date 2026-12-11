//go:build linux

package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const (
	linuxApplySocket   = "/run/axis-managed/control/apply.sock"
	applyRequestMax    = (maxPlanBytes+maxApproval+ed25519.SignatureSize+8)*4/3 + 256
	applyResponseMax   = 2 * maxApproval
	applyTimeLimit     = 2 * time.Minute
	applyFrameDeadline = 5 * time.Second
	applyErrorMax      = 2048
)

var errApplyTransport = errors.New("protected apply transport unavailable")

type linuxApplyResult struct {
	Receipt *ApplyReceipt `json:"receipt,omitempty"`
	Error   string        `json:"error,omitempty"`
}

// SubmitLinuxApply reads the raw signed material and submits it to the local
// service. No process environment or flags select an alternate controller.
func SubmitLinuxApply(ctx context.Context, planPath, decisionPath, signaturePath string) (ApplyReceipt, error) {
	if err := verifyLinuxApplySocket(linuxApplySocket); err != nil {
		return ApplyReceipt{}, err
	}
	request, err := readApplyRequest(planPath, decisionPath, signaturePath)
	if err != nil {
		return ApplyReceipt{}, err
	}
	return exchangeLinuxApply(ctx, linuxApplySocket, request, 0)
}

func readApplyRequest(planPath, decisionPath, signaturePath string) (Request, error) {
	plan, err := readBoundedInput(planPath, maxPlanBytes)
	if err != nil {
		return Request{}, fmt.Errorf("read engine plan: %w", err)
	}
	decision, err := readBoundedInput(decisionPath, maxApproval)
	if err != nil {
		return Request{}, fmt.Errorf("read approval decision: %w", err)
	}
	signature, err := readBoundedInput(signaturePath, ed25519.SignatureSize)
	if err != nil {
		return Request{}, fmt.Errorf("read detached approval signature: %w", err)
	}
	if len(signature) != ed25519.SignatureSize {
		return Request{}, fmt.Errorf("%w: expected a raw detached Ed25519 signature", ErrApproval)
	}
	return Request{Plan: plan, Decision: decision, Signature: signature}, nil
}

func exchangeLinuxApply(ctx context.Context, path string, request Request, owner uint32) (ApplyReceipt, error) {
	ctx, cancel := context.WithTimeout(ctx, applyTimeLimit+3*applyFrameDeadline)
	defer cancel()
	deadline, _ := ctx.Deadline()
	conn, err := (&net.Dialer{Timeout: applyFrameDeadline}).DialContext(ctx, "unix", path)
	if err != nil {
		return ApplyReceipt{}, fmt.Errorf("%w: connect to local controller: %w", errApplyTransport, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	unixConn := conn.(*net.UnixConn)
	if err := verifyApplyPeer(unixConn, owner); err != nil {
		return ApplyReceipt{}, err
	}
	if err := unixConn.SetWriteDeadline(applyDeadline(ctx, applyFrameDeadline)); err != nil {
		return ApplyReceipt{}, err
	}
	if err := writeApplyFrame(unixConn, request, applyRequestMax); err != nil {
		return ApplyReceipt{}, err
	}
	if err := unixConn.CloseWrite(); err != nil {
		return ApplyReceipt{}, err
	}
	if err := unixConn.SetReadDeadline(deadline); err != nil {
		return ApplyReceipt{}, err
	}
	var result linuxApplyResult
	if err := readApplyFrame(unixConn, applyResponseMax, &result); err != nil {
		return ApplyReceipt{}, fmt.Errorf("%w: read result; exact replay can reconcile: %w", errApplyTransport, err)
	}
	return result.receiptFor(request)
}

// Only return progress that belongs to the submitted decision. An operator
// may use a partial receipt to reconcile a lost reply or a stopped operation.
func (r linuxApplyResult) receiptFor(request Request) (ApplyReceipt, error) {
	invalid := fmt.Errorf("%w: inconsistent controller receipt", errApplyTransport)
	if r.Receipt == nil {
		if r.Error != "" {
			return ApplyReceipt{}, errors.New(r.Error)
		}
		return ApplyReceipt{}, invalid
	}
	receipt := *r.Receipt
	v, err := decodeApplyRequest(request)
	if err != nil || receipt.Prepared == nil {
		return ApplyReceipt{}, invalid
	}
	d, prepared := v.decision, *receipt.Prepared
	if d.Target.Supervisor != models.SupervisorSystemdSystem || *d.ExpectedGeneration != 0 ||
		prepared.DecisionHash != digest(request.Decision) || prepared.DeploymentID != d.DeploymentID ||
		prepared.OperationID != d.OperationID || prepared.Generation != *d.ExpectedGeneration+1 ||
		prepared.ClaimedAt.Before(d.IssuedAt) || !prepared.ClaimedAt.Before(d.ExpiresAt) {
		return ApplyReceipt{}, invalid
	}
	owner := reservation.ManagedOwner{OperationID: d.OperationID, DeploymentID: d.DeploymentID,
		Generation: prepared.Generation, DecisionSHA256: prepared.DecisionHash}
	switch receipt.Stage {
	case ApplyPrepared:
		if receipt.ReservationID != "" || receipt.Invocation != nil {
			return ApplyReceipt{}, invalid
		}
	case ApplyReserved, ApplyStartPending:
		if receipt.ReservationID != owner.ReservationID() || receipt.Invocation != nil {
			return ApplyReceipt{}, invalid
		}
	case ApplyStarted:
		if r.Error != "" || receipt.ReservationID != owner.ReservationID() ||
			!receipt.Invocation.matchesManifest(launchKey(d, prepared), v.manifest) {
			return ApplyReceipt{}, invalid
		}
		return receipt, nil
	default:
		return ApplyReceipt{}, invalid
	}
	if r.Error == "" {
		return ApplyReceipt{}, invalid
	}
	return receipt, errors.New(r.Error)
}

// LinuxApplyServer is hosted by the protected target service. The child
// activation broker must run independently and outlive individual requests.
type LinuxApplyServer struct {
	listener         *net.UnixListener
	applier          *Applier
	operationTimeout time.Duration
	// peerUID is the only client uid served: 0 (root) in the service.
	peerUID uint32
	// frameDeadline bounds reading a request and writing its result.
	frameDeadline time.Duration
}

func NewLinuxApplyServer(applier *Applier) (*LinuxApplyServer, error) {
	return listenLinuxApply(linuxApplySocket, applier)
}

func listenLinuxApply(path string, applier *Applier) (*LinuxApplyServer, error) {
	if os.Geteuid() != 0 || applier == nil || applier.preparer == nil || applier.preparer.target.Supervisor != models.SupervisorSystemdSystem {
		return nil, errApplyTransport
	}
	if err := verifyLinuxApplyParent(path); err != nil {
		return nil, err
	}
	if err := removeStaleSocket(path, 0); err != nil {
		return nil, fmt.Errorf("%w: %w", errApplyTransport, err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("%w: listen: %w", errApplyTransport, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("%w: protect socket: %w", errApplyTransport, err)
	}
	return &LinuxApplyServer{listener: listener, applier: applier, operationTimeout: applyTimeLimit, frameDeadline: applyFrameDeadline}, nil
}

func (s *LinuxApplyServer) Close() error { return s.listener.Close() }

// ServeNext handles one request. The service serializes these calls and keeps
// accepting requests after an individual timeout, refusal, or lost result.
func (s *LinuxApplyServer) ServeNext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Waiting for a client does not spend that client's operation budget.
	if err := s.listener.SetDeadline(applyDeadline(ctx, applyAcceptWindow)); err != nil {
		return err
	}
	acceptDone := make(chan struct{})
	stopAccept := context.AfterFunc(ctx, func() {
		_ = s.listener.SetDeadline(time.Now())
		close(acceptDone)
	})
	conn, err := s.listener.AcceptUnix()
	if !stopAccept() {
		<-acceptDone
	}
	if err != nil {
		return idleAccept(ctx, err)
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := verifyApplyPeer(conn, s.peerUID); err != nil {
		return err
	}
	if err := conn.SetReadDeadline(applyDeadline(ctx, s.frameDeadline)); err != nil {
		return err
	}
	var request Request
	if err := readApplyFrame(conn, applyRequestMax, &request); err != nil {
		return err
	}
	if len(request.Plan) == 0 || len(request.Plan) > maxPlanBytes || len(request.Decision) == 0 ||
		len(request.Decision) > maxApproval || len(request.Signature) != ed25519.SignatureSize {
		return fmt.Errorf("%w: invalid request envelope", errApplyTransport)
	}
	workCtx, cancelWork := context.WithTimeout(ctx, s.operationTimeout)
	receipt, err := s.applier.Apply(workCtx, request)
	cancelWork()
	var result linuxApplyResult
	if receipt.Stage != "" {
		result.Receipt = &receipt
	}
	if err != nil {
		result.Error = err.Error()
		if len(result.Error) > applyErrorMax {
			result.Error = result.Error[:applyErrorMax] + " (truncated)"
		}
	}
	if err := conn.SetWriteDeadline(applyDeadline(ctx, s.frameDeadline)); err != nil {
		return err
	}
	return writeApplyFrame(conn, result, applyResponseMax)
}

// removeStaleSocket deletes a dead socket owned by owner. A missing path is
// the normal first start. A live listener, a different owner, a regular file,
// or a symlink is left in place and refused, because ListenUnix would either
// fail with "address already in use" or replace something this service does
// not own.
func removeStaleSocket(path string, owner uint32) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect socket: %w", err)
	}
	if !ownedSocket(info, owner) {
		return fmt.Errorf("socket path is not a socket owned by uid %d", owner)
	}
	conn, err := net.Dial("unix", path)
	if err == nil {
		_ = conn.Close()
		return fmt.Errorf("socket has a live listener")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		return fmt.Errorf("probe socket: %w", err)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	return nil
}

func verifyLinuxApplySocket(path string) error {
	if err := verifyLinuxApplyParent(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: inspect socket: %w", errApplyTransport, err)
	}
	if !ownedSocket(info, 0) || info.Mode().Perm() != 0o600 {
		return fmt.Errorf("%w: socket is not private and root-owned", errApplyTransport)
	}
	return nil
}

func verifyLinuxApplyParent(path string) error {
	if !cleanAbsolute(path) {
		return errApplyTransport
	}
	dir, err := openProtectedPath(filepath.Dir(path), 0, true)
	if err != nil {
		return fmt.Errorf("%w: verify local socket directory: %w", errApplyTransport, err)
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil {
		return fmt.Errorf("%w: stat local socket directory: %w", errApplyTransport, err)
	}
	if info.Mode().Perm() != 0o700 {
		return fmt.Errorf("%w: socket directory is not private", errApplyTransport)
	}
	return nil
}

func verifyApplyPeer(conn *net.UnixConn, owner uint32) error {
	peer, err := unixPeerCredentials(conn)
	if err != nil || peer.Uid != owner || peer.Pid <= 0 {
		return fmt.Errorf("%w: local peer credentials could not be verified", errApplyTransport)
	}
	return nil
}

// ErrIdleAccept reports an accept window that ended with no client. A service
// loop continues after it; a deadline after accept is an ordinary error.
var ErrIdleAccept = errors.New("managed control socket: no client before the accept window ended")

// applyAcceptWindow bounds one wait for an apply client. Tests shorten it.
var applyAcceptWindow = applyTimeLimit

func idleAccept(ctx context.Context, err error) error {
	// The listener deadline equals the context deadline when the context is
	// the binding limit, and Accept can time out before the context's timer
	// fires. A passed context deadline is therefore never an idle window.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return err
	}
	if ctx.Err() == nil && errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrIdleAccept, err)
	}
	return err
}

func applyDeadline(ctx context.Context, limit time.Duration) time.Time {
	frame := time.Now().Add(limit)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(frame) {
		return deadline
	}
	return frame
}

func readApplyFrame(r io.Reader, limit int, value any) error {
	data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fmt.Errorf("%w: frame exceeds size limit", errApplyTransport)
	}
	return persist.DecodeStrictJSON(data, value)
}

func writeApplyFrame(w io.Writer, value any, limit int) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fmt.Errorf("%w: frame exceeds size limit", errApplyTransport)
	}
	n, err := w.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}
