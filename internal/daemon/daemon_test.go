package daemon

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/discovery"
	"github.com/toasterbook88/axis/internal/execution"
	"github.com/toasterbook88/axis/internal/mesh"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/multipath"
	"github.com/toasterbook88/axis/internal/reservation"
	"github.com/toasterbook88/axis/internal/skills"
	"github.com/toasterbook88/axis/internal/state"
)

func TestRefreshStoresSnapshotAndMeta(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	d := New(30*time.Second, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Timestamp: time.Unix(1700000000, 0).UTC(),
			Status:    models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				{
					Name:        "alpha",
					Status:      models.StatusComplete,
					CollectedAt: time.Now().UTC(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  4096,
					},
				},
			},
			Summary: models.ClusterSummary{
				TotalNodes:     1,
				ReachableNodes: 1,
				TotalRAMMB:     8192,
				TotalFreeRAMMB: 4096,
			},
		}, nil
	})

	path := filepath.Join(t.TempDir(), "snapshot.json")
	d.SetSnapshotPath(path)

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	snap, ok := d.Snapshot()
	if !ok {
		t.Fatal("expected cached snapshot")
	}
	if snap.Summary.TotalFreeRAMMB != 4096 {
		t.Fatalf("expected free ram 4096, got %d", snap.Summary.TotalFreeRAMMB)
	}
	if snap.Summary.TotalAllocatableMB != 4096 {
		t.Fatalf("expected allocatable ram 4096, got %d", snap.Summary.TotalAllocatableMB)
	}
	if snap.Publication == nil || snap.Publication.Source != "daemon-cache" {
		t.Fatalf("expected daemon publication envelope, got %+v", snap.Publication)
	}
	if !snap.Publication.Facts.Available || !snap.Publication.Ledger.Available || !snap.Publication.State.Available {
		t.Fatalf("expected component evidence to be available, got %+v", snap.Publication)
	}
	if snap.Publication.CacheAgeSec < 0 {
		t.Fatalf("expected non-negative publication cache age, got %d", snap.Publication.CacheAgeSec)
	}

	meta := d.Meta()
	if !meta.Ready {
		t.Fatal("expected daemon to be ready")
	}
	if meta.Source != "daemon-cache" {
		t.Fatalf("expected source daemon-cache, got %q", meta.Source)
	}
	if meta.PublicationID != snap.Publication.ID {
		t.Fatalf("metadata publication %q does not bind snapshot %q", meta.PublicationID, snap.Publication.ID)
	}
	if meta.Version != Version {
		t.Fatalf("expected version %q, got %q", Version, meta.Version)
	}
	if meta.RefreshIntervalSec != 30 {
		t.Fatalf("expected refresh interval sec 30, got %d", meta.RefreshIntervalSec)
	}
	if meta.LastRefreshTrigger != "manual" {
		t.Fatalf("expected last refresh trigger manual, got %q", meta.LastRefreshTrigger)
	}
	if meta.CollectedAt.IsZero() {
		t.Fatal("expected collected_at to be populated")
	}
	if meta.NextRefreshAt.IsZero() {
		t.Fatal("expected next_refresh_at to be populated")
	}
	if meta.LastError != "" {
		t.Fatalf("expected empty last_error, got %q", meta.LastError)
	}
	if meta.CacheAgeSec < 0 {
		t.Fatalf("expected non-negative cache age, got %d", meta.CacheAgeSec)
	}
	if meta.Stale {
		t.Fatal("expected fresh metadata immediately after refresh")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read snapshot file: %v", err)
	}
	var persisted models.ClusterSnapshot
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("unmarshal snapshot file: %v", err)
	}
	if persisted.Summary.TotalNodes != 1 {
		t.Fatalf("expected persisted total nodes 1, got %d", persisted.Summary.TotalNodes)
	}
	if persisted.Publication == nil || persisted.Publication.ID != snap.Publication.ID {
		t.Fatalf("persisted publication identity mismatch: memory=%+v disk=%+v", snap.Publication, persisted.Publication)
	}
}

func TestRefreshEmitsReceiptAfterPersistingStateMaintenance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	now := time.Now().UTC()
	st := &state.ClusterState{Nodes: map[string]state.NodeState{
		"alpha": {
			ReservedMB:         1024,
			LastPlacedAt:       now.Add(-10 * time.Minute),
			ActiveTasks:        1,
			ActiveExecs:        []string{"exec-stale"},
			ExecReservationsMB: map[string]int64{"exec-stale": 1024},
			ExecHeartbeatAt:    map[string]time.Time{"exec-stale": now.Add(-10 * time.Minute)},
		},
	}}
	if err := st.Save(); err != nil {
		t.Fatalf("save stale state: %v", err)
	}

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previousLogger)

	d := New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.SetSnapshotPath("")
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	persisted, err := state.Load()
	if err != nil {
		t.Fatalf("load maintained state: %v", err)
	}
	if _, ok := persisted.Nodes["alpha"]; ok {
		t.Fatal("state maintenance was not persisted before receipt")
	}
	if got := logs.String(); !strings.Contains(got, `"msg":"maintenance receipt"`) || !strings.Contains(got, `"source_authority":"state"`) {
		t.Fatalf("state maintenance receipt missing from logs:\n%s", got)
	}
}

