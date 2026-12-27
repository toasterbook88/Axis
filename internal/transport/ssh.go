// Package transport is STABLE — SSH command execution layer with host-key verification.
// It is part of the stable operator path.
package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/toasterbook88/axis/internal/procutil"
)

// runSSHConfigCommand passes -F $HOME/.ssh/config only when $HOME is not the
// passwd home: ssh finds its user config through the passwd entry, and -F
// keeps config and keys from the same home but hides the system-wide
// ssh_config. Without -F, OpenSSH also permission-checks the config files, so
// a failed run is retried once with -F to keep today's result.
var runSSHConfigCommand = func(ctx context.Context, host string, port int, user string) (string, error) {
	base := []string{"-G"}
	if port > 0 {
		base = append(base, "-p", strconv.Itoa(port))
	}
	if user != "" {
		base = append(base, "-l", user)
	}
	home, _ := os.UserHomeDir()
	configPath := ""
	if home != "" {
		if p := filepath.Join(home, ".ssh", "config"); fileExists(p) {
			configPath = p
		}
	}
	run := func(withF bool) (string, error) {
		args := append([]string(nil), base...)
		if withF {
			args = append(args, "-F", configPath)
		}
		out, err := procutil.CommandContext(ctx, "ssh", append(args, host)...).Output()
		if err != nil {
			return "", err
		}
		return string(out), nil
	}

	if configPath == "" {
		return run(false)
	}
	if !homeIsPasswdHome(home) {
		return run(true)
	}
	out, err := run(false)
	if err == nil {
		return out, nil
	}
	slog.Warn("transport: ssh -G without -F failed; retrying with -F, so the system-wide ssh_config is not read",
		"host", host, "error", err)
	return run(true)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type resolvedSSHConfig struct {
	IdentityFiles        []string
	IdentitiesOnly       bool
	UserKnownHostsFiles  []string
	GlobalKnownHostsFile []string
	Hostname             string
	User                 string
	HostKeyAlias         string
	HostKeyAlgorithms    []string
	Port                 int
	ProxyJump            string
	ProxyCommand         string
}

// sshConfigLease owns the short-lived resources needed to authenticate one
// SSH handshake. Agent-backed signers retain the agent client, so its socket
// must remain open until ssh.NewClientConn finishes authentication. It is not
// needed for the lifetime of the established SSH connection.
type sshConfigLease struct {
	config    *ssh.ClientConfig
	agentConn net.Conn
}

func (l *sshConfigLease) Close() error {
	if l == nil || l.agentConn == nil {
		return nil
	}
	err := l.agentConn.Close()
	l.agentConn = nil
	return err
}

type probeRemoteAddr string

func (a probeRemoteAddr) Network() string { return "tcp" }
func (a probeRemoteAddr) String() string  { return string(a) }

var (
	hostKeyProbeOnce sync.Once
	hostKeyProbeKey  ssh.PublicKey
	hostKeyProbeErr  error
)

// Executor abstracts command execution on a target node.
// This is the seam where axisd-based collection will later plug in.
// StdinRemoteExecutor is implemented by executors that can feed stdin to the
// remote process, enabling large payload delivery without inflating the
// command string (MAX_ARG_STRLEN).
type StdinRemoteExecutor interface {
	RunWithStdin(ctx context.Context, cmd string, stdin []byte) (stdout string, err error)
}

// MaxContextInlineBytes is the largest execution-context payload (post-base64)
// that may ride in the command string. Above this, delivery switches to SSH
// stdin. Budget: 131072 MAX_ARG_STRLEN minus base64 expansion (4/3) headroom
// and shell overhead.
const MaxContextInlineBytes = 90 * 1024

type Executor interface {
	Connect(ctx context.Context) error
	Run(ctx context.Context, cmd string) (stdout string, err error)
	// RunWithStdin feeds stdin to the remote process. Used for large payloads
	// that cannot ride in the command string (MAX_ARG_STRLEN). Executors that
	// do not support it fall back to chunked command delivery.
	RunWithStdin(ctx context.Context, cmd string, stdin []byte) (stdout string, err error)
	Close() error
}

// SSHExecutor executes commands on a remote node via SSH.
// This is the current remote transport mechanism.
type SSHExecutor struct {
	Host               string
	Port               int
	User               string
	TimeoutSec         int
	ResolvedDialTarget string
	// DialFallbacks are alternate hostnames tried if the primary Host dial fails.
	DialFallbacks      []string
	mu                 sync.RWMutex
	client             *ssh.Client
	handshakeLatencyMs int64
}

// NewSSHExecutor creates an SSH executor for a remote node.
func NewSSHExecutor(host string, port int, user string, timeoutSec int) *SSHExecutor {
	return &SSHExecutor{Host: host, Port: port, User: user, TimeoutSec: timeoutSec}
}

// SetDialFallbacks configures alternate dial hostnames (e.g. Tailscale after LAN).
// Hosts must be logical seed values (SSH Host aliases or explicit IPs), not the
// already-resolved HostName from a prior ssh -G of the primary alias.
func (e *SSHExecutor) SetDialFallbacks(hosts []string) {
	if e == nil {
		return
	}
	e.DialFallbacks = append([]string(nil), hosts...)
}

// NewSSHExecutorFromDial builds an executor with primary host and optional fallbacks.
func NewSSHExecutorFromDial(host string, port int, user string, dialTimeoutSec int, fallbacks []string) *SSHExecutor {
	exec := NewSSHExecutor(host, port, user, dialTimeoutSec)
	if len(fallbacks) > 0 {
		exec.SetDialFallbacks(fallbacks)
	}
	return exec
}

// ConnectedHost returns the logical host currently bound to this executor.
// After a successful Connect via a dial fallback, this is the host that worked.
func (e *SSHExecutor) ConnectedHost() string {
	if e == nil {
		return ""
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.Host
}

// NewSSHExecutorWithDialTarget creates an SSH executor with a specific IP override.
func NewSSHExecutorWithDialTarget(host string, port int, user string, timeoutSec int, resolvedDialTarget string) *SSHExecutor {
	return &SSHExecutor{
		Host:               host,
		Port:               port,
		User:               user,
		TimeoutSec:         timeoutSec,
		ResolvedDialTarget: resolvedDialTarget,
	}
}

// HandshakeLatencyMs returns the measured duration of the SSH connection and handshake.
func (e *SSHExecutor) HandshakeLatencyMs() int64 {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.handshakeLatencyMs
}

// Connect establishes the SSH client connection.
func (e *SSHExecutor) Connect(ctx context.Context) error {
	e.mu.Lock()
	if e.client != nil {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	resolved := e.resolveSSHConfig(ctx)
	hostKeyAddr := net.JoinHostPort(resolvedHostKeyName(resolved, e.Host), strconv.Itoa(resolvedPort(resolved, e.Port)))

	// Dial/handshake budget is TimeoutSec (EffectiveDialTimeout), never the full
	// parent collect context alone — otherwise a stalled handshake burns the
	// entire fact-collection window and blocks endpoint fallback.
	dialTimeout := time.Duration(e.TimeoutSec) * time.Second
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}

	dialer := net.Dialer{Timeout: dialTimeout}

	// handshakeDeadline = min(now+dialTimeout, ctx.Deadline if set).
	handshakeDeadline := func() time.Time {
		d := time.Now().Add(dialTimeout)
		if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(d) {
			return ctxDeadline
		}
		return d
	}

	// tryDial uses dialAddr for TCP and the current hostKeyAddr/config for crypto.
	tryDial := func(dialAddr string, hkAddr string, cfg *ssh.ClientConfig, hkName string, hkPort int) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, int64, error) {
		start := time.Now()
		// Cap dial context by dial timeout so one bad endpoint cannot exhaust collect budget.
		dialCtx, dialCancel := context.WithTimeout(ctx, dialTimeout)
		defer dialCancel()
		conn, err := dialer.DialContext(dialCtx, "tcp", dialAddr)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, nil, 0, ctxErr
			}
			if dialCtx.Err() != nil {
				return nil, nil, nil, 0, fmt.Errorf("ssh dial %s: %w", dialAddr, context.DeadlineExceeded)
			}
			return nil, nil, nil, 0, fmt.Errorf("ssh dial %s: %w", dialAddr, err)
		}

		if err := conn.SetDeadline(handshakeDeadline()); err != nil {
			conn.Close()
			return nil, nil, nil, 0, fmt.Errorf("ssh set deadline %s: %w", dialAddr, err)
		}

		sshConn, chans, reqs, err := ssh.NewClientConn(conn, hkAddr, cfg)
		if err != nil {
			conn.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, nil, 0, ctxErr
			}
			if handshakeDeadlineExceeded(ctx, err) || errors.Is(err, os.ErrDeadlineExceeded) {
				return nil, nil, nil, 0, fmt.Errorf("ssh handshake %s: %w", dialAddr, context.DeadlineExceeded)
			}
			if cause, hint := classifyHandshakeError(err, hkName, hkPort); cause != "" {
				return nil, nil, nil, 0, fmt.Errorf("%s (%s): %w; remediation: %s", cause, dialAddr, err, hint)
			}
			return nil, nil, nil, 0, fmt.Errorf("ssh dial %s: %w", dialAddr, err)
		}

		// Clear deadline after handshake
		if err := conn.SetDeadline(time.Time{}); err != nil {
			conn.Close()
			return nil, nil, nil, 0, fmt.Errorf("ssh clear deadline %s: %w", dialAddr, err)
		}

		return sshConn, chans, reqs, time.Since(start).Milliseconds(), nil
	}

	// tryDialWithConfig scopes the SSH-agent connection to exactly one
	// synchronous handshake attempt. NewClientConn returns only after client
	// authentication completes, so the agent is no longer needed afterward.
	tryDialWithConfig := func(dialAddr string, resolved resolvedSSHConfig, hkAddr string, hkName string, hkPort int) (ssh.Conn, <-chan ssh.NewChannel, <-chan *ssh.Request, int64, error) {
		lease, err := e.sshConfig(resolved, hkAddr)
		if err != nil {
			return nil, nil, nil, 0, fmt.Errorf("ssh config: %w", err)
		}
		defer lease.Close()

		lease.config.Timeout = dialTimeout
		return tryDial(dialAddr, hkAddr, lease.config, hkName, hkPort)
	}

	var sshConn ssh.Conn
	var chans <-chan ssh.NewChannel
	var reqs <-chan *ssh.Request
	var handshakeLatencyMs int64
	var err error

	// 1. Try the dynamic fast-path (ResolvedDialTarget) first
	if e.ResolvedDialTarget != "" && unsupportedDirective(resolved, e.Host) == nil {
		dialAddr := net.JoinHostPort(e.ResolvedDialTarget, strconv.Itoa(resolvedPort(resolved, e.Port)))
		sshConn, chans, reqs, handshakeLatencyMs, err = tryDialWithConfig(
			dialAddr, resolved, hostKeyAddr,
			resolvedHostKeyName(resolved, e.Host), resolvedPort(resolved, e.Port),
		)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			// Fast-path failed (e.g. DPI firewall blocked SSH handshake on a fast TCP link).
			// We swallow the error and fall back to the logical OS resolution.
			sshConn = nil
		}
	}

	// 2. Logical primary host, then optional dial fallbacks (LAN → Tailscale).
	// Candidates are logical seed/alias names so ssh -G keeps HostKeyAlias,
	// IdentityFile, User, and Port from the operator's SSH config.
	if sshConn == nil {
		candidates := []string{e.Host}
		candidates = append(candidates, e.DialFallbacks...)
		var dialErrs []error
		var refusal error
		for i, hostCand := range candidates {
			hostCand = strings.TrimSpace(hostCand)
			if hostCand == "" {
				continue
			}
			candResolved := resolved
			if i > 0 || hostCand != e.Host {
				// Primary already resolved as `resolved`; only re-resolve true alternates.
				if hostCand != e.Host {
					candResolved = e.resolveSSHConfigForHost(ctx, hostCand)
				}
			}
			if err := unsupportedDirective(candResolved, hostCand); err != nil {
				if refusal == nil {
					refusal = err
				}
				continue
			}
			dialHost := resolvedDialHost(candResolved, hostCand)
			logicalAddr := net.JoinHostPort(dialHost, strconv.Itoa(resolvedPort(candResolved, e.Port)))
			hkName := resolvedHostKeyName(candResolved, hostCand)
			hkPort := resolvedPort(candResolved, e.Port)
			hkAddr := net.JoinHostPort(hkName, strconv.Itoa(hkPort))
			sshConn, chans, reqs, handshakeLatencyMs, err = tryDialWithConfig(logicalAddr, candResolved, hkAddr, hkName, hkPort)
			if err == nil {
				e.mu.Lock()
				e.Host = hostCand
				e.mu.Unlock()
				dialErrs = nil
				break
			}
			dialErrs = append(dialErrs, err)
			sshConn = nil
		}
		if sshConn == nil {
			allErrs := make([]error, 0, len(dialErrs)+1)
			allErrs = append(allErrs, dialErrs...)
			if refusal != nil {
				allErrs = append(allErrs, refusal)
			}
			if len(allErrs) == 1 {
				return allErrs[0]
			}
			if len(allErrs) > 1 {
				return multiDialError{errs: allErrs}
			}
			return fmt.Errorf("ssh dial: no dial targets")
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client != nil {
		sshConn.Close()
		return nil
	}
	e.client = ssh.NewClient(sshConn, chans, reqs)
	e.handshakeLatencyMs = handshakeLatencyMs

	return nil
}

// Close terminates the SSH client connection.
func (e *SSHExecutor) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.client != nil {
		err := e.client.Close()
		e.client = nil
		return err
	}
	return nil
}

