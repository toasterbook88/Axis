package api

import (
	"context"
	"net/http"

	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
)

// Recover reopens an existing intent. There is deliberately no path from
// missing evidence back to prepare, even for a dropped initial request.
func (c *LocalLeaseClient) Recover(ctx context.Context, ref string) (LeaseObservation, error) {
	i, err := c.load(ref)
	if err != nil {
		return unknownLease(), err
	}
	return c.observe(ctx, i)
}

func unknownLease() LeaseObservation {
	return LeaseObservation{State: "reconciliation_required"}
}

func (c *LocalLeaseClient) observe(ctx context.Context, i leaseIntent) (LeaseObservation, error) {
	if err := ctx.Err(); err != nil {
		return unknownLease(), err
	}
	if c.ledger.IssuerFingerprint() != i.Issuer {
		return unknownLease(), reservation.ErrReconcile
	}
	code, body := c.post(ctx, i.action("status"))
	if err := ctx.Err(); err != nil {
		return unknownLease(), err
	}
	if c.ledger.IssuerFingerprint() != i.Issuer {
		return unknownLease(), reservation.ErrReconcile
	}
	return i.classify(code, body)
}

func (i leaseIntent) classify(code int, body []byte) (LeaseObservation, error) {
	// Both HTTP 200 and 409 can carry reconciliation_required. A malformed
	// success, any conflict, or an unknown state is terminal as well.
	var status reservation.LeaseStatus
	if code == http.StatusOK && persist.DecodeStrictJSON(body, &status) == nil {
		switch status.State {
		case "prepared", "in_progress":
			if status.Entry == nil {
				return LeaseObservation{State: status.State}, nil
			}
		case "active", "stale", "expired":
			if i.matches(status.Entry) {
				return LeaseObservation{State: status.State, Entry: status.Entry}, nil
			}
		}
	}
	return unknownLease(), reservation.ErrReconcile
}
