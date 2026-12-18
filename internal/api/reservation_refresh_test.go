package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/snapshot"
)

func TestIsolatedHTTPGrantsShareOneBudget(t *testing.T) {
	isolateLedgerHome(t)
	t.Setenv("AXIS_EXECUTION_PARENT_ID", "first")
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(t.TempDir(), "isolated"))
	if err != nil {
		t.Fatal(err)
	}
	var collected time.Time
	d, err := daemon.NewIsolatedIssuer(t.Context(), time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		n := models.NodeFacts{Name: "one", Role: "worker", Identity: models.NewNodeIdentity("stable", "fixture"), Status: models.StatusComplete, CollectedAt: collected, Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192}}
		return snapshot.Build([]models.NodeFacts{n}), nil
	}, binding)
	if err != nil {
		t.Fatal(err)
	}
	defer d.WaitStopped(t.Context())
	collected = time.Now()
	mux := http.NewServeMux()
	registerRoutes(mux, d, "test-token")
	post := func(id, ram string) int {
		req := httptest.NewRequest(http.MethodPost, "/v2/reservations", strings.NewReader(`{"node":"one","id":"`+id+`","ram_mb":`+ram+`}`))
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code
	}
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if post("first", "6000") != http.StatusCreated || post("other", "6000") == http.StatusCreated {
		t.Fatal("ambient credit changed issuer capacity")
	}
	collected = time.Now().Add(-2 * time.Minute)
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	if post("late", "128") == http.StatusCreated || d.Ledger().Summary().TotalReservedMB != 6000 {
		t.Fatal("old core admitted a lease or lost the existing charge")
	}
}

func TestOrdinaryHTTPVRAMRefused(t *testing.T) {
	isolateLedgerHome(t)
	d := daemon.New(time.Minute, nil)
	d.Ledger().SetNodeCapacity("node-a", 16384)
	mux := http.NewServeMux()
	registerRoutes(mux, d, "test-token")
	req := httptest.NewRequest(http.MethodPost, "/v2/reservations", strings.NewReader(`{"id":"one","node":"node-a","ram_mb":128,"vram_mb":6144}`))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || len(d.Ledger().Entries()) != 0 {
		t.Fatalf("expected VRAM refusal, got %d", rec.Code)
	}
}

func TestReservationLimitsFollowAcceptedRefresh(t *testing.T) {
	for _, change := range []string{"removed", "unreachable", "error", "missing resources", "invalidate", "invalidate during collection", "cancel"} {
		t.Run(change, func(t *testing.T) {
			isolateLedgerHome(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var d *daemon.Daemon
			var changing bool
			d = daemon.New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
				n := models.NodeFacts{Name: "node-a", Status: models.StatusComplete,
					CollectedAt: time.Now(),
					Resources:   &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 12000}}
				if changing {
					switch change {
					case "removed":
						return snapshot.Build(nil), nil
					case "unreachable":
						n.Status, n.Resources = models.StatusUnreachable, nil
					case "error":
						n.Status = models.StatusError // Even a retained RAM value cannot authorize a grant.
					case "missing resources":
						n.Resources = nil
					case "invalidate during collection":
						d.Invalidate()
					case "cancel":
						cancel()
						n.Status, n.Resources = models.StatusUnreachable, nil
					}
				}
				return snapshot.Build([]models.NodeFacts{n}), nil
			})
			mux := http.NewServeMux()
			registerRoutes(mux, d, "test-token")
			post := func(ctx context.Context, path, body string) int {
				req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Authorization", "Bearer test-token")
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, req)
				return rec.Code
			}
			if err := d.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			before := d.Meta().PublicationID
			if code := post(ctx, "/v2/reservations", `{"id":"kept","node":"node-a","ram_mb":100}`); code != http.StatusCreated {
				t.Fatalf("initial grant: %d", code)
			}
			changing = true
			path := "/refresh"
			if change == "invalidate" {
				path = "/invalidate"
			}
			code := post(ctx, path, "")
			rejected := change == "cancel" || change == "invalidate during collection"
			if (code == http.StatusNoContent) == rejected {
				t.Errorf("%s returned %d", path, code)
			}
			next := post(t.Context(), "/v2/reservations", `{"id":"next","node":"node-a","ram_mb":100}`)
			if change == "cancel" {
				if next != http.StatusCreated || before == "" || d.Meta().PublicationID != before {
					t.Errorf("canceled refresh replaced the accepted publication or limits, grant status %d", next)
				}
				return
			}
			if next != http.StatusBadRequest {
				t.Errorf("grant after losing capacity: HTTP %d", next)
			}
			if got := d.Ledger().Entries(); len(got) != 1 || got[0].ID != "kept" {
				t.Errorf("expected only the prior charge, got %v", got)
			}
		})
	}
}
