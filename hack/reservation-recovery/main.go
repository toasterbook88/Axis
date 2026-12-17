// Command reservation-recovery exercises a synthetic, in-process grant and
// read-only recovery with a new client. It accepts no endpoint or store.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/toasterbook88/axis/internal/api"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func main() {
	if err := trial(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func trial(ctx context.Context) error {
	dir, err := os.MkdirTemp("", "lease-trial-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(dir, "issuer"))
	if err != nil {
		return err
	}
	l, err := reservation.OpenIssuer(ctx, binding)
	if err != nil {
		return err
	}
	defer l.CloseIssuer(ctx)
	l.SetNodeLimits([]models.NodeFacts{{
		Name: "sample", Identity: models.NewNodeIdentity("fixture", "sample"), ReservationTargetID: "fixture",
		Status: models.StatusComplete, CollectedAt: time.Now(),
		Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192},
	}})
	c, err := api.NewLocalLeaseClient(l, dir)
	if err != nil {
		return err
	}
	terms := api.LeaseTerms{V2ReservationRequest: api.V2ReservationRequest{ID: "example", Node: "sample", RAMMB: 128}, TTLSeconds: 60}
	first, err := c.Start(ctx, terms)
	if err != nil {
		return err
	}
	reopened, err := api.NewLocalLeaseClient(l, dir)
	if err != nil {
		return err
	}
	got, err := reopened.Recover(ctx, terms.ID, api.RecoveryEvidence{})
	if err != nil {
		return err
	}
	if got.Entry == nil || first.Entry == nil || got.Entry.ID != first.Entry.ID || got.State != "active" || got.WouldResend || len(l.Entries()) != 1 {
		return fmt.Errorf("unexpected local recovery result: %s", got.State)
	}
	fmt.Printf("Synthetic lease %s, %d MB charged, %d status poll, automatic grant retries disabled\n", got.State, got.Entry.RAMMB, got.Polls)
	return nil
}
