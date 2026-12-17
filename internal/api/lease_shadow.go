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
	decision := shadowDecision{At: time.Now().UTC(), State: got.State, Reason: got.Reason, Polls: got.Polls, WouldResend: positive}
	data, err := json.Marshal(decision)
	if err == nil {
		err = c.write(path, data)
	}
	if err != nil {
		got.Reason = "shadow_write_failed"
		return got, err
	}
	// A slow sync may outlive the authority that justified the record.
	// Retain the spent slot, but never surface a late suggestion.
	if err := ctx.Err(); err != nil {
		if positive {
			got.Reason = "canceled"
		}
		return got, err
	}
	if positive && (c.ledger.VerifyIssuer(ctx, i.Issuer) != nil || !w.open()) {
		got.Reason = "window_closed"
		return got, reservation.ErrReconcile
	}
	got.WouldResend = positive
	return got, nil
}
