// Package reservation implements a double-entry reservation ledger for node RAM and VRAM.
// Persisted on disk and wired into the daemon, guarded execution, snapshot overlays, and CLI.

// Integration: The daemon holds the Ledger. Placement consults it for
// allocatable headroom. Execution creates/releases entries via the Ledger API.
package reservation

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/repairs"
)

// EventEmitter receives advisory reservation lifecycle events. It is optional;
// callers that do not configure one retain the ledger's core behavior.
type EventEmitter func(name string, payload map[string]any)

var emitEvent EventEmitter

// SetEventEmitter configures the advisory reservation event sink.
func SetEventEmitter(emitter EventEmitter) {
	emitEvent = emitter
}

func emitReservationEvent(name string, payload map[string]any) {
	if emitEvent != nil {
		emitEvent(name, payload)
	}
}

// Entry represents a single reservation on a node.
type Entry struct {
	ID             string                 `json:"id"`
	Node           string                 `json:"node"`
	TargetStableID string                 `json:"target_stable_id,omitempty"`
	OwnerExecID    string                 `json:"owner_exec_id"`
	OwnerSurface   string                 `json:"owner_surface"`
	OwnerPID       int                    `json:"owner_pid,omitempty"`
	OwnerOrigin    models.ExecutionOrigin `json:"owner_origin,omitempty"`
	RAMMB          int64                  `json:"ram_mb"`
	VRAMMB         int64                  `json:"vram_mb,omitempty"`
	CreatedAt      time.Time              `json:"created_at"`
	LastHeartbeat  time.Time              `json:"last_heartbeat"`
	ExpiresAt      time.Time              `json:"expires_at,omitempty"` // 0 = no hard expiry
	Description    string                 `json:"description,omitempty"`
	Managed        ManagedHold            `json:"managed,omitempty,omitzero"`
}

// IsStale returns true if the entry has missed its heartbeat window.
func (e Entry) IsStale(now time.Time, window time.Duration) bool {
	if e.Managed != (ManagedHold{}) {
		return false
	}
	diff := now.Sub(e.LastHeartbeat)
	if diff < 0 {
		return false
	}
	return diff > window
}

// IsExpired includes the deadline itself.
func (e Entry) IsExpired(now time.Time) bool {
	return e.Managed == (ManagedHold{}) && !e.ExpiresAt.IsZero() && !now.Before(e.ExpiresAt)
}

type LivenessState string

const (
	LivenessActive  LivenessState = "active"
	LivenessStale   LivenessState = "stale"
	LivenessExpired LivenessState = "expired"
)

// ClassifyLiveness classifies the entry's liveness state based on full limits.
func (e Entry) ClassifyLiveness(now time.Time, limits Limits) LivenessState {
	if e.Managed != (ManagedHold{}) {
		return LivenessActive
	}
	if e.IsExpired(now) {
		return LivenessExpired
	}
	if !e.LastHeartbeat.IsZero() {
		diff := now.Sub(e.LastHeartbeat)
		if diff > 0 && diff > limits.HeartbeatStaleWindow {
			return LivenessStale
		}
	} else {
		diff := now.Sub(e.CreatedAt)
		if diff > 0 && diff > limits.LegacyStaleWindow {
			return LivenessStale
		}
	}
	return LivenessActive
}

// NodeSummary aggregates reservation state for a single node.
type NodeSummary struct {
	Node           string  `json:"node"`
	TotalRAMMB     int64   `json:"total_ram_mb"`
	ReservedRAMMB  int64   `json:"reserved_ram_mb"`
	ReservedVRAMMB int64   `json:"reserved_vram_mb"`
	ActiveEntries  int     `json:"active_entries"`
	StaleEntries   int     `json:"stale_entries"`
	UtilizationPct float64 `json:"utilization_pct"`
}

// ClusterSummary aggregates reservation state across all nodes.
type ClusterSummary struct {
	Nodes           []NodeSummary `json:"nodes"`
	TotalReservedMB int64         `json:"total_reserved_mb"`
	TotalVRAMMB     int64         `json:"total_vram_mb"`
	ActiveEntries   int           `json:"active_entries"`
	StaleEntries    int           `json:"stale_entries"`
}

// Limits controls over-commitment policy.
type Limits struct {
	// MaxOvercommitRatio is the max ratio of reserved/total RAM per node.
	// 1.0 = no overcommit. 1.5 = allow 50% overcommit. 0 = unlimited.
	MaxOvercommitRatio float64 `yaml:"max_overcommit_ratio" json:"max_overcommit_ratio"`
	// SystemReserveMB is RAM held back from allocation (default 1024).
	SystemReserveMB int64 `yaml:"system_reserve_mb" json:"system_reserve_mb"`
	// HeartbeatStaleWindow is how long since last heartbeat before stale.
	HeartbeatStaleWindow time.Duration `yaml:"heartbeat_stale_window" json:"heartbeat_stale_window"`
	// MaxEntriesPerNode caps concurrent reservations per node.
	MaxEntriesPerNode int `yaml:"max_entries_per_node" json:"max_entries_per_node"`
	// LegacyStaleWindow is the legacy fallback stale window for zero heartbeats.
	LegacyStaleWindow time.Duration `yaml:"legacy_stale_window" json:"legacy_stale_window"`
}