func TestRefreshFailurePreservesPreviousSnapshot(t *testing.T) {
	calls := 0
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls++
		if calls == 1 {
			return &models.ClusterSnapshot{
				Status: models.SnapshotHealthy,
				Summary: models.ClusterSummary{
					TotalFreeRAMMB: 2048,
				},
			}, nil
		}
		return nil, context.DeadlineExceeded
	})
	d.SetSnapshotPath(filepath.Join(t.TempDir(), "snapshot.json"))

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if err := d.Refresh(context.Background()); err == nil {
		t.Fatal("expected second refresh to fail")
	}

	snap, ok := d.Snapshot()
	if !ok {
		t.Fatal("expected previous snapshot to remain available")
	}
	if snap.Summary.TotalFreeRAMMB != 2048 {
		t.Fatalf("expected preserved free ram 2048, got %d", snap.Summary.TotalFreeRAMMB)
	}

	meta := d.Meta()
	if !meta.Ready {
		t.Fatal("expected cache to remain ready after failed refresh")
	}
	if !strings.Contains(meta.LastError, "deadline exceeded") {
		t.Fatalf("expected deadline exceeded in last_error, got %q", meta.LastError)
	}
	if snap.Publication == nil || meta.PublicationID != snap.Publication.ID {
		t.Fatalf("failed refresh detached metadata from preserved publication: meta=%q snapshot=%+v", meta.PublicationID, snap.Publication)
	}
}

func TestRefreshLedgerLoadFailurePreservesPreviousSnapshot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	freeRAM := int64(4096)
	d := New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{{
				Name:        "alpha",
				Status:      models.StatusComplete,
				CollectedAt: time.Now().UTC(),
				Resources:   &models.Resources{RAMTotalMB: 8192, RAMFreeMB: freeRAM},
			}},
			Summary: models.ClusterSummary{TotalFreeRAMMB: freeRAM},
		}, nil
	})
	d.SetSnapshotPath("")

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("first refresh: %v", err)
	}
	if err := os.WriteFile(reservation.Path(), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	freeRAM = 2048
	if err := d.Refresh(context.Background()); err == nil {
		t.Fatal("expected refresh to fail when ledger cannot load")
	}

	snap, ok := d.Snapshot()
	if !ok {
		t.Fatal("expected previous snapshot to remain available")
	}
	if got := snap.Summary.TotalFreeRAMMB; got != 4096 {
		t.Fatalf("previous snapshot replaced after ledger failure: got free RAM %d, want 4096", got)
	}
	if meta := d.Meta(); meta.Ready || !meta.LedgerUnavailable {
		t.Fatalf("cached snapshot masked ledger failure: %+v", meta)
	}
	if got := d.Meta().LastError; !strings.Contains(got, "load reservation ledger") {
		t.Fatalf("expected ledger failure in metadata, got %q", got)
	}
}

func TestInvalidateClearsSnapshotAndRemovesPersistedFile(t *testing.T) {
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 1,
			},
		}, nil
	})

	path := filepath.Join(t.TempDir(), "snapshot.json")
	d.SetSnapshotPath(path)

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected persisted snapshot file: %v", err)
	}

	d.Invalidate()

	if _, ok := d.Snapshot(); ok {
		t.Fatal("expected snapshot to be cleared")
	}

	meta := d.Meta()
	if meta.Ready {
		t.Fatal("expected cache to be marked not ready")
	}
	if !meta.CollectedAt.IsZero() {
		t.Fatal("expected collected_at to be cleared")
	}

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected snapshot file to be removed, got %v", err)
	}
}

func TestRefreshNowStoresSnapshotImmediately(t *testing.T) {
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 2,
			},
		}, nil
	})
	d.SetSnapshotPath(filepath.Join(t.TempDir(), "snapshot.json"))

	if err := d.RefreshNow(context.Background()); err != nil {
		t.Fatalf("RefreshNow: %v", err)
	}

	snap, ok := d.Snapshot()
	if !ok {
		t.Fatal("expected snapshot after RefreshNow")
	}
	if snap.Summary.TotalNodes != 2 {
		t.Fatalf("expected total nodes 2, got %d", snap.Summary.TotalNodes)
	}

	if !d.Meta().Ready {
		t.Fatal("expected daemon to be ready after RefreshNow")
	}
	if got := d.Meta().LastRefreshTrigger; got != "manual" {
		t.Fatalf("expected RefreshNow trigger manual, got %q", got)
	}
}

func TestRefreshWithTriggerStoresExplicitTrigger(t *testing.T) {
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.SetSnapshotPath("")

	if err := d.RefreshWithTrigger(context.Background(), execution.StateChangeExecutionFinished); err != nil {
		t.Fatalf("RefreshWithTrigger: %v", err)
	}
	if got := d.Meta().LastRefreshTrigger; got != execution.StateChangeExecutionFinished {
		t.Fatalf("expected explicit execution trigger, got %q", got)
	}
}

func TestMetaIncludesReservedMB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.ledger.SetNodeCapacity("alpha", 8192)
	d.ledger.SetNodeCapacity("beta", 8192)
	d.ledger.Reserve(reservation.Entry{
		ID:          "exec-a",
		Node:        "alpha",
		OwnerExecID: "exec-a",
		RAMMB:       512,
	})
	d.ledger.Reserve(reservation.Entry{
		ID:          "exec-b",
		Node:        "beta",
		OwnerExecID: "exec-b",
		RAMMB:       256,
	})
	meta := d.Meta()
	if meta.ReservedMB != 768 {
		t.Fatalf("expected reserved_mb 768, got %d", meta.ReservedMB)
	}
}

