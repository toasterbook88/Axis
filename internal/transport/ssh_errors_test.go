package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func startLocalSSHServer(t *testing.T, serverCfg *ssh.ServerConfig) (string, int, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("host keygen: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}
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
				for range chans {
				}
			}(conn)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, signer
}

func setupIsolatedSSHHome(t *testing.T, knownHostsContent string) (string, string) {
	t.Helper()
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("client keygen: %v", err)
	}
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	keyPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}
	khPath := filepath.Join(sshDir, "known_hosts")
	if err := os.WriteFile(khPath, []byte(knownHostsContent), 0o644); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}
	cfgLines := "userknownhostsfile " + khPath + "\nidentityfile " + keyPath + "\nidentitiesonly yes\n"
	return home, cfgLines
}

func TestConnectClassifiesUnknownHostKey(t *testing.T) {
	host, port, _ := startLocalSSHServer(t, &ssh.ServerConfig{NoClientAuth: true})
	home, cfgLines := setupIsolatedSSHHome(t, "")
	stubSSHConfigPerHost(t, home, map[string]string{
		host: cfgLines + "hostname " + host + "\nport " + strconv.Itoa(port) + "\n",
	})

	exec := NewSSHExecutor(host, port, "tester", 2)
	defer exec.Close()

	err := exec.Connect(context.Background())
	if err == nil {
		t.Fatal("expected unknown host key error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "unknown host key (") {
		t.Fatalf("expected leading 'unknown host key', got: %s", msg)
	}
	if !strings.Contains(msg, "remediation:") || !strings.Contains(msg, "known_hosts") {
		t.Fatalf("expected known_hosts remediation hint, got: %s", msg)
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) != 0 {
		t.Fatalf("expected wrapped *knownhosts.KeyError with empty Want, got: %v", err)
	}
}

func TestConnectClassifiesHostKeyMismatch(t *testing.T) {
	host, port, _ := startLocalSSHServer(t, &ssh.ServerConfig{NoClientAuth: true})
	_, wrongPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("wrong keygen: %v", err)
	}
	wrongSigner, err := ssh.NewSignerFromKey(wrongPriv)
	if err != nil {
		t.Fatalf("wrong signer: %v", err)
	}
	kh := knownhosts.Line([]string{net.JoinHostPort(host, strconv.Itoa(port))}, wrongSigner.PublicKey()) + "\n"
	home, cfgLines := setupIsolatedSSHHome(t, kh)
	stubSSHConfigPerHost(t, home, map[string]string{
		host: cfgLines + "hostname " + host + "\nport " + strconv.Itoa(port) + "\n",
	})

	exec := NewSSHExecutor(host, port, "tester", 2)
	defer exec.Close()

	err = exec.Connect(context.Background())
	if err == nil {
		t.Fatal("expected host key mismatch error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "host key mismatch (") {
		t.Fatalf("expected leading 'host key mismatch', got: %s", msg)
	}
	if !strings.Contains(msg, "remediation:") || !strings.Contains(msg, "ssh-keygen -R") {
		t.Fatalf("expected mismatch remediation hint, got: %s", msg)
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		t.Fatalf("expected wrapped *knownhosts.KeyError with Want, got: %v", err)
	}
}

func TestConnectClassifiesAuthRejected(t *testing.T) {
	host, port, hostSigner := startLocalSSHServer(t, &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, errors.New("key rejected")
		},
	})
	kh := knownhosts.Line([]string{net.JoinHostPort(host, strconv.Itoa(port))}, hostSigner.PublicKey()) + "\n"
	home, cfgLines := setupIsolatedSSHHome(t, kh)
	stubSSHConfigPerHost(t, home, map[string]string{
		host: cfgLines + "hostname " + host + "\nport " + strconv.Itoa(port) + "\n",
	})

	exec := NewSSHExecutor(host, port, "tester", 2)
	defer exec.Close()

	err := exec.Connect(context.Background())
	if err == nil {
		t.Fatal("expected auth rejected error")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "auth rejected (") {
		t.Fatalf("expected leading 'auth rejected', got: %s", msg)
	}
	if !strings.Contains(msg, "remediation:") || !strings.Contains(msg, "authorized_keys") {
		t.Fatalf("expected authorized_keys remediation hint, got: %s", msg)
	}
}

func TestConnectPreservesPerAddressErrorsAcrossFallbacks(t *testing.T) {
	host, port, _ := startLocalSSHServer(t, &ssh.ServerConfig{NoClientAuth: true})
	home, cfgLines := setupIsolatedSSHHome(t, "")

	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen closed: %v", err)
	}
	closedPort := closedLn.Addr().(*net.TCPAddr).Port
	_ = closedLn.Close()

	stubSSHConfigPerHost(t, home, map[string]string{
		"primary-unknown": cfgLines + "hostname " + host + "\nport " + strconv.Itoa(port) + "\n",
		"fallback-dead":   cfgLines + "hostname 127.0.0.1\nport " + strconv.Itoa(closedPort) + "\n",
	})

	exec := NewSSHExecutorFromDial("primary-unknown", 22, "tester", 2, []string{"fallback-dead"})
	defer exec.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = exec.Connect(ctx)
	if err == nil {
		t.Fatal("expected combined dial error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "unknown host key") {
		t.Fatalf("expected first address's unknown host key error to be preserved, got: %s", msg)
	}
	if !strings.Contains(msg, net.JoinHostPort("127.0.0.1", strconv.Itoa(closedPort))) {
		t.Fatalf("expected fallback address error to be preserved, got: %s", msg)
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) {
		t.Fatalf("expected errors.As to match *knownhosts.KeyError through multiDialError, got: %v", err)
	}
}