// DefaultLimits returns conservative defaults.
func DefaultLimits() Limits {
	return Limits{
		MaxOvercommitRatio:   1.0, // no overcommit
		SystemReserveMB:      1024,
		HeartbeatStaleWindow: 2 * time.Minute,
		MaxEntriesPerNode:    32,
		LegacyStaleWindow:    45 * time.Minute,
	}
}

// grantedRetention is how long a ledger remembers a lease it granted after the
// lease leaves the ledger file, so a late Release of a lease another process
// removed still succeeds.
const grantedRetention = time.Hour

// Ledger is the central reservation accounting system.
type Ledger struct {
	mu      sync.RWMutex
	entries map[string]*Entry // key: entry ID
	limits  Limits
	logger  *slog.Logger
	now     func() time.Time

	// Limit changes must be ordered with the final admission decision and
	// replacement, but never block revocation behind a wait for the file lock.
	limitsMu     sync.RWMutex
	nodeObserved map[string]time.Time

	// nodeRAM maps node name → total RAM in MB (populated from snapshots).
	nodeRAM map[string]int64
	// nodeTargets binds names to the physical targets observed at grant time.
	nodeTargets map[string]string
	owners      ChargeOwners

	// granted holds the IDs this ledger reserved and has not released. A reload
	// can drop one that another process removed; Release then treats it as
	// already released rather than unknown.
	granted map[string]time.Time

	// nodeReserve maps node name → system reserve in MB (per-node override).
	// When zero or missing, falls back to limits.SystemReserveMB.
	nodeReserve map[string]int64

	// fileMu serializes disk persistence (file-lock bookkeeping + marshal +
	// atomic write) across goroutines. It is always acquired before mu when
	// both are needed. Holding it during I/O leaves mu free so concurrent
	// readers are not blocked while the ledger is written to disk.
	fileMu   sync.Mutex
	lockFile *os.File     // file lock for cross-process synchronization
	issuer   *issuerLease // non-nil only for an isolated ordinary issuer

	// Metrics
	totalReserved   int64
	totalReleased   int64
	totalReclaimed  int64
	reserveFailures int64
}

// NewLedger creates a reservation ledger.
func NewLedger(limits Limits, logger *slog.Logger) *Ledger {
	if logger == nil {
		logger = slog.Default()
	}
	return &Ledger{
		entries:     make(map[string]*Entry),
		limits:      limits,
		logger:      logger.With("component", "reservation-ledger"),
		nodeRAM:     make(map[string]int64),
		nodeReserve: make(map[string]int64),
		granted:     make(map[string]time.Time),
		now:         time.Now,
	}
}

// SetNodeCapacity updates the total RAM capacity for a node.
// Called when snapshots are refreshed.
func (l *Ledger) SetNodeCapacity(node string, totalRAMMB int64) {
	if l.IsIssuer() {
		return
	}
	l.limitsMu.Lock()
	defer l.limitsMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nodeRAM[node] = totalRAMMB
}

// SetNodeReserve updates the system reserve override for a node.
// A value <= 0 clears the override and falls back to limits.SystemReserveMB.
func (l *Ledger) SetNodeReserve(node string, reserveMB int64) {
	if l.IsIssuer() {
		return
	}
	l.limitsMu.Lock()
	defer l.limitsMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	if reserveMB <= 0 {
		delete(l.nodeReserve, node)
		return
	}
	l.nodeReserve[node] = reserveMB
}

// SetNodeLimits replaces the whole snapshot's capacity, keeping existing
// commitments even when their node disappears. A nil snapshot revokes grants.
func (l *Ledger) SetNodeLimits(nodes []models.NodeFacts) {
	l.limitsMu.Lock()
	defer l.limitsMu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.nodeRAM)
	clear(l.nodeReserve)
	l.nodeTargets = make(map[string]string)
	l.nodeObserved = make(map[string]time.Time)
	now := l.now()
	rows := models.CapacityView(nodes)
	l.owners = NewChargeOwners(rows)
	for _, n := range rows {
		// A cleared binding may reflect a conflict hidden by deduplication
		// in an older publication. Never recreate it by name.
		if !n.CapacityEligible() || n.ObservedStableID() != n.ReservationTargetID || l.IssuerCapacityIssue(n) != "" {
			continue
		}
		l.nodeRAM[n.Name] = n.Resources.RAMTotalMB
		// Preserve an explicit invalid source. It must not become eligible
		// later when the wall clock catches up with a future timestamp.
		if n.CoreIssue(now) == "" {
			l.nodeObserved[n.Name] = n.CollectedAt
		} else {
			l.nodeObserved[n.Name] = time.Time{}
		}
		if n.SystemReserveMB > 0 {
			l.nodeReserve[n.Name] = n.SystemReserveMB
		}
		if target := n.ReservationTargetID; target != "" {
			l.nodeTargets[n.Name] = target
		}
	}
}

