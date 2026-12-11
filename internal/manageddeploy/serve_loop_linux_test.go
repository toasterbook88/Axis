//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Acceptance 7: an idle accept is not logged. A deadline after accept is
// logged, and the loop continues until the listener is closed. With no
// signal, that close exits non-zero.
func TestServeLoopContinuesAfterIdleAndLogsOtherDeadline(t *testing.T) {
	var logs []string
	var calls int
	brokerClosed := make(chan struct{})
	var closeOnce sync.Once
	err := serveManagedTarget(context.Background(), managedServeListeners{
		Apply: func(context.Context) error {
			calls++
			switch calls {
			case 1:
				return ErrIdleAccept
			case 2:
				return os.ErrDeadlineExceeded
			default:
				return net.ErrClosed
			}
		},
		Broker: func(context.Context) error {
			select {
			case <-brokerClosed:
				return net.ErrClosed
			default:
				runtime.Gosched()
				return ErrIdleAccept
			}
		},
		CloseApply: func() error { return nil },
		CloseBroker: func() error {
			closeOnce.Do(func() { close(brokerClosed) })
			return nil
		},
		Log: func(step string, got error) {
			logs = append(logs, step+": "+got.Error())
		},
	})
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("error = %v, want a closed listener without a signal", err)
	}
	if calls < 3 {
		t.Fatalf("apply calls = %d, want the loop to continue after the idle accept and the deadline", calls)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "apply") || !strings.Contains(logs[0], os.ErrDeadlineExceeded.Error()) {
		t.Fatalf("logs = %v, want only the non-idle deadline", logs)
	}
}

// Acceptance 7: a refused peer is logged and the loop continues. The log names
// the step and the error, and an idle accept beside it stays out of the log.
func TestServeLoopLogsARequestErrorAndContinues(t *testing.T) {
	var logs []string
	var calls int
	brokerClosed := make(chan struct{})
	var closeOnce sync.Once
	refused := errors.New("refused peer")
	err := serveManagedTarget(context.Background(), managedServeListeners{
		Apply: func(context.Context) error {
			calls++
			switch calls {
			case 1:
				return refused
			case 2:
				return ErrIdleAccept
			default:
				return net.ErrClosed
			}
		},
		Broker: func(context.Context) error {
			select {
			case <-brokerClosed:
				return net.ErrClosed
			default:
				runtime.Gosched()
				return ErrIdleAccept
			}
		},
		CloseApply: func() error { return nil },
		CloseBroker: func() error {
			closeOnce.Do(func() { close(brokerClosed) })
			return nil
		},
		Log: func(step string, got error) {
			logs = append(logs, step+": "+got.Error())
		},
	})
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("error = %v, want the listener closing after the request error", err)
	}
	if calls < 3 {
		t.Fatalf("apply calls = %d, want the loop to continue after the request error", calls)
	}
	if len(logs) != 1 || logs[0] != "apply: refused peer" {
		t.Fatalf("logs = %v, want only the request error", logs)
	}
}

func TestHistoryActivationPendingIsScheduledUnactivatedAndInTime(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	job := &NativeJob{JobID: 7, InvocationID: "invoke", ManagerIdentity: "manager"}
	record := nativeStartRecord{
		Scheduled: job,
		Dispatch:  LaunchDispatch{DispatchBefore: now.Add(time.Minute)},
	}
	state := nativeStartFile{Effects: map[string]nativeStartRecord{"effect": record}}
	if !historyActivationPending(state, now) {
		t.Fatal("a scheduled, unactivated, in-time record was not pending")
	}
	activated := record
	activated.Activation = &ActivationReceipt{InvocationID: job.InvocationID}
	state.Effects["effect"] = activated
	if historyActivationPending(state, now) {
		t.Fatal("an activated record stayed pending")
	}
	expired := record
	expired.Dispatch.DispatchBefore = now
	state.Effects["effect"] = expired
	if historyActivationPending(state, now) {
		t.Fatal("a record whose dispatch deadline has arrived stayed pending")
	}
	unscheduled := record
	unscheduled.Scheduled = nil
	state.Effects["effect"] = unscheduled
	if historyActivationPending(state, now) {
		t.Fatal("a record with no scheduled job stayed pending")
	}
}

