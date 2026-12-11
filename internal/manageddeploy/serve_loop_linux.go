//go:build linux

package manageddeploy

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"
)

const (
	// managedBrokerDrain is how long a signal keeps the broker serving while
	// a scheduled start has not activated and its dispatch deadline remains.
	managedBrokerDrain = 60 * time.Second
	managedDrainPoll   = 10 * time.Millisecond
	// A logged error delays the next accept, doubling to the cap, so a
	// persistent error such as EMFILE cannot spin a CPU or flood the journal.
	managedServeBackoffMin = 5 * time.Millisecond
	managedServeBackoffMax = time.Second
)

// managedServeListeners is the acceptance-7 seam over the two ServeNext
// functions. The signal context is never passed into Apply or Broker, so a
// signal cannot cut a request that has already been accepted.
type managedServeListeners struct {
	Apply       func(context.Context) error
	Broker      func(context.Context) error
	CloseApply  func() error
	CloseBroker func() error
	Pending     func(time.Time) bool
	Log         func(step string, err error)
	Now         func() time.Time
	Sleep       func(time.Duration)
	Drain       time.Duration
}

func logManagedServe(step string, err error) {
	fmt.Fprintf(os.Stderr, "managed-serve: %s: %v\n", step, err)
}

// serveManagedTarget runs both accept loops. ErrIdleAccept continues with no
// log. A closed listener without a cancelled signal closes the other listener
// and returns that error.
func serveManagedTarget(signalCtx context.Context, l managedServeListeners) error {
	if l.Apply == nil || l.Broker == nil || l.CloseApply == nil || l.CloseBroker == nil {
		return errors.New("managed serve listeners are not composed in this slice")
	}
	if l.Log == nil {
		l.Log = logManagedServe
	}
	if l.Now == nil {
		l.Now = time.Now
	}
	if l.Sleep == nil {
		l.Sleep = time.Sleep
	}
	if l.Pending == nil {
		l.Pending = func(time.Time) bool { return false }
	}
	drain := l.Drain
	if drain <= 0 {
		drain = managedBrokerDrain
	}
	applyDone := make(chan error, 1)
	brokerDone := make(chan error, 1)
	go func() { applyDone <- runManagedAcceptLoop("apply", l.Apply, signalCtx, l.Log) }()
	go func() { brokerDone <- runManagedAcceptLoop("broker", l.Broker, signalCtx, l.Log) }()
	select {
	case <-signalCtx.Done():
		return finishManagedSignal(l, drain, applyDone, brokerDone, false, false)
	case err := <-applyDone:
		if signalCtx.Err() != nil {
			return finishManagedSignal(l, drain, applyDone, brokerDone, true, false)
		}
		_ = l.CloseBroker()
		<-brokerDone
		return err
	case err := <-brokerDone:
		if signalCtx.Err() != nil {
			return finishManagedSignal(l, drain, applyDone, brokerDone, false, true)
		}
		_ = l.CloseApply()
		<-applyDone
		return err
	}
}

// finishManagedSignal closes apply first when it is still running, waits out a
// pending broker activation, then closes the broker. A loop result that was
// already received is not read again.
func finishManagedSignal(l managedServeListeners, drain time.Duration, applyDone, brokerDone <-chan error, applyStopped, brokerStopped bool) error {
	if !applyStopped {
		_ = l.CloseApply()
		<-applyDone
	}
	deadline := l.Now().Add(drain)
	for l.Pending(l.Now()) && l.Now().Before(deadline) {
		l.Sleep(managedDrainPoll)
	}
	_ = l.CloseBroker()
	if !brokerStopped {
		<-brokerDone
	}
	return nil
}

func runManagedAcceptLoop(step string, serve func(context.Context) error, signalCtx context.Context, log func(string, error)) error {
	return runManagedAcceptLoopWith(step, serve, signalCtx, log, time.Sleep)
}

func runManagedAcceptLoopWith(step string, serve func(context.Context) error, signalCtx context.Context, log func(string, error), sleep func(time.Duration)) error {
	backoff := managedServeBackoffMin
	for {
		err := serve(context.Background())
		if err == nil || errors.Is(err, ErrIdleAccept) {
			backoff = managedServeBackoffMin
			continue
		}
		if errors.Is(err, net.ErrClosed) {
			if signalCtx.Err() != nil {
				return nil
			}
			return err
		}
		log(step, err)
		sleep(backoff)
		backoff = min(2*backoff, managedServeBackoffMax)
	}
}