func (l *Ledger) systemReserveFor(node string) int64 {
	if r, ok := l.nodeReserve[node]; ok && r > 0 {
		return r
	}
	return l.limits.SystemReserveMB
}

// Reserve attempts to create a reservation. Returns the Entry on success.
// Fails if node capacity is unknown or if it would violate overcommit limits
// or per-node caps.
func (l *Ledger) Reserve(req Entry) (*Entry, error) {
	return l.ReserveContext(context.Background(), req)
}

func checkOrdinaryRequest(req Entry) error {
	if req.Managed != (ManagedHold{}) || strings.HasPrefix(req.ID, managedIDPrefix) {
		return ErrManagedHold
	}
	if !validLeaseID(req.ID) || strings.HasPrefix(req.ID, leasePrefix) || strings.HasPrefix(req.ID, operationPrefix) {
		return errors.New("reservation: invalid or reserved lease ID")
	}
	if req.VRAMMB != 0 {
		return errors.New("reservation: ordinary grants require zero VRAM; a device-bound managed claim is required for VRAM")
	}
	return nil
}

// ReserveContext admits an ordinary RAM grant under the caller's deadline.
func (l *Ledger) ReserveContext(ctx context.Context, req Entry) (*Entry, error) {
	if err := checkOrdinaryRequest(req); err != nil {
		return nil, err
	}
	return l.reserve(ctx, l.path(), req, grantWindow{}, nil, nil)
}

type grantWindow struct {
	intent      string // optional anonymous request fingerprint
	ttl         time.Duration
	observedAt  time.Time // set only for a standalone snapshot grant
	before      time.Time
	sourceLimit time.Duration
}

// ReserveFromSnapshot uses a private ledger. The optional relative TTL is
// resolved at admission and is required for anonymous triangle requests.
// Reclamation and admission share one write, so refusal cannot persist a sweep.
func ReserveFromSnapshot(ctx context.Context, req Entry, snap *models.ClusterSnapshot, maxAge time.Duration, ttl ...time.Duration) (*Entry, error) {
	var window grantWindow
	if len(ttl) != 0 {
		if len(ttl) != 1 || ttl[0] <= 0 || ttl[0] > MaxLeaseTTL || !req.ExpiresAt.IsZero() {
			return nil, errors.New("invalid lease duration")
		}
		var err error
		req, window, err = legacyGrant(req, "lease", ttl[0])
		if err != nil {
			return nil, err
		}
	} else if err := checkOrdinaryRequest(req); err != nil {
		return nil, err
	}
	if snap == nil || snap.Timestamp.IsZero() || maxAge <= 0 {
		return nil, errors.New("reservation: snapshot time and positive freshness window required")
	}
	if snap.Publication != nil && snap.Publication.Ledger.Isolated {
		return nil, errors.New("reservation: isolated snapshots require the owning issuer")
	}
	window.observedAt, window.before, window.sourceLimit = snap.Timestamp, snap.Timestamp.Add(maxAge), min(maxAge, models.CoreMaxAge)
	now := time.Now()
	if now.Before(window.observedAt) || !now.Before(window.before) {
		return nil, errors.New("reservation: cluster snapshot is stale or from the future")
	}
	l := NewLedger(DefaultLimits(), nil)
	l.SetNodeLimits(snap.Nodes)
	if at := l.nodeObserved[req.Node]; !at.IsZero() {
		if deadline := at.Add(window.sourceLimit); deadline.Before(window.before) {
			window.before = deadline
		}
	}
	ctx, cancel := context.WithDeadline(ctx, window.before)
	defer cancel()
	return l.reserve(ctx, Path(), req, window, nil, nil)
}

