package reservation

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func prepareTestLease(t *testing.T, l *Ledger, ttl time.Duration) LeasePreparation {
	t.Helper()
	p, err := l.PrepareLease(t.Context(), Entry{ID: "same", Node: "alpha", RAMMB: 512, OwnerExecID: "task"}, ttl)
	if err != nil || p.Reference != "same" || p.LeaseID == p.OperationID || p.LeaseID == "same" {
		t.Fatalf("prepare %+v: %v", p, err)
	}
	return p
}

func TestPreparedGrantRaceAndRecovery(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	now := time.Now()
	l.now = func() time.Time { return now }
	observeIssuer(l)
	p := prepareTestLease(t, l, time.Minute)
	ctx := t.Context()
	old := emitEvent
	defer SetEventEmitter(old)
	var events atomic.Int32
	SetEventEmitter(func(name string, _ map[string]any) {
		if name == "reservation.granted" {
			events.Add(1)
			// Callback still owns the writer. Inquiry about this operation
			// must not recursively acquire that lock or permit another grant.
			if s, err := l.LeaseStatus(ctx, p.OperationID, p.LeaseID); err != nil || s.State != "in_progress" {
				t.Errorf("callback status %+v %v", s, err)
			}
		}
	})
	if _, err := l.GrantLease(ctx, p.OperationID, "other"); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	results := make(chan error, 16)
	for range cap(results) {
		go func() { _, err := l.GrantLease(ctx, p.OperationID, p.LeaseID); results <- err }()
	}
	successes := 0
	for range cap(results) {
		if err := <-results; err == nil {
			successes++
		} else if !errors.Is(err, ErrReconcile) {
			t.Fatal(err)
		}
	}
	if successes != 1 || events.Load() != 1 || l.Summary().TotalReservedMB != 512 {
		t.Fatalf("successes=%d events=%d", successes, events.Load())
	}
	if err := l.CloseIssuer(ctx); err != nil {
		t.Fatal(err)
	}
	next := ownIssuer(t, b)
	next.now = func() time.Time { return now }
	if _, err := next.GrantLease(ctx, p.OperationID, p.LeaseID); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	path := filepath.Join(b.Directory, issuerData)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	s, err := next.LeaseStatus(ctx, "", p.LeaseID)
	if err != nil || s.State != "expired" || s.Entry == nil || !s.Entry.ExpiresAt.Equal(now) || s.Entry.OwnerExecID != "task" {
		t.Fatalf("%+v %v", s, err)
	}
	if next.Heartbeat(p.LeaseID) == nil {
		t.Fatal("revived expired lease")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) || events.Load() != 1 {
		t.Fatal("changed ledger or events")
	}
}

func TestLeasePreparationConsumption(t *testing.T) {
	b := issuerFixture(t)
	l := ownIssuer(t, b)
	now := time.Now()
	l.now = func() time.Time { return now }
	observeIssuer(l)
	ctx := t.Context()
	for _, kind := range []string{"cancel", "expiry", "backwards", "capacity", "canceled context", "target", "restart"} {
		t.Run(kind, func(t *testing.T) {
			observeIssuer(l)
			p := prepareTestLease(t, l, 0)
			grant := func(c context.Context) error { _, err := l.GrantLease(c, p.OperationID, p.LeaseID); return err }
			switch kind {
			case "cancel":
				if err := l.CancelLease(p.OperationID, p.LeaseID); err != nil {
					t.Fatal(err)
				}
			case "expiry", "backwards":
				now = p.Deadline
				if kind == "backwards" {
					now = now.Add(-preparationTTL - time.Second)
				}
				if !errors.Is(grant(ctx), ErrReconcile) {
					t.Fatal("accepted invalid clock")
				}
				now = p.Deadline
			case "capacity", "target":
				target, total := "one", int64(1024)
				if kind == "target" {
					target, total = "two", 8192
				}
				l.SetNodeLimits([]models.NodeFacts{{Name: "alpha", Identity: models.NewNodeIdentity(target, "fixture"), ReservationTargetID: target, Status: models.StatusComplete, CollectedAt: now, Resources: &models.Resources{RAMTotalMB: total}}})
				if grant(ctx) == nil {
					t.Fatal("ignored changed admission")
				}
				observeIssuer(l)
			case "canceled context":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				if !errors.Is(grant(canceled), context.Canceled) {
					t.Fatal("accepted canceled request")
				}
			case "restart":
				if err := l.CloseIssuer(ctx); err != nil {
					t.Fatal(err)
				}
				l = ownIssuer(t, b)
				observeIssuer(l)
			}
			if !errors.Is(grant(ctx), ErrReconcile) || len(l.Entries()) != 0 {
				t.Fatal("reused consumed operation")
			}
		})
	}
}

