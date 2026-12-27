package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func TestDoctorSSHDialBudgetScalesWithFallbacks(t *testing.T) {
	single := config.SSHDialSpec{Host: "192.0.2.10", Port: 22, DialTimeoutSec: 5}
	if got := doctorSSHDialBudget(single); got != 5*time.Second {
		t.Fatalf("single budget = %s, want 5s", got)
	}

	withFallbacks := config.SSHDialSpec{
		Host:           "192.0.2.10",
		Port:           22,
		DialTimeoutSec: 5,
		Fallbacks:      []string{"192.0.2.20", "192.0.2.30"},
	}
	if got := doctorSSHDialBudget(withFallbacks); got != 15*time.Second {
		t.Fatalf("multi budget = %s, want 15s", got)
	}

	defaulted := config.SSHDialSpec{Host: "192.0.2.10", Port: 22, Fallbacks: []string{"192.0.2.20"}}
	if got := doctorSSHDialBudget(defaulted); got != 16*time.Second {
		t.Fatalf("defaulted budget = %s, want 16s", got)
	}
}

func TestDoctorSSHFallbackReachesWorkingEndpointAfterStalledPrimary(t *testing.T) {
	home := t.TempDir()
	sshDir := filepath.Join(home, ".ssh")
	binDir := filepath.Join(home, "bin")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatalf("mkdir bin: %v", err)
	}

	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("client keygen: %v", err)
	}
	clientPEM, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	clientKeyPath := filepath.Join(sshDir, "id_ed25519")
	if err := os.WriteFile(clientKeyPath, pem.EncodeToMemory(clientPEM), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("host keygen: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}

	// 1. Silent primary listener accepts TCP but never sends an SSH banner,
	// forcing a per-attempt handshake timeout.
	stalledLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen stalled: %v", err)
	}
	defer stalledLn.Close()
	go func() {
		for {
			conn, err := stalledLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				time.Sleep(5 * time.Second)
			}(conn)
		}
	}()

	// 2. Working fallback SSH server on loopback.
	okLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ok: %v", err)
	}
	defer okLn.Close()

	var okHits atomic.Int32
	serverCfg := &ssh.ServerConfig{NoClientAuth: true}
	serverCfg.AddHostKey(hostSigner)
	go func() {
		for {
			conn, err := okLn.Accept()
			if err != nil {
				return
			}
			okHits.Add(1)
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

	stalledPort := stalledLn.Addr().(*net.TCPAddr).Port
	okPort := okLn.Addr().(*net.TCPAddr).Port

	khPath := filepath.Join(sshDir, "known_hosts")
	khLine := knownhosts.Line([]string{net.JoinHostPort("127.0.0.1", strconv.Itoa(okPort))}, hostSigner.PublicKey())
	if err := os.WriteFile(khPath, []byte(khLine+"\n"), 0o644); err != nil {
		t.Fatalf("write known_hosts: %v", err)
	}

	// Hermetic ssh -G shim so the test does not read the operator's ~/.ssh/config.
	shim := "#!/bin/sh\n" +
		"target=\"\"\n" +
		"for a in \"$@\"; do target=\"$a\"; done\n" +
		"host=\"${target#*@}\"\n" +
		"echo \"userknownhostsfile " + khPath + "\"\n" +
		"echo \"identityfile " + clientKeyPath + "\"\n" +
		"echo \"identitiesonly yes\"\n" +
		"echo \"user tester\"\n" +
		"if [ \"$host\" = \"stalled-peer\" ]; then\n" +
		"  echo \"hostname 127.0.0.1\"\n" +
		"  echo \"port " + strconv.Itoa(stalledPort) + "\"\n" +
		"else\n" +
		"  echo \"hostname 127.0.0.1\"\n" +
		"  echo \"port " + strconv.Itoa(okPort) + "\"\n" +
		"fi\n"
	if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write ssh shim: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	node := config.NodeConfig{
		Name:           "peer-fallback",
		Hostname:       "stalled-peer",
		SSHUser:        "tester",
		DialTimeoutSec: 1,
		Endpoints: []config.NodeEndpoint{
			{Name: "lan", Hostname: "stalled-peer"},
			{Name: "tailscale", Hostname: "ok-peer"},
		},
	}

	spec := node.SSHDialSpec()
	ctx, cancel := context.WithTimeout(context.Background(), doctorSSHDialBudget(spec))
	defer cancel()

	if err := doctorCheckNodeSSH(ctx, node); err != nil {
		t.Fatalf("expected doctorCheckNodeSSH to reach fallback within doctorSSHDialBudget(%s), got: %v", doctorSSHDialBudget(spec), err)
	}
	if okHits.Load() == 0 {
		t.Fatal("expected fallback SSH server to receive a connection")
	}
}
