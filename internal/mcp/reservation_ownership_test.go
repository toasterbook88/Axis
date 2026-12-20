package axismcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/runtimectx"
)

func listingSnapshot(name string) *models.ClusterSnapshot {
	now := time.Now()
	return &models.ClusterSnapshot{Timestamp: now, Nodes: []models.NodeFacts{
		{Name: name, Status: models.StatusComplete, CollectedAt: now, Identity: &models.NodeIdentity{StableID: "physical-a"}, ReservationTargetID: "physical-a", Resources: &models.Resources{RAMTotalMB: 8192}},
		{Name: "original", Status: models.StatusComplete, CollectedAt: now, Identity: &models.NodeIdentity{StableID: "physical-b"}, ReservationTargetID: "physical-b"},
	}}
}

func listingFixture(t *testing.T) {
	t.Helper()
	t.Setenv("AXIS_HOME", t.TempDir())
	raw := []byte(`{"entries":[
 {"id":"moved","node":"original","target_stable_id":"physical-a","ram_mb":1800,"expires_at":"2020-01-01T00:00:00Z"},
 {"id":"legacy","node":"original","ram_mb":200,"created_at":"2020-01-02T00:00:00Z"}]}`)
	if err := os.WriteFile(reservation.Path(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if after, err := os.ReadFile(reservation.Path()); err != nil || !bytes.Equal(after, raw) {
			t.Errorf("ledger changed on read: %v", err)
		}
	})
}

type listingResult struct {
	Entries []reservation.Entry
	Summary reservation.ClusterSummary
}

func (r listingResult) charge(name string) int64 {
	for _, n := range r.Summary.Nodes {
		if n.Node == name {
			return n.ReservedRAMMB
		}
	}
	return 0
}