func (l *Ledger) reserve(ctx context.Context, path string, req Entry, window grantWindow,
	store *ManagedLedger, managedAdmission func(context.Context) (ManagedObservation, error)) (*Entry, error) {
	if err := l.lockWriter(ctx); err != nil {
		return nil, err
	}
	defer l.fileMu.Unlock()

	var root *os.Root
	if store != nil {
		var err error
		root, err = store.open()
		if err != nil {
			return nil, err
		}
		defer root.Close()
	}
	wasLocked := l.lockFile != nil
	if store == nil && wasLocked && l.lockFile.Name() != path+".lock" {
		return nil, fmt.Errorf("reservation: existing lock belongs to another ledger")
	}
	if !wasLocked {
		lockCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var err error
		if store != nil {
			err = l.lockManagedStore(lockCtx, store, root)
		} else {
			err = l.lockFileAtLocked(lockCtx, path)
		}
		if err != nil {
			return nil, err
		}
		defer l.unlockFileLocked()
	}
	var observation ManagedObservation
	var reclaimReceipts []repairs.RepairEvent
	var reclaimedMB int64
	if store == nil {
		if err := l.reloadAtLocked(path); err != nil {
			return nil, fmt.Errorf("reservation: cannot persist ledger without reloading committed state: %w", err)
		}
		if !window.observedAt.IsZero() {
			l.mu.Lock()
			if l.entries[req.ID] != nil {
				l.mu.Unlock()
				return nil, fmt.Errorf("%w %q", ErrDuplicateID, req.ID)
			}
			_, reclaimReceipts, reclaimedMB = l.dropInactiveLocked(false)
			l.mu.Unlock()
		}
	} else {
		if err := store.verifyHeldLock(l.lockFile); err != nil {
			return nil, err
		}
		// An absent, ambiguous or historic unbound commitment cannot serve as
		// an empty pool. Read the same committed ledger under the writer lock.
		data, err := store.read(root)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrManagedHold, err)
		}
		records, managed, err := ledgerRecords(data, true)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid persisted ledger: %w", ErrManagedHold, err)
		}
		entries, err := decodeManagedEntries(records, managed, false)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrManagedHold, err)
		}
		// Reclaim in memory only, unannounced. The grant below persists the
		// result through the bound directory and only then logs and counts
		// it; nothing is written by pathname here.
		reclaimReceipts, reclaimedMB = l.loadEntriesQuietLocked(entries)
		// A dead unbound lease is reclaimed like any other; a live one keeps
		// admission unavailable until it is released or reclaimed.
		if err := l.requireBoundEntries(); err != nil {
			return nil, err
		}
		observation, err = managedAdmission(ctx)
		if errors.Is(err, ErrManagedHold) {
			return nil, err
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrManagedHold, err)
		}
		if err := store.Check(); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var snap []*Entry
	var reservedMetricBefore int64
	var replay bool
	l.limitsMu.RLock()
	holdingLimits := true
	defer func() {
		if holdingLimits {
			l.limitsMu.RUnlock()
		}
	}()
	result, err := func() (*Entry, error) {
		l.mu.Lock()
		defer l.mu.Unlock()

		if req.ID == "" {
			return nil, fmt.Errorf("reservation: entry ID required")
		}
		if req.Node == "" {
			return nil, fmt.Errorf("reservation: node required")
		}
		if req.RAMMB <= 0 {
			return nil, fmt.Errorf("reservation: RAM must be > 0")
		}
		if req.VRAMMB < 0 {
			return nil, fmt.Errorf("reservation: VRAM must be >= 0")
		}
		target := l.nodeTargets[req.Node]
		if expected := models.NormalizeStableID(req.TargetStableID); expected != "" && expected != target {
			if managedAdmission != nil {
				return nil, fmt.Errorf("%w: target identity changed or is unavailable", ErrManagedHold)
			}
			return nil, fmt.Errorf("reservation: target identity changed or is unavailable")
		}
		req.TargetStableID = target
		if l.IsIssuer() && !boundEntry(req) {
			return nil, fmt.Errorf("reservation: isolated issuer requires a verified target")
		}

		totalRAM, ok := l.nodeRAM[req.Node]
		if !ok || totalRAM <= 0 {
			l.reserveFailures++
			return nil, fmt.Errorf("reservation: node %q capacity unknown", req.Node)
		}

		// Check existing
		if previous, exists := l.entries[req.ID]; exists {
			if managedAdmission != nil && previous.Managed.Owner == req.Managed.Owner &&
				previous.Managed.DeviceFingerprint == req.Managed.DeviceFingerprint && previous.TargetStableID == target &&
				previous.RAMMB == req.RAMMB && previous.VRAMMB == req.VRAMMB {
				replay = true
				copy := *previous
				return &copy, nil
			}
			return nil, fmt.Errorf("%w %q", ErrDuplicateID, req.ID)
		}
		// Check per-node cap
		nodeCount := 0
		var nodeReserved int64
		var clusterReserved int64
		var parentEntry *Entry
		var hasManaged bool
		var parentID string
		if !l.IsIssuer() {
			parentID = os.Getenv("AXIS_EXECUTION_PARENT_ID")
		}
		for _, e := range l.entries {
			// Capacity uses the current entries, including another process's
			// leases reloaded under the file lock, not cumulative metrics.
			if e.RAMMB < 0 || e.RAMMB > math.MaxInt64-clusterReserved {
				l.reserveFailures++
				return nil, fmt.Errorf("reservation: RAM accounting overflow")
			}
			clusterReserved += e.RAMMB
			if e.Managed != (ManagedHold{}) {
				hasManaged = true
				if managedAdmission != nil && e.Managed.Owner.DeploymentID == req.Managed.Owner.DeploymentID &&
					e.Managed.Owner.Generation == req.Managed.Owner.Generation {
					return nil, fmt.Errorf("%w: deployment generation already holds capacity", ErrManagedHold)
				}
			}
			if l.owners.Node(*e) == req.Node {
				nodeCount++
				nodeReserved += e.RAMMB
				if managedAdmission == nil && e.Managed == (ManagedHold{}) && parentID != "" && (e.ID == parentID || e.OwnerExecID == parentID) {
					parentEntry = e
				}
			}
		}
		// Parent credit and unlimited overcommit do not change the stored sum.
		if req.RAMMB > math.MaxInt64-clusterReserved {
			l.reserveFailures++
			return nil, fmt.Errorf("reservation: RAM accounting overflow")
		}
		if parentEntry != nil {
			nodeReserved -= parentEntry.RAMMB
		}

		if l.limits.MaxEntriesPerNode > 0 && nodeCount >= l.limits.MaxEntriesPerNode {
			l.reserveFailures++
			return nil, fmt.Errorf("reservation: node %q at max entries (%d)", req.Node, l.limits.MaxEntriesPerNode)
		}

		// Check overcommit ratio
		if l.limits.MaxOvercommitRatio > 0 {
			allocatable := totalRAM - l.systemReserveFor(req.Node)
			if allocatable <= 0 {
				l.reserveFailures++
				return nil, fmt.Errorf("reservation: node %q has no allocatable RAM after system reserve", req.Node)
			}
			newTotal := nodeReserved + req.RAMMB
			ratio := float64(newTotal) / float64(allocatable)
			if ratio > l.limits.MaxOvercommitRatio {
				l.reserveFailures++
				return nil, fmt.Errorf("reservation: node %q would exceed overcommit ratio (%.2f > %.2f, reserved=%dMB, allocatable=%dMB)",
					req.Node, ratio, l.limits.MaxOvercommitRatio, newTotal, allocatable)
			}
		}

		now := l.now()
		if managedAdmission != nil && !now.Before(window.before) {
			return nil, fmt.Errorf("%w: reservation dispatch window expired", ErrManagedHold)
		}
		if managedAdmission != nil || hasManaged {
			// Only managed admission needs a verified target and a fully
			// bound ledger. An ordinary grant still shares RAM and VRAM with
			// any managed hold on the same node or target.
			budget, err := l.measureCommitments(req.Node, managedAdmission != nil)
			if err != nil {
				return nil, err
			}
			if err := budget.check(req); err != nil {
				return nil, err
			}
			if managedAdmission != nil {
				if err := budget.grantLimits(&req, observation, now, totalRAM, l.systemReserveFor(req.Node)); err != nil {
					return nil, err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !window.observedAt.IsZero() {
			now = l.now()
			if now.Before(window.observedAt) || !now.Before(window.before) {
				return nil, errors.New("reservation: snapshot no longer fresh at admission")
			}
		}
		if managedAdmission == nil && !l.currentSource(req.Node, l.now(), window.sourceLimit) {
			return nil, errors.New("reservation: source measurement missing, incomplete, stale or from the future")
		}
		if managedAdmission == nil {
			// Refuse before the ID is spent. The caller's expiry is checked
			// again at admission, in case the clock steps back in between.
			if window.ttl > MaxLeaseTTL || (!req.ExpiresAt.IsZero() && req.ExpiresAt.Sub(l.now()) > MaxLeaseTTL) {
				return nil, fmt.Errorf("reservation: lease expiry exceeds the %v maximum", MaxLeaseTTL)
			}
			// Keep readers free during durable history I/O. Both writer locks
			// and the capacity read lock still fence changes to admission.
			l.mu.Unlock()
			err := l.spendLease(path, req.ID, window.intent)
			l.mu.Lock()
			if err != nil {
				return nil, err
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var reversed bool
			now, reversed = l.leaseTime()
			// A caller's deadline may precede preparation expiry. After
			// writer waits, cancellation propagation can lag the deadline.
			// Compare on the local monotonic clock, not the issuer wall clock.
			// A deadline or a closed window leaves the image unchanged so a
			// late attempt can still be reconciled. A reversed clock or an
			// expiry that cannot follow admission has already staged a
			// one-shot fingerprint, and that key stays spent.
			if deadline, ok := ctx.Deadline(); l.IsIssuer() && ok && !time.Now().Before(deadline) {
				return nil, context.DeadlineExceeded
			}
			if reversed {
				return nil, l.refuseIssuerSpend(ErrReconcile)
			}
			if l.IsIssuer() && !window.before.IsZero() && !now.Before(window.before) {
				return nil, ErrReconcile
			}
			if !l.currentSource(req.Node, now, window.sourceLimit) ||
				(!window.observedAt.IsZero() && (now.Before(window.observedAt) || !now.Before(window.before))) {
				// Lapsed evidence is neither a deadline nor a closed window.
				return nil, l.refuseIssuerSpend(errors.New("reservation: observation expired during admission"))
			}
			if window.ttl > 0 {
				req.ExpiresAt = now.Add(window.ttl)
			}
			if !req.ExpiresAt.IsZero() && req.ExpiresAt.Sub(now) > MaxLeaseTTL {
				return nil, l.refuseIssuerSpend(fmt.Errorf("reservation: lease expiry exceeds the %v maximum", MaxLeaseTTL))
			}
			if l.IsIssuer() && !req.ExpiresAt.IsZero() && !req.ExpiresAt.After(now) {
				return nil, l.refuseIssuerSpend(errors.New("reservation: grant expiry must follow admission"))
			}
		}
		req.CreatedAt = now
		if managedAdmission == nil {
			req.LastHeartbeat = now
		}
		l.entries[req.ID] = &req
		reservedMetricBefore = l.totalReserved
		// The cumulative grant metric saturates; it cannot limit current capacity.
		if l.totalReserved < 0 || req.RAMMB > math.MaxInt64-l.totalReserved {
			l.totalReserved = math.MaxInt64
		} else {
			l.totalReserved += req.RAMMB
		}
		snap = l.snapshotEntriesLocked()
		return &req, nil
	}()
	if err != nil {
		return result, err
	}
	if replay {
		if err := store.sync(root); err != nil {
			return nil, fmt.Errorf("reservation: sync managed hold: %w", err)
		}
		return result, nil
	}

	// An unwritten lease would vanish at the next reload while its task runs.
	var writeErr error
	if store == nil {
		writeErr = l.writeSnapshotAt(path, snap)
	} else {
		var data []byte
		data, writeErr = encodeLedgerSnapshot(snap)
		if writeErr == nil {
			writeErr = writeManagedLedger(store, root, data)
		}
	}
	l.limitsMu.RUnlock()
	holdingLimits = false
	if writeErr != nil {
		committed, readErr := l.readAfterWriteFailure(path, store, root)
		l.mu.Lock()
		if readErr == nil {
			l.entries = make(map[string]*Entry, len(committed))
			for _, record := range committed {
				l.entries[record.ID] = record
			}
			if l.entries[req.ID] == nil {
				l.totalReserved = reservedMetricBefore
			}
		}
		l.reserveFailures++
		l.mu.Unlock()
		l.logger.Error("failed to verify reservation persistence", "id", req.ID, "error", writeErr)
		if store == nil {
			return nil, fmt.Errorf("%w: persist ledger: %w", ErrReconcile, errors.Join(writeErr, readErr))
		}
		return nil, fmt.Errorf("reservation: persist ledger: %w", errors.Join(writeErr, readErr))
	}
	// Leases staged for reclamation are now persisted with the grant.
	repairs.EmitAll(l.logger, reclaimReceipts)
	if len(reclaimReceipts) > 0 {
		l.mu.Lock()
		l.totalReclaimed += reclaimedMB
		l.mu.Unlock()
		l.logger.Info("reservations reclaimed with grant", "count", len(reclaimReceipts), "ram_mb", reclaimedMB)
	}
	l.mu.Lock()
	l.granted[req.ID] = l.now()
	l.mu.Unlock()

	l.logger.Info("reservation created",
		"id", req.ID,
		"node", req.Node,
		"ram_mb", req.RAMMB,
		"owner", req.OwnerSurface,
	)

	// Advisory event for external observers
	emitReservationEvent("reservation.granted", map[string]any{
		"node":   req.Node,
		"id":     req.ID,
		"ram_mb": req.RAMMB,
		"owner":  req.OwnerSurface,
	})
	return result, nil
}

// ChargeOwners resolves existing commitments identically for the ledger
// and snapshot overlay. This lookup never authorizes a new grant.
type ChargeOwners struct {
	byTarget, byName map[string]string
}

// NewChargeOwners indexes a complete, classified CapacityView.
func NewChargeOwners(rows []models.NodeFacts) ChargeOwners {
	o := ChargeOwners{byTarget: make(map[string]string), byName: make(map[string]string)}
	for _, n := range rows {
		// Identity proof can locate a historical charge even if this row
		// lacks the resource measurements needed for a new grant.
		if n.Status != models.StatusComplete || n.CapacityConflict != "" {
			continue
		}
		o.byName[strings.ToLower(strings.TrimSpace(n.Name))] = n.Name
		if n.ReservationTargetID != "" && n.ReservationTargetID == n.ObservedStableID() {
			o.byTarget[n.ReservationTargetID] = n.Name
		}
	}
	return o
}

// Node follows the sole proven owner, falling back to the original name
// when a target disappears or becomes ambiguous.
func (o ChargeOwners) Node(entry Entry) string {
	if name := o.byTarget[models.NormalizeStableID(entry.TargetStableID)]; name != "" {
		return name
	}
	if name := o.byName[strings.ToLower(strings.TrimSpace(entry.Node))]; name != "" {
		return name
	}
	return entry.Node
}

// Release removes a reservation by ID.
func (l *Ledger) Release(id string) error {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	l.mu.RLock()
	_, inMemory := l.entries[id]
	_, wasGranted := l.granted[id]
	heldBefore := inMemory || wasGranted
	l.mu.RUnlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			return err
		}
		defer l.unlockFileLocked()
	}
	if err := l.reloadLocked(); err != nil {
		return err
	}

	var snap []*Entry
	var released Entry
	alreadyGone := false
	err := func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		e, ok := l.entries[id]
		if !ok && heldBefore {
			alreadyGone = true
			delete(l.granted, id)
			return nil
		}
		if !ok {
			return fmt.Errorf("reservation: unknown entry %q", id)
		}
		if e.Managed != (ManagedHold{}) {
			return ErrManagedHold
		}
		released = *e
		snap = l.snapshotEntriesLocked()
		snap = slices.DeleteFunc(snap, func(entry *Entry) bool { return entry.ID == id })
		return nil
	}()
	if err != nil {
		return err
	}
	if alreadyGone {
		l.logger.Info("reservation already removed by another process", "id", id)
		return nil
	}

	// Readers continue to see the charge until durable release.
	if l.IsIssuer() {
		err = l.releaseIssuer(snap, &released)
	} else {
		err = l.writeSnapshot(snap)
	}
	if err != nil {
		return err
	}
	l.mu.Lock()
	delete(l.entries, id)
	delete(l.granted, id)
	l.totalReleased += released.RAMMB
	l.mu.Unlock()
	l.logger.Info("reservation released", "id", id, "node", released.Node, "ram_mb", released.RAMMB)

	// Advisory event
	emitReservationEvent("reservation.released", map[string]any{
		"id":     id,
		"node":   released.Node,
		"ram_mb": released.RAMMB,
	})

	return nil
}