// newSession opens an SSH session while honoring ctx cancellation/deadlines.
// golang.org/x/crypto/ssh's Client.NewSession has no context parameter and can
// block indefinitely if a remote sshd stops answering after the handshake.
func (e *SSHExecutor) newSession(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		sess *ssh.Session
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		sess, err := client.NewSession()
		ch <- result{sess: sess, err: err}
	}()

	select {
	case res := <-ch:
		if ctxErr := ctx.Err(); ctxErr != nil {
			if res.sess != nil {
				_ = res.sess.Close()
			}
			return nil, ctxErr
		}
		if res.err != nil {
			return nil, fmt.Errorf("ssh session: %w", res.err)
		}
		return res.sess, nil
	case <-ctx.Done():
		_ = e.Close()
		_ = client.Close()
		res := <-ch
		if res.sess != nil {
			_ = res.sess.Close()
		}
		return nil, ctx.Err()
	}
}

// RunWithStdin executes a command via SSH, feeding stdin to the remote process.
// Used to deliver large payloads (execution context) without inflating the
// command string: ssh passes cmd to the remote shell as ONE argv element, and
// Linux MAX_ARG_STRLEN (131072) applies to that whole string — payloads over
// ~90KB fail execve with E2BIG ("Argument list too long") on some shells (fish).
func (e *SSHExecutor) RunWithStdin(ctx context.Context, cmd string, stdin []byte) (string, error) {
	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client == nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.Connect(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", err
		}
		e.mu.RLock()
		client = e.client
		e.mu.RUnlock()
	}
	if client == nil {
		return "", fmt.Errorf("ssh client not connected")
	}

	session, err := e.newSession(ctx, client)
	if err != nil {
		return "", err
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr
	session.Stdin = bytes.NewReader(stdin)

	done := make(chan error, 1)
	go func() {
		done <- session.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		return "", ctx.Err()
	case err := <-done:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return stdout.String(), err
	}
}

