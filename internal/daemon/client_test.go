package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/auth"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/models"
)

func TestSnapshotReadsNeverProvisionCredentials(t *testing.T) {
	for _, read := range []string{"meta", "snapshot"} {
		t.Run(read, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("AXIS_HOME", "")
			t.Setenv(auth.TokenEnvVar, "")
			path := auth.TokenPath()
			addr := filepath.Join(t.TempDir(), "absent.sock")
			check := func(ctx context.Context, want error) {
				t.Helper()
				var err error
				if read == "snapshot" {
					_, _, err = FetchSnapshot(ctx, addr)
				} else {
					_, err = FetchMeta(ctx, addr)
				}
				if !errors.Is(err, want) {
					t.Errorf("read error = %v, want %v", err, want)
				}
				if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
					t.Error("read touched the token writer lock")
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			check(ctx, context.Canceled)
			check(t.Context(), auth.ErrTokenFileMissing)
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("read created a token")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			const invalid = "invalid fixture"
			if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
				t.Fatal(err)
			}
			check(t.Context(), auth.ErrTokenFileInvalid)
			if data, err := os.ReadFile(path); err != nil || string(data) != invalid {
				t.Fatal("read replaced invalid token")
			}
		})
	}
}

func TestUniqueCapacityLegacyCache(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "fixture")
	a := models.NodeFacts{Name: "alpha", Status: models.StatusComplete, Identity: models.NewNodeIdentity("shared", "fixture"), ReservationTargetID: "shared", Resources: &models.Resources{RAMTotalMB: 8192, RAMFreeMB: 4096}, RAMAllocatableMB: 4096}
	b, c := a, a
	b.Name = "beta"
	c.Name, c.Identity, c.ReservationTargetID = "cleared", models.NewNodeIdentity("other", "fixture"), ""
	stamp := time.Now().UTC()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot/meta" {
			_ = json.NewEncoder(w).Encode(Metadata{Ready: true, PublicationID: "legacy"})
			return
		}
		_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{Timestamp: stamp, Nodes: []models.NodeFacts{a, b, c}, Summary: models.ClusterSummary{TotalRAMMB: 24576, TotalFreeRAMMB: 12288, TotalReservableMB: 12288, TotalAllocatableMB: 12288, TotalReservedMB: 128}, Publication: &models.PublicationEnvelope{ID: "legacy"}})
	}))
	defer server.Close()
	s, _, err := FetchSnapshot(t.Context(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if s.Summary.TotalRAMMB != 0 || s.Summary.TotalFreeRAMMB != 0 || s.Summary.TotalReservableMB != 0 || s.Summary.TotalAllocatableMB != 0 || s.Summary.TotalReservedMB != 128 || !s.Timestamp.Equal(stamp) || s.Publication.ID != "legacy" {
		t.Fatalf("legacy cache: %+v", s.Summary)
	}
	for _, n := range s.Nodes {
		if n.CapacityConflict == "" || n.ReservationTargetID != "" || n.RAMAllocatableMB != 0 {
			t.Fatalf("unrestricted cache row %s", n.Name)
		}
	}
}

func TestFetchSnapshotReadsDaemonEndpoints(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/snapshot/meta":
			_ = json.NewEncoder(w).Encode(Metadata{
				Source:             "daemon-cache",
				Ready:              true,
				PublicationID:      "pub-1",
				RefreshIntervalSec: 60,
			})
		case "/snapshot":
			_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{
				Status:      models.SnapshotHealthy,
				Publication: &models.PublicationEnvelope{ID: "pub-1"},
				Summary: models.ClusterSummary{
					TotalNodes: 3,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	snap, source, err := FetchSnapshot(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("FetchSnapshot: %v", err)
	}
	if source != "daemon-cache" {
		t.Fatalf("expected daemon-cache source, got %q", source)
	}
	if snap.Summary.TotalNodes != 3 {
		t.Fatalf("expected cached snapshot total nodes 3, got %d", snap.Summary.TotalNodes)
	}
}

func TestFetchSnapshotRejectsUnboundOrMixedPublications(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")
	tests := []struct {
		name       string
		metaID     string
		snapshotID string
		want       string
	}{
		{name: "metadata missing id", snapshotID: "pub-1", want: "metadata missing publication_id"},
		{name: "snapshot missing id", metaID: "pub-1", want: "snapshot payload missing publication.id"},
		{name: "refresh raced reads", metaID: "pub-1", snapshotID: "pub-2", want: "snapshot publication changed during read"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/snapshot/meta":
					_ = json.NewEncoder(w).Encode(Metadata{Source: "daemon-cache", Ready: true, PublicationID: tt.metaID})
				case "/snapshot":
					var publication *models.PublicationEnvelope
					if tt.snapshotID != "" {
						publication = &models.PublicationEnvelope{ID: tt.snapshotID}
					}
					_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{Status: models.SnapshotHealthy, Publication: publication})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			if _, _, err := FetchSnapshot(context.Background(), server.URL); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("FetchSnapshot error = %v, want containing %q", err, tt.want)
			}
		})
	}
}