// Heartbeat updates the liveness timestamp for a reservation.
func (l *Ledger) Heartbeat(id string) error {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			return err
		}
		defer l.unlockFileLocked()
	}
	if err := l.reloadLocked(); err != nil {
		return err
	}

	var snap []*Entry
	err := func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		e, ok := l.entries[id]
		if !ok {
			return fmt.Errorf("reservation: unknown entry %q for heartbeat", id)
		}
		if e.Managed != (ManagedHold{}) {
			return ErrManagedHold
		}
		now, reversed := l.leaseTime()
		if l.IsIssuer() && (reversed || e.ClassifyLiveness(now, l.limits) != LivenessActive || now.Before(e.LastHeartbeat)) {
			return errors.New("reservation: inactive lease requires reconciliation")
		}
		e.LastHeartbeat = now
		snap = l.snapshotEntriesLocked()
		return nil
	}()
	if err != nil {
		return err
	}
	return l.writeSnapshot(snap)
}

// Reclaim removes all stale and expired reservations. Returns count reclaimed.
// This is the primary orphan sweeper for the ledger.
func (l *Ledger) Reclaim() int {
	if l.IsIssuer() {
		// Absence of a recent heartbeat cannot establish termination.
		return 0
	}
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	wasLocked := l.lockFile != nil
	if !wasLocked {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.lockFileLocked(ctx); err != nil {
			l.logger.Error("failed to acquire file lock for reclaim", "error", err)
			return 0
		}
		defer l.unlockFileLocked()
	}
	if err := l.reloadLocked(); err != nil {
		l.logger.Error("failed to reload ledger for reclaim", "error", err)
		return 0
	}

	l.mu.Lock()
	reclaimed, receipts := l.reclaimInMemoryLocked()
	var snap []*Entry
	if reclaimed > 0 {
		snap = l.snapshotEntriesLocked()
	}
	l.mu.Unlock()

	if reclaimed > 0 {
		if err := l.writeSnapshot(snap); err != nil {
			l.logger.Error("failed to persist ledger during reclaim", "error", err)
		} else {
			repairs.EmitAll(l.logger, receipts)
		}
	}
	return reclaimed
}