func TestMetaMarksStaleSnapshots(t *testing.T) {
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.mu.Lock()
	d.collectedAt = time.Now().UTC().Add(-6 * time.Minute)
	d.publishMetadataLocked()
	d.mu.Unlock()

	meta := d.Meta()
	if !meta.Stale {
		t.Fatal("expected metadata to be stale")
	}
	if meta.CacheAgeSec < 360 {
		t.Fatalf("expected cache age >= 360s, got %d", meta.CacheAgeSec)
	}
}

func TestWatchConfigRefreshesOnContentChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	configPath := filepath.Join(home, "nodes.yaml")
	if err := os.WriteFile(configPath, []byte("nodes:\n  - name: alpha\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	var calls atomic.Int32
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls.Add(1)
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 1,
			},
		}, nil
	})
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.WatchConfig(ctx, configPath)
	time.Sleep(3 * watchConfigPollInterval)

	if err := os.WriteFile(configPath, []byte("nodes:\n  - name: beta\n"), 0o644); err != nil {
		t.Fatalf("rewrite config: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meta := d.Meta()
		if calls.Load() >= 1 && meta.LastRefreshTrigger == "config-change" && !meta.LastConfigEventAt.IsZero() && meta.Ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected config change refresh, got meta=%+v calls=%d", d.Meta(), calls.Load())
}

func TestWatchConfigInvalidatesCacheWhenConfigDisappears(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	configPath := filepath.Join(home, "nodes.yaml")
	if err := os.WriteFile(configPath, []byte("nodes:\n  - name: alpha\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		if _, err := os.Stat(configPath); err != nil {
			return nil, err
		}
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 1,
			},
		}, nil
	})
	d.SetSnapshotPath("")

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if !d.Meta().Ready {
		t.Fatal("expected initial cache readiness")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.WatchConfig(ctx, configPath)
	time.Sleep(3 * watchConfigPollInterval)

	if err := os.Remove(configPath); err != nil {
		t.Fatalf("remove config: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meta := d.Meta()
		if !meta.Ready && meta.LastRefreshTrigger == "config-change" && strings.Contains(meta.LastError, "no such file or directory") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected config removal to invalidate cache, got meta=%+v", d.Meta())
}

func TestWatchStateRefreshesOnContentChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {ReservedMB: 256, LastPlacedAt: time.Now().UTC(), ActiveTasks: 1, ActiveExecs: []string{"exec-a"}},
		},
	}
	if err := st.Save(); err != nil {
		t.Fatalf("state save: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	var calls atomic.Int32
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls.Add(1)
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{{
				Name: "alpha",
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
				},
				Status: models.StatusComplete,
			}},
		}, nil
	})
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.WatchState(ctx, state.Path())
	time.Sleep(3 * watchConfigPollInterval)

	st.Nodes["alpha"] = state.NodeState{ReservedMB: 512, LastPlacedAt: time.Now().UTC(), ActiveTasks: 1, ActiveExecs: []string{"exec-b"}}
	if err := st.Save(); err != nil {
		t.Fatalf("state resave: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meta := d.Meta()
		if calls.Load() >= 1 && meta.LastRefreshTrigger == "state-change" && meta.Ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected state change refresh, got meta=%+v calls=%d", d.Meta(), calls.Load())
}

func TestWatchStateIgnoresHeartbeatOnlyChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	st := &state.ClusterState{
		Nodes: map[string]state.NodeState{
			"alpha": {
				ReservedMB:   256,
				LastPlacedAt: time.Now().UTC(),
				ActiveTasks:  1,
				ActiveExecs:  []string{"exec-a"},
				ExecReservationsMB: map[string]int64{
					"exec-a": 256,
				},
				ExecHeartbeatAt: map[string]time.Time{
					"exec-a": time.Now().UTC().Add(-time.Minute),
				},
			},
		},
	}
	if err := st.Save(); err != nil {
		t.Fatalf("state save: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	var calls atomic.Int32
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls.Add(1)
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{{
				Name: "alpha",
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  4096,
				},
				Status: models.StatusComplete,
			}},
		}, nil
	})
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.WatchState(ctx, state.Path())
	time.Sleep(3 * watchConfigPollInterval)

	ns := st.Nodes["alpha"]
	ns.ExecHeartbeatAt["exec-a"] = time.Now().UTC()
	st.Nodes["alpha"] = ns
	if err := st.Save(); err != nil {
		t.Fatalf("state heartbeat save: %v", err)
	}

	time.Sleep(6 * watchConfigPollInterval)
	if got := calls.Load(); got != 0 {
		t.Fatalf("expected heartbeat-only state write to avoid refresh, got %d refresh calls", got)
	}
	if meta := d.Meta(); meta.LastRefreshTrigger == RefreshTriggerStateChange {
		t.Fatalf("expected no state-change trigger for heartbeat-only write, got meta=%+v", meta)
	}

	ns.ReservedMB = 512
	ns.ExecReservationsMB["exec-a"] = 512
	st.Nodes["alpha"] = ns
	if err := st.Save(); err != nil {
		t.Fatalf("state reservation save: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meta := d.Meta()
		if calls.Load() >= 1 && meta.LastRefreshTrigger == RefreshTriggerStateChange && meta.Ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected reservation change refresh after heartbeat-only write, got meta=%+v calls=%d", d.Meta(), calls.Load())
}

func TestWatchFileWithFingerprintReportsFingerprintErrors(t *testing.T) {
	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	errCh := make(chan struct {
		path    string
		trigger string
		err     error
	}, 2)
	prevReport := reportWatchFingerprintError
	reportWatchFingerprintError = func(path, trigger string, err error) {
		// Only the first report is needed. Repeated poll errors must not
		// block shutdown if the test goroutine is descheduled.
		select {
		case errCh <- struct {
			path    string
			trigger string
			err     error
		}{path: path, trigger: trigger, err: err}:
		default:
		}
	}

	d := New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		d.wg.Wait()
		reportWatchFingerprintError = prevReport
	}()

	path := filepath.Join(t.TempDir(), "state.json")
	wantErr := errors.New("fingerprint boom")
	d.watchFileWithFingerprint(ctx, path, RefreshTriggerStateChange, func(string) (configFingerprint, error) {
		return configFingerprint{}, wantErr
	})

	select {
	case got := <-errCh:
		if got.path != path {
			t.Fatalf("path = %q, want %q", got.path, path)
		}
		if got.trigger != RefreshTriggerStateChange {
			t.Fatalf("trigger = %q, want %q", got.trigger, RefreshTriggerStateChange)
		}
		if !errors.Is(got.err, wantErr) {
			t.Fatalf("err = %v, want %v", got.err, wantErr)
		}
	case <-time.After(time.Second):
		t.Fatal("expected fingerprint error to be reported")
	}
}

