package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/toasterbook88/axis/internal/buildinfo"
	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/discovery"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/mesh"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/multipath"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/publication"
	"github.com/toasterbook88/axis/internal/repairs"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/skills"
	"github.com/toasterbook88/axis/internal/snapshot"
	"github.com/toasterbook88/axis/internal/snapshotview"
	"github.com/toasterbook88/axis/internal/state"
)

// ShutdownDrainTimeout is the maximum time to wait for in-flight requests and
// the background refresh goroutines to finish when the daemon is stopping.
const ShutdownDrainTimeout = 10 * time.Second

const (
	defaultRefreshInterval = time.Minute
	// RefreshTimeout bounds a complete collection, including daemon-owned
	// refreshes that run immediately or after coalescing in the queue.
	RefreshTimeout = time.Minute
	// DefaultStaleThreshold is how old a daemon publication may be before
	// readers must not treat it as fresh. Daemon.Meta uses the same duration
	// unless an operator overrides it with SetStaleThreshold.
	DefaultStaleThreshold = 5 * time.Minute
	defaultStaleThreshold = DefaultStaleThreshold
	DefaultAddr           = "127.0.0.1:42425"
)

type Collector func(context.Context) (*models.ClusterSnapshot, error)

type SnapshotCache interface {
	Snapshot() (*models.ClusterSnapshot, bool)
	Meta() Metadata
	Invalidate()
	RefreshNow(context.Context) error
	Mesh() *mesh.Mesh
}

