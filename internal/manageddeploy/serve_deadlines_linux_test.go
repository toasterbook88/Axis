package manageddeploy

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func shortBrokerWindows(t *testing.T, accept, budget time.Duration) {
	t.Helper()
	oldAccept, oldBudget := brokerAcceptWindow, brokerRequestBudget
	t.Cleanup(func() { brokerAcceptWindow, brokerRequestBudget = oldAccept, oldBudget })
	brokerAcceptWindow, brokerRequestBudget = accept, budget
}

// testBroker listens on a temporary socket and accepts this process as the
// payload peer, so a request reaches the frame read without root.
func testBroker(t *testing.T) (*LinuxActivationBroker, string) {
	t.Helper()
	path := filepath.Join(protectedTemp(t), "broker.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	history := &NativeStartHistory{target: Target{UID: uint32(os.Getuid())}}
	return &LinuxActivationBroker{listener: listener, observer: &LinuxSystemdObserver{history: history,
		payloadGID: uint32(os.Getgid())}}, path
}

// Acceptance 6: an idle window is ErrIdleAccept, and a context without a
// deadline is served instead of refused.
func TestBrokerIdleAcceptIsDistinct(t *testing.T) {
	shortBrokerWindows(t, 50*time.Millisecond, time.Second)
	broker, _ := testBroker(t)
	if err := broker.ServeNext(context.Background()); !errors.Is(err, ErrIdleAccept) {
		t.Fatalf("idle broker window returned %v, want ErrIdleAccept", err)
	}
}

// Acceptance 6: a client accepted near the end of the window keeps a full
// request budget, so the broker is still reading when it sends late.
func TestBrokerRequestBudgetStartsAtAccept(t *testing.T) {
	shortBrokerWindows(t, 200*time.Millisecond, 2*time.Second)
	broker, path := testBroker(t)
	served := make(chan error, 1)
	var returned time.Time
	go func() {
		err := broker.ServeNext(context.Background())
		returned = time.Now()
		served <- err
	}()
	time.Sleep(150 * time.Millisecond)
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	time.Sleep(300 * time.Millisecond) // past the accept window
	sent := time.Now()
	if err := writeActivationFrame(conn, activationRequest{EffectID: "not-a-digest"}); err != nil {
		t.Fatalf("broker closed the request before its budget: %v", err)
	}
	err = <-served
	if !errors.Is(err, ErrChildActivation) || errors.Is(err, ErrIdleAccept) {
		t.Fatalf("unexpected result %v", err)
	}
	if returned.Before(sent) {
		t.Fatal("broker ended the accepted request at the accept window instead of its own budget")
	}
}

// Acceptance 6: the apply server reports an idle window the same way.
func TestApplyServerIdleAcceptIsDistinct(t *testing.T) {
	path := filepath.Join(protectedTemp(t), "apply.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	server := &LinuxApplyServer{listener: listener, operationTimeout: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// A context deadline is cancellation, not an idle window.
	if err := server.ServeNext(ctx); errors.Is(err, ErrIdleAccept) {
		t.Fatalf("context expiry reported as idle: %v", err)
	}
	old := applyAcceptWindow
	t.Cleanup(func() { applyAcceptWindow = old })
	applyAcceptWindow = 50 * time.Millisecond
	if err := server.ServeNext(context.Background()); !errors.Is(err, ErrIdleAccept) {
		t.Fatalf("idle apply window returned %v, want ErrIdleAccept", err)
	}
}

// lateTimerContext has a deadline that has passed while its timer has not yet
// fired, the window in which Accept can time out before ctx.Err is set.
type lateTimerContext struct {
	context.Context
	deadline time.Time
}

func (c lateTimerContext) Deadline() (time.Time, bool) { return c.deadline, true }

func TestIdleAcceptIsNotAPassedContextDeadline(t *testing.T) {
	ctx := lateTimerContext{Context: context.Background(), deadline: time.Now().Add(-time.Millisecond)}
	err := &net.OpError{Op: "accept", Err: os.ErrDeadlineExceeded}
	if errors.Is(idleAccept(ctx, err), ErrIdleAccept) {
		t.Fatal("a passed context deadline was reported as an idle accept window")
	}
	if !errors.Is(idleAccept(context.Background(), err), ErrIdleAccept) {
		t.Fatal("an accept window with no context deadline was not idle")
	}
}
