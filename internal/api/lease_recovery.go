package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

const (
	pollLimit   = 4
	pollTimeout = time.Second
	restartSkew = 2 * time.Second
)

// RecoveryEvidence is explicit on every reopen. ClockTrusted means the
// relative wall-clock error since preparation is independently known to
// be at most restartSkew. The zero value permits inspection only.
type RecoveryEvidence struct {
	Authorized   bool
	ClockTrusted bool
}

type leaseWindow struct {
	until  time.Time
	reason string
}

func (w leaseWindow) open() bool {
	return w.reason == "" && time.Now().Before(w.until)
}

func (i leaseIntent) restartWindow(now time.Time, evidence RecoveryEvidence) leaseWindow {
	if !evidence.Authorized {
		return leaseWindow{reason: "authorization_missing"}
	}
	if !evidence.ClockTrusted || now.Before(i.Started) || now.Before(i.Pair.Deadline.Add(-admissionLimit)) {
		return leaseWindow{reason: "clock_uncertain"}
	}
	// Serialized times have no monotonic component. Bound the remaining
	// wall interval once, subtract skew, then anchor it on this process.
	remaining := min(i.Started.Add(admissionLimit).Sub(now), i.Pair.Deadline.Sub(now)) - restartSkew
	if remaining <= 0 {
		return leaseWindow{reason: "deadline"}
	}
	return leaseWindow{until: now.Add(remaining)}
}

// Recover reopens an existing intent. There is deliberately no path from
// missing evidence back to prepare, even for a dropped initial request.
func (c *LocalLeaseClient) Recover(ctx context.Context, ref string, evidence RecoveryEvidence) (LeaseObservation, error) {
	i, err := c.load(ref)
	if err != nil {
		return unknownLease(), err
	}
	return c.observe(ctx, i, i.restartWindow(time.Now(), evidence))
}

func unknownLease() LeaseObservation {
	return LeaseObservation{State: "reconciliation_required", Reason: "reconciliation_required"}
}

func (c *LocalLeaseClient) observe(ctx context.Context, i leaseIntent, w leaseWindow) (LeaseObservation, error) {
	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()
	release, err := persist.LockFileContext(ctx, filepath.Join(c.path(i.Terms.ID), "decision"))
	if err != nil {
		return unknownLease(), err
	}
	defer release()
	got, pollErr := c.poll(ctx, i)
	got, writeErr := c.record(ctx, i, w, got)
	return got, errors.Join(pollErr, writeErr)
}

// visibleChargeLimit bounds the one status read visibleCharge makes.
const visibleChargeLimit = time.Second

// visibleCharge reports a committed lease for this pair. Verification
// rejects that state; the caller still has to show the charge and must
// not send another grant. It reads only what the pinned issuer vouches
// for: its own status of the exact pair, from the committed image, with
// the issuer unchanged before and after. A closed window or a canceled
// caller still gets one bounded read, so the charge is not hidden.
func (c *LocalLeaseClient) visibleCharge(ctx context.Context, i leaseIntent) (LeaseObservation, bool) {
	if c.ledger == nil || c.ledger.IssuerFingerprint() != i.Issuer {
		return LeaseObservation{}, false
	}
	read, cancel := context.WithTimeout(context.WithoutCancel(ctx), visibleChargeLimit)
	defer cancel()
	status, err := c.ledger.LeaseStatus(read, i.Pair.OperationID, i.Pair.LeaseID)
	if err != nil || status.Entry == nil || !i.matches(status.Entry) || c.ledger.IssuerFingerprint() != i.Issuer {
		return LeaseObservation{}, false
	}
	found := *status.Entry
	return LeaseObservation{State: status.State, Entry: &found, Reason: status.State}, true
}

func (c *LocalLeaseClient) poll(ctx context.Context, i leaseIntent) (LeaseObservation, error) {
	status := i.action("status")
	unknown := unknownLease()
	inProgress := false
	for n := 0; n < pollLimit; n++ {
		if n > 0 {
			delay := 10 * time.Millisecond << (n - 1)
			select {
			case <-ctx.Done():
				return unknown, ctx.Err()
			case <-time.After(delay + rand.N(delay/2)):
			}
		}
		if err := ctx.Err(); err != nil {
			return unknown, err
		}
		if c.ledger.IssuerFingerprint() != i.Issuer {
			return unknown, reservation.ErrReconcile
		}
		code, body := c.post(ctx, status)
		unknown.Polls++
		if err := ctx.Err(); err != nil {
			return unknown, err
		}
		if c.ledger.IssuerFingerprint() != i.Issuer {
			return unknown, reservation.ErrReconcile
		}
		if code == 0 && len(body) == 0 { // A body without a status code is malformed, not lost.
			continue
		}
		got, err := i.classify(code, body)
		if err != nil || (inProgress && got.State == "prepared") {
			return unknown, reservation.ErrReconcile
		}
		if got.State == "in_progress" {
			inProgress = true
			continue
		}
		if got.State == "prepared" {
			if err := c.verify(ctx, i.Issuer, i.Pair); err != nil {
				if charge, ok := c.visibleCharge(ctx, i); ok {
					charge.Polls = unknown.Polls
					return charge, nil
				}
				unknown.Reason = "issuer_unqualified"
				return unknown, err
			}
			if err := c.confirm(i); err != nil {
				unknown.Reason = "intent_unavailable"
				return unknown, err
			}
		}
		got.Polls = unknown.Polls
		got.Reason = got.State
		return got, nil
	}
	unknown.Reason = "poll_limit"
	return unknown, reservation.ErrReconcile
}

func (i leaseIntent) classify(code int, body []byte) (LeaseObservation, error) {
	// Both HTTP 200 and 409 can carry reconciliation_required. A malformed
	// success, any conflict, or an unknown state is terminal as well.
	var status reservation.LeaseStatus
	if code == http.StatusOK && persist.DecodeStrictJSON(body, &status) == nil {
		switch status.State {
		case "prepared", "in_progress":
			// Only this exact response shape from the pinned local handler
			// can support a positive decision. Even an explicit null is suspect.
			canonical, _ := json.Marshal(status)
			if status.Entry == nil && bytes.Equal(bytes.TrimSpace(body), canonical) {
				return LeaseObservation{State: status.State}, nil
			}
		case "active", "stale", "expired":
			if i.matches(status.Entry) {
				// A lease can age out while status is in flight. The
				// local clock may disqualify a charge, never revive it.
				now := time.Now()
				if now.Before(status.Entry.LastHeartbeat) {
					return unknownLease(), reservation.ErrReconcile
				}
				if status.State == "active" || status.Entry.IsExpired(now) {
					status.State = string(status.Entry.ClassifyLiveness(now, reservation.DefaultLimits()))
				}
				return LeaseObservation{State: status.State, Entry: status.Entry}, nil
			}
		}
	}
	return unknownLease(), reservation.ErrReconcile
}
