package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/reservation"
)

func replayStore(t *testing.T) reservation.IssuerBinding {
	t.Helper()
	isolateLedgerHome(t)
	binding, err := reservation.ProvisionIssuerStore(filepath.Join(t.TempDir(), "trial"))
	if err != nil {
		t.Fatal(err)
	}
	return binding
}

func replayIssuer(t *testing.T, binding reservation.IssuerBinding) (*http.ServeMux, *reservation.Ledger) {
	t.Helper()
	ledger, err := reservation.OpenIssuer(t.Context(), binding)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ledger.CloseIssuer(context.Background()); err != nil {
			t.Error(err)
		}
	})
	ledger.SetNodeLimits([]models.NodeFacts{{
		Name: "one", Identity: models.NewNodeIdentity("stable", "fixture"), ReservationTargetID: "stable",
		Status: models.StatusComplete, CollectedAt: time.Now(),
		Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 8192},
	}})
	mux := http.NewServeMux()
	registerRoutes(mux, &fakeCache{ledger: ledger}, "test-token")
	return mux, ledger
}

func replayPost(t *testing.T, mux http.Handler, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v2/reservations", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != want {
		t.Fatalf("POST %.200s: got %d %s, want %d", body, rec.Code, rec.Body, want)
	}
	return rec.Body.Bytes()
}

const prepareBody = `{"action":"prepare","id":"client-ref","node":"one","ram_mb":128,"description":"sample","ttl_seconds":60}`

type preparedPair struct {
	OperationID string    `json:"operation_id"`
	LeaseID     string    `json:"lease_id"`
	Reference   string    `json:"reference"`
	Deadline    time.Time `json:"deadline"`
}

func (p preparedPair) action(action string) string {
	return fmt.Sprintf(`{"action":%q,"operation_id":%q,"lease_id":%q}`, action, p.OperationID, p.LeaseID)
}

func preparePair(t *testing.T, mux http.Handler) preparedPair {
	t.Helper()
	var p preparedPair
	err := json.Unmarshal(replayPost(t, mux, prepareBody, http.StatusOK), &p)
	if err != nil || p.LeaseID == "" || p.OperationID == "" || p.LeaseID == p.OperationID ||
		p.Reference != "client-ref" || p.LeaseID == p.Reference || p.Deadline.IsZero() {
		t.Fatalf("preparation: %+v, %v", p, err)
	}
	return p
}

type lostGrantReply struct{ *httptest.ResponseRecorder }

func (lostGrantReply) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestReservationReplayLostGrant(t *testing.T) {
	binding := replayStore(t)
	mux, l := replayIssuer(t, binding)
	p := preparePair(t, mux)
	status := func(body, want string) *reservation.Entry {
		t.Helper()
		var s struct {
			State string             `json:"state"`
			Entry *reservation.Entry `json:"entry"`
		}
		err := json.Unmarshal(replayPost(t, mux, body, http.StatusOK), &s)
		if err != nil || s.State != want {
			t.Fatalf("status: %+v, %v, want %s", s, err, want)
		}
		return s.Entry
	}
	if status(p.action("status"), "prepared") != nil || len(l.Entries()) != 0 {
		t.Fatal("preparation charged capacity")
	}
	grant := p.action("grant")
	req := httptest.NewRequest(http.MethodPost, "/v2/reservations", strings.NewReader(grant))
	req.Header.Set("Authorization", "Bearer test-token")
	dropped := lostGrantReply{httptest.NewRecorder()}
	mux.ServeHTTP(dropped, req)
	if dropped.Code != http.StatusCreated || l.Summary().TotalReservedMB != 128 {
		t.Fatal("grant did not commit before reply loss")
	}
	replayPost(t, mux, grant, http.StatusConflict)
	if err := l.CloseIssuer(t.Context()); err != nil {
		t.Fatal(err)
	}
	mux, l = replayIssuer(t, binding)
	replayPost(t, mux, grant, http.StatusConflict)
	byID := fmt.Sprintf(`{"action":"status","lease_id":%q}`, p.LeaseID)
	got := status(byID, "active")
	if got == nil || got.ID != p.LeaseID || got.RAMMB != 128 || got.Description != "sample" ||
		got.ExpiresAt.Sub(got.CreatedAt) != time.Minute || l.Summary().TotalReservedMB != 128 || len(l.Entries()) != 1 {
		t.Fatalf("recovered entry: %+v, charges: %+v", got, l.Entries())
	}
	if err := l.Release(p.LeaseID); err != nil {
		t.Fatal(err)
	}
	if status(byID, "reconciliation_required") != nil || len(l.Entries()) != 0 {
		t.Fatal("inquiry revived a released lease")
	}
	next := preparePair(t, mux)
	if next.OperationID == p.OperationID || next.LeaseID == p.LeaseID {
		t.Fatal("new preparation reused a released handle")
	}
	replayPost(t, mux, next.action("grant"), http.StatusCreated)
	path := "/v2/reservations/" + p.LeaseID
	for method, url := range map[string]string{http.MethodDelete: path, http.MethodPost: path + "/heartbeat"} {
		req := httptest.NewRequest(method, url, nil)
		req.Header.Set("Authorization", "Bearer test-token")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("stale %s returned %d", method, rec.Code)
		}
	}
	if entries := l.Entries(); len(entries) != 1 || entries[0].ID != next.LeaseID {
		t.Fatalf("delayed cleanup changed replacement: %+v", entries)
	}
}

