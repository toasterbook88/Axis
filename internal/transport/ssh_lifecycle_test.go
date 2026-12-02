package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type sshCommandResponse struct {
	stdout     string
	stderr     string
	exitStatus uint32
	delay      time.Duration
	// holdOpen keeps the channel open after exit-status, as sshd does while
	// a background child of the remote shell still holds stdout.
	holdOpen bool
	// streamUntilClose keeps writing stdout bytes while the channel is held open,
	// exercising concurrent copy-goroutine writes on cancellation.
	streamUntilClose bool
	// blockSignal withholds the SSH reply to a "signal" channel request until
	// the channel closes, simulating a stalled or blackholed peer.
	blockSignal bool
}

type sshTestServer struct {
	listener net.Listener
	config   *ssh.ServerConfig
	done     chan struct{}
}

func TestSSHExecutorConnectRunClose(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"echo hi": {stdout: "hi\n"},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	if exec.client == nil {
		t.Fatal("expected ssh client after connect")
	}
	if exec.HandshakeLatencyMs() <= 0 {
		t.Fatalf("expected positive handshake latency, got %d", exec.HandshakeLatencyMs())
	}

	out, err := exec.Run(context.Background(), "echo hi")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if out != "hi\n" {
		t.Fatalf("unexpected stdout: %q", out)
	}

	if err := exec.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if exec.client != nil {
		t.Fatal("expected client to be nil after close")
	}
	if err := exec.Close(); err != nil {
		t.Fatalf("second close should be harmless, got %v", err)
	}
}

func TestSSHExecutorRunIncludesStderrOnFailure(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"fail": {stdout: "partial\n", stderr: "boom\n", exitStatus: 17},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	out, err := exec.Run(context.Background(), "fail")
	if err == nil {
		t.Fatal("expected run failure")
	}
	if out != "partial\n" {
		t.Fatalf("unexpected partial stdout: %q", out)
	}
	if got := err.Error(); !bytes.Contains([]byte(got), []byte("stderr: boom")) {
		t.Fatalf("expected stderr in error, got %v", err)
	}
}

func TestSSHExecutorRunHonorsContextCancellation(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"sleep": {delay: 300 * time.Millisecond},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, err := exec.Run(ctx, "sleep"); err == nil {
		t.Fatal("expected context cancellation")
	} else if err != context.DeadlineExceeded {
		t.Fatalf("expected deadline exceeded, got %v", err)
	}
}

func TestSSHExecutorStreamWritesOutput(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"stream": {stdout: "hello\n", stderr: "warn\n"},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	var stdout, stderr bytes.Buffer
	if err := exec.Stream(context.Background(), "stream", &stdout, &stderr); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if stdout.String() != "hello\n" {
		t.Fatalf("unexpected stdout: %q", stdout.String())
	}
	if stderr.String() != "warn\n" {
		t.Fatalf("unexpected stderr: %q", stderr.String())
	}
}