// Run executes a command via SSH and returns stdout.
func (e *SSHExecutor) Run(ctx context.Context, cmd string) (string, error) {
	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client == nil {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := e.Connect(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return "", ctxErr
			}
			return "", err
		}
		e.mu.RLock()
		client = e.client
		e.mu.RUnlock()
	}
	if client == nil {
		return "", fmt.Errorf("ssh client not connected")
	}

	session, err := e.newSession(ctx, client)
	if err != nil {
		return "", err
	}
	defer session.Close()

	var stdout, stderr bytes.Buffer
	session.Stdout = &stdout
	session.Stderr = &stderr

	done := make(chan error, 1)
	go func() {
		// Intentional remote execution boundary: this transport forwards cmd
		// to the remote SSH session. Callers must ensure cmd is trusted and
		// correctly quoted or escaped for the remote shell context.
		// codeql[go/command-injection]
		done <- session.Run(cmd)
	}()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGKILL)
		return "", ctx.Err()
	case err := <-done:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		if err != nil {
			return stdout.String(), fmt.Errorf("ssh run %q on %s: %w (stderr: %s)",
				cmd, e.Host, err, stderr.String())
		}
		return stdout.String(), nil
	}
}

// closingWriter gates writes to a caller-provided io.Writer so Stream can
// guarantee no background SSH copy goroutine touches the writer after Stream
// returns on cancellation.
type closingWriter struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func newClosingWriter(w io.Writer) *closingWriter {
	if w == nil {
		return nil
	}
	return &closingWriter{w: w}
}