func TestReservationReplayOmittedID(t *testing.T) {
	binding := replayStore(t)
	mux, l := replayIssuer(t, binding)
	replayPost(t, mux, `{"node":"one","ram_mb":128}`, http.StatusCreated)
	if err := l.CloseIssuer(t.Context()); err != nil {
		t.Fatal(err)
	}
	mux, l = replayIssuer(t, binding)
	replayPost(t, mux, `{"ram_mb":128,"id":"","node":" one "}`, http.StatusConflict)
	if l.Summary().TotalReservedMB != 128 || len(l.Entries()) != 1 {
		t.Fatalf("replay changed charges: %+v", l.Entries())
	}
	replayPost(t, mux, `{"id":"new","node":"one","ram_mb":128}`, http.StatusCreated)
}

func TestReservationReplayStrictActions(t *testing.T) {
	mux, l := replayIssuer(t, replayStore(t))
	p := preparePair(t, mux)
	for _, body := range []string{
		prepareBody, p.action("grant"), p.action("cancel"), p.action("status"),
	} {
		req := httptest.NewRequest(http.MethodPost, "/v2/reservations", strings.NewReader(body))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized %s returned %d", body, rec.Code)
		}
	}

	// Missing or malformed action metadata must never become a legacy grant.
	for _, field := range []string{
		`"action":""`, `"action":null`, `"action":"unknown"`, `"action":"grant"`,
		`"action":"prepare","action":"grant"`, `"operation_id":""`, `"lease_id":null`,
		`"ttl_seconds":0`, `"action":"prepare","ttl_seconds":-1`,
		`"action":"prepare","ttl_seconds":86401`, `"action":"prepare","ttl_seconds":9223372036854775807`,
		`"action":"prepare","lease_id":""`, `"undeclared":true`,
	} {
		replayPost(t, mux, `{"node":"one","ram_mb":128,`+field+`}`, http.StatusBadRequest)
	}
	for _, action := range []string{"grant", "cancel", "status"} {
		replayPost(t, mux, fmt.Sprintf(`{"action":%q,"operation_id":%q}`, action, p.OperationID), http.StatusBadRequest)
		if action != "status" {
			replayPost(t, mux, fmt.Sprintf(`{"action":%q,"lease_id":%q}`, action, p.LeaseID), http.StatusBadRequest)
		}
		for _, extra := range []string{`"node":"one"`, `"ram_mb":999`, `"id":""`, `"vram_mb":0`, `"description":null`, `"ttl_seconds":0`, `"unknown":true`} {
			replayPost(t, mux, strings.TrimSuffix(p.action(action), "}")+","+extra+"}", http.StatusBadRequest)
		}
	}
	replayPost(t, mux, p.action("grant")+" {}", http.StatusBadRequest)
	replayPost(t, mux, p.action("grant")+strings.Repeat(" ", 1<<20), http.StatusRequestEntityTooLarge)
	wrong := p
	wrong.LeaseID += "x"
	replayPost(t, mux, wrong.action("grant"), http.StatusConflict)
	replayPost(t, mux, p.action("cancel"), http.StatusOK)
	replayPost(t, mux, p.action("grant"), http.StatusConflict)
	if len(l.Entries()) != 0 {
		t.Fatalf("invalid requests charged capacity: %+v", l.Entries())
	}
}