func TestFetchSnapshotSurfacesStaleCacheWarning(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/snapshot/meta":
			_ = json.NewEncoder(w).Encode(Metadata{
				Source:             "daemon-cache",
				Ready:              true,
				PublicationID:      "pub-1",
				RefreshIntervalSec: 60,
				CacheAgeSec:        187,
				Stale:              true,
				StaleNodes:         []string{"m1", "m2"},
			})
		case "/snapshot":
			_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{
				Status:      models.SnapshotHealthy,
				Publication: &models.PublicationEnvelope{ID: "pub-1"},
				Summary: models.ClusterSummary{
					TotalNodes: 2,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	snap, source, err := FetchSnapshot(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("FetchSnapshot: %v", err)
	}
	if source != "daemon-cache" {
		t.Fatalf("expected daemon-cache source, got %q", source)
	}
	if len(snap.Warnings) != 1 {
		t.Fatalf("expected stale cache warning, got %#v", snap.Warnings)
	}
	if snap.Warnings[0].Kind != "cache" {
		t.Fatalf("warning kind = %q, want cache", snap.Warnings[0].Kind)
	}
	if !strings.Contains(snap.Warnings[0].Message, "daemon cache is stale (187s old)") {
		t.Fatalf("unexpected warning message: %q", snap.Warnings[0].Message)
	}
	if !strings.Contains(snap.Warnings[0].Message, "stale nodes: m1, m2") {
		t.Fatalf("expected stale node list in warning, got %q", snap.Warnings[0].Message)
	}
}

func TestFetchSnapshotTruncatesLongStaleNodeLists(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	staleNodes := make([]string, 0, 12)
	for i := 1; i <= 12; i++ {
		staleNodes = append(staleNodes, fmt.Sprintf("n%d", i))
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/snapshot/meta":
			_ = json.NewEncoder(w).Encode(Metadata{
				Source:             "daemon-cache",
				Ready:              true,
				PublicationID:      "pub-1",
				RefreshIntervalSec: 60,
				CacheAgeSec:        60,
				Stale:              true,
				StaleNodes:         staleNodes,
			})
		case "/snapshot":
			_ = json.NewEncoder(w).Encode(models.ClusterSnapshot{
				Status:      models.SnapshotHealthy,
				Publication: &models.PublicationEnvelope{ID: "pub-1"},
				Summary: models.ClusterSummary{
					TotalNodes: 12,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	snap, _, err := FetchSnapshot(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("FetchSnapshot: %v", err)
	}
	if len(snap.Warnings) != 1 {
		t.Fatalf("expected stale cache warning, got %#v", snap.Warnings)
	}

	msg := snap.Warnings[0].Message
	if !strings.Contains(msg, "stale nodes: n1, n2, n3, n4, n5, n6, n7, n8, n9, n10, ... (2 more)") {
		t.Fatalf("expected truncated stale node list, got %q", msg)
	}
	if strings.Contains(msg, "n11") || strings.Contains(msg, "n12") {
		t.Fatalf("expected n11/n12 to be truncated, got %q", msg)
	}
}

func TestFetchMetaReadsDaemonMetadata(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshot/meta" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(Metadata{
			Source:             "daemon-cache",
			Ready:              true,
			RefreshIntervalSec: 60,
			Version:            Version,
			CacheAgeSec:        12,
			Stale:              false,
		})
	}))
	defer server.Close()

	meta, err := FetchMeta(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("FetchMeta: %v", err)
	}
	if meta.Version != Version {
		t.Fatalf("expected version %q, got %q", Version, meta.Version)
	}
	if meta.CacheAgeSec != 12 {
		t.Fatalf("expected cache age 12, got %d", meta.CacheAgeSec)
	}
}

func TestRunGuardedUsesStreamTransportAndSignsForwardedExecutionOrigin(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	wantOrigin := models.NewExecutionOrigin("relay", "relay.local", "relay-123")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/run" || r.URL.Query().Get("stream") != "1" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Fatalf("Authorization = %q, want Bearer tok", got)
		}
		if got := r.Header.Get("Accept"); got != RunStreamContentType {
			t.Fatalf("Accept = %q, want %q", got, RunStreamContentType)
		}
		gotOrigin, ok, err := auth.ForwardedExecutionOriginFromRequest(r, "tok", time.Now())
		if err != nil {
			t.Fatalf("ForwardedExecutionOriginFromRequest: %v", err)
		}
		if !ok {
			t.Fatal("expected signed forwarded origin headers")
		}
		if gotOrigin != wantOrigin {
			t.Fatalf("forwarded origin = %+v, want %+v", gotOrigin, wantOrigin)
		}

		var req execution.GuardedExecutionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		if req.Description != "echo ok" || req.Mode != execution.ModeExec || req.Confirm != execution.ConfirmWord {
			t.Fatalf("unexpected request payload: %+v", req)
		}

		w.Header().Set("Content-Type", RunStreamContentType)
		events := []RunStreamEvent{
			{Type: RunStreamEventReady, Result: &execution.GuardedExecutionResult{Node: "alpha", FitScore: 91}},
			{Type: RunStreamEventStateChange, Trigger: execution.StateChangeExecutionReserved, Result: &execution.GuardedExecutionResult{Node: "alpha"}},
			{Type: RunStreamEventStdout, Text: "ok\n"},
			{Type: RunStreamEventResult, Result: &execution.GuardedExecutionResult{
				OK:      true,
				Node:    "alpha",
				Command: "echo ok",
				Output:  "ok\n",
			}},
		}
		enc := json.NewEncoder(w)
		for _, event := range events {
			if err := enc.Encode(event); err != nil {
				t.Fatalf("encode event: %v", err)
			}
		}
	}))
	defer server.Close()

	resp, err := RunGuarded(context.Background(), server.URL, execution.GuardedExecutionRequest{
		Description: "echo ok",
		Mode:        execution.ModeExec,
		Confirm:     execution.ConfirmWord,
	}, wantOrigin)
	if err != nil {
		t.Fatalf("RunGuarded: %v", err)
	}
	if !resp.OK || resp.Node != "alpha" || resp.Output != "ok\n" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestRunHTTPClientForAddrDisablesFixedTimeout(t *testing.T) {
	client, _ := runHTTPClientForAddr("127.0.0.1:7777")
	if client.Timeout != 0 {
		t.Fatalf("run http client timeout = %v, want 0", client.Timeout)
	}
}