func (cw *closingWriter) Write(p []byte) (int, error) {
	cw.mu.Lock()
	defer cw.mu.Unlock()
	if cw.closed {
		return 0, io.ErrClosedPipe
	}
	return cw.w.Write(p)
}

func (cw *closingWriter) Close() {
	if cw == nil {
		return
	}
	cw.mu.Lock()
	cw.closed = true
	cw.mu.Unlock()
}

// Stream runs a command with realtime output to the provided writers.
// Used for long-running tasks. Same SSH setup as Run().
func (e *SSHExecutor) Stream(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client == nil {
		if err := e.Connect(ctx); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		e.mu.RLock()
		client = e.client
		e.mu.RUnlock()
	}
	if client == nil {
		return fmt.Errorf("ssh client not connected")
	}

	session, err := e.newSession(ctx, client)
	if err != nil {
		return err
	}
	defer session.Close()

	stdoutW := newClosingWriter(stdout)
	stderrW := newClosingWriter(stderr)
	defer stdoutW.Close()
	defer stderrW.Close()
	if stdoutW != nil {
		session.Stdout = stdoutW
	}
	if stderrW != nil {
		session.Stderr = stderrW
	}

	done := make(chan error, 1)
	go func() {
		// Intentional remote execution boundary: this transport forwards cmd
		// to the remote SSH session. Callers must ensure cmd is trusted and
		// correctly quoted or escaped for the remote shell context.
		// codeql[go/command-injection]
		done <- session.Run(cmd)
	}()

	select {
	case err = <-done:
	case <-ctx.Done():
		// A remote child that still holds stdout keeps the channel open after
		// the shell exits, so Run would block past the deadline. Send SIGKILL
		// asynchronously so a stalled peer cannot block session.Close(), then
		// wait up to procutil.WaitDelay for the copy goroutines to drain before
		// detaching the caller's writers.
		sigDone := make(chan struct{})
		go func() {
			_ = session.Signal(ssh.SIGKILL)
			close(sigDone)
		}()
		select {
		case <-sigDone:
		case <-time.After(procutil.WaitDelay / 2):
		}
		_ = session.Close()
		select {
		case <-done:
		case <-time.After(procutil.WaitDelay):
		}
		stdoutW.Close()
		stderrW.Close()
		return ctx.Err()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		return fmt.Errorf("ssh stream %q on %s: %w", cmd, e.Host, err)
	}
	return err
}

