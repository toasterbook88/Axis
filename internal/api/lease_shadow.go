package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
)

// A shadow record is evidence about a point-in-time observation. It has
// neither grant handles nor a request body and cannot be used for dispatch.
type shadowDecision struct {
	At          time.Time `json:"at"`
	State       string    `json:"state"`
	Reason      string    `json:"reason"`
	Polls       int       `json:"polls"`
	WouldResend bool      `json:"would_resend"`
}

// Caller holds the intent's decision lock from before the first poll.
// Keep the one positive decision forever. Negative observations can only
// replace the last stop record. Even an unreadable suggestion costs the slot.
func (c *LocalLeaseClient) record(ctx context.Context, i leaseIntent, w leaseWindow, got LeaseObservation) (LeaseObservation, error) {
	dir := c.path(i.Terms.ID)
	path := filepath.Join(dir, "stop.json")
	if got.State == "prepared" {
		suggestion := filepath.Join(dir, "suggestion.json")
		_, err := os.Lstat(suggestion)
		switch {
		case w.reason != "":
			got.Reason = w.reason
		case !w.open():
			got.Reason = "deadline"
		case err == nil:
			got.Reason = "suggestion_spent"
		case !errors.Is(err, os.ErrNotExist):
			return got, err
		default:
			got.Reason = "same_pair"
			path = suggestion
		}
	}
	// The poll budget bounds issuer calls. Even when exhausted, record a
	// negative decision under the current lock, never a late suggestion.
	if err := ctx.Err(); err != nil {
		path = filepath.Join(dir, "stop.json")
		got.Reason = "canceled"
		if errors.Is(err, context.DeadlineExceeded) {
			got.Reason = "timeout"
		}
	}
	positive := got.Reason == "same_pair"
	if err := c.saveDecision(path, got, positive); err != nil {
		got.Reason = "shadow_write_failed"
		return got, err
	}
	if !positive {
		// A closed window or a preset reason still has to show a charge
		// that committed while this observation said prepared. Another
		// status is already the answer and must not be replaced.
		if got.State == "prepared" {
			if charge, ok := c.visibleCharge(ctx, i); ok {
				charge.Polls = got.Polls
				if err := c.saveDecision(filepath.Join(dir, "stop.json"), charge, false); err != nil {
					charge.Reason = "shadow_write_failed"
					return charge, err
				}
				return charge, nil
			}
		}
		return got, ctx.Err()
	}

	// A sync or the final issuer read can outlive the original decision.
	// Retain its spent slot and record why the suggestion was suppressed.
	verifyErr := c.verify(ctx, i.Issuer, i.Pair)
	if verifyErr != nil {
		if charge, ok := c.visibleCharge(ctx, i); ok {
			charge.Polls = got.Polls
			if path == filepath.Join(dir, "suggestion.json") {
				if err := c.saveDecision(path, charge, false); err != nil {
					charge.Reason = "shadow_write_failed"
					return charge, err
				}
			}
			if err := c.saveDecision(filepath.Join(dir, "stop.json"), charge, false); err != nil {
				charge.Reason = "shadow_write_failed"
				return charge, err
			}
			return charge, nil
		}
	}
	intentErr := c.confirm(i)
	err := ctx.Err()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		got.Reason = "timeout"
	case err != nil:
		got.Reason = "canceled"
	case verifyErr != nil:
		got.Reason = "issuer_unqualified"
		err = errors.Join(reservation.ErrReconcile, verifyErr)
	case intentErr != nil:
		got.Reason = "intent_unavailable"
		err = intentErr
	case !w.open():
		got.Reason = "deadline"
		err = reservation.ErrReconcile
	default:
		got.WouldResend = true
		return got, nil
	}
	return got, errors.Join(err, c.saveDecision(filepath.Join(dir, "stop.json"), got, false))
}

func (c *LocalLeaseClient) saveDecision(path string, got LeaseObservation, positive bool) error {
	decision := shadowDecision{At: time.Now().UTC(), State: got.State, Reason: got.Reason, Polls: got.Polls, WouldResend: positive}
	data, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	return c.write(path, data)
}