// Reconcile is a semantic alias for Reclaim used during startup or recovery
// to emphasize the reconciliation pass.
func (l *Ledger) Reconcile() int {
	return l.Reclaim()
}

// Prune is a synonym for Reclaim to support the lease eviction loop interface.
func (l *Ledger) Prune() int {
	return l.Reclaim()
}

// reclaimInMemoryLocked removes stale/expired entries from the in-memory map
// and returns the count reclaimed. The caller must hold l.mu and is responsible
// for persisting a snapshot afterwards (outside l.mu).
func (l *Ledger) reclaimInMemoryLocked() (int, []repairs.RepairEvent) {
	reclaimed, receipts, mb := l.dropInactiveLocked(true)
	l.totalReclaimed += mb
	return reclaimed, receipts
}

// dropInactiveLocked removes stale and expired entries from memory. With
// announce false it neither logs nor counts them, for a caller that has not
// committed the result yet; the returned MB lets it count them after commit.
func (l *Ledger) dropInactiveLocked(announce bool) (int, []repairs.RepairEvent, int64) {
	now := l.now().UTC()
	reclaimed := 0
	var mb int64
	var receipts []repairs.RepairEvent
	for id, e := range l.entries {
		liveness := e.ClassifyLiveness(now, l.limits)
		if liveness == LivenessExpired || liveness == LivenessStale {
			mb += e.RAMMB
			delete(l.entries, id)
			delete(l.granted, id)
			reclaimed++
			if announce {
				l.logger.Info("reservation reclaimed",
					"id", id,
					"node", e.Node,
					"ram_mb", e.RAMMB,
					"reason", string(liveness),
				)
			}
			receipts = append(receipts, repairs.RepairEvent{
				Timestamp:       now,
				Severity:        repairs.SeverityWarning,
				SourceAuthority: "ledger",
				ObjectType:      "reservation",
				ObjectID:        id,
				OldValue:        string(liveness),
				NewValue:        "reclaimed",
				Description:     "automatic ledger reconciliation removed an inactive reservation",
			})
		}
	}
	return reclaimed, receipts, mb
}