func TestWatchSkillsRefreshesWhenFileAppears(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	var calls atomic.Int32
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls.Add(1)
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: 1,
			},
		}, nil
	})
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	d.WatchSkills(ctx, skills.Path())
	time.Sleep(3 * watchConfigPollInterval)

	store := &skills.Store{
		Skills: []skills.LearnedSkill{{
			ID:           "skill-1",
			Description:  "test skill",
			Command:      "echo ok",
			SuccessCount: 1,
			LastUsed:     time.Now().UTC(),
		}},
	}
	if err := store.Save(); err != nil {
		t.Fatalf("skills save: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meta := d.Meta()
		if calls.Load() >= 1 && meta.LastRefreshTrigger == "skills-change" && meta.Ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("expected skills change refresh, got meta=%+v calls=%d", d.Meta(), calls.Load())
}

func TestWatchDiscoveryRefreshesOnBeaconChange(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	port := freeUDPPort(t)
	configPath := filepath.Join(home, ".axis", "nodes.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configBody := []byte("nodes:\n  - name: local\n    hostname: localhost\n    ssh_user: axis\n    role: primary\ndiscovery:\n  enabled: true\n  udp_port: " + strconv.Itoa(port) + "\n  beacon_interval_sec: 60\n  secret: shared\n")
	if err := os.WriteFile(configPath, configBody, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	var calls atomic.Int32
	registry := discovery.NewBeaconRegistry()
	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		calls.Add(1)
		nodes := registry.Snapshot()
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Summary: models.ClusterSummary{
				TotalNodes: len(nodes),
			},
		}, nil
	})
	d.beaconRegistry = registry
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		drainCtx, drainCancel := context.WithTimeout(context.Background(), time.Second)
		defer drainCancel()
		d.WaitStopped(drainCtx)
		watchConfigPollInterval = prevPoll
	}()
	d.WatchDiscovery(ctx, configPath)
	time.Sleep(3 * watchConfigPollInterval)

	beacon := discovery.Beacon{
		Type:      "axis",
		Name:      "beacon-node",
		StableID:  "abc-123",
		IP:        "10.0.0.9",
		SSHPort:   2200,
		Role:      "worker",
		Timestamp: time.Now().UTC(),
	}
	beacon.Sig = discoveryTestSignBeacon(beacon, "shared")

	deadline := time.Now().Add(2 * time.Second)
	sendTicker := time.NewTicker(25 * time.Millisecond)
	defer sendTicker.Stop()
	for time.Now().Before(deadline) {
		sendDaemonBeacon(t, port, beacon)
		meta := d.Meta()
		snap, ok := d.Snapshot()
		if ok && calls.Load() >= 1 && meta.LastRefreshTrigger == RefreshTriggerBeaconChange && snap.Summary.TotalNodes == 1 {
			return
		}
		<-sendTicker.C
	}

	snap, _ := d.Snapshot()
	t.Fatalf("expected beacon change refresh, got meta=%+v calls=%d snap=%+v", d.Meta(), calls.Load(), snap)
}

