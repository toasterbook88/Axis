//go:build linux

package manageddeploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

func TestApplyClientSendsNoBytesToWrongPeer(t *testing.T) {
	path := filepath.Join(protectedTemp(t), "peer.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := exchangeLinuxApply(t.Context(), path, Request{Plan: []byte("private-plan")}, uint32(os.Geteuid())+1); !errors.Is(err, errApplyTransport) {
		t.Fatalf("unexpected peer result: %v", err)
	}
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if data, err := io.ReadAll(peer); err != nil || len(data) != 0 {
		t.Fatalf("unrecognized peer received %d bytes, read error %v", len(data), err)
	}
}

func TestApplyRejectsMalformedFrames(t *testing.T) {
	for _, frame := range []string{`{"plan":"","plan":""}`, `{"socket":"unexpected"}`, `{"plan":""}{}`, strings.Repeat(" ", 65)} {
		var req Request
		if err := readApplyFrame(strings.NewReader(frame), 64, &req); err == nil {
			t.Fatalf("accepted invalid frame %q", frame)
		}
	}
}

func TestApplyServerKeepsPartialReceiptAfterTimeoutAndOversize(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned socket qualification requires a root test namespace or disposable guest")
	}
	for _, trial := range []string{"operation expired", "opaque error capped"} {
		t.Run(trial, func(t *testing.T) {
			t.Setenv(persist.AxisHomeEnv, t.TempDir())
			fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
			p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
			ledger, _ := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
			capacity := capacityProbe(func(ctx context.Context, _ string, _ reservation.ManagedClaim) (reservation.ManagedObservation, error) {
				if trial == "operation expired" {
					<-ctx.Done()
					return reservation.ManagedObservation{}, ctx.Err()
				}
				return reservation.ManagedObservation{}, errors.New(strings.Repeat("\x00", applyResponseMax+1))
			})
			applier, err := NewApplier(p, ledger, capacity, &testSupervisor{state: SupervisorState{NeverAccepted: true}}, fixtureLaunchInputs(fixture.target))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(protectedTemp(t), "apply.sock")
			server, err := listenLinuxApply(path, applier)
			if err != nil {
				t.Fatal(err)
			}
			defer server.Close()
			server.operationTimeout = 500 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			served := make(chan error, 1)
			go func() { served <- server.ServeNext(ctx) }()
			receipt, err := exchangeLinuxApply(ctx, path, fixture.sign(t), 0)
			if err == nil || receipt.Stage != ApplyPrepared || receipt.Prepared == nil || receipt.ReservationID != "" {
				t.Fatalf("client lost partial receipt: %+v, %v", receipt, err)
			}
			if serveErr := <-served; serveErr != nil {
				t.Fatal(serveErr)
			}
			if trial == "operation expired" && !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) ||
				trial == "opaque error capped" && !strings.HasSuffix(err.Error(), "(truncated)") {
				t.Fatalf("unexpected action failure: %q", err)
			}
		})
	}
}

func TestApplyServerRelistensOverAStaleSocket(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("root-owned socket qualification requires a root test namespace or disposable guest")
	}
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	fixture := newFixtureAt(t, models.AcceleratorCUDA, time.Now().UTC())
	p := fixture.open(t, routeCheck(func(context.Context, RouteScope) error { return nil }))
	ledger, _ := fixtureCapacity(t, fixture, models.AcceleratorCUDA)
	applier, err := NewApplier(p, ledger, capacityProbe(func(context.Context, string, reservation.ManagedClaim) (reservation.ManagedObservation, error) {
		return reservation.ManagedObservation{}, nil
	}), &testSupervisor{state: SupervisorState{NeverAccepted: true}}, fixtureLaunchInputs(fixture.target))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(protectedTemp(t), "apply.sock")
	live, err := listenLinuxApply(path, applier)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := listenLinuxApply(path, applier); err == nil {
		t.Fatal("a second server took over a live apply socket")
	}
	// An unclean exit leaves the socket file behind.
	live.listener.SetUnlinkOnClose(false)
	_ = live.listener.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("fixture did not leave a stale socket: %v", err)
	}
	next, err := listenLinuxApply(path, applier)
	if err != nil {
		t.Fatalf("restart after an unclean exit: %v", err)
	}
	if err := next.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("clean close left the socket: %v", err)
	}
}

func TestApplyClientRefusesAnEmptyPlanOrDecision(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	plan, decision := write("plan.json", []byte(`{"schema":"x"}`)), write("decision.json", []byte(`{"schema":"y"}`))
	empty := write("empty.json", []byte("\n"))
	signature := write("decision.sig", bytes.Repeat([]byte{1}, ed25519.SignatureSize))
	for _, paths := range [][2]string{{empty, decision}, {plan, empty}} {
		if _, err := readApplyRequest(paths[0], paths[1], signature); !errors.Is(err, ErrApproval) {
			t.Fatalf("empty input %v reached the transport: %v", paths, err)
		}
	}
	if _, err := readApplyRequest(plan, decision, signature); err != nil {
		t.Fatalf("well-formed inputs refused: %v", err)
	}
}
