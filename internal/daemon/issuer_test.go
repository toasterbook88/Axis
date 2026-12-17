package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshot"
)

func TestIsolatedDaemonRetainsOwnershipUntilManualRefreshDrains(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(t.TempDir(), "trial"))
	if err != nil {
		t.Fatal(err)
	}
	started, resume := make(chan struct{}), make(chan struct{})
	collector := func(context.Context) (*models.ClusterSnapshot, error) {
		close(started)
		<-resume
		return snapshot.Build(nil), nil
	}
	d, err := NewIsolatedIssuer(t.Context(), time.Minute, collector, binding)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- d.Refresh(t.Context()) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("refresh returned early: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("refresh did not start")
	}
	defer d.WaitStopped(context.Background())
	func() {
		defer close(resume)
		drain, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		d.WaitStopped(drain)
		if !errors.Is(drain.Err(), context.DeadlineExceeded) {
			t.Fatalf("unexpected drain: %v", drain.Err())
		}
		ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		defer cancel()
		if next, err := NewIsolatedIssuer(ctx, time.Minute, collector, binding); !errors.Is(err, context.DeadlineExceeded) {
			if next != nil {
				next.WaitStopped(context.Background())
			}
			t.Fatalf("concurrent issuer after failed drain: %v", err)
		}
	}()
	if err := <-done; err == nil {
		t.Fatal("cancelled refresh succeeded")
	}
	d.WaitStopped(t.Context())
	if _, ok := d.Snapshot(); ok {
		t.Fatal("late publication escaped cancellation")
	}
	next, err := NewIsolatedIssuer(t.Context(), time.Minute, collector, binding)
	if err != nil {
		t.Fatal(err)
	}
	next.WaitStopped(t.Context())
}

func TestIsolatedAliasRecoveryAcrossRestart(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(t.TempDir(), "trial"))
	if err != nil {
		t.Fatal(err)
	}
	row := func(name string) models.NodeFacts {
		n := models.NodeFacts{Name: name, Role: "worker", Status: models.StatusComplete, Identity: models.NewNodeIdentity("unique", "fixture"), CollectedAt: time.Now(), Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}
		n.RecordDirectRuntime(nil)
		return n
	}
	var rows []models.NodeFacts
	open := func() *Daemon {
		d, err := NewIsolatedIssuer(t.Context(), time.Minute, func(context.Context) (*models.ClusterSnapshot, error) { return snapshot.Build(rows), nil }, binding)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.WaitStopped(context.Background()) })
		return d
	}
	d := open()
	refresh := func(total, reserved int64) {
		t.Helper()
		if err := d.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		s, ok := d.Snapshot()
		if !ok {
			t.Fatal("missing publication")
		}
		if total == 0 && (s.Summary.TotalReservableMB != 0 || s.Summary.TotalAllocatableMB != 0) {
			t.Fatalf("offered ineligible capacity: %+v", s.Summary)
		}
		if s.Summary.TotalReservedMB != reserved || s.Summary.TotalRAMMB != total || s.Summary.ReachableNodes != len(rows) {
			t.Fatalf("unexpected accounting: %+v", s.Summary)
		}
		t.Logf("routes=%d total=%d reserved=%d", len(rows), total, reserved)
	}
	attempt := func(id, node string, ram int64, want bool) {
		t.Helper()
		_, err := d.Ledger().Reserve(reservation.Entry{ID: id, Node: node, RAMMB: ram})
		if (err == nil) != want {
			t.Fatalf("%s grant=%t want %t, error %v", id, err == nil, want, err)
		}
		t.Logf("%s accepted=%t", id, want)
	}
	rows = []models.NodeFacts{row("first")}
	refresh(8192, 0)
	attempt("prior", "first", 6000, true)
	rows = []models.NodeFacts{row("first"), row("second")}
	refresh(0, 6000)
	attempt("a", "first", 1, false)
	attempt("b", "second", 1, false)
	rows = rows[1:]
	d.WaitStopped(t.Context())
	d = open()
	// The old row is recent, but predates this owner's acquisition.
	refresh(0, 6000)
	attempt("replay", "second", 1, false)
	unbound := row("second")
	unbound.Identity = nil
	rows = []models.NodeFacts{unbound}
	refresh(0, 6000)
	attempt("unbound", "second", 1, false)
	rows = []models.NodeFacts{row("second")}
	refresh(8192, 6000)
	attempt("over", "second", 6000, false)
	attempt("small", "second", 100, true)
	refresh(8192, 6100)
	if err := d.Ledger().Release("prior"); err != nil {
		t.Fatal(err)
	}
	refresh(8192, 100)
	attempt("restored", "second", 6000, true)
}