// A remote background child holding stdout keeps the channel open after the
// shell exits; Stream must still return when its context ends.
func TestSSHExecutorStreamHonorsContextWhileChannelHeldOpen(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"background": {stdout: "parent-done\n", holdOpen: true},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	var stdout safeBuffer
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- exec.Stream(ctx, "background", &stdout, io.Discard) }()
	select {
	case err := <-done:
		if err != context.DeadlineExceeded {
			t.Fatalf("Stream = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Stream returned %s after a 300ms deadline", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream still blocked 3s after a 300ms deadline while the remote channel stayed open")
	}
	if !strings.Contains(stdout.String(), "parent-done") {
		t.Fatalf("stdout = %q, want the output written before the deadline", stdout.String())
	}
}

// Stream must detach caller-provided writers before returning on cancellation so
// an unsynchronized bytes.Buffer cannot race with background SSH copy goroutines.
func TestSSHExecutorStreamCallerBufferNoRaceOnCancel(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"noisy": {stdout: "first-chunk\n", holdOpen: true, streamUntilClose: true},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	err := exec.Stream(ctx, "noisy", &stdout, &stderr)
	if err != context.DeadlineExceeded {
		t.Fatalf("Stream = %v, want context.DeadlineExceeded", err)
	}
	// Read immediately without external locking — under -race, any late write
	// from the session's copy goroutine triggers the race detector.
	if !strings.Contains(stdout.String(), "first-chunk") {
		t.Fatalf("stdout = %q, want initial chunk written before deadline", stdout.String())
	}
	_ = stderr.String()
}

// A peer that stalls on the "signal" request must not block session.Close() past
// the context deadline.
func TestSSHExecutorStreamHonorsContextWhenSignalBlocks(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"stalled-signal": {stdout: "started\n", holdOpen: true, blockSignal: true},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	var stdout bytes.Buffer
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- exec.Stream(ctx, "stalled-signal", &stdout, io.Discard) }()
	select {
	case err := <-done:
		if err != context.DeadlineExceeded {
			t.Fatalf("Stream = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("Stream returned %s after a 200ms deadline with blocked signal", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stream blocked past 3s when peer ignored SSH signal request")
	}
	if !strings.Contains(stdout.String(), "started") {
		t.Fatalf("stdout = %q, want output written before deadline", stdout.String())
	}
}

// safeBuffer is a bytes.Buffer safe for the session's copy goroutine and the test.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSSHExecutorStreamWrapsFailureWithCommandAndHost(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"fail": {stderr: "boom\n", exitStatus: 23},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	var stdout, stderr bytes.Buffer
	err := exec.Stream(context.Background(), "fail", &stdout, &stderr)
	if err == nil {
		t.Fatal("expected stream failure")
	}
	if !strings.Contains(err.Error(), "ssh stream \"fail\" on "+server.Host()) {
		t.Fatalf("expected wrapped stream error with command and host, got %q", err.Error())
	}
	if !strings.Contains(err.Error(), "status 23") {
		t.Fatalf("expected upstream ssh exit status in error, got %q", err.Error())
	}
	if stderr.String() != "boom\n" {
		t.Fatalf("expected stderr writer to receive remote stderr, got %q", stderr.String())
	}
}

func TestSSHExecutorStreamReturnsCanceledContextBeforeConnect(t *testing.T) {
	exec := NewSSHExecutor("127.0.0.1", 1, "axis", 5)
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	defer cancel()

	start := time.Now()
	err := exec.Stream(ctx, "sleep", &stdout, &stderr)
	if err == nil {
		t.Fatal("expected stream cancellation")
	}
	if err != context.Canceled {
		t.Fatalf("expected context canceled, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 100*time.Millisecond {
		t.Fatalf("expected prompt cancel return, got %s", elapsed)
	}
}

func TestSSHExecutorConnectFailsOnDial(t *testing.T) {
	exec := NewSSHExecutor("127.0.0.1", 1, "axis", 1)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if err := exec.Connect(ctx); err == nil {
		t.Fatal("expected connect failure")
	}
}

func TestSSHExecutorConnectReportsHostKeyMismatchRemediation(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, serverHostSigner := generateTestKeyPair(t)
	_, staleHostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), serverHostSigner, map[string]sshCommandResponse{
		"echo hi": {stdout: "hi\n"},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, staleHostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	err := exec.Connect(context.Background())
	if err == nil {
		t.Fatal("expected host key mismatch")
	}

	msg := err.Error()
	if !strings.Contains(msg, "known_hosts key mismatch") {
		t.Fatalf("expected known_hosts mismatch guidance, got %q", msg)
	}
	if !strings.Contains(msg, "remediation:") {
		t.Fatalf("expected remediation guidance in error, got %q", msg)
	}
	target := fmt.Sprintf("[%s]:%d", server.Host(), server.Port())
	if !strings.Contains(msg, target) {
		t.Fatalf("expected host target %q in remediation, got %q", target, msg)
	}
	if !strings.Contains(msg, "ssh-keygen -R") {
		t.Fatalf("expected ssh-keygen hint in remediation, got %q", msg)
	}
}

func TestSSHExecutorConnectUsesResolvedHostnameAndHostKeyAlias(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"echo hi": {stdout: "hi\n"},
	})
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, "cluster-node", server.Port())
	restore := stubSSHConfigEnvWithOutput(t, home, fmt.Sprintf(
		"identityfile ~/.ssh/test_key\nuserknownhostsfile ~/.ssh/known_hosts\nhostname %s\nhostkeyalias cluster-node\n",
		server.Host(),
	))
	defer restore()

	exec := NewSSHExecutor("mesh-alias", server.Port(), "axis", 5)
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("connect with resolved hostname + hostkeyalias: %v", err)
	}
}

