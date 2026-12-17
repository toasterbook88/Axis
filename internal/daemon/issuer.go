package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/toasterbook88/axis/internal/reservation"
)

// NewIsolatedIssuer is for offline-qualified ordinary-only trials. Ownership
// precedes ledger recovery, collection and any listener. A caller supplies
// the collector and cancels and drains this daemon before allowing takeover.
func NewIsolatedIssuer(ctx context.Context, interval time.Duration, collector Collector, binding reservation.IssuerBinding) (*Daemon, error) {
	if collector == nil {
		return nil, errors.New("isolated issuer requires an explicit collector")
	}
	ledger, err := reservation.OpenIssuer(ctx, binding)
	if err != nil {
		return nil, err
	}
	d := newWithLedger(interval, collector, ledger)
	// Never export trial capacity to the default disk cache.
	d.SetSnapshotPath("")
	d.onDrained = ledger.CloseIssuer
	return d, nil
}
