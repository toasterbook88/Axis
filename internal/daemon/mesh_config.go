package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/mesh"
)

// Mesh transport and self identity are fixed for the lifetime of its listener.
// Peer membership may change without partially applying those settings.
type meshRuntimeSettings struct {
	enabled                    bool
	port                       int
	interval                   time.Duration
	secret                     string
	selfName, selfHost, selfID string
}

func meshSettings(cfg *config.Config) meshRuntimeSettings {
	s := meshRuntimeSettings{enabled: cfg.IsMeshEnabled(), port: 42426, interval: mesh.DefaultConfig().GossipInterval}
	if cfg == nil {
		return s
	}
	if d := cfg.Discovery; d != nil {
		if d.GossipPort > 0 {
			s.port = d.GossipPort
		}
		if d.BeaconInterval > 0 {
			s.interval = time.Duration(d.BeaconInterval) * time.Second
		}
		s.secret = d.Secret
	}
	for _, n := range cfg.Nodes {
		if n.IsLocal() {
			s.selfName, s.selfHost, s.selfID = n.Name, n.PrimaryHostname(), n.StableID
			break
		}
	}
	return s
}

// errMeshRestartRequired marks a config version that can only take effect
// after the daemon restarts.
var errMeshRestartRequired = errors.New("restart required")

func (d *Daemon) applyMeshConfig(data []byte) (mesh.ReconcileCounts, error) {
	d.mesh.SuspendGossip()
	cfg, err := config.Parse(data)
	if err != nil {
		return mesh.ReconcileCounts{}, err
	}
	settings := meshSettings(cfg)
	// A port collision is a config error, not a pending restart: a daemon
	// started on this config disables the mesh (NewDefault), so it must not
	// carry errMeshRestartRequired or status/doctor would advise a restart.
	// Check it first so a transport change that also collides reports the
	// collision.
	beaconPort := 42424
	if cfg.Discovery != nil && cfg.Discovery.UDPPort > 0 {
		beaconPort = cfg.Discovery.UDPPort
	}
	if beaconPort == settings.port {
		return mesh.ReconcileCounts{}, fmt.Errorf("mesh and beacon ports conflict on %d; set distinct discovery.gossip_port and discovery.udp_port", beaconPort)
	}
	if settings != d.meshSettings {
		return mesh.ReconcileCounts{}, fmt.Errorf("mesh transport, enablement or local identity changed: %w", errMeshRestartRequired)
	}
	seeds := make([]mesh.Peer, 0, len(cfg.Nodes))
	for _, n := range cfg.Nodes {
		if n.Name != settings.selfName {
			seeds = append(seeds, meshPeerFromNode(n, settings.port))
		}
	}
	return d.mesh.ReconcileSeeds(seeds)
}

// setMeshRestartRequired records whether the last evaluated readable config
// version was refused because it needs a restart; any other outcome clears it.
func (d *Daemon) setMeshRestartRequired(err error) {
	if errors.Is(err, errMeshRestartRequired) {
		reason := err.Error()
		d.meshRestartReason.Store(&reason)
		return
	}
	d.meshRestartReason.Store(nil)
}

// All daemon readers share an observation order. A newer read cannot be
// overtaken by reconciliation of previously observed bytes. Only the mesh
// watcher may resume sends. The other readers can only suspend them.
type configObservation struct {
	mu               sync.Mutex
	fingerprint      configFingerprint
	version, applied uint64
}

func (d *Daemon) readConfigVersion(path string, reconcile bool) ([]byte, uint64, error) {
	o := &d.configObservation
	o.mu.Lock()
	defer o.mu.Unlock()

	data, err := os.ReadFile(path)
	fp := configFingerprint{exists: err == nil, sum: sha256.Sum256(data)}
	if o.version == 0 || o.fingerprint != fp {
		if d.mesh != nil {
			d.mesh.SuspendGossip()
		}
		o.version++
		o.fingerprint = fp
	}
	if err != nil {
		return nil, o.version, fmt.Errorf("reading config %s: %w", path, err)
	}
	if reconcile && o.version != o.applied {
		counts, applyErr := d.applyMeshConfig(data)
		d.setMeshRestartRequired(applyErr)
		if applyErr != nil {
			return data, o.version, applyErr
		}
		if o.applied != 0 || counts != (mesh.ReconcileCounts{}) {
			slog.Info("daemon: mesh config applied", "path", path, "added", counts.Added, "updated", counts.Updated, "removed", counts.Removed)
		}
		o.applied = o.version
	}
	return data, o.version, nil
}

func (d *Daemon) loadConfig(path string) (*config.Config, error) {
	data, _, err := d.readConfigVersion(path, false)
	if err != nil {
		return nil, err
	}
	return config.Parse(data)
}

func (d *Daemon) watchMeshConfig(ctx context.Context, path string) {
	d.wg.Go(func() {
		var observed uint64
		ticker := time.NewTicker(watchConfigPollInterval)
		defer ticker.Stop()
		for {
			_, version, err := d.readConfigVersion(path, true)
			// Retry rejected bytes, but report and invalidate only once per
			// version. Even a brief A -> B -> A seen by another reader counts.
			if version != observed {
				observed = version
				d.Invalidate()
				d.scheduleRefresh(ctx, RefreshTriggerConfigChange)
				if err != nil {
					reportWatchFingerprintError(path, RefreshTriggerConfigChange, fmt.Errorf("mesh config not applied; keeping last valid peers: %w", err))
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}