type Metadata struct {
	LedgerUnavailable  bool      `json:"ledger_unavailable,omitempty"`
	Source             string    `json:"source"`
	Ready              bool      `json:"ready"`
	PublicationID      string    `json:"publication_id,omitempty"`
	RefreshIntervalSec int       `json:"refresh_interval_sec"`
	LastRefreshTrigger string    `json:"last_refresh_trigger,omitempty"`
	LastConfigEventAt  time.Time `json:"last_config_event_at,omitempty"`
	CollectedAt        time.Time `json:"collected_at,omitempty"`
	NextRefreshAt      time.Time `json:"next_refresh_at,omitempty"`
	LastError          string    `json:"last_error,omitempty"`
	SnapshotPath       string    `json:"snapshot_path,omitempty"`
	ReservedMB         int64     `json:"reserved_mb,omitempty"`
	Version            string    `json:"version,omitempty"`
	CacheAgeSec        int       `json:"cache_age_sec,omitempty"`
	Stale              bool      `json:"stale,omitempty"`
	MeshPeers          int       `json:"mesh_peers,omitempty"`
	// MeshRestartRequired is set while nodes.yaml holds mesh settings that
	// apply only after a daemon restart; MeshRestartReason says which.
	MeshRestartRequired bool   `json:"mesh_restart_required,omitempty"`
	MeshRestartReason   string `json:"mesh_restart_reason,omitempty"`
	StaleThresholdSec   int    `json:"stale_threshold_sec,omitempty"`
	// Phase 3: refresh metrics
	RefreshCount        int64                      `json:"refresh_count"`
	LastRefreshMs       int64                      `json:"last_refresh_duration_ms,omitempty"`
	MaxRefreshLatencyMs int64                      `json:"max_refresh_latency_ms,omitempty"`
	StaleNodes          []string                   `json:"stale_nodes,omitempty"`
	Freshness           *models.DiscoveryFreshness `json:"freshness,omitempty"`
	RouteProbeStats     multipath.Stats            `json:"route_probe_stats"`
	// Process identity for version/restart diagnostics
	Commit     string    `json:"commit,omitempty"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	PID        int       `json:"pid,omitempty"`
	Executable string    `json:"executable,omitempty"`
}

type daemonMetadata struct {
	ledgerUnavailable   bool
	ready               bool
	publicationID       string
	freshness           *models.DiscoveryFreshness
	interval            time.Duration
	staleThreshold      time.Duration
	snapshotPath        string
	collectedAt         time.Time
	nextRefreshAt       time.Time
	lastTrigger         string
	lastConfigAt        time.Time
	lastError           string
	refreshCount        int64
	lastRefreshDuration time.Duration
	staleNodes          []string
	commit              string
	startedAt           time.Time
	pid                 int
	executable          string
}

type Daemon struct {
	mu                sync.RWMutex
	wg                sync.WaitGroup // tracks background goroutines for graceful drain
	collector         Collector
	interval          time.Duration
	staleThreshold    time.Duration
	snapshotPath      string
	beaconRegistry    *discovery.BeaconRegistry
	ledger            *reservation.Ledger
	mesh              *mesh.Mesh
	meshSettings      meshRuntimeSettings
	configObservation configObservation
	// meshRestartReason is non-nil while the current nodes.yaml needs a
	// daemon restart before its mesh settings can apply.
	meshRestartReason atomic.Pointer[string]

	writeSnapshotCache func(string, *models.ClusterSnapshot) error
	// Serialize publication and revocation of limits with invalidation. Never
	// hold mu over a ledger call or publishMu while dispatching hooks.
	publishMu          sync.Mutex
	snapshotGeneration uint64 // protected by publishMu
	// limitsWithdrawn records that the ledger limits were cleared by a
	// decision (stop, invalidation, or a publication that did not install
	// them), not by the transient clear around publication. A canceled
	// refresh must not restore limits from a snapshot that never had them.
	limitsWithdrawn bool // protected by publishMu

	snapshot          *models.ClusterSnapshot
	collectedAt       time.Time
	nextRefreshAt     time.Time
	lastTrigger       string
	lastConfigAt      time.Time
	lastError         string
	discoveryWarning  string
	ledgerUnavailable bool

	// Phase 3: refresh metrics
	refreshCount        int64
	lastRefreshDuration time.Duration
	staleNodes          []string // nodes that degraded in the last refresh

	// Process identity for version/restart diagnostics
	commit     string
	startedAt  time.Time
	pid        int
	executable string

	pendingMu          sync.Mutex
	refreshLifetime    context.Context    // service lifetime for coalesced work
	cancelRefresh      context.CancelFunc // includes claimed work awaiting dispatch
	refreshStopped     bool
	started            bool
	pendingTriggers    map[string]map[<-chan struct{}]context.Context
	refreshOwners      []context.Context
	pendingRequestedAt time.Time
	refreshDone        chan struct{} // non-nil while a collector owns the queue
	maxRefreshLatency  time.Duration
	onDrained          func(context.Context) error // optional isolated issuer shutdown

	// Snapshot change subscribers (O-10). Hooks are invoked once per refresh
	// whose content hash differs from the previous one for that subscriber,
	// so a periodic RefreshTriggerInterval tick with unchanged cluster state
	// does not fire hooks (OQ-5 resolution).
	hooksMu       sync.Mutex
	snapshotHooks map[string]*snapshotHook

	snapshotPublished atomic.Pointer[models.ClusterSnapshot]
	metaPublished     atomic.Pointer[daemonMetadata]
}

// snapshotHook records a subscriber to the OnSnapshotChanged event plus its
// per-subscriber content hash used for debounce.
type snapshotHook struct {
	mu       sync.Mutex
	fn       SnapshotChangedFunc
	lastHash [sha256.Size]byte
	lastSet  bool
}

// SnapshotChangedFunc is invoked by the daemon after a successful refresh
// whose content hash differs from the previous one for this subscriber. The
// hook runs synchronously on the refresh goroutine but the daemon
// intentionally does not hold its write lock during dispatch (callers must
// be safe to call without holding d.mu).
//
// Implementations should be non-blocking; a slow handler will stall the next
// refresh tick. The trigger label is one of the RefreshTrigger* constants.
type SnapshotChangedFunc func(snap *models.ClusterSnapshot, trigger string)

type configFingerprint struct {
	exists bool
	sum    [sha256.Size]byte
}

var watchConfigPollInterval = 500 * time.Millisecond
var reportWatchFingerprintError = func(path, trigger string, err error) {
	slog.Error("daemon: watch fingerprint failed", "path", path, "trigger", trigger, "error", err)
}
var routeProbeStats = multipath.SnapshotStats

func (d *Daemon) RefreshNow(ctx context.Context) error {
	return d.RefreshWithTrigger(ctx, RefreshTriggerManual)
}

func (d *Daemon) RefreshWithTrigger(ctx context.Context, trigger string) error {
	normalized, err := NormalizeRefreshTrigger(trigger)
	if err != nil {
		return err
	}
	return d.refreshWithTrigger(ctx, normalized)
}

// meshPeerFromNode builds a trusted config-sourced mesh peer.
// Uses PrimaryHostname so endpoints-only nodes still get a dialable address
// (mesh fan-out skips peers with empty Hostname).
func meshPeerFromNode(n config.NodeConfig, udpPort int) mesh.Peer {
	now := time.Now().UTC()
	return mesh.Peer{
		Name:       n.Name,
		Hostname:   n.PrimaryHostname(),
		Port:       udpPort,
		StableID:   n.StableID,
		State:      mesh.PeerTrusted,
		Source:     "config",
		FirstSeen:  now,
		LastSeen:   now,
		Generation: 1,
	}
}

func NewDefault(interval time.Duration) *Daemon {
	registry := discovery.NewBeaconRegistry()
	d := New(interval, nil)
	d.collector = d.defaultCollector(registry)
	d.beaconRegistry = registry

	cfg, _ := d.loadConfig(config.DefaultConfigPath())
	d.meshSettings = meshSettings(cfg)
	if cfg == nil || cfg.IsMeshEnabled() {
		var selfPeer mesh.Peer
		var seedPeers []mesh.Peer
		meshDisabled := false

		// Beacon (discovery) and gossip (mesh) are separate UDP planes.
		// Default gossip to 42426 and NEVER inherit the beacon udp_port:
		// sharing one port makes the daemon's two listeners fight over the
		// bind and pins the cache in a self-inflicted degraded state.
		gossipPort := 42426
		if cfg != nil {
			if cfg.Discovery != nil {
				beaconPort := 42424
				if cfg.Discovery.UDPPort > 0 {
					beaconPort = cfg.Discovery.UDPPort
				}
				if cfg.Discovery.GossipPort > 0 {
					gossipPort = cfg.Discovery.GossipPort
				}
				if gossipPort == beaconPort {
					slog.Error("daemon: beacon and gossip listeners cannot share a UDP port; mesh disabled until config is corrected",
						"gossip_port", gossipPort, "udp_port", beaconPort)
					meshDisabled = true
				}
			}

			if !meshDisabled {
				var localNode config.NodeConfig
				var foundLocal bool
				for _, n := range cfg.Nodes {
					if n.IsLocal() {
						localNode = n
						foundLocal = true
						break
					}
				}
				if foundLocal {
					selfPeer = meshPeerFromNode(localNode, gossipPort)
				}
				for _, n := range cfg.Nodes {
					// Don't add ourselves as a seed
					if foundLocal && n.Name == localNode.Name {
						continue
					}
					seedPeers = append(seedPeers, meshPeerFromNode(n, gossipPort))
				}
			}
		}

		meshCfg := mesh.DefaultConfig()
		if cfg != nil && cfg.Discovery != nil && !meshDisabled {
			meshCfg.ListenAddr = fmt.Sprintf(":%d", gossipPort)
			if cfg.Discovery.BeaconInterval > 0 {
				meshCfg.GossipInterval = time.Duration(cfg.Discovery.BeaconInterval) * time.Second
			}
			if cfg.Discovery.Secret != "" {
				meshCfg.SharedSecret = cfg.Discovery.Secret
			}
		}

		if !meshDisabled {
			d.mesh = mesh.New(selfPeer, meshCfg, nil)
			if _, err := d.mesh.ReconcileSeeds(seedPeers); err != nil {
				slog.Error("daemon: initial mesh routes rejected, gossip suspended", "error", err)
			}
		}
	}
	return d
}

func New(interval time.Duration, collector Collector) *Daemon {
	return newWithLedger(interval, collector, reservation.NewLedger(reservation.DefaultLimits(), nil))
}

func newWithLedger(interval time.Duration, collector Collector, ledger *reservation.Ledger) *Daemon {
	if interval <= 0 {
		interval = defaultRefreshInterval
	}
	d := &Daemon{
		collector:       collector,
		interval:        interval,
		staleThreshold:  defaultStaleThreshold,
		snapshotPath:    DefaultSnapshotPath(),
		ledger:          ledger,
		pendingTriggers: make(map[string]map[<-chan struct{}]context.Context),
		refreshLifetime: context.Background(),
		snapshotHooks:   make(map[string]*snapshotHook),
		startedAt:       time.Now(),

		writeSnapshotCache: persistSnapshot,
	}
	if d.collector == nil {
		d.collector = d.defaultCollector(nil)
	}
	if exe, err := os.Executable(); err == nil {
		d.executable = exe
	}
	d.pid = os.Getpid()
	d.commit = buildinfo.ResolvedCommit()
	// An isolated issuer opens and verifies its store before construction.
	if !ledger.IsIssuer() {
		if err := d.ledger.Load(); err != nil {
			d.ledgerUnavailable = true
			err = fmt.Errorf("load reservation ledger: %w", err)
			d.lastError = err.Error()
			slog.Error("failed to load reservation ledger", "error", err)
		}
	}
	d.publishMetadataLocked()
	return d
}

func (d *Daemon) Ledger() *reservation.Ledger {
	return d.ledger
}

func (d *Daemon) Mesh() *mesh.Mesh {
	return d.mesh
}

func DefaultSnapshotPath() string {
	return persist.AxisPath("snapshot.json")
}

func (d *Daemon) SetSnapshotPath(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.snapshotPath = path
	d.publishMetadataLocked()
}

// SetStaleThreshold configures how old the cache must be before it is
// considered stale. The default is 5 minutes. A value <= 0 resets to default.
func (d *Daemon) SetStaleThreshold(threshold time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if threshold <= 0 {
		threshold = defaultStaleThreshold
	}
	d.staleThreshold = threshold
	d.publishMetadataLocked()
}

func (d *Daemon) Start(ctx context.Context) {
	d.pendingMu.Lock()
	if d.started || d.refreshStopped {
		d.pendingMu.Unlock()
		return
	}
	d.started = true
	d.refreshLifetime = ctx
	d.pendingMu.Unlock()
	// A manual refresh can have an independent caller, even one which
	// acquired the queue before Start. Stop it and revoke admission before
	// waiting for background work to drain.
	d.wg.Go(func() {
		<-ctx.Done()
		d.stopRefreshes()
		d.publishMu.Lock()
		defer d.publishMu.Unlock()
		if d.ledger != nil {
			d.ledger.SetNodeLimits(nil)
		}
		d.limitsWithdrawn = true
	})
	d.mu.Lock()
	d.nextRefreshAt = time.Now().UTC().Add(d.interval)
	d.publishMetadataLocked()
	d.mu.Unlock()

	// Periodic cache refresh loop
	d.wg.Go(func() {
		_ = d.refreshWithTrigger(ctx, RefreshTriggerStartup)

		ticker := time.NewTicker(d.interval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = d.refreshWithTrigger(ctx, RefreshTriggerInterval)
			}
		}
	})

	// Periodic lease eviction loop (every 10 seconds)
	d.wg.Go(func() {
		evictTicker := time.NewTicker(10 * time.Second)
		defer evictTicker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-evictTicker.C:
				if d.ledger != nil {
					d.ledger.Prune()
				}
			}
		}
	})
}

// WatchConfig polls configPath and triggers Invalidate+Refresh whenever the
// file contents appear or change, or when the file disappears. Runs until ctx
// is cancelled. This is the primary config-driven cache trigger.
func (d *Daemon) WatchConfig(ctx context.Context, configPath string) {
	if d.mesh != nil {
		// The listener may start before the first poll runs. Revalidate
		// the constructor's seeds before authorizing the first batch.
		d.configObservation.mu.Lock()
		d.mesh.SuspendGossip()
		d.configObservation.applied = 0
		d.configObservation.mu.Unlock()
		d.watchMeshConfig(ctx, configPath)
		return
	}
	d.watchFile(ctx, configPath, RefreshTriggerConfigChange)
}

// WatchState polls statePath and triggers Invalidate+Refresh whenever local
// reservation/failure memory changes on disk. This keeps cached snapshots in
// step with guarded execution and local placement memory.
func (d *Daemon) WatchState(ctx context.Context, statePath string) {
	d.watchFileWithFingerprint(ctx, statePath, RefreshTriggerStateChange, fingerprintStateFile)
}

// WatchSkills polls skillsPath and triggers Invalidate+Refresh whenever the
// learned skills/failures store changes on disk.
func (d *Daemon) WatchSkills(ctx context.Context, skillsPath string) {
	d.watchFile(ctx, skillsPath, RefreshTriggerSkillsChange)
}

// WatchDiscovery keeps a long-lived UDP discovery watcher aligned with the
// current config file and refreshes the daemon cache when beacon-derived nodes
// appear, change, or age out.
func (d *Daemon) WatchDiscovery(ctx context.Context, configPath string) {
	if d.beaconRegistry == nil {
		d.beaconRegistry = discovery.NewBeaconRegistry()
	}

	d.wg.Go(func() {

		var watcherCancel context.CancelFunc
		defer func() {
			if watcherCancel != nil {
				watcherCancel()
			}
		}()

		applyWatcher := func(data []byte) {
			if watcherCancel != nil {
				watcherCancel()
				watcherCancel = nil
			}
			_ = d.beaconRegistry.Reset()

			cfg, err := config.Parse(data)
			if err != nil || cfg == nil || cfg.Discovery == nil || !cfg.Discovery.Enabled {
				d.mu.Lock()
				if d.lastError == d.discoveryWarning {
					d.lastError = ""
				}
				d.discoveryWarning = ""
				var snapCopy *models.ClusterSnapshot
				snapshotPath := d.snapshotPath
				if d.snapshot != nil {
					newWarnings := make([]models.Warning, 0, len(d.snapshot.Warnings))
					for _, w := range d.snapshot.Warnings {
						if w.Kind != "discovery" {
							newWarnings = append(newWarnings, w)
						}
					}
					d.snapshot.Warnings = newWarnings
					snapCopy = snapshotview.Clone(d.snapshot)
					d.snapshotPublished.Store(snapCopy)
				}
				d.publishMetadataLocked()
				if snapCopy != nil && snapshotPath != "" {
					_ = d.writeSnapshotCache(snapshotPath, snapCopy)
				}
				d.mu.Unlock()
				return
			}

			watchCtx, cancel := context.WithCancel(ctx)
			join, err := discovery.StartBeaconWatcher(watchCtx, cfg, d.beaconRegistry, func() {
				d.scheduleRefresh(watchCtx, RefreshTriggerBeaconChange)
			})
			watcherCancel = func() { cancel(); join() }
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				slog.Error("daemon: failed to start discovery beacon watcher", "error", err)
				d.mu.Lock()
				d.lastError = err.Error()
				d.discoveryWarning = err.Error()
				var snapCopy *models.ClusterSnapshot
				snapshotPath := d.snapshotPath
				if d.snapshot != nil {
					models.AppendWarningIfMissing(d.snapshot, models.Warning{
						Kind:    "discovery",
						Message: err.Error(),
					})
					snapCopy = snapshotview.Clone(d.snapshot)
					d.snapshotPublished.Store(snapCopy)
				}
				d.publishMetadataLocked()
				if snapCopy != nil && snapshotPath != "" {
					_ = d.writeSnapshotCache(snapshotPath, snapCopy)
				}
				d.mu.Unlock()
				return
			}
			d.mu.Lock()
			if d.lastError == d.discoveryWarning {
				d.lastError = ""
			}
			d.discoveryWarning = ""
			var snapCopy *models.ClusterSnapshot
			snapshotPath := d.snapshotPath
			if d.snapshot != nil {
				newWarnings := make([]models.Warning, 0, len(d.snapshot.Warnings))
				for _, w := range d.snapshot.Warnings {
					if w.Kind != "discovery" {
						newWarnings = append(newWarnings, w)
					}
				}
				d.snapshot.Warnings = newWarnings
				snapCopy = snapshotview.Clone(d.snapshot)
				d.snapshotPublished.Store(snapCopy)
			}
			d.publishMetadataLocked()
			if snapCopy != nil && snapshotPath != "" {
				_ = d.writeSnapshotCache(snapshotPath, snapCopy)
			}
			d.mu.Unlock()
		}

		var observed uint64
		ticker := time.NewTicker(watchConfigPollInterval)
		defer ticker.Stop()
		for {
			data, version, err := d.readConfigVersion(configPath, false)
			if version != observed {
				observed = version
				if err != nil {
					data = nil
				}
				applyWatcher(data)
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (d *Daemon) watchFile(ctx context.Context, path, trigger string) {
	d.watchFileWithFingerprint(ctx, path, trigger, fingerprintFile)
}

func (d *Daemon) watchFileWithFingerprint(ctx context.Context, path, trigger string, fingerprintFn func(string) (configFingerprint, error)) {
	d.wg.Go(func() {

		lastFingerprint, err := fingerprintFn(path)
		if err != nil {
			reportWatchFingerprintError(path, trigger, err)
		}

		ticker := time.NewTicker(watchConfigPollInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				fingerprint, err := fingerprintFn(path)
				if err != nil {
					reportWatchFingerprintError(path, trigger, err)
					continue
				}
				if fingerprint != lastFingerprint {
					lastFingerprint = fingerprint
					d.Invalidate()
					_ = d.refreshWithTrigger(ctx, trigger)
				}
			}
		}
	})
}

// WatchMesh starts the mesh gossip layer and refreshes cache on peer events
func (d *Daemon) WatchMesh(ctx context.Context) {
	if d.mesh == nil {
		return
	}
	d.wg.Go(func() {

		d.mesh.OnPeerJoin = func(p mesh.Peer) {
			slog.Info("mesh: peer joined", "peer", p.Name)
			_ = d.RefreshWithTrigger(ctx, RefreshTriggerDiscovery)
		}

		d.mesh.OnPeerLeave = func(p mesh.Peer) {
			slog.Info("mesh: peer left", "peer", p.Name)
			_ = d.RefreshWithTrigger(ctx, RefreshTriggerDiscovery)
		}

		if err := d.mesh.Start(ctx); err != nil {
			slog.Error("mesh: failed to start", "error", err)
		}

		<-ctx.Done()
		d.mesh.Stop()
	})
}

// discardRefreshesLocked also covers the handoff between two refreshes. A
// later claim may enqueue fresh work unless the whole daemon has stopped.
func (d *Daemon) discardRefreshesLocked() {
	if d.cancelRefresh != nil {
		d.cancelRefresh()
	}
	clear(d.pendingTriggers)
	d.pendingRequestedAt = time.Time{}
}

func (d *Daemon) stopRefreshes() {
	d.ledger.SealIssuer()
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	d.refreshStopped = true
	d.discardRefreshesLocked()
}

// WaitStopped blocks until all background goroutines have finished or ctx
// expires. Call after cancelling the context passed to Start/WatchConfig to
// ensure in-flight refreshes complete before the process exits.
func (d *Daemon) WaitStopped(ctx context.Context) {
	if d.onDrained != nil {
		// Also seal an issuer used for manual refreshes without Start.
		d.stopRefreshes()
	}
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		return
	}
	d.pendingMu.Lock()
	active := d.refreshDone
	d.pendingMu.Unlock()
	if active != nil {
		select {
		case <-active:
		case <-ctx.Done():
			return
		}
	}
	if d.onDrained != nil && ctx.Err() == nil {
		if err := d.onDrained(ctx); err != nil {
			slog.Error("daemon: issuer drain incomplete", "error", err)
		}
	}
}

func (d *Daemon) Refresh(ctx context.Context) error {
	return d.RefreshWithTrigger(ctx, RefreshTriggerManual)
}

// Claim the queue before launching work. A blocked collector cannot stall
// configuration observation or cause a goroutine per pending hint.
func (d *Daemon) scheduleRefresh(ctx context.Context, trigger string) {
	requested := time.Now()
	if run, _ := d.claimRefresh(ctx, trigger, requested); run != nil {
		go d.drainRefreshes(run, trigger, requested)
	}
}

func (d *Daemon) refreshErrLocked() error {
	if d.refreshStopped {
		return context.Canceled
	}
	return d.refreshLifetime.Err()
}

type daemonQueuedRefreshKey struct{}

// WithDaemonQueue transfers ownership only when a refresh is accepted into
// the daemon queue. An immediate attempt still belongs to its caller. A
// queued attempt runs under the daemon lifetime and RefreshTimeout.
func WithDaemonQueue(ctx context.Context) context.Context {
	return context.WithValue(ctx, daemonQueuedRefreshKey{}, true)
}

// Remember distinct cancellation sources per trigger, coalescing repeated
// notices from each source. Bound retention and leave room for service hints.
func (d *Daemon) enqueueLocked(ctx context.Context, trigger string) error {
	const maxOwners = 64
	if ctx.Value(daemonQueuedRefreshKey{}) == true {
		ctx = d.refreshLifetime
	}
	key := ctx.Done()
	for part := range strings.SplitSeq(trigger, ",") {
		owners := d.pendingTriggers[part]
		for id, owner := range owners {
			if owner.Err() != nil {
				delete(owners, id)
			}
		}
		if len(owners) >= maxOwners && owners[key] == nil && key != d.refreshLifetime.Done() {
			return errors.New("daemon refresh queue full")
		}
	}
	// Preflight all labels first so a refused request schedules no work.
	for part := range strings.SplitSeq(trigger, ",") {
		if d.pendingTriggers[part] == nil {
			d.pendingTriggers[part] = make(map[<-chan struct{}]context.Context)
		}
		d.pendingTriggers[part][key] = ctx
	}
	return nil
}

func (d *Daemon) claimRefresh(ctx context.Context, trigger string, requested time.Time) (context.Context, error) {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := d.refreshErrLocked(); err != nil {
		return nil, err
	}
	if d.refreshDone != nil {
		if err := d.enqueueLocked(ctx, trigger); err != nil {
			return nil, err
		}
		if d.pendingRequestedAt.IsZero() {
			d.pendingRequestedAt = requested
		}
		return nil, nil
	}
	d.refreshDone = make(chan struct{})
	run, cancel := context.WithCancel(ctx)
	d.cancelRefresh = cancel
	return run, nil
}

func (d *Daemon) refreshWithTrigger(ctx context.Context, trigger string) error {
	requested := time.Now()
	run, err := d.claimRefresh(ctx, trigger, requested)
	if run == nil {
		return err
	}
	err = d.doRefresh(run, trigger)
	if next, queued, lifetime := d.takePending(requested); next != "" {
		go d.drainRefreshes(lifetime, next, queued)
	}
	return err
}

// takePending transfers ownership directly to the next batch or goes idle.
// A caller joining after this decision either sees an owner or becomes one.
func (d *Daemon) takePending(requested time.Time) (string, time.Time, context.Context) {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	d.maxRefreshLatency = max(d.maxRefreshLatency, time.Since(requested))
	d.cancelRefresh()
	d.cancelRefresh = nil
	d.refreshOwners = nil
	if d.refreshErrLocked() != nil {
		d.discardRefreshesLocked()
	}
	keys := make([]string, 0, len(d.pendingTriggers))
	live := make(map[<-chan struct{}]context.Context)
	for key, owners := range d.pendingTriggers {
		wanted := false
		for id, owner := range owners {
			if owner.Err() == nil {
				live[id] = owner
				wanted = true
			}
		}
		if wanted {
			keys = append(keys, key)
		}
	}
	queued := d.pendingRequestedAt
	clear(d.pendingTriggers)
	d.pendingRequestedAt = time.Time{}
	if len(keys) == 0 {
		close(d.refreshDone)
		d.refreshDone = nil
		return "", time.Time{}, nil
	}
	sort.Strings(keys)
	// A stopped watcher does not own the lifetime of unrelated requests
	// that arrived while its collector was running. Cancel a coalesced run
	// only when the last of its requesting owners goes away.
	run, cancel := context.WithCancel(d.refreshLifetime)
	var remaining atomic.Int32
	remaining.Store(int32(len(live)))
	var detach []func() bool
	for _, owner := range live {
		d.refreshOwners = append(d.refreshOwners, owner)
		detach = append(detach, context.AfterFunc(owner, func() {
			if remaining.Add(-1) == 0 {
				cancel()
			}
		}))
	}
	d.cancelRefresh = func() {
		for _, stop := range detach {
			stop()
		}
		cancel()
	}
	return strings.Join(keys, ","), queued, run
}

func (d *Daemon) drainRefreshes(parent context.Context, trigger string, requested time.Time) {
	for trigger != "" {
		ctx, cancel := context.WithTimeout(parent, RefreshTimeout)
		if ctx.Err() == nil {
			_ = d.doRefresh(ctx, trigger)
		}
		cancel()
		trigger, requested, parent = d.takePending(requested)
	}
}

func (d *Daemon) refreshErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	// A cancellation callback may not have run yet.
	if len(d.refreshOwners) != 0 && !slices.ContainsFunc(d.refreshOwners, func(c context.Context) bool { return c.Err() == nil }) {
		return context.Canceled
	}
	return d.refreshErrLocked()
}

func (d *Daemon) doRefresh(ctx context.Context, trigger string) error {
	// Advisory pre-refresh event
	events.EmitToBuffer(events.NoopEmitter{}, events.EventDaemonRefreshPre, map[string]any{
		events.PayloadKeyTrigger: trigger,
	})

	start := time.Now()
	d.publishMu.Lock()
	generation := d.snapshotGeneration
	d.publishMu.Unlock()
	if err := d.refreshErr(ctx); err != nil {
		return err
	}
	snap, err := d.collector(ctx)
	now := time.Now().UTC()
	if err == nil {
		err = d.refreshErr(ctx)
	}
	if err == nil && snap == nil {
		err = errors.New("collector returned no snapshot")
	}

	var st *state.ClusterState
	var stateWarning error
	var admission *models.PublicationAdmission
	var ledgerEntries []reservation.Entry
	loaded := err == nil && d.ledger != nil
	var loadErr error
	if loaded {
		loadErr = d.ledger.Load()
		if loadErr != nil {
			err = fmt.Errorf("load reservation ledger: %w", loadErr)
		} else {
			if !d.ledger.IsIssuer() {
				admission = publicationAdmission(snap)
			}
			ledgerEntries = d.ledger.Entries()
		}
	}
	if err == nil {
		st, stateWarning = state.Load()
		if st != nil {
			if state.Maintain(st) {
				var maintenance state.MaintenanceReport
				if err := state.Update(func(latest *state.ClusterState) error {
					maintenance = state.MaintainWithReport(latest)
					st = latest
					return nil
				}); err != nil {
					slog.Error("failed to save maintained state", "path", state.Path(), "error", err)
				} else {
					repairs.EmitAll(slog.Default().With("component", "state-maintenance"), maintenance.Receipts)
				}
			}
		}
		if stateWarning != nil && st == nil {
			err = stateWarning
		}
	}

	if err == nil {
		snap = snapshotview.Clone(snap)
		envelope, buildErr := publication.Build(publication.SourceDaemonCache, now, snap, ledgerEntries, loaded, st, stateWarning)
		if buildErr != nil {
			err = buildErr
		} else {
			envelope.Ledger.Admission = admission
			snap.Publication = envelope
			if loaded && d.ledger.IsIssuer() {
				envelope.Ledger.Isolated = true
				for i := range snap.Nodes {
					n := &snap.Nodes[i]
					if n.CapacityEligible() {
						n.CapacityUnavailable = d.ledger.IssuerCapacityIssue(*n)
					}
				}
				snap.ProjectEvidence(now)
				snapshotview.ApplyIssuerEntries(snap, st, ledgerEntries, loaded)
			} else {
				snapshotview.ApplyReservationEntries(snap, st, ledgerEntries, loaded)
			}
		}
	}

	var skillErr error
	var skillsUnavailable bool
	if err == nil {
		store, loadSkillsErr := skills.Load()
		skillErr, skillsUnavailable = loadSkillsErr, store == nil
	}
	d.publishMu.Lock()
	if generation != d.snapshotGeneration {
		// Count the completed attempt without changing the next generation's
		// trigger, deadlines, error or reservation limits.
		d.mu.Lock()
		d.refreshCount++
		d.publishMetadataLocked()
		d.mu.Unlock()
		d.publishMu.Unlock()
		return errors.New("snapshot invalidated during refresh")
	}
	if err == nil {
		err = d.refreshErr(ctx)
	}
	// Close admission while changing the published view. A canceled candidate
	// leaves the previous limits intact, but a failed ledger read cannot.
	cleared := d.ledger != nil && (err == nil || loadErr != nil)
	if cleared {
		d.ledger.SetNodeLimits(nil)
	}
	result := refreshResult{
		trigger: trigger, start: start, collectedAt: now,
		err: err, stateWarning: stateWarning, ledgerErr: loadErr, skillErr: skillErr, skillsUnavailable: skillsUnavailable,
	}
	snapCopy, publishErr := d.publishRefresh(ctx, snap, result)
	if d.ledger != nil && err == nil && snapCopy != nil {
		// A caller canceled while waiting for publication leaves the
		// previous accepted limits in place, with their original expiry.
		d.ledger.SetNodeLimits(snapCopy.Nodes)
		d.limitsWithdrawn = false
	} else if cleared {
		d.limitsWithdrawn = true
	}
	d.publishMu.Unlock()
	if publishErr != nil {
		return publishErr
	}

	slog.Debug("daemon: refresh ok", "trigger", trigger, "duration_ms", time.Since(start).Milliseconds(), "nodes", len(snapCopy.Nodes))
	events.EmitToBuffer(events.NoopEmitter{}, events.EventDaemonRefreshPost, map[string]any{
		events.PayloadKeyTrigger: trigger,
		"nodes":                  len(snapCopy.Nodes),
	})
	d.dispatchSnapshotHooks(snapCopy, trigger)
	return nil
}

type refreshResult struct {
	trigger                      string
	start, collectedAt           time.Time
	err, stateWarning, ledgerErr error
	skillErr                     error
	skillsUnavailable            bool
}

// publishRefresh runs under publishMu after checking the collection generation.
func (d *Daemon) publishRefresh(ctx context.Context, snap *models.ClusterSnapshot, result refreshResult) (*models.ClusterSnapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// Recheck after waiting for the ledger and snapshot locks. No I/O
	// separates this decision from accepting the new generation.
	if result.err == nil {
		if err := d.refreshErr(ctx); err != nil {
			// A canceled candidate keeps the limits that were in force. An
			// unavailable ledger, withdrawn admission, or no published
			// snapshot, cannot be restored. Leave lastError as the earlier
			// failure recorded it.
			if d.ledgerUnavailable || d.limitsWithdrawn {
				return nil, err
			}
			if prior := d.snapshotPublished.Load(); prior != nil {
				return prior, err
			}
			return nil, err
		}
	}
	if result.ledgerErr != nil || result.err == nil {
		d.ledgerUnavailable = result.ledgerErr != nil
	}

	now, trigger := result.collectedAt, result.trigger
	d.nextRefreshAt = now.Add(d.interval)
	d.lastTrigger = trigger
	if slices.Contains(strings.Split(trigger, ","), RefreshTriggerConfigChange) {
		d.lastConfigAt = now
	}
	d.refreshCount++
	d.lastRefreshDuration = time.Since(result.start)

	if err := result.err; err != nil {
		d.lastError = err.Error()
		d.publishMetadataLocked()
		slog.Warn("daemon: refresh failed", "trigger", trigger, "duration_ms", d.lastRefreshDuration.Milliseconds(), "error", err)
		return nil, err
	}

	// Detect nodes that degraded since the last refresh (complete → error/unreachable).
	// These are surfaced in Metadata.StaleNodes for operator visibility.
	var staleNodes []string
	previousSnapshot := d.snapshotPublished.Load()
	if previousSnapshot != nil && snap != nil {
		prevStatus := make(map[string]models.NodeStatus, len(previousSnapshot.Nodes))
		for _, n := range previousSnapshot.Nodes {
			prevStatus[n.Name] = n.Status
		}
		for _, n := range snap.Nodes {
			if prev, ok := prevStatus[n.Name]; ok &&
				prev == models.StatusComplete &&
				(n.Status == models.StatusError || n.Status == models.StatusUnreachable) {
				staleNodes = append(staleNodes, n.Name)
			}
		}
	}
	d.staleNodes = staleNodes

	d.snapshot = snap

	// Advisory snapshot collected event
	events.EmitToBuffer(events.NoopEmitter{}, events.EventSnapshotCollected, map[string]any{
		events.PayloadKeyTrigger: trigger,
		"node_count":             len(snap.Nodes),
	})

	if stateWarning := result.stateWarning; stateWarning != nil {
		d.snapshot.Warnings = append(d.snapshot.Warnings, models.Warning{
			Kind:    "state",
			Message: stateWarning.Error(),
		})
	}
	if skillErr := result.skillErr; skillErr != nil {
		if result.skillsUnavailable {
			d.lastError = skillErr.Error()
			d.collectedAt = now
			d.snapshotPublished.Store(snapshotview.Clone(d.snapshot))
			d.publishMetadataLocked()
			return nil, skillErr
		}
		d.snapshot.Warnings = append(d.snapshot.Warnings, models.Warning{
			Kind:    "skills",
			Message: skillErr.Error(),
		})
	}
	if d.discoveryWarning != "" {
		models.AppendWarningIfMissing(d.snapshot, models.Warning{
			Kind:    "discovery",
			Message: d.discoveryWarning,
		})
		d.lastError = d.discoveryWarning
	} else {
		d.lastError = ""
	}
	d.collectedAt = now

	// The mutable working snapshot must never alias a lock-free publication.
	// Discovery can update its warnings after this refresh releases d.mu.
	snapCopy := snapshotview.Clone(d.snapshot)
	snapshotPath := d.snapshotPath
	d.snapshotPublished.Store(snapCopy)
	d.publishMetadataLocked()
	// Serialize disk writes with invalidation too, so a late write cannot
	// recreate the removed cache. Snapshot and Meta readers remain lock-free.
	if snapshotPath != "" {
		if err := d.writeSnapshotCache(snapshotPath, snapCopy); err != nil {
			d.lastError = err.Error()
			d.publishMetadataLocked()
			return nil, err
		}
	}
	return snapCopy, nil
}

// AddOnSnapshotChanged registers a subscriber that will be invoked after each
// successful refresh whose content hash differs from the previous one seen
// by that subscriber. The returned function unregisters the hook.
//
// The daemon's interval refresh can produce a byte-identical snapshot when
// the cluster is idle; hooks are debounced per-subscriber so an idle cluster
// does not generate redundant notifications (OQ-5).
//
// The hook runs on the refresh goroutine after d.mu has been released. It
// must not call back into d.Snapshot() with a long-held read lock; clone the
// snapshot first if persistence is required beyond the callback.
//
// This API is intended for in-process consumers (MCP server, HTTP cache
// watcher). It is not part of the public HTTP surface.
func (d *Daemon) AddOnSnapshotChanged(fn SnapshotChangedFunc) (remove func()) {
	if fn == nil {
		return func() {}
	}
	id := uuid.NewString()
	d.hooksMu.Lock()
	if d.snapshotHooks == nil {
		d.snapshotHooks = make(map[string]*snapshotHook)
	}
	d.snapshotHooks[id] = &snapshotHook{fn: fn}
	d.hooksMu.Unlock()
	return func() {
		d.hooksMu.Lock()
		delete(d.snapshotHooks, id)
		d.hooksMu.Unlock()
	}
}

// dispatchSnapshotHooks fires every registered hook whose stored hash differs
// from the SHA-256 of snap. Must not be called with d.mu held.
//
// Errors from individual hooks are logged and swallowed; one bad subscriber
// must not block the others or the next refresh.
func (d *Daemon) dispatchSnapshotHooks(snap *models.ClusterSnapshot, trigger string) {
	if snap == nil {
		return
	}
	d.hooksMu.Lock()
	hooks := make([]*snapshotHook, 0, len(d.snapshotHooks))
	for _, h := range d.snapshotHooks {
		hooks = append(hooks, h)
	}
	d.hooksMu.Unlock()

	hash := hashSnapshot(snap)
	for _, h := range hooks {
		h.mu.Lock()
		if h.lastSet && h.lastHash == hash {
			h.mu.Unlock()
			continue
		}
		// Update before invocation so a re-entrant call from inside the hook
		// does not see a stale hash.
		h.lastHash = hash
		h.lastSet = true
		h.mu.Unlock()

		func(h *snapshotHook) {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("daemon: snapshot hook panic recovered",
						"trigger", trigger, "panic", r)
				}
			}()
			h.fn(snap, trigger)
		}(h)
	}
}

// hashSnapshot computes a deterministic SHA-256 over the entire snapshot by
// marshaling its fields to JSON. It intentionally zeroes out the Timestamp
// field first so that refresh timestamps do not defeat the debounce logic.
func hashSnapshot(snap *models.ClusterSnapshot) [sha256.Size]byte {
	if snap == nil {
		return [sha256.Size]byte{}
	}
	// Shallow copy the snapshot to zero out observation/publication identity so
	// time and a fresh publication ID do not defeat content debounce.
	snapCopy := *snap
	snapCopy.Timestamp = time.Time{}
	if snap.Publication != nil {
		publicationCopy := *snap.Publication
		publicationCopy.ID = ""
		publicationCopy.AssembledAt = time.Time{}
		publicationCopy.CacheAgeSec = 0
		publicationCopy.Facts.ObservedAt = time.Time{}
		snapCopy.Publication = &publicationCopy
	}

	// Use the canonical JSON for stability. A malformed snapshot will hash
	// to the empty struct, which still produces a deterministic value.
	data, err := json.Marshal(&snapCopy)
	if err != nil {
		return [sha256.Size]byte{}
	}
	return sha256.Sum256(data)
}

func fingerprintFile(path string) (configFingerprint, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return configFingerprint{}, nil
		}
		return configFingerprint{}, err
	}
	return configFingerprint{
		exists: true,
		sum:    sha256.Sum256(data),
	}, nil
}

func fingerprintStateFile(path string) (configFingerprint, error) {
	sum, exists, err := state.SemanticFingerprint(path)
	if err != nil {
		return configFingerprint{}, err
	}
	return configFingerprint{
		exists: exists,
		sum:    sum,
	}, nil
}

func (d *Daemon) Snapshot() (*models.ClusterSnapshot, bool) {
	snapshot := d.snapshotPublished.Load()
	if snapshot == nil {
		return nil, false
	}
	clone := snapshotview.Clone(snapshot)
	clone.ProjectEvidence(time.Now())
	if clone.Publication != nil {
		age := max(time.Since(clone.Publication.AssembledAt), 0)
		clone.Publication.CacheAgeSec = int64(age / time.Second)
	}
	return clone, true
}

func (d *Daemon) Invalidate() {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()
	d.snapshotGeneration++
	d.pendingMu.Lock()
	d.discardRefreshesLocked()
	d.pendingMu.Unlock()
	if d.ledger != nil {
		d.ledger.SetNodeLimits(nil)
	}
	d.limitsWithdrawn = true
	d.mu.Lock()
	path := d.snapshotPath
	d.snapshot = nil
	d.collectedAt = time.Time{}
	if d.discoveryWarning != "" {
		d.lastError = d.discoveryWarning
	} else {
		d.lastError = ""
	}
	d.snapshotPublished.Store(nil)
	d.publishMetadataLocked()
	if path != "" {
		_ = os.Remove(path)
	}
	d.mu.Unlock()
}

func (d *Daemon) Meta() Metadata {
	metaState := d.metaPublished.Load()
	if metaState == nil {
		metaState = &daemonMetadata{}
	}
	age := time.Duration(0)
	stale := false
	if !metaState.collectedAt.IsZero() {
		age = time.Since(metaState.collectedAt)
		stale = age > metaState.staleThreshold
	}

	meta := Metadata{
		Source:             "daemon-cache",
		Ready:              metaState.ready,
		LedgerUnavailable:  metaState.ledgerUnavailable,
		PublicationID:      metaState.publicationID,
		RefreshIntervalSec: int(metaState.interval / time.Second),
		LastRefreshTrigger: metaState.lastTrigger,
		LastConfigEventAt:  metaState.lastConfigAt,
		CollectedAt:        metaState.collectedAt,
		NextRefreshAt:      metaState.nextRefreshAt,
		LastError:          metaState.lastError,
		SnapshotPath:       metaState.snapshotPath,
		Version:            Version,
		CacheAgeSec:        int(age.Seconds()),
		Stale:              stale,
		StaleThresholdSec:  int(metaState.staleThreshold / time.Second),
		RouteProbeStats:    routeProbeStats(),
		Commit:             metaState.commit,
		StartedAt:          metaState.startedAt,
		PID:                metaState.pid,
		Executable:         metaState.executable,
	}
	mesh := d.mesh
	if mesh != nil {
		meta.MeshPeers = len(mesh.ActivePeers())
	}
	if reason := d.meshRestartReason.Load(); reason != nil {
		meta.MeshRestartRequired, meta.MeshRestartReason = true, *reason
	}
	meta.RefreshCount = metaState.refreshCount
	meta.LastRefreshMs = metaState.lastRefreshDuration.Milliseconds()
	d.pendingMu.Lock()
	meta.MaxRefreshLatencyMs = d.maxRefreshLatency.Milliseconds()
	d.pendingMu.Unlock()
	meta.StaleNodes = append([]string(nil), metaState.staleNodes...)
	if metaState.freshness != nil {
		freshness := *metaState.freshness
		meta.Freshness = &freshness
	}

	ledger := d.ledger
	if ledger != nil {
		meta.ReservedMB = ledger.Summary().TotalReservedMB
	} else if st, err := state.Load(); st != nil {
		for _, ns := range st.Nodes {
			meta.ReservedMB += ns.ReservedMB
		}
		if err != nil && meta.LastError == "" {
			meta.LastError = err.Error()
		}
	}

	return meta
}

func (d *Daemon) publishMetadataLocked() {
	var (
		ready         bool
		publicationID string
		freshness     *models.DiscoveryFreshness
	)
	if snapshot := d.snapshotPublished.Load(); snapshot != nil {
		ready = true
		if snapshot.Publication != nil {
			publicationID = snapshot.Publication.ID
		}
		if snapshot.Freshness != nil {
			copy := *snapshot.Freshness
			freshness = &copy
		}
	}
	d.metaPublished.Store(&daemonMetadata{
		ready:               ready && !d.ledgerUnavailable,
		ledgerUnavailable:   d.ledgerUnavailable,
		publicationID:       publicationID,
		freshness:           freshness,
		interval:            d.interval,
		staleThreshold:      d.staleThreshold,
		snapshotPath:        d.snapshotPath,
		collectedAt:         d.collectedAt,
		nextRefreshAt:       d.nextRefreshAt,
		lastTrigger:         d.lastTrigger,
		lastConfigAt:        d.lastConfigAt,
		lastError:           d.lastError,
		refreshCount:        d.refreshCount,
		lastRefreshDuration: d.lastRefreshDuration,
		staleNodes:          append([]string(nil), d.staleNodes...),
		commit:              d.commit,
		startedAt:           d.startedAt,
		pid:                 d.pid,
		executable:          d.executable,
	})
}

func CanReserve(snap *models.ClusterSnapshot, node string, mb int64) bool {
	return execution.CanReserve(snap, node, mb)
}

func (d *Daemon) defaultCollector(registry *discovery.BeaconRegistry) Collector {
	return func(ctx context.Context) (*models.ClusterSnapshot, error) {
		cfg, err := d.loadConfig(config.DefaultConfigPath())
		if err != nil {
			return nil, err
		}

		runCtx, cancel := context.WithTimeout(ctx, RefreshTimeout)
		defer cancel()

		var result discovery.Result
		if registry != nil && cfg.Discovery != nil && cfg.Discovery.Enabled {
			result = discovery.DiscoverSeededResult(runCtx, cfg, registry.Snapshot())
			result.Freshness = registry.Freshness(cfg, len(cfg.Nodes))
		} else {
			result = discovery.DiscoverResult(runCtx, cfg)
		}
		snap := snapshot.Build(result.Nodes)
		if snap == nil {
			snap = &models.ClusterSnapshot{}
		}
		snap.Freshness = result.Freshness
		for _, warning := range result.Warnings {
			models.AppendWarningIfMissing(snap, warning)
		}
		if snap.Freshness != nil && snap.Freshness.Warning != "" {
			models.AppendWarningIfMissing(snap, models.Warning{
				Kind:    "discovery",
				Message: snap.Freshness.Warning,
			})
		}
		if err := runCtx.Err(); err != nil {
			return nil, err
		}
		return snap, nil
	}
}

func persistSnapshot(path string, snap *models.ClusterSnapshot) error {
	if snap == nil {
		return errors.New("nil snapshot")
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	return persist.WritePrivateFileAtomic(path, data)
}

func cloneSnapshot(snap *models.ClusterSnapshot) *models.ClusterSnapshot {
	return snapshotview.Clone(snap)
}

func CloneSnapshot(snap *models.ClusterSnapshot) *models.ClusterSnapshot {
	return cloneSnapshot(snap)
}

// ApplyReservationView overlays locally persisted reservations onto a snapshot
// so read paths can reason about allocatable RAM without requiring daemon-only
// semantics.
func ApplyReservationView(snap *models.ClusterSnapshot, st *state.ClusterState, ledger *reservation.Ledger) {
	snapshotview.ApplyReservationView(snap, st, ledger)
}

func (d *Daemon) MaxRefreshLatency() time.Duration {
	d.pendingMu.Lock()
	defer d.pendingMu.Unlock()
	return d.maxRefreshLatency
}