func TestWatchDiscoverySurfacesErrorOnBindFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	pc, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer pc.Close()
	port := pc.LocalAddr().(*net.UDPAddr).Port

	configPath := filepath.Join(home, ".axis", "nodes.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configBody := []byte("nodes:\n  - name: local\n    hostname: localhost\n    ssh_user: axis\n    role: primary\ndiscovery:\n  enabled: true\n  udp_port: " + strconv.Itoa(port) + "\n  beacon_interval_sec: 60\n  secret: shared\n")
	if err := os.WriteFile(configPath, configBody, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	prevPoll := watchConfigPollInterval
	watchConfigPollInterval = 10 * time.Millisecond
	defer func() { watchConfigPollInterval = prevPoll }()

	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				{Name: "local", Status: models.StatusComplete},
			},
		}, nil
	})
	d.SetSnapshotPath("")

	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		drainCtx, drainCancel := context.WithTimeout(context.Background(), time.Second)
		defer drainCancel()
		d.WaitStopped(drainCtx)
		watchConfigPollInterval = prevPoll
	}()

	d.WatchDiscovery(ctx, configPath)
	time.Sleep(3 * watchConfigPollInterval)

	meta := d.Meta()
	if meta.LastError == "" {
		t.Fatalf("expected LastError on bind failure, got empty string")
	}

	if err := d.RefreshNow(ctx); err != nil {
		t.Fatalf("RefreshNow: %v", err)
	}
	snap, ok := d.Snapshot()
	if !ok {
		t.Fatalf("expected snapshot to be present")
	}
	var foundDiscoveryWarn bool
	for _, w := range snap.Warnings {
		if w.Kind == "discovery" {
			foundDiscoveryWarn = true
			break
		}
	}
	if !foundDiscoveryWarn {
		t.Fatalf("expected discovery warning in snapshot warnings, got: %+v", snap.Warnings)
	}

	_ = pc.Close()
	configBodyDisabled := []byte("nodes:\n  - name: local\n    hostname: localhost\n    ssh_user: axis\n    role: primary\ndiscovery:\n  enabled: false\n")
	if err := os.WriteFile(configPath, configBodyDisabled, 0o644); err != nil {
		t.Fatalf("write disabled config: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		meta = d.Meta()
		if meta.LastError == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if meta.LastError != "" {
		t.Fatalf("expected LastError to be cleared after disabling discovery, got %q", meta.LastError)
	}

	if err := d.RefreshNow(ctx); err != nil {
		t.Fatalf("RefreshNow after recovery: %v", err)
	}
	snap, ok = d.Snapshot()
	if !ok {
		t.Fatalf("expected snapshot after recovery")
	}
	for _, w := range snap.Warnings {
		if w.Kind == "discovery" {
			t.Fatalf("expected discovery warning to be cleared from snapshot, got %+v", snap.Warnings)
		}
	}
}

func TestRefreshInjectsReservationViewIntoSnapshot(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				{
					Name:        "alpha",
					Status:      models.StatusComplete,
					CollectedAt: time.Now().UTC(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  4096,
					},
				},
			},
		}, nil
	})
	d.ledger.SetNodeCapacity("alpha", 8192)
	d.ledger.Reserve(reservation.Entry{
		ID:           "exec-a",
		Node:         "alpha",
		OwnerExecID:  "exec-a",
		OwnerSurface: "test",
		RAMMB:        768,
	})
	path := filepath.Join(t.TempDir(), "snapshot.json")
	d.SetSnapshotPath(path)

	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	snap, ok := d.Snapshot()
	if !ok {
		t.Fatal("expected cached snapshot")
	}
	if got := snap.Nodes[0].RAMReservedMB; got != 768 {
		t.Fatalf("expected reserved RAM 768, got %d", got)
	}
	if got := snap.Nodes[0].RAMAllocatableMB; got != 3328 {
		t.Fatalf("expected allocatable RAM 3328, got %d", got)
	}
	if got := snap.Summary.TotalReservedMB; got != 768 {
		t.Fatalf("expected summary reserved RAM 768, got %d", got)
	}
	if got := snap.Summary.TotalAllocatableMB; got != 3328 {
		t.Fatalf("expected summary allocatable RAM 3328, got %d", got)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read snapshot file: %v", err)
	}
	var persisted models.ClusterSnapshot
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatalf("unmarshal snapshot file: %v", err)
	}
	if got := persisted.Nodes[0].RAMAllocatableMB; got != 3328 {
		t.Fatalf("expected persisted allocatable RAM 3328, got %d", got)
	}
	if got := persisted.Summary.TotalAllocatableMB; got != 3328 {
		t.Fatalf("expected persisted summary allocatable RAM 3328, got %d", got)
	}
}

func TestRefreshRegistersNodeCapacitiesInLedger(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	d := New(time.Minute, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
			Nodes: []models.NodeFacts{
				{
					Name:        "alpha",
					Status:      models.StatusComplete,
					CollectedAt: time.Now().UTC(),
					Resources: &models.Resources{
						RAMTotalMB: 16384,
						RAMFreeMB:  8192,
					},
				},
				{
					Name:        "beta",
					Status:      models.StatusComplete,
					CollectedAt: time.Now().UTC(),
					Resources: &models.Resources{
						RAMTotalMB: 8192,
						RAMFreeMB:  4096,
					},
				},
			},
		}, nil
	})
	// Do NOT call d.ledger.SetNodeCapacity manually — the daemon should do it.
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	// Reserve should now succeed because capacities were auto-registered.
	_, err := d.ledger.Reserve(reservation.Entry{
		ID:    "exec-a",
		Node:  "alpha",
		RAMMB: 4096,
	})
	if err != nil {
		t.Fatalf("expected reserve to succeed after auto capacity registration: %v", err)
	}
	_, err = d.ledger.Reserve(reservation.Entry{
		ID:    "exec-b",
		Node:  "beta",
		RAMMB: 2048,
	})
	if err != nil {
		t.Fatalf("expected reserve on beta to succeed: %v", err)
	}

	// Node without capacity should still fail.
	_, err = d.ledger.Reserve(reservation.Entry{
		ID:    "exec-c",
		Node:  "gamma",
		RAMMB: 1024,
	})
	if err == nil {
		t.Fatal("expected reserve on unknown node gamma to fail")
	}
}