// ForwardLocal listens on a local port and forwards connections to a remote port on the host.
// If localPort is 0, it dynamically binds to a random free local port.
// Returns the bound local port, a cancellation function to stop forwarding, and any error.
func (e *SSHExecutor) ForwardLocal(ctx context.Context, localPort, remotePort int) (int, func(), error) {
	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client == nil {
		if err := e.Connect(ctx); err != nil {
			return 0, nil, err
		}
		e.mu.RLock()
		client = e.client
		e.mu.RUnlock()
	}
	if client == nil {
		return 0, nil, fmt.Errorf("ssh client not connected")
	}

	localAddr := fmt.Sprintf("127.0.0.1:%d", localPort)
	listener, err := net.Listen("tcp", localAddr)
	if err != nil && localPort != 0 {
		// Try to bind dynamically
		fallbackListener, fallbackErr := net.Listen("tcp", "127.0.0.1:0")
		if fallbackErr == nil {
			boundPort := fallbackListener.Addr().(*net.TCPAddr).Port
			fmt.Fprintf(os.Stderr, "[AXIS] Warning: Local port %d is already in use. Bound dynamically to 127.0.0.1:%d instead.\n", localPort, boundPort)
			listener = fallbackListener
			err = nil
		}
	}
	if err != nil {
		return 0, nil, fmt.Errorf("local listen failed: %w", err)
	}

	boundPort := listener.Addr().(*net.TCPAddr).Port

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var acceptWg sync.WaitGroup

	acceptWg.Go(func() {
		<-ctx.Done()
		_ = listener.Close()
	})

	acceptWg.Go(func() {
		defer listener.Close()
		for {
			localConn, err := listener.Accept()
			if err != nil {
				select {
				case <-ctx.Done():
					return // closed intentionally
				default:
					return
				}
			}

			wg.Go(func() {
				e.handleForwardConnection(ctx, localConn, remotePort)
			})
		}
	})

	closeFn := func() {
		cancel()
		_ = listener.Close()
		acceptWg.Wait()
		wg.Wait()
	}

	return boundPort, closeFn, nil
}

func (e *SSHExecutor) handleForwardConnection(ctx context.Context, localConn net.Conn, remotePort int) {
	defer localConn.Close()

	e.mu.RLock()
	client := e.client
	e.mu.RUnlock()
	if client == nil {
		fmt.Fprintf(os.Stderr, "ssh port-forward remote dial failed: client not connected\n")
		return
	}

	remoteAddr := fmt.Sprintf("127.0.0.1:%d", remotePort)
	remoteConn, err := client.Dial("tcp", remoteAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ssh port-forward remote dial failed to %s: %v\n", remoteAddr, err)
		return
	}
	defer remoteConn.Close()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remoteConn, localConn)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(localConn, remoteConn)
		done <- struct{}{}
	}()

	select {
	case <-ctx.Done():
	case <-done:
	}
}