// Acceptance 7: a signal closes the apply listener and lets the accepted
// apply finish. The broker keeps serving while a dispatch is still pending,
// then the drain cap closes it and the process exits 0.
func TestServeLoopDrainsBrokerAfterApplyOnSignal(t *testing.T) {
	if managedBrokerDrain != 60*time.Second {
		t.Fatalf("broker drain = %s, want 60s", managedBrokerDrain)
	}
	signalCtx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	applyClosed := make(chan struct{})
	brokerClosed := make(chan struct{})
	var applyOnce, brokerOnce sync.Once
	var applyCalls atomic.Int32
	var brokerDuring atomic.Int32
	var order []string
	var orderMu sync.Mutex
	mark := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}
	now := time.Unix(0, 0)
	var waited time.Duration
	const drain = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() {
		done <- serveManagedTarget(signalCtx, managedServeListeners{
			Apply: func(ctx context.Context) error {
				if ctx.Err() != nil {
					t.Errorf("apply ServeNext received the signal context: %v", ctx.Err())
				}
				if _, limited := ctx.Deadline(); limited {
					t.Error("apply ServeNext received a deadline from the loop")
				}
				if applyCalls.Add(1) == 1 {
					close(started)
					<-release
					mark("apply-finished")
					return nil
				}
				return net.ErrClosed
			},
			Broker: func(ctx context.Context) error {
				if ctx.Err() != nil {
					t.Errorf("broker ServeNext received the signal context: %v", ctx.Err())
				}
				select {
				case <-brokerClosed:
					return net.ErrClosed
				default:
				}
				select {
				case <-applyClosed:
					brokerDuring.Add(1)
				default:
				}
				runtime.Gosched()
				return ErrIdleAccept
			},
			CloseApply: func() error {
				applyOnce.Do(func() {
					mark("close-apply")
					close(applyClosed)
				})
				return nil
			},
			CloseBroker: func() error {
				brokerOnce.Do(func() {
					mark("close-broker")
					close(brokerClosed)
				})
				return nil
			},
			Pending: func(time.Time) bool { return true },
			Now:     func() time.Time { return now },
			Sleep: func(d time.Duration) {
				deadline := time.Now().Add(2 * time.Second)
				for brokerDuring.Load() == 0 && time.Now().Before(deadline) {
					runtime.Gosched()
				}
				waited += d
				now = now.Add(d)
			},
			Drain: drain,
		})
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("apply did not start")
	}
	cancel()
	select {
	case <-applyClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("signal did not close the apply listener")
	}
	select {
	case <-brokerClosed:
		t.Fatal("broker closed before the in-flight apply finished")
	default:
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("signal shutdown returned %v, want a clean exit", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve loop did not exit after the broker drain")
	}
	if waited < drain {
		t.Fatalf("drain waited %s, want at least %s while a dispatch was pending", waited, drain)
	}
	if brokerDuring.Load() == 0 {
		t.Fatal("broker did not keep serving during the drain")
	}
	pos := map[string]int{}
	orderMu.Lock()
	recorded := append([]string(nil), order...)
	orderMu.Unlock()
	for i, step := range recorded {
		if _, ok := pos[step]; !ok {
			pos[step] = i
		}
	}
	if !(pos["close-apply"] < pos["apply-finished"] && pos["apply-finished"] < pos["close-broker"]) {
		t.Fatalf("shutdown order = %v, want close-apply then apply-finished then close-broker", recorded)
	}
}

// Review A F4: a persistent accept error backs off instead of spinning.
func TestServeLoopBacksOffOnRepeatedErrors(t *testing.T) {
	var calls, sleeps int
	var slept time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	err := runManagedAcceptLoopWith("apply", func(context.Context) error {
		calls++
		if calls == 6 {
			cancel()
			return net.ErrClosed
		}
		return &net.OpError{Op: "accept", Err: errors.New("too many open files")}
	}, ctx, func(string, error) {}, func(d time.Duration) { sleeps++; slept += d })
	if err != nil {
		t.Fatalf("closed after signal returned %v", err)
	}
	if sleeps != 5 || slept < 5*managedServeBackoffMin {
		t.Fatalf("5 errors slept %d times for %s", sleeps, slept)
	}
}
