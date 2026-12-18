package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// The local handler cannot report transport loss. Only a fault-injecting
// transport can supply this exact outcome. Delivery may still complete.
var errGrantLost = errors.New("grant delivery uncertain")

type grantPilot struct {
	optIn   bool
	enabled func() bool
	// A single attempt, with no transport retries. The same function handles both.
	send func(context.Context, []byte) (int, []byte, error)
}

func (p grantPilot) allowed() bool {
	return p.optIn && p.send != nil && p.enabled != nil && p.enabled()
}

// Only start's live first-attempt outcome can reach this path. Nothing in
// the shadow journal can request, revive or replenish a retry.
func (c *LocalLeaseClient) resolveLoss(ctx context.Context, i leaseIntent, w leaseWindow, p grantPilot) (LeaseObservation, error) {
	first, sent, err := c.tryOnce(ctx, i, w, p)
	if !sent {
		return first, err
	}
	// Even a definitive-looking response can race the delayed original.
	// A new bounded observation is the last step, including on reply loss.
	w.reason = "retry_spent"
	last, err := c.observe(ctx, i, w)
	last.Polls += first.Polls
	return last, err
}

func (c *LocalLeaseClient) tryOnce(parent context.Context, i leaseIntent, w leaseWindow, p grantPilot) (LeaseObservation, bool, error) {
	// A charge remains observable after the right to send has expired.
	ctx, cancel := context.WithTimeout(parent, pollTimeout)
	defer cancel()
	dir := c.path(i.Terms.ID)
	release, err := persist.LockFileContext(ctx, filepath.Join(dir, "decision"))
	if err != nil {
		return unknownLease(), false, err
	}
	defer release()
	got, err := c.poll(ctx, i)
	if err != nil || got.State != "prepared" {
		return got, false, err
	}
	blocked := func(reason string, err error) (LeaseObservation, bool, error) {
		// The original may have committed after the poll qualified the
		// pair. Show that charge rather than a stale prepared state.
		if charge, ok := c.visibleCharge(ctx, i); ok {
			charge.Polls = got.Polls
			return charge, false, nil
		}
		got.Reason = reason
		return got, false, errors.Join(reservation.ErrReconcile, err, parent.Err(), ctx.Err())
	}
	// A timer can fire before its context cancellation is observable.
	// Check the admission window independently of the observation deadline.
	deadline, _ := ctx.Deadline()
	ready := func() bool {
		// The caller may already be canceled while its notification to
		// the derived polling context is still queued.
		return p.allowed() && parent.Err() == nil && ctx.Err() == nil && time.Now().Before(deadline) && w.open()
	}
	if !ready() {
		return blocked("retry_disabled", nil)
	}
	if err := c.spendRetry(i); err != nil {
		return blocked("retry_unavailable", err)
	}
	if err := c.confirm(i); err != nil {
		return blocked("intent_unavailable", err)
	}
	if err := c.verify(ctx, i.Issuer, i.Pair); err != nil {
		if charge, ok := c.visibleCharge(ctx, i); ok {
			charge.Polls = got.Polls
			return charge, false, nil
		}
		return blocked("issuer_unqualified", err)
	}
	data := i.action("grant")
	admission, stop := context.WithDeadline(parent, w.until)
	defer stop()
	if !ready() {
		return blocked("retry_disabled", nil)
	}
	// Hold the decision lock through handoff. The writer is constrained by
	// the original admission and caller deadlines, independent of polling.
	p.send(admission, data)
	return got, true, nil
}

// The exclusive directory itself permanently burns the allowance, even if
// the proof is incomplete. No reader can use it to authorize a later send.
func (c *LocalLeaseClient) spendRetry(i leaseIntent) error {
	dir := filepath.Join(c.path(i.Terms.ID), "retry")
	if err := os.Mkdir(dir, persist.PrivateDirMode); err != nil {
		return err
	}
	if err := persist.SyncParentStrict(dir); err != nil {
		return err
	}
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(data)
	path := filepath.Join(dir, "spend.sha256")
	if err := c.write(path, bytes.Clone(digest[:])); err != nil {
		return err
	}
	if !privatePath(dir, true) || !privatePath(path, false) {
		return reservation.ErrReconcile
	}
	proof, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(proof, digest[:]) {
		return reservation.ErrReconcile
	}
	return nil
}