func handshakeDeadlineExceeded(ctx context.Context, err error) bool {
	if ctx == nil || err == nil {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Now().Before(deadline) {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type multiDialError struct {
	errs []error
}

func (m multiDialError) Error() string {
	parts := make([]string, 0, len(m.errs))
	for _, err := range m.errs {
		if err != nil {
			parts = append(parts, err.Error())
		}
	}
	return strings.Join(parts, "; ")
}

func (m multiDialError) Unwrap() []error {
	return m.errs
}

func classifyHandshakeError(err error, host string, port int) (string, string) {
	if err == nil || host == "" || port <= 0 {
		return "", ""
	}

	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		if len(keyErr.Want) > 0 {
			return "host key mismatch", fmt.Sprintf("known_hosts key mismatch for [%s]:%d; verify host identity and refresh the known_hosts entry (for example: ssh-keygen -R '[%s]:%d')", host, port, host, port)
		}
		return "unknown host key", fmt.Sprintf("add the verified host key for [%s]:%d to known_hosts (for example: ssh-keyscan -p %d %s >> ~/.ssh/known_hosts)", host, port, port, host)
	}

	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "knownhosts: key mismatch") {
		return "host key mismatch", fmt.Sprintf("known_hosts key mismatch for [%s]:%d; verify host identity and refresh the known_hosts entry (for example: ssh-keygen -R '[%s]:%d')", host, port, host, port)
	}
	if strings.Contains(lower, "knownhosts: key is unknown") {
		return "unknown host key", fmt.Sprintf("add the verified host key for [%s]:%d to known_hosts (for example: ssh-keyscan -p %d %s >> ~/.ssh/known_hosts)", host, port, port, host)
	}
	if strings.Contains(lower, "unable to authenticate") {
		return "auth rejected", fmt.Sprintf("verify ssh_user and install this host's public key in authorized_keys on %s", host)
	}

	return "", ""
}

func (e *SSHExecutor) sshConfig(resolved resolvedSSHConfig, hostKeyAddr string) (*sshConfigLease, error) {
	lease := &sshConfigLease{}
	var signers []ssh.Signer
	home, _ := os.UserHomeDir()

	// When IdentitiesOnly yes is set, skip SSH agent and default key names
	// to match OpenSSH behavior: only offer explicitly configured identity files.
	if !resolved.IdentitiesOnly {
		// Try SSH agent first
		if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
			if conn, err := net.Dial("unix", sock); err == nil {
				if agentSigners, err := agent.NewClient(conn).Signers(); err == nil {
					signers = append(signers, agentSigners...)
					if len(agentSigners) > 0 {
						lease.agentConn = conn
					} else {
						_ = conn.Close()
					}
				} else {
					_ = conn.Close()
				}
			}
		}
	}

	for _, keyPath := range signerPaths(home, resolved) {
		data, err := os.ReadFile(keyPath)
		if err != nil {
			continue
		}
		signer, err := ssh.ParsePrivateKey(data)
		if err != nil {
			continue
		}
		signers = append(signers, signer)
	}

	if len(signers) == 0 {
		_ = lease.Close()
		return nil, fmt.Errorf("no SSH keys or agent available")
	}

	// SSH Host Key verification is MANDATORY.
	// Users MUST populate their ~/.ssh/known_hosts for security.
	knownHostsPaths, err := existingKnownHostsPaths(
		home,
		resolved,
		resolvedHostKeyName(resolved, e.Host),
		resolvedPort(resolved, e.Port),
	)
	if err != nil {
		_ = lease.Close()
		return nil, err
	}

	hostKeyCallback, err := knownhosts.New(knownHostsPaths...)
	if err != nil {
		_ = lease.Close()
		return nil, fmt.Errorf("failed to load known_hosts: %w", err)
	}

	hostKeyAlgorithms := preferredHostKeyAlgorithms(resolved, knownHostsPaths, hostKeyAddr)
	user := strings.TrimSpace(resolved.User)
	if user == "" {
		user = e.User
	}

	lease.config = &ssh.ClientConfig{
		User:              user,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(signers...)},
		HostKeyCallback:   hostKeyCallback,
		HostKeyAlgorithms: hostKeyAlgorithms,
		Timeout:           time.Duration(e.TimeoutSec) * time.Second,
	}
	return lease, nil
}

func (e *SSHExecutor) resolveSSHConfig(ctx context.Context) resolvedSSHConfig {
	return e.resolveSSHConfigForHost(ctx, e.Host)
}

