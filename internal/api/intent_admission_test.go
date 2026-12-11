package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/daemon"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/state"
)

func TestEngineIntentMetaRejectsNewCommitmentAndPreservesLegacyState(t *testing.T) {
	root := t.TempDir()
	t.Setenv(persist.AxisHomeEnv, root)
	if err := os.WriteFile(reservation.Path(), []byte(`{"entries":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	d := daemon.New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Timestamp:          time.Now().UTC(),
			ReservationTargets: map[string]string{"example-node": "example-target"},
			Nodes: []models.NodeFacts{{
				Name: "example-node", Status: models.StatusComplete, CollectedAt: time.Now().UTC(),
				Identity:            &models.NodeIdentity{StableID: "example-target"},
				ReservationTargetID: "example-target",
				Resources:           &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 4096},
			}},
		}, nil
	})
	d.SetSnapshotPath("")
	if err := d.RefreshNow(t.Context()); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte("{bad")
	if err := os.WriteFile(state.Path(), corrupt, 0600); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerRoutes(mux, d, "test-token")
	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	frozen, _ := d.Snapshot()
	rec := get(daemon.EngineIntentMetadataPath)
	var meta daemon.EngineIntentMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &meta); rec.Code != http.StatusOK || err != nil ||
		meta.PublicationID != frozen.Publication.ID || meta.AdmissionDigest != frozen.Publication.Ledger.Admission.Digest {
		t.Fatalf("intent metadata = %d %s, %v", rec.Code, rec.Body, err)
	}

	if err := os.Rename(reservation.Path(), reservation.Path()+".fixture"); err != nil {
		t.Fatal(err)
	}
	if rec := get(daemon.EngineIntentMetadataPath); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("missing current ledger accepted: %d, %s", rec.Code, rec.Body)
	}
	if _, err := os.Stat(reservation.Path()); !os.IsNotExist(err) {
		t.Fatalf("intent read created a ledger: %v", err)
	}
	if err := os.Rename(reservation.Path()+".fixture", reservation.Path()); err != nil {
		t.Fatal(err)
	}

	if _, err := d.Ledger().Reserve(reservation.Entry{ID: "lease-new", Node: "example-node", RAMMB: 256}); err != nil {
		t.Fatal(err)
	}
	if rec := get(daemon.EngineIntentMetadataPath); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "committed capacity changed") {
		t.Fatalf("stale admission = %d, %s", rec.Code, rec.Body)
	}
	if rec := get("/snapshot/meta"); rec.Code != http.StatusOK {
		t.Fatalf("legacy metadata returned %d", rec.Code)
	}

	if err := os.WriteFile(reservation.Path(), []byte("{invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.RefreshNow(t.Context()); err == nil {
		t.Fatal("invalid ledger did not degrade the published daemon")
	}
	if err := os.WriteFile(reservation.Path(), []byte(`{"entries":[]}`), 0600); err != nil {
		t.Fatal(err)
	}
	if rec := get(daemon.EngineIntentMetadataPath); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "healthy daemon publication") {
		t.Fatalf("degraded authority with matching restored commitments was accepted: %d %s", rec.Code, rec.Body)
	}

	got, err := os.ReadFile(state.Path())
	if err != nil || string(got) != string(corrupt) {
		t.Fatalf("intent metadata changed the malformed legacy state: %q, %v", got, err)
	}
	files, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), "state.json.corrupt-") {
			t.Fatalf("intent metadata quarantined state: %s", file.Name())
		}
	}
}