func TestReservationListingSources(t *testing.T) {
	listingFixture(t)
	disk, err := json.Marshal(listingSnapshot("disk"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon.DefaultSnapshotPath(), disk, 0600); err != nil {
		t.Fatal(err)
	}
	prev := loadMCPRuntime
	defer func() { loadMCPRuntime = prev }()
	loadMCPRuntime = func(context.Context) (*runtimectx.Context, error) {
		t.Fatal("list started live discovery")
		return nil, nil
	}
	calls := 0
	defer stubCachedSnapshotFetcher(t, func(ctx context.Context, addr string) (*models.ClusterSnapshot, string, error) {
		calls++
		if _, ok := ctx.Deadline(); !ok || addr != "configured" {
			t.Fatalf("unbounded or wrong daemon request: %q", addr)
		}
		l := reservation.NewLedger(reservation.DefaultLimits(), nil)
		if err := l.LockFile(ctx); err != nil {
			t.Fatalf("fetch under lock: %v", err)
		}
		l.UnlockFile()
		return listingSnapshot("cached"), "daemon-cache", nil
	})()
	for _, cached := range []bool{false, true} {
		tools := NewServer(cached, "configured", nil).ListTools()
		name := "disk"
		if cached {
			name = "cached"
		}
		for _, node := range []string{name, "original", ""} {
			res, err := tools["list_reservations"].Handler(t.Context(), toolRequest(map[string]any{"node": node}))
			if err != nil || res.IsError {
				t.Fatalf("list: %v %v", err, res)
			}
			var got listingResult
			raw, err := json.Marshal(res.StructuredContent)
			if err != nil || json.Unmarshal(raw, &got) != nil {
				t.Fatalf("list payload: %s", raw)
			}
			if got.charge(name) != 1800 || got.charge("original") != 200 || got.Summary.TotalReservedMB != 2000 || len(got.Summary.Nodes) != 2 {
				t.Fatalf("%q filter %q: %+v", name, node, got)
			}
			for _, n := range got.Summary.Nodes {
				if n.TotalRAMMB != 0 {
					t.Fatal("imported snapshot capacity")
				}
			}
			want := map[string][]string{name: {"moved"}, "original": {"legacy"}, "": {"moved", "legacy"}}[node]
			if len(got.Entries) != len(want) {
				t.Fatalf("filter %q: %+v", node, got.Entries)
			}
			for i, e := range got.Entries {
				if e.ID != want[i] || e.Node != "original" {
					t.Fatalf("rewritten or misordered entry: %+v", e)
				}
			}
		}
		res, err := tools["inspect_reservation"].Handler(t.Context(), toolRequest(map[string]any{"id": "moved"}))
		if err != nil || res.IsError {
			t.Fatalf("inspect: %v %v", err, res)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var e reservation.Entry
		if json.Unmarshal(raw, &e) != nil || e.Node != "original" || e.TargetStableID != "physical-a" {
			t.Fatalf("inspect: %s", raw)
		}
	}
	if calls != 3 {
		t.Fatalf("daemon fetch count: %d", calls)
	}
}

func TestReservationListingSession(t *testing.T) {
	listingFixture(t)
	c := NewSessionCache(time.Minute, false, "")
	disk, err := json.Marshal(listingSnapshot("disk"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon.DefaultSnapshotPath(), disk, 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c.now = func() time.Time { return now }
	c.entries["other"] = &mcpCacheEntry{cachedAt: now, snapshot: listingSnapshot("other")}
	same := listingSnapshot("session")
	same.Timestamp = now
	same.Nodes[0].CollectedAt = now
	c.entries["global"] = &mcpCacheEntry{cachedAt: now, snapshot: same}
	for _, name := range []string{"session", "disk"} {
		res, err := listReservationsTool(t.Context(), toolRequest(map[string]any{"node": name}), c)
		if err != nil || res.IsError {
			t.Fatalf("list: %v %v", err, res)
		}
		raw, _ := json.Marshal(res.StructuredContent)
		var got listingResult
		if json.Unmarshal(raw, &got) != nil || len(got.Entries) != 1 || got.charge(name) != 1800 {
			t.Fatalf("wanted %s: %s", name, raw)
		}
		if same.Nodes[0].Resources == nil {
			t.Fatal("mutated shared snapshot")
		}
		c.entries["global"].cachedAt = now.Add(-c.ttl)
	}
}

func TestReservationListingEvidenceFallback(t *testing.T) {
	listingFixture(t)
	c := NewSessionCache(time.Minute, true, "configured")
	for name, change := range map[string]func(*models.ClusterSnapshot){
		"isolated": func(s *models.ClusterSnapshot) {
			s.Publication = &models.PublicationEnvelope{Ledger: models.PublicationLedgerEvidence{Isolated: true}}
		},
		"expired snapshot": func(s *models.ClusterSnapshot) { s.Timestamp = s.Timestamp.Add(-models.CoreMaxAge) },
		"future snapshot":  func(s *models.ClusterSnapshot) { s.Timestamp = s.Timestamp.Add(time.Hour) },
		"expired owner":    func(s *models.ClusterSnapshot) { s.Nodes[0].CollectedAt = s.Timestamp.Add(-models.CoreMaxAge) },
		"future owner":     func(s *models.ClusterSnapshot) { s.Nodes[0].CollectedAt = s.Timestamp.Add(time.Hour) },
		"unbound":          func(s *models.ClusterSnapshot) { s.Nodes[0].ReservationTargetID = "" },
		"unobserved":       func(s *models.ClusterSnapshot) { s.Nodes[0].Identity = nil },
		"disputed":         func(s *models.ClusterSnapshot) { s.Nodes[0].CapacityConflict = "disputed" },
		"expired duplicate": func(s *models.ClusterSnapshot) {
			n := s.Nodes[0]
			n.Name = "duplicate"
			n.CollectedAt = time.Time{}
			s.Nodes = append(s.Nodes, n)
		},
		"partial duplicate": func(s *models.ClusterSnapshot) {
			n := s.Nodes[0]
			n.Name = "duplicate"
			n.Status = models.StatusPartial
			s.Nodes = append(s.Nodes, n)
		},
	} {
		t.Run(name, func(t *testing.T) {
			snap := listingSnapshot("renamed")
			change(snap)
			defer stubCachedSnapshotFetcher(t, func(context.Context, string) (*models.ClusterSnapshot, string, error) {
				return snap, "daemon-cache", nil
			})()
			res, err := listReservationsTool(t.Context(), toolRequest(map[string]any{"node": "original"}), c)
			if err != nil || res.IsError {
				t.Fatalf("list: %v %v", err, res)
			}
			raw, _ := json.Marshal(res.StructuredContent)
			var got listingResult
			if json.Unmarshal(raw, &got) != nil || len(got.Entries) != 2 || got.charge("original") != 2000 {
				t.Fatalf("invalid evidence moved charge: %s", raw)
			}
		})
	}
}

func TestReservationListingCancellation(t *testing.T) {
	listingFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	defer stubCachedSnapshotFetcher(t, func(fetch context.Context, _ string) (*models.ClusterSnapshot, string, error) {
		cancel()
		if fetch.Err() != context.Canceled {
			t.Fatal("fetch detached from request")
		}
		return nil, "", fetch.Err()
	})()
	if _, err := listReservationsTool(ctx, toolRequest(nil), NewSessionCache(time.Minute, true, "configured")); err != context.Canceled {
		t.Fatalf("cancellation: %v", err)
	}
}