func TestHttpClientForAddrKeepsShortMetadataTimeout(t *testing.T) {
	client, _ := HttpClientForAddr("127.0.0.1:7777")
	if client.Timeout != daemonRequestTimeout {
		t.Fatalf("metadata http client timeout = %v, want %v", client.Timeout, daemonRequestTimeout)
	}
}

func TestRunGuardedStreamDispatchesReadyAndOutput(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/run" || r.URL.Query().Get("stream") != "1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", RunStreamContentType)
		events := []RunStreamEvent{
			{Type: RunStreamEventReady, Result: &execution.GuardedExecutionResult{Node: "alpha", FitScore: 87}},
			{Type: RunStreamEventStateChange, Trigger: execution.StateChangeExecutionReserved, Result: &execution.GuardedExecutionResult{Node: "alpha"}},
			{Type: RunStreamEventStdout, Text: "hello\n"},
			{Type: RunStreamEventStderr, Text: "warn\n"},
			{Type: RunStreamEventStateChange, Trigger: execution.StateChangeExecutionFinished, Result: &execution.GuardedExecutionResult{Node: "alpha", OK: true}},
			{Type: RunStreamEventResult, Result: &execution.GuardedExecutionResult{OK: true, Node: "alpha", Output: "hello\nwarn"}},
		}
		enc := json.NewEncoder(w)
		for _, event := range events {
			if err := enc.Encode(event); err != nil {
				t.Fatalf("encode event: %v", err)
			}
		}
	}))
	defer server.Close()

	var stdout, stderr strings.Builder
	var ready execution.GuardedExecutionResult
	var triggers []string
	resp, err := RunGuardedStream(context.Background(), server.URL, execution.GuardedExecutionRequest{
		Description: "echo ok",
		Mode:        execution.ModeExec,
		Confirm:     execution.ConfirmWord,
		Stdout:      &stdout,
		Stderr:      &stderr,
		OnReady: func(resp execution.GuardedExecutionResult) {
			ready = resp
		},
		OnStateChange: func(_ context.Context, trigger string, _ execution.GuardedExecutionResult) {
			triggers = append(triggers, trigger)
		},
	}, models.ExecutionOrigin{})
	if err != nil {
		t.Fatalf("RunGuardedStream: %v", err)
	}
	if ready.Node != "alpha" || ready.FitScore != 87 {
		t.Fatalf("unexpected ready payload: %+v", ready)
	}
	if stdout.String() != "hello\n" {
		t.Fatalf("stdout = %q, want hello\\n", stdout.String())
	}
	if stderr.String() != "warn\n" {
		t.Fatalf("stderr = %q, want warn\\n", stderr.String())
	}
	if len(triggers) != 2 || triggers[0] != execution.StateChangeExecutionReserved || triggers[1] != execution.StateChangeExecutionFinished {
		t.Fatalf("state-change triggers = %v, want reserved then finished", triggers)
	}
	if !resp.OK || resp.Node != "alpha" {
		t.Fatalf("unexpected final response: %+v", resp)
	}
}

func TestRunGuardedStreamReturnsFinalExecutionError(t *testing.T) {
	t.Setenv(auth.TokenEnvVar, "tok")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/run" || r.URL.Query().Get("stream") != "1" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", RunStreamContentType)
		if err := json.NewEncoder(w).Encode(RunStreamEvent{
			Type: RunStreamEventResult,
			Result: &execution.GuardedExecutionResult{
				OK:          false,
				Description: "echo ok",
				Mode:        execution.ModeExec,
				Error:       "node discovery failed",
			},
		}); err != nil {
			t.Fatalf("encode event: %v", err)
		}
	}))
	defer server.Close()

	resp, err := RunGuardedStream(context.Background(), server.URL, execution.GuardedExecutionRequest{
		Description: "echo ok",
		Mode:        execution.ModeExec,
		Confirm:     execution.ConfirmWord,
	}, models.ExecutionOrigin{})
	if err == nil {
		t.Fatal("expected final stream error")
	}
	if !strings.Contains(err.Error(), "node discovery failed") {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.Error != "node discovery failed" {
		t.Fatalf("unexpected final response: %+v", resp)
	}
}