func (e *SSHExecutor) resolveSSHConfigForHost(ctx context.Context, host string) resolvedSSHConfig {
	output, err := runSSHConfigCommand(ctx, host, e.Port, e.User)
	if err != nil {
		slog.Warn("transport: ssh -G failed; using built-in defaults", "host", host, "error", err)
		return resolvedSSHConfig{}
	}
	return parseSSHConfigDump(output)
}

func parseSSHConfigDump(output string) resolvedSSHConfig {
	var resolved resolvedSSHConfig

	for rawLine := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(strings.TrimSpace(rawLine))
		if len(fields) < 2 {
			continue
		}

		key := strings.ToLower(fields[0])
		values := fields[1:]

		switch key {
		case "hostname":
			resolved.Hostname = values[0]
		case "user":
			resolved.User = values[0]
		case "port":
			if port, err := strconv.Atoi(values[0]); err == nil && port > 0 {
				resolved.Port = port
			}
		case "hostkeyalias":
			resolved.HostKeyAlias = values[0]
		case "proxyjump":
			resolved.ProxyJump = unlessNone(strings.Join(values, " "))
		case "proxycommand":
			resolved.ProxyCommand = unlessNone(strings.Join(values, " "))
		case "hostkeyalgorithms":
			resolved.HostKeyAlgorithms = appendAlgorithmValues(resolved.HostKeyAlgorithms, values...)
		case "identityfile":
			resolved.IdentityFiles = append(resolved.IdentityFiles, values...)
		case "identitiesonly":
			if len(values) > 0 && strings.ToLower(values[0]) == "yes" {
				resolved.IdentitiesOnly = true
			}
		case "userknownhostsfile":
			resolved.UserKnownHostsFiles = append(resolved.UserKnownHostsFiles, values...)
		case "globalknownhostsfile":
			resolved.GlobalKnownHostsFile = append(resolved.GlobalKnownHostsFile, values...)
		}
	}

	return resolved
}

func signerPaths(home string, resolved resolvedSSHConfig) []string {
	paths := make([]string, 0, len(resolved.IdentityFiles)+3)
	for _, path := range resolved.IdentityFiles {
		paths = append(paths, normalizedSSHPath(home, path))
	}
	if !resolved.IdentitiesOnly {
		for _, name := range []string{"id_ed25519", "id_rsa", "id_ecdsa"} {
			paths = append(paths, filepath.Join(home, ".ssh", name))
		}
	}
	return uniqueNonEmptyPaths(paths)
}

func existingKnownHostsPaths(home string, resolved resolvedSSHConfig, host string, port int) ([]string, error) {
	candidates := make([]string, 0, len(resolved.UserKnownHostsFiles)+len(resolved.GlobalKnownHostsFile)+1)
	for _, path := range resolved.UserKnownHostsFiles {
		candidates = append(candidates, normalizedSSHPath(home, path))
	}
	for _, path := range resolved.GlobalKnownHostsFile {
		candidates = append(candidates, normalizedSSHPath(home, path))
	}
	if len(candidates) == 0 {
		candidates = append(candidates, filepath.Join(home, ".ssh", "known_hosts"))
	}

	candidates = uniqueNonEmptyPaths(candidates)
	existing := make([]string, 0, len(candidates))
	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			existing = append(existing, path)
		}
	}
	if len(existing) > 0 {
		return existing, nil
	}

	if len(candidates) == 0 {
		return nil, fmt.Errorf("no known_hosts paths available")
	}
	first := candidates[0]
	return nil, fmt.Errorf("%s not found. To trust a host, run: ssh-keyscan -p %d %s >> %s", first, port, host, first)
}

func normalizedSSHPath(home, path string) string {
	path = strings.TrimSpace(path)
	if path == "" || strings.EqualFold(path, "none") {
		return ""
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

func uniqueNonEmptyPaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		out = append(out, path)
	}
	return out
}

func appendAlgorithmValues(existing []string, values ...string) []string {
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			existing = append(existing, part)
		}
	}
	return existing
}

func unlessNone(value string) string {
	if strings.EqualFold(value, "none") {
		return ""
	}
	return value
}

// SSHTarget is what `ssh -G` resolves a host to. Transport dials Hostname and
// Port as User, and checks known_hosts under HostKeyAlias when it is set. It
// refuses a host whose config sets ProxyJump or ProxyCommand
// (UnsupportedSSHDirectiveError); they are reported so callers can tell when
// the operator's ssh would reach a different machine. It resolves through
// runSSHConfigCommand, so it reads the system-wide ssh_config exactly when
// transport does.
type SSHTarget struct {
	Hostname     string
	Port         int
	User         string
	HostKeyAlias string
	ProxyJump    string
	ProxyCommand string
}

