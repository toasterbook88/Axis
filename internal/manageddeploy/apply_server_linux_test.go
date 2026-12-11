//go:build linux

package manageddeploy

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestApplyServer listens on a private temporary socket without the root
// checks of listenLinuxApply, accepting peers with peerUID. Its applier is
// nil: a request that reaches Apply panics, so every test here proves the
// server refused before Apply ran.
func newTestApplyServer(t *testing.T, peerUID uint32, frame time.Duration) (*LinuxApplyServer, string) {
	t.Helper()
	path := filepath.Join(protectedTemp(t), "apply.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return &LinuxApplyServer{listener: listener, operationTimeout: applyTimeLimit, peerUID: peerUID, frameDeadline: frame}, path
}

func sendApplyRequest(t *testing.T, path string, req Request) {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := writeApplyFrame(conn, req, applyRequestMax); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
}

func wellFormedApplyRequest() Request {
	return Request{Plan: []byte("p"), Decision: []byte("d"), Signature: make([]byte, ed25519.SignatureSize)}
}

func TestApplyServerRefusesAWrongPeerBeforeApply(t *testing.T) {
	server, path := newTestApplyServer(t, uint32(os.Geteuid())+1, applyFrameDeadline)
	sendApplyRequest(t, path, wellFormedApplyRequest())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := server.ServeNext(ctx); !errors.Is(err, errApplyTransport) || !strings.Contains(err.Error(), "peer credentials") {
		t.Fatalf("wrong peer: err = %v, want a peer refusal", err)
	}
}

func TestApplyServerRefusesAMalformedEnvelopeBeforeApply(t *testing.T) {
	server, path := newTestApplyServer(t, uint32(os.Geteuid()), applyFrameDeadline)
	bad := wellFormedApplyRequest()
	bad.Signature = bad.Signature[:ed25519.SignatureSize-1]
	sendApplyRequest(t, path, bad)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := server.ServeNext(ctx); !errors.Is(err, errApplyTransport) || !strings.Contains(err.Error(), "invalid request envelope") {
		t.Fatalf("malformed envelope: err = %v, want an envelope refusal", err)
	}
}

// A client that connects and never finishes its frame is cut off by the frame
// deadline, not by the caller's context, and the next request is served.
func TestApplyServerBoundsAStalledClientAndServesTheNext(t *testing.T) {
	server, path := newTestApplyServer(t, uint32(os.Geteuid()), 200*time.Millisecond)
	stalled, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	start := time.Now()
	err = server.ServeNext(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("stalled client: err = %v, ctx = %v; want the frame deadline to end it", err, ctx.Err())
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("stalled client held the server for %s", elapsed)
	}
	bad := wellFormedApplyRequest()
	bad.Plan = nil
	sendApplyRequest(t, path, bad)
	if err := server.ServeNext(ctx); !errors.Is(err, errApplyTransport) || !strings.Contains(err.Error(), "invalid request envelope") {
		t.Fatalf("request after a stall: err = %v, want it read and refused on its envelope", err)
	}
}