func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func sendDaemonBeacon(t *testing.T, port int, beacon discovery.Beacon) {
	t.Helper()
	conn, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatalf("DialUDP: %v", err)
	}
	defer conn.Close()

	data, err := json.Marshal(beacon)
	if err != nil {
		t.Fatalf("Marshal beacon: %v", err)
	}
	if _, err := conn.Write(data); err != nil {
		t.Fatalf("Write beacon: %v", err)
	}
}

func discoveryTestSignBeacon(b discovery.Beacon, secret string) string {
	timestamp := b.Timestamp
	data, err := json.Marshal(struct {
		Type      string    `json:"t"`
		Name      string    `json:"n"`
		Hostname  string    `json:"h"`
		StableID  string    `json:"id,omitempty"`
		IP        string    `json:"ip"`
		SSHPort   int       `json:"p"`
		Role      string    `json:"r"`
		Version   string    `json:"v"`
		Timestamp time.Time `json:"ts"`
	}{
		Type:      b.Type,
		Name:      b.Name,
		Hostname:  b.Hostname,
		StableID:  b.StableID,
		IP:        b.IP,
		SSHPort:   b.SSHPort,
		Role:      b.Role,
		Version:   b.Version,
		Timestamp: timestamp,
	})
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestCanReserveUsesReservableRAMCap(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{
			{
				Name:        "alpha",
				Status:      models.StatusComplete,
				CollectedAt: time.Now().UTC(),
				Resources: &models.Resources{
					RAMTotalMB: 8192,
					RAMFreeMB:  3072,
				},
			},
		},
	}
	snap.Nodes[0].RAMReservedMB = 2048

	if !CanReserve(snap, "alpha", 1024) {
		t.Fatal("expected reservation to fit under cap")
	}
	if CanReserve(snap, "alpha", 1025) {
		t.Fatal("expected reservation to exceed live reservable cap")
	}
}

func TestQueuedRefreshSurvivesWatcherCancellation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	owner, stop := context.WithCancel(ctx)
	defer stop()
	started := make(chan struct{})
	var calls atomic.Int32
	d := New(time.Hour, func(run context.Context) (*models.ClusterSnapshot, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-run.Done()
			return nil, run.Err()
		}
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.SetSnapshotPath("")
	d.scheduleRefresh(owner, RefreshTriggerConfigChange)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := d.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	stop()
	d.WaitStopped(ctx)
	if ctx.Err() != nil || calls.Load() != 2 || !d.Meta().Ready || d.Meta().LastRefreshTrigger != RefreshTriggerManual {
		t.Fatalf("lost pending manual refresh after stopping watcher: calls=%d trigger=%s", calls.Load(), d.Meta().LastRefreshTrigger)
	}
}

func TestDaemonRefreshCoalescingAndLatency(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started := make(chan int, 4)
	release := make(chan struct{})
	var d *Daemon
	var calls atomic.Int32
	d = New(time.Hour, func(context.Context) (*models.ClusterSnapshot, error) {
		n := int(calls.Add(1))
		if n == 3 && d.Meta().LastRefreshTrigger != "skills-change,state-change" {
			t.Errorf("wrong coalesced trigger: %q", d.Meta().LastRefreshTrigger)
		}
		started <- n
		if n <= 2 {
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &models.ClusterSnapshot{Status: models.SnapshotHealthy}, nil
	})
	d.SetSnapshotPath("")
	waitFor := func(want int) {
		t.Helper()
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("collector %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatalf("missing refresh %d", want)
		}
	}
	first := make(chan error, 1)
	go func() { first <- d.Refresh(ctx) }()
	waitFor(1)
	for _, label := range []string{"state-change", "skills-change,state-change"} {
		if err := d.RefreshWithTrigger(ctx, label); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("overlapping collectors")
	}
	release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	waitFor(2)
	// The first pending set has been claimed. No ticker or additional
	// trigger will come along to rescue this single late request.
	if err := d.RefreshWithTrigger(ctx, RefreshTriggerBeaconChange); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatal("overlapping follow-up")
	}
	release <- struct{}{}
	waitFor(3)
	d.WaitStopped(ctx)
	if ctx.Err() != nil || calls.Load() != 3 || d.Meta().LastRefreshTrigger != RefreshTriggerBeaconChange || d.MaxRefreshLatency() <= 0 {
		t.Fatalf("failed to drain queue: calls=%d meta=%+v", calls.Load(), d.Meta())
	}
}

func TestDaemonMetaExposesRouteProbeStats(t *testing.T) {
	previous := routeProbeStats
	t.Cleanup(func() { routeProbeStats = previous })
	routeProbeStats = func() multipath.Stats {
		return multipath.Stats{
			Decisions:          7,
			CandidateAttempts:  11,
			CacheRevalidations: 4,
			FanoutDecisions:    3,
			FailedAttempts:     2,
		}
	}

	d := New(time.Minute, func(context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{}, nil
	})
	meta := d.Meta()
	if meta.RouteProbeStats.Decisions != 7 || meta.RouteProbeStats.CacheRevalidations != 4 {
		t.Fatalf("route probe stats = %+v", meta.RouteProbeStats)
	}
}

