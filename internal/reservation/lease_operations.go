package reservation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

const (
	maxPreparations     = 256
	maxPreparationBytes = 8 << 10
	preparationTTL      = 30 * time.Second
)

// MaxLeaseTTL bounds how far after admission an ordinary grant can set its
// hard expiry. A grant without an expiry is not bounded by it.
const MaxLeaseTTL = 24 * time.Hour

var ErrReconcile = errors.New("reservation: unknown or consumed operation, reconciliation required")

type LeasePreparation struct {
	OperationID string    `json:"operation_id"`
	LeaseID     string    `json:"lease_id"`
	Deadline    time.Time `json:"deadline"`
	Reference   string    `json:"reference,omitempty"`
}

type leaseAttempt struct {
	request    Entry
	ttl        time.Duration
	prepared   time.Time
	inProgress bool
}

// Only the current issuer can consume a preparation. No caller-provided
// field (including a prior operation ID) can reconstruct this table.
type leaseOperations struct {
	mu      sync.Mutex
	pending map[string]*leaseAttempt
}

// Persist the observed time floor across opening the same generation again
// in this process. A lookup never changes a heartbeat or any file. Keep
// the registry bounded without evicting clocks that could still be needed.
type issuerClock struct {
	mu     sync.Mutex
	latest time.Time
}

var issuerClocks = struct {
	sync.Mutex
	byGeneration map[string]*issuerClock
}{byGeneration: make(map[string]*issuerClock)}

func clockForGeneration(generation string) (*issuerClock, error) {
	issuerClocks.Lock()
	defer issuerClocks.Unlock()
	if clock := issuerClocks.byGeneration[generation]; clock != nil {
		return clock, nil
	}
	const maxStoreGenerations = 65536
	if len(issuerClocks.byGeneration) >= maxStoreGenerations {
		return nil, errors.New("reservation: issuer clock registry full")
	}
	clock := new(issuerClock)
	issuerClocks.byGeneration[generation] = clock
	return clock, nil
}

func (l *Ledger) leaseTime() (time.Time, bool) {
	s := l.issuer
	if s == nil {
		return l.now(), false
	}
	s.clock.mu.Lock()
	defer s.clock.mu.Unlock()
	now := l.now().UTC()
	if now.Before(s.clock.latest) {
		return s.clock.latest, true
	}
	s.clock.latest = now
	return now, false
}

func (a *leaseAttempt) valid(now time.Time) bool {
	return !now.Before(a.prepared) && now.Before(a.prepared.Add(preparationTTL))
}

func (l *Ledger) PrepareLease(ctx context.Context, req Entry, ttl time.Duration) (LeasePreparation, error) {
	var empty LeasePreparation
	if !l.IsIssuer() || ttl < 0 || ttl > MaxLeaseTTL || req.RAMMB <= 0 || req.VRAMMB != 0 ||
		strings.TrimSpace(req.Node) == "" || req.Managed != (ManagedHold{}) ||
		!req.ExpiresAt.IsZero() || !req.LastHeartbeat.IsZero() || !req.CreatedAt.IsZero() {
		return empty, errors.New("reservation: invalid isolated lease request")
	}
	if data, err := json.Marshal(req); err != nil || len(data) > maxPreparationBytes {
		return empty, errors.New("reservation: invalid or oversized preparation")
	}
	if err := l.lockWriter(ctx); err != nil {
		return empty, err
	}
	defer l.fileMu.Unlock()
	if err := l.issuer.check(nil); err != nil {
		return empty, err
	}
	l.mu.RLock()
	target := l.nodeTargets[req.Node]
	l.mu.RUnlock()
	if target == "" || (req.TargetStableID != "" && models.NormalizeStableID(req.TargetStableID) != target) {
		return empty, errors.New("reservation: missing or changed target")
	}
	req.TargetStableID = target
	ops := &l.issuer.operations
	ops.mu.Lock()
	defer ops.mu.Unlock()
	now, reversed := l.leaseTime()
	if reversed {
		return empty, ErrReconcile
	}
	if ops.pending == nil {
		ops.pending = make(map[string]*leaseAttempt)
	}
	for id, a := range ops.pending {
		if !a.inProgress && !a.valid(now) {
			delete(ops.pending, id)
		}
	}
	if len(ops.pending) >= maxPreparations {
		return empty, errors.New("reservation: too many pending preparations")
	}
	var random [64]byte
	if _, err := rand.Read(random[:]); err != nil {
		return empty, err
	}
	p := LeasePreparation{
		OperationID: fmt.Sprintf("%s%x", operationPrefix, random[:32]),
		LeaseID:     fmt.Sprintf("%s%x", leasePrefix, random[32:]),
		Reference:   req.ID, Deadline: now.Add(preparationTTL),
	}
	if ops.pending[p.OperationID] != nil || slices.Contains(l.issuer.spent, leaseFingerprint(p.LeaseID)) {
		return empty, ErrDuplicateID
	}
	for _, a := range ops.pending {
		if a.request.ID == p.LeaseID {
			return empty, ErrDuplicateID
		}
	}
	req.ID = p.LeaseID
	if data, err := json.Marshal(req); err != nil || len(data) > maxPreparationBytes {
		return empty, errors.New("reservation: oversized frozen preparation")
	}
	ops.pending[p.OperationID] = &leaseAttempt{request: req, ttl: ttl, prepared: now}
	return p, nil
}