// AllocatableRAM returns the allocatable RAM on a node after subtracting
// current reservations and system reserve.
func (l *Ledger) AllocatableRAM(node string) int64 {
	l.mu.RLock()
	defer l.mu.RUnlock()
	total, ok := l.nodeRAM[node]
	now, reversed := l.leaseTime()
	if !ok || reversed || !l.currentSource(node, now, 0) {
		return 0
	}
	allocatable := total - l.systemReserveFor(node)
	var reserved int64
	for _, e := range l.entries {
		if l.owners.Node(*e) == node {
			reserved += e.RAMMB
		}
	}
	result := allocatable - reserved
	if result < 0 {
		return 0
	}
	return result
}

// NodeSummaryFor returns the reservation summary for a specific node.
func (l *Ledger) NodeSummaryFor(node string) NodeSummary {
	l.mu.RLock()
	defer l.mu.RUnlock()
	now, reversed := l.leaseTime()
	summary := NodeSummary{
		Node:       node,
		TotalRAMMB: l.nodeRAM[node],
	}
	if reversed || !l.currentSource(node, now, 0) {
		summary.TotalRAMMB = 0
	}
	for _, e := range l.entries {
		if l.owners.Node(*e) != node {
			continue
		}
		summary.ReservedRAMMB += e.RAMMB
		summary.ReservedVRAMMB += e.VRAMMB
		if e.ClassifyLiveness(now, l.limits) != LivenessActive {
			summary.StaleEntries++
		} else {
			summary.ActiveEntries++
		}
	}
	if summary.TotalRAMMB > 0 {
		summary.UtilizationPct = float64(summary.ReservedRAMMB) / float64(summary.TotalRAMMB) * 100
	}
	return summary
}