func TestMeshPeerFromNode_UsesPrimaryHostnameForEndpointsOnly(t *testing.T) {
	// Devin #239: after dropping Hostname backfill, mesh peers must still dial
	// endpoints-only nodes (mesh selectFanOut skips empty Hostname).
	n := config.NodeConfig{
		Name:    "edge",
		SSHUser: "axis",
		Endpoints: []config.NodeEndpoint{
			{Name: "lan", Hostname: "192.168.1.50"},
			{Name: "ts", Hostname: "100.1.2.3"},
		},
		StableID: "abc-123",
	}
	if n.Hostname != "" {
		t.Fatalf("test setup wants empty authored Hostname, got %q", n.Hostname)
	}
	p := meshPeerFromNode(n, 42426)
	if p.Hostname != "192.168.1.50" {
		t.Fatalf("Hostname = %q, want PrimaryHostname 192.168.1.50", p.Hostname)
	}
	if p.Name != "edge" || p.Port != 42426 || p.StableID != "abc-123" {
		t.Fatalf("unexpected peer: %+v", p)
	}
	if p.Source != "config" || p.State != mesh.PeerTrusted {
		t.Fatalf("unexpected trust/source: %+v", p)
	}
}

func TestNewDefaultCreatesMeshWhenNoDiscoveryConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	d := NewDefault(time.Minute)
	if d.Mesh() == nil {
		t.Fatal("expected mesh to be created when no discovery config exists")
	}
}

func TestNewDefaultCreatesMeshWhenDiscoveryEnabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	configPath := filepath.Join(home, ".axis", "nodes.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configBody := []byte("nodes:\n  - name: local\n    hostname: localhost\n    ssh_user: axis\ndiscovery:\n  enabled: true\n")
	if err := os.WriteFile(configPath, configBody, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	d := NewDefault(time.Minute)
	if d.Mesh() == nil {
		t.Fatal("expected mesh to be created when discovery.enabled is true")
	}
}

func TestNewDefaultOmitsMeshWhenDiscoveryDisabled(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	configPath := filepath.Join(home, ".axis", "nodes.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	configBody := []byte("nodes:\n  - name: local\n    hostname: localhost\n    ssh_user: axis\ndiscovery:\n  enabled: false\n")
	if err := os.WriteFile(configPath, configBody, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	d := NewDefault(time.Minute)
	if d.Mesh() != nil {
		t.Fatal("expected mesh to be omitted when discovery.enabled is false")
	}
}

func TestDaemonSnapshotChangedHooks(t *testing.T) {
	var count int32
	var lastTrigger string
	var lastSnap *models.ClusterSnapshot

	// Set up a collector that returns different snapshots
	var mockSnap atomic.Pointer[models.ClusterSnapshot]
	mockSnap.Store(&models.ClusterSnapshot{
		Status: models.SnapshotHealthy,
		Summary: models.ClusterSummary{
			TotalFreeRAMMB: 1024,
		},
	})

	d := New(10*time.Second, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return mockSnap.Load(), nil
	})

	// Register a subscriber hook
	remove := d.AddOnSnapshotChanged(func(snap *models.ClusterSnapshot, trigger string) {
		atomic.AddInt32(&count, 1)
		lastTrigger = trigger
		lastSnap = snap

		// Test deadlock avoidance: call d.Snapshot() which acquires d.mu lock.
		// If d.mu was held during the dispatch, this would deadlock.
		_, _ = d.Snapshot()
	})
	defer remove()

	// 1. Initial refresh should trigger the hook since it's the first time
	if err := d.RefreshWithTrigger(context.Background(), "manual"); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if atomic.LoadInt32(&count) != 1 {
		t.Fatalf("expected hook to be called once, got %d", count)
	}
	if lastTrigger != "manual" {
		t.Fatalf("expected trigger 'manual', got %q", lastTrigger)
	}
	if lastSnap.Summary.TotalFreeRAMMB != 1024 {
		t.Fatalf("expected RAM 1024, got %d", lastSnap.Summary.TotalFreeRAMMB)
	}

	// 2. Trigger again with identical snapshot content -> should NOT fire (debounced)
	if err := d.RefreshWithTrigger(context.Background(), "manual"); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if atomic.LoadInt32(&count) != 1 {
		t.Fatalf("expected hook count to remain 1, got %d (debounce failed)", count)
	}

	// 3. Update snapshot content and refresh -> should fire
	mockSnap.Store(&models.ClusterSnapshot{
		Status: models.SnapshotHealthy,
		Summary: models.ClusterSummary{
			TotalFreeRAMMB: 2048,
		},
	})

	if err := d.RefreshWithTrigger(context.Background(), "discovery"); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if atomic.LoadInt32(&count) != 2 {
		t.Fatalf("expected hook count to be 2, got %d", count)
	}
	if lastTrigger != "discovery" {
		t.Fatalf("expected trigger 'discovery', got %q", lastTrigger)
	}
	if lastSnap.Summary.TotalFreeRAMMB != 2048 {
		t.Fatalf("expected RAM 2048, got %d", lastSnap.Summary.TotalFreeRAMMB)
	}

	// 4. Remove hook and update snapshot -> should NOT fire
	remove()

	mockSnap.Store(&models.ClusterSnapshot{
		Status: models.SnapshotHealthy,
		Summary: models.ClusterSummary{
			TotalFreeRAMMB: 4096,
		},
	})

	if err := d.RefreshWithTrigger(context.Background(), "manual"); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if atomic.LoadInt32(&count) != 2 {
		t.Fatalf("expected hook count to remain 2 after removal, got %d", count)
	}
}

func TestDaemonSnapshotChangedHooksPanicRecovery(t *testing.T) {
	d := New(10*time.Second, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
		}, nil
	})

	called := false
	d.AddOnSnapshotChanged(func(snap *models.ClusterSnapshot, trigger string) {
		panic("intentional hook panic")
	})
	d.AddOnSnapshotChanged(func(snap *models.ClusterSnapshot, trigger string) {
		called = true
	})

	// Should not crash the daemon refresh
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatalf("refresh failed due to hook panic: %v", err)
	}

	if !called {
		t.Fatal("expected second hook to be called despite first hook panicking")
	}
}

