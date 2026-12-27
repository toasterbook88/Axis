package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func stubSSHConfigPerHost(t *testing.T, home string, outputs map[string]string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	prev := runSSHConfigCommand
	runSSHConfigCommand = func(_ context.Context, host string, _ int, _ string) (string, error) {
		out, ok := outputs[host]
		if !ok {
			return "", fmt.Errorf("unexpected ssh -G for %q", host)
		}
		return out, nil
	}
	t.Cleanup(func() { runSSHConfigCommand = prev })
}

const proxyTestKeys = "identityfile ~/.ssh/test_key\nuserknownhostsfile ~/.ssh/known_hosts\n"

func liveProxyServer(t *testing.T) (*sshTestServer, string) {
	t.Helper()
	clientKey, clientSigner := generateTestKeyPair(t)
	_, hostSigner := generateTestKeyPair(t)
	server := startSSHTestServer(t, clientSigner.PublicKey(), hostSigner, map[string]sshCommandResponse{
		"echo hi": {stdout: "hi\n"},
	})
	t.Cleanup(server.Close)
	return server, writeSSHClientEnv(t, clientKey, hostSigner, server.Host(), server.Port())
}

func wantDirectiveError(t *testing.T, err error, host, directive string) {
	t.Helper()
	var de *UnsupportedSSHDirectiveError
	if !errors.As(err, &de) {
		t.Fatalf("Connect error = %v, want *UnsupportedSSHDirectiveError", err)
	}
	if de.Host != host || de.Directive != directive {
		t.Fatalf("directive error = %+v, want host %q directive %q", de, host, directive)
	}
	if msg := err.Error(); !strings.Contains(msg, directive) || !strings.Contains(msg, host) {
		t.Fatalf("message %q does not name %s and %s", msg, directive, host)
	}
}

func TestConnectRefusesProxyDirectives(t *testing.T) {
	for _, tc := range []struct{ line, directive string }{
		{"proxyjump jump.example.com", "ProxyJump"},
		{"proxycommand nc %h %p", "ProxyCommand"},
	} {
		t.Run(tc.directive, func(t *testing.T) {
			server, home := liveProxyServer(t)
			stubSSHConfigPerHost(t, home, map[string]string{
				"jumped": proxyTestKeys + "hostname " + server.Host() + "\n" + tc.line + "\n",
			})
			exec := NewSSHExecutor("jumped", server.Port(), "axis", 5)
			defer exec.Close()
			wantDirectiveError(t, exec.Connect(context.Background()), "jumped", tc.directive)
		})
	}
}

// Observe only TCP attempts by this Connect call. Unrelated clients can
// reach a loopback fixture, so accepting a connection cannot identify its caller.
func connectWithDialCount(exec *SSHExecutor) (int32, error) {
	var attempts atomic.Int32
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		ConnectStart: func(_, _ string) { attempts.Add(1) },
	})
	err := exec.Connect(ctx)
	return attempts.Load(), err
}

func TestConnectProxyJumpNoneStillDials(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"direct": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump none\nproxycommand none\n",
	})
	exec := NewSSHExecutor("direct", server.Port(), "axis", 5)
	defer exec.Close()
	dials, err := connectWithDialCount(exec)
	if err != nil {
		t.Fatalf("Connect with proxyjump none: %v", err)
	}
	if dials == 0 {
		t.Fatal("no TCP attempt observed for the successful direct connection")
	}
}

func TestConnectRefusedHostIsNeverDialed(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"jumped": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
	})
	exec := NewSSHExecutorWithDialTarget("jumped", server.Port(), "axis", 1, server.Host())
	defer exec.Close()
	dials, err := connectWithDialCount(exec)
	wantDirectiveError(t, err, "jumped", "ProxyJump")
	if dials != 0 {
		t.Fatalf("observed %d TCP attempts by the refused executor, want zero", dials)
	}
}

func TestConnectFallsBackPastARefusedHost(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"jumped": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
		"direct": proxyTestKeys + "hostname " + server.Host() + "\n",
	})
	exec := NewSSHExecutorFromDial("jumped", server.Port(), "axis", 5, []string{"direct"})
	defer exec.Close()
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if got := exec.ConnectedHost(); got != "direct" {
		t.Fatalf("ConnectedHost = %q, want direct", got)
	}
}

