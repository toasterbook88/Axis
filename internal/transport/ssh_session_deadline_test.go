package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strconv"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// startStalledSessionSSHServer completes the SSH handshake and then intentionally
// refuses to accept or reject incoming NewChannel requests, reproducing a hung
// remote sshd that blocks Client.NewSession() indefinitely.
func startStalledSessionSSHServer(t *testing.T) (string, int, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("host keygen: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
	serverCfg := &ssh.ServerConfig{NoClientAuth: true}
	serverCfg.AddHostKey(signer)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sconn, chans, reqs, err := ssh.NewServerConn(c, serverCfg)
				if err != nil {
					return
				}
				defer sconn.Close()
				go ssh.DiscardRequests(reqs)
				// Drain channel notifications without calling Accept() or Reject()
				// so the client's NewSession() blocks until the connection closes.
				for range chans {
				}
			}(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, signer
}

func newConnectedStalledExecutor(t *testing.T) *SSHExecutor {
	t.Helper()
	host, port, hostSigner := startStalledSessionSSHServer(t)
	kh := knownhosts.Line([]string{net.JoinHostPort(host, strconv.Itoa(port))}, hostSigner.PublicKey()) + "\n"
	home, cfgLines := setupIsolatedSSHHome(t, kh)
	stubSSHConfigPerHost(t, home, map[string]string{
		host: cfgLines + "hostname " + host + "\nport " + strconv.Itoa(port) + "\n",
	})

	exec := NewSSHExecutor(host, port, "tester", 2)
	t.Cleanup(func() { _ = exec.Close() })
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	return exec
}

func TestSSHNewSessionHonorsContextDeadline(t *testing.T) {
	t.Run("Run", func(t *testing.T) {
		exec := newConnectedStalledExecutor(t)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := exec.Run(ctx, "echo hi")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Run error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Run blocked for %s past 150ms deadline", elapsed)
		}
	})

	t.Run("RunWithStdin", func(t *testing.T) {
		exec := newConnectedStalledExecutor(t)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := exec.RunWithStdin(ctx, "cat", []byte("hello"))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("RunWithStdin error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("RunWithStdin blocked for %s past 150ms deadline", elapsed)
		}
	})

	t.Run("Stream", func(t *testing.T) {
		exec := newConnectedStalledExecutor(t)
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()

		var stdout, stderr bytes.Buffer
		start := time.Now()
		err := exec.Stream(ctx, "echo hi", &stdout, &stderr)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Stream error = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Stream blocked for %s past 150ms deadline", elapsed)
		}
	})
}