// ResolveSSHTarget runs `ssh -G` for host with port and user, as transport does
// before dialing. Unlike transport, it returns the command's error instead of
// falling back to defaults.
func ResolveSSHTarget(ctx context.Context, host string, port int, user string) (SSHTarget, error) {
	output, err := runSSHConfigCommand(ctx, host, port, user)
	if err != nil {
		return SSHTarget{}, err
	}
	resolved := parseSSHConfigDump(output)
	return SSHTarget{
		Hostname:     resolved.Hostname,
		Port:         resolved.Port,
		User:         resolved.User,
		HostKeyAlias: resolved.HostKeyAlias,
		ProxyJump:    resolved.ProxyJump,
		ProxyCommand: resolved.ProxyCommand,
	}, nil
}

// UnsupportedSSHDirectiveError reports that the operator's SSH config routes
// Host through a directive the in-process client does not implement. Connect
// returns it without dialing, so the node is never reached around that route.
// Only directives ssh -G reports are seen. The system-wide ssh_config is not
// read when $HOME differs from the /etc/passwd home, when the uid has no
// /etc/passwd entry, or when OpenSSH rejects a config file's permissions
// (runSSHConfigCommand then uses -F ~/.ssh/config).
type UnsupportedSSHDirectiveError struct {
	Host      string
	Directive string
}

func (e *UnsupportedSSHDirectiveError) Error() string {
	return fmt.Sprintf("ssh %s: SSH config sets %s, which Axis transport does not support, so Axis did not dial it; "+
		"point the node's hostname or an endpoint at an address Axis can reach directly, and if the directive "+
		"comes from a wildcard Host block, add \"%s none\" in a more specific Host block placed before it",
		e.Host, e.Directive, e.Directive)
}

func unsupportedDirective(resolved resolvedSSHConfig, host string) error {
	switch {
	case resolved.ProxyJump != "":
		return &UnsupportedSSHDirectiveError{Host: host, Directive: "ProxyJump"}
	case resolved.ProxyCommand != "":
		return &UnsupportedSSHDirectiveError{Host: host, Directive: "ProxyCommand"}
	}
	return nil
}

func resolvedDialHost(resolved resolvedSSHConfig, fallback string) string {
	if host := strings.TrimSpace(resolved.Hostname); host != "" {
		return host
	}
	return fallback
}

func resolvedHostKeyName(resolved resolvedSSHConfig, fallback string) string {
	if alias := strings.TrimSpace(resolved.HostKeyAlias); alias != "" {
		return alias
	}
	return resolvedDialHost(resolved, fallback)
}

func resolvedPort(resolved resolvedSSHConfig, fallback int) int {
	if resolved.Port > 0 {
		return resolved.Port
	}
	return fallback
}

func preferredHostKeyAlgorithms(resolved resolvedSSHConfig, knownHostsPaths []string, hostKeyAddr string) []string {
	if explicit := uniqueNonEmptyPaths(resolved.HostKeyAlgorithms); len(explicit) > 0 {
		return explicit
	}
	return knownHostKeyAlgorithms(knownHostsPaths, hostKeyAddr)
}

func knownHostKeyAlgorithms(paths []string, hostKeyAddr string) []string {
	if len(paths) == 0 || strings.TrimSpace(hostKeyAddr) == "" {
		return nil
	}
	callback, err := knownhosts.New(paths...)
	if err != nil {
		return nil
	}
	probeKey, err := hostKeyProbePublicKey()
	if err != nil {
		return nil
	}

	err = callback(hostKeyAddr, probeRemoteAddr(hostKeyAddr), probeKey)
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		return nil
	}

	var algorithms []string
	for _, known := range keyErr.Want {
		algorithms = append(algorithms, expandHostKeyAlgorithm(known.Key.Type())...)
	}
	return uniqueNonEmptyPaths(algorithms)
}

func expandHostKeyAlgorithm(algo string) []string {
	switch algo {
	case ssh.KeyAlgoRSA:
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	default:
		return []string{algo}
	}
}

func hostKeyProbePublicKey() (ssh.PublicKey, error) {
	hostKeyProbeOnce.Do(func() {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			hostKeyProbeErr = err
			return
		}
		hostKeyProbeKey, hostKeyProbeErr = ssh.NewPublicKey(pub)
	})
	return hostKeyProbeKey, hostKeyProbeErr
}