func startSSHTestServer(t testing.TB, authorized ssh.PublicKey, hostSigner ssh.Signer, responses map[string]sshCommandResponse) *sshTestServer {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	config := &ssh.ServerConfig{
		NoClientAuth: false,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("unauthorized key for %s", conn.User())
		},
	}
	config.AddHostKey(hostSigner)

	server := &sshTestServer{
		listener: listener,
		config:   config,
		done:     make(chan struct{}),
	}

	go func() {
		defer close(server.done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSHConn(conn, config, responses)
		}
	}()

	return server
}

func serveSSHConn(conn net.Conn, config *ssh.ServerConfig, responses map[string]sshCommandResponse) {
	sshConn, chans, reqs, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() == "direct-tcpip" {
			channel, requests, err := newChannel.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(requests)
			go func(ch ssh.Channel) {
				defer ch.Close()
				_, _ = io.Copy(ch, ch)
			}(channel)
			continue
		}

		if newChannel.ChannelType() != "session" {
			newChannel.Reject(ssh.UnknownChannelType, "unsupported channel type")
			continue
		}

		channel, requests, err := newChannel.Accept()
		if err != nil {
			continue
		}
		go func(ch ssh.Channel, in <-chan *ssh.Request) {
			defer ch.Close()
			for req := range in {
				switch req.Type {
				case "exec":
					var payload struct {
						Command string
					}
					if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
						req.Reply(false, nil)
						return
					}
					req.Reply(true, nil)
					resp := responses[payload.Command]
					if resp.delay > 0 {
						time.Sleep(resp.delay)
					}
					if resp.stdout != "" {
						_, _ = ch.Write([]byte(resp.stdout))
					}
					if resp.stderr != "" {
						_, _ = ch.Stderr().Write([]byte(resp.stderr))
					}
					_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: resp.exitStatus}))
					if resp.holdOpen {
						stopStream := make(chan struct{})
						if resp.streamUntilClose {
							go func() {
								ticker := time.NewTicker(2 * time.Millisecond)
								defer ticker.Stop()
								for {
									select {
									case <-stopStream:
										return
									case <-ticker.C:
										if _, err := ch.Write([]byte("streaming-chunk\n")); err != nil {
											return
										}
										if _, err := ch.Stderr().Write([]byte("stderr-chunk\n")); err != nil {
											return
										}
									}
								}
							}()
						}
						for heldReq := range in {
							if heldReq.Type == "signal" {
								if !resp.blockSignal {
									heldReq.Reply(true, nil)
								}
								continue
							}
							heldReq.Reply(false, nil)
						}
						close(stopStream)
					}
					return
				case "signal":
					req.Reply(true, nil)
				default:
					req.Reply(false, nil)
				}
			}
		}(channel, requests)
	}
}

func (s *sshTestServer) Close() {
	if s == nil {
		return
	}
	_ = s.listener.Close()
	<-s.done
}

func (s *sshTestServer) Host() string {
	host, _, _ := net.SplitHostPort(s.listener.Addr().String())
	return host
}

func (s *sshTestServer) Port() int {
	_, portStr, _ := net.SplitHostPort(s.listener.Addr().String())
	port, _ := net.LookupPort("tcp", portStr)
	return port
}

func generateTestKeyPair(t testing.TB) (*rsa.PrivateKey, ssh.Signer) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatalf("new signer: %v", err)
	}
	return key, signer
}

func writeSSHClientEnv(t testing.TB, clientKey *rsa.PrivateKey, hostSigner ssh.Signer, host string, port int) string {
	t.Helper()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o755); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}

	keyPath := filepath.Join(sshDir, "test_key")
	block := &pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(clientKey),
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	knownHostsPath := filepath.Join(sshDir, "known_hosts")
	line := knownhosts.Line([]string{fmt.Sprintf("[%s]:%d", host, port)}, hostSigner.PublicKey())
	if err := os.WriteFile(knownHostsPath, []byte(line+"\n"), 0o644); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	return home
}