func TestHashSnapshotIgnoresTimestamp(t *testing.T) {
	snap1 := &models.ClusterSnapshot{
		Status:    models.SnapshotHealthy,
		Timestamp: time.Now(),
		Nodes: []models.NodeFacts{
			{Name: "node-1"},
		},
	}
	snap2 := &models.ClusterSnapshot{
		Status:    models.SnapshotHealthy,
		Timestamp: time.Now().Add(5 * time.Minute),
		Nodes: []models.NodeFacts{
			{Name: "node-1"},
		},
	}

	h1 := hashSnapshot(snap1)
	h2 := hashSnapshot(snap2)

	if h1 != h2 {
		t.Errorf("expected hashSnapshot to ignore Timestamp, but got different hashes: %x vs %x", h1, h2)
	}
}

func TestDaemonSnapshotChangedHooksConcurrent(t *testing.T) {
	t.Parallel()
	d := New(10*time.Second, func(ctx context.Context) (*models.ClusterSnapshot, error) {
		return &models.ClusterSnapshot{
			Status: models.SnapshotHealthy,
		}, nil
	})

	var wg sync.WaitGroup
	var count int32

	d.AddOnSnapshotChanged(func(snap *models.ClusterSnapshot, trigger string) {
		atomic.AddInt32(&count, 1)
	})

	// Run concurrent refreshes to trigger potential data race on lastHash/lastSet
	for range 10 {
		wg.Go(func() {
			_ = d.RefreshWithTrigger(context.Background(), "manual")
		})
	}

	wg.Wait()
	// Since the snapshot doesn't change, the hook should only fire once!
	if atomic.LoadInt32(&count) != 1 {
		t.Fatalf("expected hook to be called exactly once, got %d", count)
	}
}

func TestHashSnapshotFieldsTripwire(t *testing.T) {
	t.Parallel()
	snap := &models.ClusterSnapshot{
		Status:    models.SnapshotHealthy,
		Timestamp: time.Now(),
		Nodes: []models.NodeFacts{
			{Name: "node-1"},
		},
		Warnings: []models.Warning{{Node: "node-1", Kind: "test", Message: "warning-1"}},
		Publication: &models.PublicationEnvelope{
			ID:          "pub-one",
			Source:      "daemon-cache",
			AssembledAt: time.Now(),
			Facts: models.PublicationFactsEvidence{
				Available:       true,
				ObservedAt:      time.Now(),
				DiscoveryDigest: "sha256:facts-one",
			},
		},
	}

	baseHash := hashSnapshot(snap)

	// Changing Timestamp should not change hash
	snapTime := *snap
	snapTime.Timestamp = snap.Timestamp.Add(time.Hour)
	if hashSnapshot(&snapTime) != baseHash {
		t.Error("expected changing Timestamp to not change snapshot hash")
	}

	// Publication identity and age are per-assembly/read metadata, not content.
	snapPublicationIdentity := *snap
	publicationIdentity := *snap.Publication
	publicationIdentity.ID = "pub-two"
	publicationIdentity.AssembledAt = publicationIdentity.AssembledAt.Add(time.Hour)
	publicationIdentity.CacheAgeSec = 99
	publicationIdentity.Facts.ObservedAt = publicationIdentity.Facts.ObservedAt.Add(time.Hour)
	snapPublicationIdentity.Publication = &publicationIdentity
	if hashSnapshot(&snapPublicationIdentity) != baseHash {
		t.Error("expected publication identity and observation times not to change snapshot content hash")
	}

	// Component evidence is semantic content and must trip the debounce hash.
	snapPublicationEvidence := *snap
	publicationEvidence := *snap.Publication
	publicationEvidence.Facts.DiscoveryDigest = "sha256:facts-two"
	snapPublicationEvidence.Publication = &publicationEvidence
	if hashSnapshot(&snapPublicationEvidence) == baseHash {
		t.Error("expected publication component evidence to change snapshot content hash")
	}

	// Changing Status should change hash
	snapStatus := *snap
	snapStatus.Status = models.SnapshotDegraded
	if hashSnapshot(&snapStatus) == baseHash {
		t.Error("expected changing Status to change snapshot hash")
	}

	// Changing Nodes should change hash
	snapNodes := *snap
	snapNodes.Nodes = []models.NodeFacts{
		{Name: "node-2"},
	}
	if hashSnapshot(&snapNodes) == baseHash {
		t.Error("expected changing Nodes to change snapshot hash")
	}

	// Changing Warnings should change hash
	snapWarnings := *snap
	snapWarnings.Warnings = []models.Warning{{Node: "node-1", Kind: "test", Message: "warning-2"}}
	if hashSnapshot(&snapWarnings) == baseHash {
		t.Error("expected changing Warnings to change snapshot hash")
	}
}