func TestIsolatedDaemonOwnsItsGrantsAcrossRecovery(t *testing.T) {
	t.Setenv(persist.AxisHomeEnv, t.TempDir())
	// Even a valid, bound regular ledger must not leak into this publication.
	if err := os.WriteFile(reservation.Path(), []byte(`{"entries":[{"id":"other","node":"alpha","target_stable_id":"one","ram_mb":512}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := reservation.ReadAdmission(); err != nil {
		t.Fatal(err)
	}
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(t.TempDir(), "trial"))
	if err != nil {
		t.Fatal(err)
	}
	collect := func(context.Context) (*models.ClusterSnapshot, error) {
		n := models.NodeFacts{Name: "alpha", Role: "worker", Status: models.StatusComplete, Identity: models.NewNodeIdentity("one", "fixture"), CollectedAt: time.Now().UTC(), Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}
		n.RecordDirectRuntime(nil)
		return snapshot.Build([]models.NodeFacts{n}), nil
	}
	open := func() *Daemon {
		d, err := NewIsolatedIssuer(t.Context(), time.Minute, collect, binding)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.WaitStopped(context.Background()) })
		return d
	}
	d := open()
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	req := reservation.Entry{ID: "prior", Node: "alpha", RAMMB: 6000}
	p, err := d.Ledger().PrepareLease(t.Context(), req, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("AXIS_EXECUTION_PARENT_ID", p.LeaseID)
	prior, err := d.Ledger().GrantLease(t.Context(), p.OperationID, p.LeaseID)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(prior.ExpiresAt))
	if d.Ledger().Summary().ActiveEntries != 0 {
		t.Fatal("fixture failed to expire prior grant")
	}
	req.ID = "next"
	if _, err := d.Ledger().Reserve(req); err == nil {
		t.Fatal("issuer granted ambient parent credit")
	}
	for round := range 2 {
		d.WaitStopped(t.Context())
		old := d
		d = open()
		if err := old.Ledger().Release(p.LeaseID); err == nil {
			t.Fatal("old owner released a recovered charge")
		}
		if _, err := d.Ledger().Reserve(reservation.Entry{ID: "early", Node: "alpha", RAMMB: 1}); err == nil {
			t.Fatal("grant before new observation")
		}
		if err := d.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		snap, ok := d.Snapshot()
		if !ok || snap.Publication == nil || !snap.Publication.Ledger.Isolated || snap.Publication.Ledger.Admission != nil || snap.Summary.TotalReservedMB != 6000 || snap.Nodes[0].RAMReservedMB != 6000 {
			t.Fatalf("wrong isolated publication on restart %d: %+v", round, snap)
		}
		if _, err := reservation.ReserveFromSnapshot(t.Context(), req, snap, time.Minute); err == nil {
			t.Fatal("isolated observation authorized a default grant")
		}
		if _, err := d.EngineIntentMeta(); err == nil {
			t.Fatal("isolated trial exposed engine admission")
		}
		if d.Ledger().Prune() != 0 || d.Ledger().Summary().TotalReservedMB != 6000 {
			t.Fatal("recovery discarded an uncertain charge")
		}
		if _, err := d.Ledger().Reserve(req); err == nil {
			t.Fatal("double grant on recovered issuer")
		}
	}
	if err := d.Ledger().Release(p.LeaseID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Ledger().Reserve(req); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(DefaultSnapshotPath()); !os.IsNotExist(err) {
		t.Fatalf("trial exported a default disk snapshot: %v", err)
	}
	if entries, err := reservation.ReadDiskEntries(); err != nil || len(entries) != 1 || entries[0].ID != "other" {
		t.Fatalf("default store changed: %+v %v", entries, err)
	}
}