func stubSSHConfigEnv(t testing.TB, home string) func() {
	t.Helper()

	prevHome := os.Getenv("HOME")
	prevSock := os.Getenv("SSH_AUTH_SOCK")
	prevRunner := runSSHConfigCommand

	if err := os.Setenv("HOME", home); err != nil {
		t.Fatalf("set HOME: %v", err)
	}
	if err := os.Unsetenv("SSH_AUTH_SOCK"); err != nil {
		t.Fatalf("unset SSH_AUTH_SOCK: %v", err)
	}
	runSSHConfigCommand = func(ctx context.Context, host string, port int, user string) (string, error) {
		return "identityfile ~/.ssh/test_key\nuserknownhostsfile ~/.ssh/known_hosts\n", nil
	}

	return func() {
		runSSHConfigCommand = prevRunner
		_ = os.Setenv("HOME", prevHome)
		if prevSock == "" {
			_ = os.Unsetenv("SSH_AUTH_SOCK")
		} else {
			_ = os.Setenv("SSH_AUTH_SOCK", prevSock)
		}
	}
}

func stubSSHConfigEnvWithOutput(t testing.TB, home, output string) func() {
	t.Helper()

	prevHome := os.Getenv("HOME")
	prevSock := os.Getenv("SSH_AUTH_SOCK")
	prevRunner := runSSHConfigCommand

	if err := os.Setenv("HOME", home); err != nil {
		t.Fatalf("set HOME: %v", err)
	}
	if err := os.Unsetenv("SSH_AUTH_SOCK"); err != nil {
		t.Fatalf("unset SSH_AUTH_SOCK: %v", err)
	}
	runSSHConfigCommand = func(ctx context.Context, host string, port int, user string) (string, error) {
		return output, nil
	}

	return func() {
		runSSHConfigCommand = prevRunner
		_ = os.Setenv("HOME", prevHome)
		if prevSock == "" {
			_ = os.Unsetenv("SSH_AUTH_SOCK")
		} else {
			_ = os.Setenv("SSH_AUTH_SOCK", prevSock)
		}
	}
}

func TestSSHExecutorPortForwarding(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, nil)
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer exec.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	localPort, stopForward, err := exec.ForwardLocal(ctx, 0, 9999)
	if err != nil {
		t.Fatalf("ForwardLocal failed: %v", err)
	}
	defer stopForward()

	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", localPort), 2*time.Second)
	if err != nil {
		t.Fatalf("failed to dial local port %d: %v", localPort, err)
	}
	defer conn.Close()

	payload := []byte("hello port forwarding!")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("failed to write payload: %v", err)
	}

	buf := make([]byte, len(payload))
	_, err = io.ReadFull(conn, buf)
	if err != nil {
		t.Fatalf("failed to read echoed payload: %v", err)
	}

	if string(buf) != string(payload) {
		t.Fatalf("expected echoed %q, got %q", string(payload), string(buf))
	}

	stopForward()

	conn2, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", localPort), 200*time.Millisecond)
	if err == nil {
		conn2.Close()
		t.Fatalf("expected dial to fail after stopForward")
	}
}

func TestSSHExecutorPortForwardingCollision(t *testing.T) {
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)

	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, nil)
	defer server.Close()

	home := writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
	restore := stubSSHConfigEnv(t, home)
	defer restore()

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer exec.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Occupy a local port first
	occupiedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to bind occupied port: %v", err)
	}
	defer occupiedListener.Close()

	_, occupiedPortStr, _ := net.SplitHostPort(occupiedListener.Addr().String())
	occupiedPort, _ := strconv.Atoi(occupiedPortStr)

	// Attempt to forward on the occupied port, should fall back dynamically
	boundPort, stopForward, err := exec.ForwardLocal(ctx, occupiedPort, 9999)
	if err != nil {
		t.Fatalf("ForwardLocal failed: %v", err)
	}
	defer stopForward()

	if boundPort == occupiedPort {
		t.Fatalf("expected boundPort to be different from occupiedPort %d, but got %d", occupiedPort, boundPort)
	}
	if boundPort <= 0 {
		t.Fatalf("expected positive boundPort, got %d", boundPort)
	}

	// Make sure the port forward is functional by dialing the new port
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", boundPort), 2*time.Second)
	if err != nil {
		t.Fatalf("failed to dial local port %d: %v", boundPort, err)
	}
	conn.Close()
}