// Summary returns the cluster-wide reservation summary.
func (l *Ledger) Summary() ClusterSummary {
	l.mu.RLock()
	defer l.mu.RUnlock()
	now, reversed := l.leaseTime()

	nodeMap := make(map[string]*NodeSummary)
	for node, ram := range l.nodeRAM {
		if reversed || !l.currentSource(node, now, 0) {
			ram = 0
		}
		nodeMap[node] = &NodeSummary{Node: node, TotalRAMMB: ram}
	}
	var cs ClusterSummary
	for _, e := range l.entries {
		name := l.owners.Node(*e)
		stale := e.ClassifyLiveness(now, l.limits) != LivenessActive
		cs.TotalReservedMB += e.RAMMB
		cs.TotalVRAMMB += e.VRAMMB
		if stale {
			cs.StaleEntries++
		} else {
			cs.ActiveEntries++
		}
		ns, ok := nodeMap[name]
		if !ok {
			ns = &NodeSummary{Node: name}
			nodeMap[name] = ns
		}
		ns.ReservedRAMMB += e.RAMMB
		ns.ReservedVRAMMB += e.VRAMMB
		if stale {
			ns.StaleEntries++
		} else {
			ns.ActiveEntries++
		}
	}

	for _, ns := range nodeMap {
		if ns.TotalRAMMB > 0 {
			ns.UtilizationPct = float64(ns.ReservedRAMMB) / float64(ns.TotalRAMMB) * 100
		}
		cs.Nodes = append(cs.Nodes, *ns)
	}
	sort.Slice(cs.Nodes, func(i, j int) bool { return cs.Nodes[i].Node < cs.Nodes[j].Node })
	return cs
}

// Entries returns all current reservation entries.
func (l *Ledger) Entries() []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	out := make([]Entry, 0, len(l.entries))
	for _, e := range l.entries {
		out = append(out, *e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// EntriesForNode filters by charge owner, preserving the recorded node on each entry.
func (l *Ledger) EntriesForNode(node string) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	var out []Entry
	for _, e := range l.entries {
		if l.owners.Node(*e) == node {
			out = append(out, *e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Metrics returns ledger-level metrics.
type Metrics struct {
	TotalReservedMB  int64 `json:"total_reserved_mb"`
	TotalReleasedMB  int64 `json:"total_released_mb"`
	TotalReclaimedMB int64 `json:"total_reclaimed_mb"`
	ReserveFailures  int64 `json:"reserve_failures"`
	ActiveEntries    int   `json:"active_entries"`
}

func (l *Ledger) Metrics() Metrics {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return Metrics{
		TotalReservedMB:  l.totalReserved,
		TotalReleasedMB:  l.totalReleased,
		TotalReclaimedMB: l.totalReclaimed,
		ReserveFailures:  l.reserveFailures,
		ActiveEntries:    len(l.entries),
	}
}