func TestReversedClockWithholdsIssuerCapacity(t *testing.T) {
	l := ownIssuer(t, issuerFixture(t))
	now := time.Now()
	l.now = func() time.Time { return now }
	observeIssuer(l)
	if _, err := l.Reserve(Entry{ID: "prior", Node: "alpha", RAMMB: 512}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if l.NodeSummaryFor("alpha").TotalRAMMB != 8192 {
		t.Fatal("missing current capacity")
	}
	now = now.Add(-2 * time.Second)
	s := l.Summary()
	if len(s.Nodes) != 1 || s.Nodes[0].TotalRAMMB != 0 || s.TotalReservedMB != 512 || l.NodeSummaryFor("alpha").TotalRAMMB != 0 || l.AllocatableRAM("alpha") != 0 {
		t.Fatalf("future capacity or lost charge: %+v", s)
	}
}

func TestLeaseDeadlinesDoNotReverse(t *testing.T) {
	for _, kind := range []string{"prepared", "stale", "expired"} {
		t.Run(kind, func(t *testing.T) {
			b := issuerFixture(t)
			l := ownIssuer(t, b)
			now := time.Now()
			l.now = func() time.Time { return now }
			observeIssuer(l)
			ttl := time.Minute
			if kind == "stale" {
				ttl = 0
			}
			p := prepareTestLease(t, l, ttl)
			ctx := t.Context()
			status := func(want string) {
				t.Helper()
				s, err := l.LeaseStatus(ctx, p.OperationID, p.LeaseID)
				if err != nil || s.State != want {
					t.Fatalf("want %s, got %+v, %v", want, s, err)
				}
			}
			if kind == "prepared" {
				now = p.Deadline
				status("reconciliation_required")
				now = now.Add(-time.Second)
				if _, err := l.GrantLease(ctx, p.OperationID, p.LeaseID); !errors.Is(err, ErrReconcile) {
					t.Fatal("renewed preparation")
				}
				return
			}
			e, err := l.GrantLease(ctx, p.OperationID, p.LeaseID)
			if err != nil {
				t.Fatal(err)
			}
			now = e.ExpiresAt
			if kind == "stale" {
				now = e.CreatedAt.Add(l.limits.HeartbeatStaleWindow + time.Second)
			}
			for range 2 {
				status(kind)
				if l.Heartbeat(e.ID) == nil || l.Summary().ActiveEntries != 0 || l.NodeSummaryFor("alpha").ActiveEntries != 0 || l.Summary().TotalReservedMB != 512 {
					t.Fatal("renewed or discarded inactive lease")
				}
				now = now.Add(-2 * time.Second)
			}
			if err := l.CloseIssuer(ctx); err != nil {
				t.Fatal(err)
			}
			l = ownIssuer(t, b)
			l.now = func() time.Time { return now }
			status(kind)
			if l.Heartbeat(e.ID) == nil {
				t.Fatal("reopening reversed observed inactivity")
			}
		})
	}
}

func TestLeaseUncertainWrite(t *testing.T) {
	l := ownIssuer(t, issuerFixture(t))
	observeIssuer(l)
	p := prepareTestLease(t, l, 0)
	old := syncIssuerDirectory
	defer func() { syncIssuerDirectory = old }()
	failure := errors.New("sync failure")
	syncIssuerDirectory = func(*os.Root) error { return failure }
	if _, err := l.GrantLease(t.Context(), p.OperationID, p.LeaseID); !errors.Is(err, failure) || !errors.Is(err, ErrReconcile) {
		t.Fatalf("grant: %v", err)
	}
	syncIssuerDirectory = old
	if _, err := l.GrantLease(t.Context(), p.OperationID, p.LeaseID); !errors.Is(err, ErrReconcile) {
		t.Fatal(err)
	}
	if s, err := l.LeaseStatus(t.Context(), "", p.LeaseID); err != nil || s.State != "active" || s.Entry == nil || s.Entry.RAMMB != 512 {
		t.Fatalf("status: %+v %v", s, err)
	}
}

func TestPreparationBoundsAndReservedIDs(t *testing.T) {
	l := ownIssuer(t, issuerFixture(t))
	observeIssuer(l)
	if _, err := l.Reserve(Entry{ID: "past", Node: "alpha", RAMMB: 128, ExpiresAt: time.Now().Add(-time.Minute)}); err == nil {
		t.Fatal("granted an expired lease")
	}
	large := strings.Repeat("a", maxPreparationBytes)
	l.SetNodeLimits([]models.NodeFacts{{Name: "alpha", Identity: models.NewNodeIdentity(large, "fixture"), ReservationTargetID: large, Status: models.StatusComplete, CollectedAt: l.now(), Resources: &models.Resources{RAMTotalMB: 8192}}})
	if _, err := l.PrepareLease(t.Context(), Entry{Node: "alpha", RAMMB: 128}, 0); err == nil {
		t.Fatal("retained an oversized target")
	}
	observeIssuer(l)
	for _, id := range []string{"..", "a/b", "\xff", " ", operationPrefix + "a", leasePrefix + "b"} {
		if _, err := l.Reserve(Entry{ID: id, Node: "alpha", RAMMB: 128}); err == nil {
			t.Fatalf("accepted %q", id)
		}
	}
	req := Entry{Node: "alpha", RAMMB: 128, Description: strings.Repeat("x", 8192)}
	if _, err := l.PrepareLease(t.Context(), req, 0); err == nil {
		t.Fatal("accepted oversized request")
	}
	req.Description = ""
	for range maxPreparations {
		prepareTestLease(t, l, 0)
	}
	if _, err := l.PrepareLease(t.Context(), req, 0); err == nil {
		t.Fatal("unbounded preparations")
	}
	if len(l.Entries()) != 0 {
		t.Fatal("preparation issued a grant")
	}
}