func TestLeaseTTLBounds(t *testing.T) {
	for ttl, want := range map[int64]bool{0: true, 86400: true, 86401: false, -1: false} {
		terms := trialTerms()
		terms.TTLSeconds = ttl
		if got := terms.valid(); got != want {
			t.Errorf("terms with TTL %d: valid %v, want %v", ttl, got, want)
		}
		var p reservationPost
		body := fmt.Sprintf(`{"action":"prepare","node":"one","ram_mb":128,"ttl_seconds":%d}`, ttl)
		if got := p.decode([]byte(body)); got != want {
			t.Errorf("replay with TTL %d: accepted %v, want %v", ttl, got, want)
		}
	}
}

func TestReservationReplayRequiresToken(t *testing.T) {
	_, issuer := replayIssuer(t, replayStore(t))
	unauth := http.NewServeMux()
	registerRoutes(unauth, &fakeCache{ledger: issuer}, "")
	replayPost(t, unauth, prepareBody, http.StatusUnauthorized)
}

func TestReservationIdentitySpelling(t *testing.T) {
	mux, l := replayIssuer(t, replayStore(t))
	for _, id := range []string{`broken\ud800`, `broken\udc00`, "a?b", "a#b", "a%31", "a/b"} {
		replayPost(t, mux, `{"node":"one","ram_mb":128,"id":"`+id+`"}`, http.StatusBadRequest)
	}
	replayPost(t, mux, `{"node":"one","ram_mb":128,"id":"valid\ud83d\ude00"}`, http.StatusCreated)
	if got := l.Entries(); len(got) != 1 || got[0].ID != "valid\U0001F600" {
		t.Fatalf("unexpected identities: %+v", got)
	}
}

func TestReservationUnsettledReleaseStatus(t *testing.T) {
	b := replayStore(t)
	mux, _ := replayIssuer(t, b)
	p := preparePair(t, mux)
	replayPost(t, mux, p.action("grant"), http.StatusCreated)
	data, err := os.ReadFile(filepath.Join(b.Directory, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(b.Directory, "ledger.json.releasing")
	if err := os.WriteFile(marker, data, 0600); err != nil {
		t.Fatal(err)
	}
	result := replayPost(t, mux, p.action("status"), http.StatusConflict)
	var got reservation.LeaseStatus
	if json.Unmarshal(result, &got) != nil || got.State != "reconciliation_required" || got.Entry != nil {
		t.Fatalf("unexpected outcome: %s", result)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("status changed release marker")
	}
}

func TestReservationReplayStandalone(t *testing.T) {
	isolateLedgerHome(t)
	open := func() (*http.ServeMux, *reservation.Ledger) {
		ledger := reservation.NewLedger(reservation.DefaultLimits(), nil)
		ledger.SetNodeCapacity("one", 8192)
		mux := http.NewServeMux()
		registerRoutes(mux, &fakeCache{ledger: ledger}, "test-token")
		return mux, ledger
	}
	mux, standalone := open()
	replayPost(t, mux, prepareBody, http.StatusBadRequest)
	if len(standalone.Entries()) != 0 {
		t.Fatal("preparation leaked into legacy reservation creation")
	}
	const legacy = `{"node":"one","ram_mb":128}`
	replayPost(t, mux, legacy, http.StatusCreated)
	mux, reopened := open()
	replayPost(t, mux, legacy, http.StatusConflict)
	if reopened.Summary().TotalReservedMB != 128 || len(reopened.Entries()) != 1 {
		t.Fatalf("standalone replay changed charges: %+v", reopened.Entries())
	}
}