func TestConnectRefusalSurvivesALaterDialFailure(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"jumped": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
		"dead":   proxyTestKeys + "hostname 127.0.0.1\nport 1\n",
	})
	exec := NewSSHExecutorFromDial("jumped", server.Port(), "axis", 2, []string{"dead"})
	err := exec.Connect(context.Background())
	wantDirectiveError(t, err, "jumped", "ProxyJump")
	if _, ok := errors.AsType[*net.OpError](err); !ok {
		t.Fatalf("Connect error = %v, want the fallback's dial error too", err)
	}
	if strings.Index(err.Error(), "ssh dial") > strings.Index(err.Error(), "ProxyJump") {
		t.Fatalf("dial error should come first: %q", err)
	}
}

func TestUnsupportedSSHDirectiveMessage(t *testing.T) {
	msg := (&UnsupportedSSHDirectiveError{Host: "node-a", Directive: "ProxyCommand"}).Error()
	for _, want := range []string{"node-a", "ProxyCommand", "did not dial", "reach directly", "ProxyCommand none"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q lacks %q", msg, want)
		}
	}
}

func TestConnectWildcardProxyRuleAndItsOverride(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"node-a": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
		"node-b": proxyTestKeys + "hostname " + server.Host() + "\n",
	})
	refused := NewSSHExecutor("node-a", server.Port(), "axis", 5)
	wantDirectiveError(t, refused.Connect(context.Background()), "node-a", "ProxyJump")
	overridden := NewSSHExecutor("node-b", server.Port(), "axis", 5)
	defer overridden.Close()
	if err := overridden.Connect(context.Background()); err != nil {
		t.Fatalf("host with proxyjump none (omitted by ssh -G): %v", err)
	}
}

func TestConnectDialFailureSurvivesALaterRefusal(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"dead":   proxyTestKeys + "hostname 127.0.0.1\nport 1\n",
		"jumped": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
	})
	exec := NewSSHExecutorFromDial("dead", server.Port(), "axis", 2, []string{"jumped"})
	err := exec.Connect(context.Background())
	wantDirectiveError(t, err, "jumped", "ProxyJump")
	if _, ok := errors.AsType[*net.OpError](err); !ok {
		t.Fatalf("Connect error = %v, want the primary's dial error too", err)
	}
	if strings.Index(err.Error(), "ssh dial") > strings.Index(err.Error(), "ProxyJump") {
		t.Fatalf("dial error should come first: %q", err)
	}
}

func TestConnectDialsWithDefaultsWhenSSHConfigFails(t *testing.T) {
	server, home := liveProxyServer(t)
	key, err := os.ReadFile(filepath.Join(home, ".ssh", "test_key"))
	if err != nil {
		t.Fatalf("read key: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_rsa"), key, 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	prev := runSSHConfigCommand
	runSSHConfigCommand = func(context.Context, string, int, string) (string, error) {
		return "", errors.New("ssh -G: bad configuration option")
	}
	t.Cleanup(func() { runSSHConfigCommand = prev })

	exec := NewSSHExecutor(server.Host(), server.Port(), "axis", 5)
	defer exec.Close()
	if err := exec.Connect(context.Background()); err != nil {
		t.Fatalf("Connect with a failing ssh -G: %v", err)
	}
}

func TestConnectPreservesAllDialErrorsWithRefusal(t *testing.T) {
	server, home := liveProxyServer(t)
	stubSSHConfigPerHost(t, home, map[string]string{
		"dead-1": proxyTestKeys + "hostname 127.0.0.1\nport 1\n",
		"dead-3": proxyTestKeys + "hostname 127.0.0.1\nport 3\n",
		"jumped": proxyTestKeys + "hostname " + server.Host() + "\nproxyjump jump.example.com\n",
	})
	exec := NewSSHExecutorFromDial("dead-1", server.Port(), "axis", 2, []string{"jumped", "dead-3"})
	err := exec.Connect(context.Background())
	wantDirectiveError(t, err, "jumped", "ProxyJump")
	msg := err.Error()
	if !strings.Contains(msg, "127.0.0.1:1:") || !strings.Contains(msg, "127.0.0.1:3:") {
		t.Fatalf("want both dial errors (port 1 and port 3) preserved: %q", msg)
	}
	if strings.Index(msg, "127.0.0.1:3:") > strings.Index(msg, "ProxyJump") {
		t.Fatalf("dial errors should come before refusal: %q", msg)
	}
}

func TestConnectReportsTheFirstRefusal(t *testing.T) {
	stubSSHConfigPerHost(t, t.TempDir(), map[string]string{
		"jumped-a": "hostname 127.0.0.1\nproxyjump jump.example.com\n",
		"jumped-b": "hostname 127.0.0.1\nproxycommand nc %h %p\n",
	})
	exec := NewSSHExecutorFromDial("jumped-a", 22, "axis", 1, []string{"jumped-b"})
	wantDirectiveError(t, exec.Connect(context.Background()), "jumped-a", "ProxyJump")
}