// takeLease is the only transition out of prepared. Never hold the table
// mutex across a writer wait or callback. Cancellation and grant compete
// for the same transition, even if the caller subsequently times out.
func (l *Ledger) takeLease(operationID, leaseID string, cancel bool) (*leaseAttempt, error) {
	if !l.IsIssuer() || l.issuer.sealed.Load() {
		return nil, ErrReconcile
	}
	ops := &l.issuer.operations
	ops.mu.Lock()
	defer ops.mu.Unlock()
	a := ops.pending[operationID]
	if a == nil || a.request.ID != leaseID || a.inProgress {
		return nil, ErrReconcile
	}
	if now, reversed := l.leaseTime(); reversed || !a.valid(now) {
		delete(ops.pending, operationID)
		return nil, ErrReconcile
	}
	if cancel {
		delete(ops.pending, operationID)
	} else {
		a.inProgress = true
	}
	return a, nil
}

func (l *Ledger) CancelLease(operationID, leaseID string) error {
	_, err := l.takeLease(operationID, leaseID, true)
	return err
}

func (l *Ledger) GrantLease(ctx context.Context, operationID, leaseID string) (*Entry, error) {
	a, err := l.takeLease(operationID, leaseID, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		ops := &l.issuer.operations
		ops.mu.Lock()
		delete(ops.pending, operationID)
		ops.mu.Unlock()
	}()
	return l.reserve(ctx, l.path(), a.request, grantWindow{ttl: a.ttl, before: a.prepared.Add(preparationTTL)}, nil, nil)
}

type LeaseStatus struct {
	State string `json:"state"`
	Entry *Entry `json:"entry,omitempty"`
}

// LeaseStatus describes a current commitment, never a historical outcome
// or permission to execute. Only the exact pair can identify pending work.
// After a restart only a physical lease can be reconciled.
func (l *Ledger) LeaseStatus(ctx context.Context, operationID, leaseID string) (LeaseStatus, error) {
	unknown := LeaseStatus{State: "reconciliation_required"}
	if !l.IsIssuer() || !validLeaseID(leaseID) || l.issuer.sealed.Load() {
		return unknown, ErrReconcile
	}
	ops := &l.issuer.operations
	ops.mu.Lock()
	if a := ops.pending[operationID]; a != nil {
		defer ops.mu.Unlock()
		if a.request.ID != leaseID {
			return unknown, ErrReconcile
		}
		if a.inProgress {
			return LeaseStatus{State: "in_progress"}, nil
		}
		if now, reversed := l.leaseTime(); reversed || !a.valid(now) {
			return unknown, nil
		}
		return LeaseStatus{State: "prepared"}, nil
	}
	ops.mu.Unlock()
	if err := l.lockWriter(ctx); err != nil {
		return unknown, err
	}
	defer l.fileMu.Unlock()
	if err := l.lockIssuerWriter(ctx); err != nil {
		return unknown, err
	}
	defer l.unlockFileLocked()
	entries, err := l.inspectIssuer()
	if err != nil {
		return unknown, err
	}
	for _, e := range entries {
		if e.ID != leaseID {
			continue
		}
		now, _ := l.leaseTime()
		if now.Before(e.CreatedAt) || now.Before(e.LastHeartbeat) {
			return unknown, nil
		}
		state := e.ClassifyLiveness(now, l.limits)
		return LeaseStatus{State: string(state), Entry: e}, nil
	}
	return unknown, nil
}
