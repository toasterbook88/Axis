package discovery

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/facts"
	"github.com/toasterbook88/axis/internal/models"
)

func TestDiscoveryCancellationPreservesUnstartedRows(t *testing.T) {
	defer stubDiscoveryIsLocalConfig(t, func(config.NodeConfig) bool { return false })()
	for _, active := range []int{0, maxParallel} {
		t.Run(fmt.Sprintf("active-%d", active), func(t *testing.T) {
			cfg := &config.Config{}
			for i := range maxParallel * 4 {
				cfg.Nodes = append(cfg.Nodes, config.NodeConfig{Name: fmt.Sprintf("node-%02d", i), StableID: "fixture"})
			}
			timeout, end := context.WithTimeout(t.Context(), 4*time.Second)
			defer end()
			ctx, cancel := context.WithCancel(timeout)
			defer cancel()
			var probes atomic.Int32
			started := make(chan struct{}, len(cfg.Nodes))
			defer stubRemoteDiscoveryCollector(t, func(nc config.NodeConfig) facts.Collector {
				return collectorFunc(func(c context.Context) (*models.NodeFacts, error) {
					probes.Add(1)
					started <- struct{}{}
					<-c.Done()
					return &models.NodeFacts{Name: nc.Name, Status: models.StatusComplete}, nil
				})
			})()
			if active == 0 {
				cancel()
			}
			done := make(chan []models.NodeFacts, 1)
			go func() { done <- DiscoverSeeded(ctx, cfg, nil) }()
			for range active {
				select {
				case <-started:
				case <-timeout.Done():
					t.Fatal(timeout.Err())
				}
			}
			cancel()
			select {
			case rows := <-done:
				if int(probes.Load()) != active || len(rows) != len(cfg.Nodes) {
					t.Fatalf("started %d, want %d. Returned %d of %d rows", probes.Load(), active, len(rows), len(cfg.Nodes))
				}
				for i, row := range rows {
					if row.Name != cfg.Nodes[i].Name || row.ReservationNameClaims[row.Name] != "fixture" || row.Status == models.StatusComplete {
						t.Fatalf("lost diagnostic row %d: %+v", i, row)
					}
					if i >= active && (!row.CollectedAt.IsZero() || !strings.Contains(row.Error, "not probed") || row.Epistemic == nil || row.Epistemic.Source == models.SourceLiveProbe) {
						t.Fatalf("unprobed row looks observed: %+v", row)
					}
				}
			case <-timeout.Done():
				t.Fatal("discovery workers did not drain")
			}
		})
	}
}
