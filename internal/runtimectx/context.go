package runtimectx

import (
	"context"
	"fmt"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/discovery"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/publication"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/skills"
	"github.com/toasterbook88/axis/internal/snapshot"
	"github.com/toasterbook88/axis/internal/snapshotview"
	"github.com/toasterbook88/axis/internal/state"
)

type Context struct {
	Config   *config.Config
	Snapshot *models.ClusterSnapshot
	State    *state.ClusterState
	Ledger   *reservation.Ledger
	Skills   *skills.Store
}

var loadConfig = config.Load
var discoverNodes = discovery.DiscoverResult
var buildSnapshot = snapshot.Build
var loadState = state.Load
var loadLedger = func() (*reservation.Ledger, error) {
	l := reservation.NewLedger(reservation.DefaultLimits(), nil)
	err := l.Load()
	return l, err
}
var applyReservationEntries = snapshotview.ApplyReservationEntries
var loadSkills = skills.Load

// Load performs a full live discovery sweep of cluster nodes.
// It is equivalent to LoadLive.
func Load(ctx context.Context) (*Context, error) {
	return LoadLive(ctx)
}

// ObserveCapacity performs discovery without loading state or opening the
// ledger. Standalone admission reloads commitments under its own writer lock.
func ObserveCapacity(ctx context.Context) (*models.ClusterSnapshot, error) {
	_, snap, err := discoverSnapshot(ctx)
	return snap, err
}

func discoverSnapshot(ctx context.Context) (*config.Config, *models.ClusterSnapshot, error) {
	cfg, err := loadConfig(config.DefaultConfigPath())
	if err != nil {
		return nil, nil, err
	}

	discoveryResult := discoverNodes(ctx, cfg)
	snap := buildSnapshot(discoveryResult.Nodes)
	if snap == nil {
		snap = &models.ClusterSnapshot{}
	}
	snap.Freshness = discoveryResult.Freshness
	for _, warning := range discoveryResult.Warnings {
		models.AppendWarningIfMissing(snap, warning)
	}
	return cfg, snap, nil
}

// LoadLive performs a live discovery sweep across all configured cluster nodes.
func LoadLive(ctx context.Context) (*Context, error) {
	cfg, snap, err := discoverSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	st, err := loadState()
	if err != nil && st == nil {
		return nil, err
	}

	ledger, ledgerErr := loadLedger()
	if ledgerErr != nil {
		return nil, fmt.Errorf("load reservation ledger: %w", ledgerErr)
	}
	if ledger != nil {
		ledger.SetNodeLimits(snap.Nodes)
	}

	var ledgerEntries []reservation.Entry
	ledgerAvailable := ledger != nil
	if ledgerAvailable {
		ledgerEntries = ledger.Entries()
	}
	publicationEnvelope, publicationErr := publication.Build(publication.SourceLiveRuntime, time.Now().UTC(), snap, ledgerEntries, ledgerAvailable, st, err)
	if publicationErr != nil {
		return nil, publicationErr
	}
	snap.Publication = publicationEnvelope
	applyReservationEntries(snap, st, ledgerEntries, ledgerAvailable)
	snap.ProjectEvidence(time.Now())
	if err != nil {
		snap.Warnings = append(snap.Warnings, models.Warning{
			Kind:    "state",
			Message: err.Error(),
		})
	}

	skillStore, skillErr := loadSkills()
	if skillErr != nil && skillStore == nil {
		return nil, skillErr
	}
	if skillErr != nil {
		snap.Warnings = append(snap.Warnings, models.Warning{
			Kind:    "skills",
			Message: skillErr.Error(),
		})
	}

	return &Context{
		Config:   cfg,
		Snapshot: snap,
		State:    st,
		Ledger:   ledger,
		Skills:   skillStore,
	}, nil
}

func PrependWarningReasoning(reasoning []string, warnings []models.Warning) []string {
	if len(warnings) == 0 {
		return reasoning
	}

	prefixed := make([]string, 0, len(warnings)+len(reasoning))
	for _, warning := range warnings {
		if warning.Kind != "state" && warning.Kind != "skills" && warning.Kind != "cache" && warning.Kind != "discovery" {
			continue
		}
		prefixed = append(prefixed, "warning: "+warning.Message)
	}
	return append(prefixed, reasoning...)
}
