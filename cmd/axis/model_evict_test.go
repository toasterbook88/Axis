package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/events"
	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/models"
)

// drainModelEventsBeforeTempCleanup runs before t.TempDir removal. Evict and
// resume enqueue an event that creates files in the temp AXIS home after the
// command returns. RemoveAll returns ENOTEMPTY if that create lands between
// readdir and rmdir.
func drainModelEventsBeforeTempCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := events.FlushEvents(5 * time.Second); err != nil {
			t.Errorf("FlushEvents: %v", err)
		}
	})
}

func makeDualGPUSnapshot() *models.ClusterSnapshot {
	now := time.Now().UTC()
	return &models.ClusterSnapshot{
		Timestamp: now,
		Nodes: []models.NodeFacts{
			{
				Name:            "lab-1",
				Hostname:        "localhost",
				Status:          models.StatusComplete,
				CollectedAt:     now,
				RuntimeEvidence: models.RuntimeEvidence{ObservedAt: now, Coverage: models.RuntimeObserved},
				Resources:       &models.Resources{RAMTotalMB: 32768, RAMFreeMB: 16384},
				ResidentModels: []models.ResidentModel{
					{
						Name:           "llama-27b",
						Runtime:        "llama.cpp",
						Port:           8082,
						PID:            10101,
						WeightSizeMB:   9842,
						SizeVRAMMB:     9842,
						SupervisorType: "systemd-user",
						SupervisorUnit: "llama-27b.service",
						GPUIndices:     []int{0},
					},
					{
						Name:           "llama-7b",
						Runtime:        "llama.cpp",
						Port:           8081,
						PID:            10102,
						WeightSizeMB:   7574,
						SizeVRAMMB:     7574,
						SupervisorType: "systemd-user",
						SupervisorUnit: "llama-7b.service",
						GPUIndices:     []int{1},
					},
				},
			},
		},
	}
}

func TestModelEvictDefaultsToLiveSnapshot(t *testing.T) {
	snap := makeDualGPUSnapshot()
	cacheCalls := 0
	prevLive := loadModelSnapshot
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) { return snap, nil }
	prevFetch := fetchModelInventorySnapshot
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		cacheCalls++
		return snap, "daemon-cache", nil
	}
	t.Cleanup(func() {
		loadModelSnapshot = prevLive
		fetchModelInventorySnapshot = prevFetch
	})
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if cacheCalls != 0 {
		t.Fatalf("default evict read the daemon cache %d times", cacheCalls)
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.SnapshotSource != "live" {
		t.Fatalf("snapshot source = %q, want live", loaded.SnapshotSource)
	}
}

func TestModelEvictLiveFalseUsesDaemonCache(t *testing.T) {
	snap := makeDualGPUSnapshot()
	liveCalls := 0
	prevLive := loadModelSnapshot
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) {
		liveCalls++
		return snap, nil
	}
	prevFetch := fetchModelInventorySnapshot
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return snap, "daemon-cache", nil
	}
	t.Cleanup(func() {
		loadModelSnapshot = prevLive
		fetchModelInventorySnapshot = prevFetch
	})
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--live=false"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if liveCalls != 0 {
		t.Fatalf("--live=false collected a live snapshot %d times", liveCalls)
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.SnapshotSource != "daemon-cache" {
		t.Fatalf("snapshot source = %q, want daemon-cache", loaded.SnapshotSource)
	}
}

func TestModelEvictByModelName(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}

	if len(runner.evictedTargets) != 1 {
		t.Fatalf("evicted targets count = %d, want 1", len(runner.evictedTargets))
	}
	target := runner.evictedTargets[0]
	if target.Model != "llama-27b" || target.SupervisorUnit != "llama-27b.service" {
		t.Errorf("unexpected target: %+v", target)
	}
	if !strings.Contains(buf.String(), "evicted llama-27b on lab-1") {
		t.Errorf("output does not report eviction: %q", buf.String())
	}
}

func TestModelEvictByGPUIndex(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--node", "lab-1", "--gpu", "1"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}

	if len(runner.evictedTargets) != 1 {
		t.Fatalf("evicted targets count = %d, want 1", len(runner.evictedTargets))
	}
	if runner.evictedTargets[0].Model != "llama-7b" {
		t.Errorf("expected llama-7b for GPU 1, got %q", runner.evictedTargets[0].Model)
	}
}

func TestModelEvictTargetAndGPUSelection(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		want     []string
		wantMiss bool
	}{
		{"port_on_gpu", []string{"8082", "--gpu", "0"}, []string{"llama-27b"}, false},
		{"port_off_gpu", []string{"8081", "--gpu", "0"}, nil, true},
		{"unit_on_gpu", []string{"llama-3b.service", "--gpu", "0"}, []string{"llama-3b"}, false},
		{"unit_off_gpu", []string{"llama-7b.service", "--gpu", "0"}, nil, true},
		{"missing_name", []string{"absent", "--gpu", "0"}, nil, true},
		{"case_insensitive", []string{"LLAMA-27B", "--gpu", "0"}, []string{"llama-27b"}, false},
		{"named_target_on_gpu", []string{"llama-27b", "--gpu", "0"}, []string{"llama-27b"}, false},
		{"gpu_only", []string{"--gpu", "0"}, []string{"llama-27b", "llama-3b"}, false},
		{"all_on_gpu", []string{"--all", "--gpu", "0"}, []string{"llama-27b", "llama-3b"}, false},
		{"named_target_on_wrong_gpu", []string{"llama-27b", "--gpu", "1"}, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snap := makeDualGPUSnapshot()
			snap.Nodes[0].ResidentModels = append(snap.Nodes[0].ResidentModels, models.ResidentModel{
				Name:           "llama-3b",
				Runtime:        "llama.cpp",
				Port:           8083,
				PID:            10103,
				SupervisorType: "systemd-user",
				SupervisorUnit: "llama-3b.service",
				GPUIndices:     []int{0},
			})
			stubModelSnapshot(t, snap)
			stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})
			drainModelEventsBeforeTempCleanup(t)

			runner := &fakeModelRunner{}
			prevRunner := defaultModelRunner
			defaultModelRunner = runner
			t.Cleanup(func() { defaultModelRunner = prevRunner })

			cmd := modelEvictCmd()
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.wantMiss {
				if err == nil || !strings.Contains(err.Error(), "no resident model instances matched evict criteria") {
					t.Errorf("model evict error = %v, want no matching residents", err)
				}
			} else if err != nil {
				t.Fatalf("model evict failed: %v\n%s", err, buf.String())
			}

			var got []string
			for _, target := range runner.evictedTargets {
				got = append(got, target.Model)
			}
			slices.Sort(got)
			if !slices.Equal(got, tt.want) {
				t.Errorf("evicted models = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestModelEvictNodeScope(t *testing.T) {
	// Both nodes have a resident on GPU 0. Only the peer hosts "other".
	for _, tc := range []struct {
		name                          string
		args                          []string
		localHost, peerHost, peerName string
		sshTarget, observedID         string
		wantModel, wantErr            string
	}{
		{name: "peer only", args: []string{"other", "--gpu", "0"}, wantErr: "no resident model instances matched"},
		{name: "peer only cached", args: []string{"other", "--gpu", "0", "--live=false"}, wantErr: "no resident model instances matched"},
		{name: "explicit peer", args: []string{"other", "--gpu", "0", "--node", "lab-2"}, wantModel: "other"},
		{name: "implicit local", args: []string{"llama-27b", "--gpu", "0"}, wantModel: "llama-27b"},
		{name: "gpu only", args: []string{"--gpu", "0"}, wantModel: "llama-27b"},
		{name: "all on gpu", args: []string{"--all", "--gpu", "0"}, wantModel: "llama-27b"},
		{name: "no local node", localHost: "first.example.org", args: []string{"other"}, wantErr: "--node"},
		{name: "two local nodes", peerHost: "localhost", args: []string{"other"}, wantErr: "--node"},
		{name: "ambiguous name", peerName: "LAB-1", args: []string{"other"}, wantErr: "--node"},
		{name: "remote reports localhost", sshTarget: "seed.example.org", args: []string{"--gpu", "0"}, wantErr: "conflicting local identity"},
		{name: "cached remote reports localhost", sshTarget: "seed.example.org", observedID: "fixture-peer", args: []string{"--gpu", "0", "--live=false"}, wantErr: "conflicting local identity"},
		{name: "explicit node conflicts with local executor", sshTarget: "seed.example.org", args: []string{"--gpu", "0", "--node", "lab-1"}, wantErr: "conflicting local identity"},
		{name: "different machine ID", observedID: "fixture-peer", args: []string{"--gpu", "0"}, wantErr: "conflicting local identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := makeDualGPUSnapshot()
			if tc.observedID != "" && tc.sshTarget == "" && models.CurrentLocalStableID() == "" {
				t.Skip("no machine ID available for comparison")
			}
			snap.Nodes[0].SSHTarget = tc.sshTarget
			snap.Nodes[0].Identity = models.NewNodeIdentity(tc.observedID, "fixture")
			if tc.localHost != "" {
				snap.Nodes[0].Hostname = tc.localHost
			}
			peer := models.NodeFacts{
				Name: "lab-2", Hostname: "peer.example.org", Status: models.StatusComplete,
				ResidentModels: []models.ResidentModel{{
					Name: "other", Runtime: "llama.cpp", Port: 8083, PID: 10103, GPUIndices: []int{0},
				}},
			}
			if tc.peerHost != "" {
				peer.Hostname = tc.peerHost
			}
			if tc.peerName != "" {
				peer.Name = tc.peerName
			}
			snap.Nodes = append(snap.Nodes, peer)
			stubModelSnapshot(t, snap)
			stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}, {Name: peer.Name}}})
			drainModelEventsBeforeTempCleanup(t)

			runner := &fakeModelRunner{}
			prev := defaultModelRunner
			defaultModelRunner = runner
			t.Cleanup(func() { defaultModelRunner = prev })
			cmd := modelEvictCmd()
			var buf bytes.Buffer
			cmd.SetOut(&buf)
			cmd.SetErr(&buf)
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || len(runner.evictedTargets) != 0 {
					t.Fatalf("want %q without eviction, got err=%v targets=%v", tc.wantErr, err, runner.evictedTargets)
				}
				return
			}
			if err != nil || len(runner.evictedTargets) != 1 || runner.evictedTargets[0].Model != tc.wantModel {
				t.Fatalf("want only %q, got err=%v targets=%v", tc.wantModel, err, runner.evictedTargets)
			}
		})
	}
}

func TestModelEvictAll(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--node", "lab-1", "--all"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}

	if len(runner.evictedTargets) != 2 {
		t.Fatalf("evicted targets count = %d, want 2", len(runner.evictedTargets))
	}
	if !strings.Contains(buf.String(), "2 instance(s)") {
		t.Errorf("output does not report 2 instances: %q", buf.String())
	}
}

func TestModelEvictGPUIndexFiltersAll(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--node", "lab-1", "--gpu", "1", "--all"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if len(runner.evictedTargets) != 1 {
		t.Fatalf("evicted targets count = %d, want 1 (GPU 1 only)", len(runner.evictedTargets))
	}
	if runner.evictedTargets[0].Model != "llama-7b" {
		t.Errorf("expected llama-7b for --gpu 1 --all, got %q", runner.evictedTargets[0].Model)
	}
}

func TestModelEvictGPUIndexMissesEmptyIndices(t *testing.T) {
	snap := makeDualGPUSnapshot()
	for ni := range snap.Nodes {
		for ri := range snap.Nodes[ni].ResidentModels {
			snap.Nodes[ni].ResidentModels[ri].GPUIndices = nil
		}
	}
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	runner := &fakeModelRunner{}
	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"--node", "lab-1", "--gpu", "0"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected no match when GPU indices were not observed")
	}
	if !strings.Contains(err.Error(), "no resident model instances matched") {
		t.Fatalf("error = %v, want no resident model instances matched", err)
	}
	if len(runner.evictedTargets) != 0 {
		t.Fatalf("unexpected eviction occurred: %+v", runner.evictedTargets)
	}
}

func TestModelEvictForcePersistsMode(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--mode", "force"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.Mode != string(modellife.EvictModeForce) {
		t.Fatalf("receipt mode = %q, want force", loaded.Mode)
	}
	script := modellife.BuildResumeShellScript(*loaded)
	if !strings.Contains(script, `systemctl --user unmask --runtime -- "$_axis_unit_0"`) {
		t.Fatalf("forced receipt resume script = %s", script)
	}
}

func loadOnlyEvictionReceipt(t *testing.T) *modellife.EvictionReceipt {
	t.Helper()
	entries, err := os.ReadDir(modellife.ReceiptDirectory())
	if err != nil {
		t.Fatalf("receipt dir: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "evict-") && strings.HasSuffix(entry.Name(), ".json") {
			names = append(names, entry.Name())
		}
	}
	if len(names) != 1 {
		t.Fatalf("receipt files = %v, want one", names)
	}
	id := strings.TrimSuffix(strings.TrimPrefix(names[0], "evict-"), ".json")
	loaded, err := modellife.LoadEvictionReceipt(id)
	if err != nil {
		t.Fatalf("load receipt: %v", err)
	}
	return loaded
}

func TestModelEvictFreezeReportsNoReclaimedVRAM(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--mode", "freeze"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "reclaimed 0 MiB") {
		t.Fatalf("output = %q, want reclaimed 0 MiB", buf.String())
	}
	if reportsWeightAsReclaimed(buf.String()) {
		t.Fatalf("freeze reported weight size as reclaimed VRAM: %q", buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.ReclaimedVRAMMB != 0 {
		t.Fatalf("receipt reclaimed = %d, want 0", loaded.ReclaimedVRAMMB)
	}
	if len(loaded.EvictedInstances) != 1 || loaded.EvictedInstances[0].VRAMFreedMB != 0 {
		t.Fatalf("instance freed = %+v, want 0", loaded.EvictedInstances)
	}
}

func TestModelEvictStopUsesObservedVRAMDelta(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{
		evictResult: modellife.EvictResult{VRAMMeasured: true, ReclaimedVRAMMB: 800},
	}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--mode", "stop"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "reclaimed 800 MiB observed") {
		t.Fatalf("output = %q, want observed delta", buf.String())
	}
	if reportsWeightAsReclaimed(buf.String()) || strings.Contains(buf.String(), "estimated") {
		t.Fatalf("output used the snapshot estimate: %q", buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if !loaded.VRAMObserved || loaded.ReclaimedVRAMMB != 800 {
		t.Fatalf("receipt observed=%v reclaimed=%d, want observed 800", loaded.VRAMObserved, loaded.ReclaimedVRAMMB)
	}
	if len(loaded.EvictedInstances) != 1 || loaded.EvictedInstances[0].VRAMFreedMB != 800 {
		t.Fatalf("instance freed = %+v, want 800", loaded.EvictedInstances)
	}
}

func TestModelEvictAllKeepsObservedDeltaOnTheReceipt(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{
		evictResult: modellife.EvictResult{VRAMMeasured: true, ReclaimedVRAMMB: 800},
	}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--all", "--node", "lab-1", "--mode", "stop"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "reclaimed 800 MiB observed") {
		t.Fatalf("output = %q, want the node-wide observed delta", buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if !loaded.VRAMObserved || loaded.ReclaimedVRAMMB != 800 {
		t.Fatalf("receipt observed=%v reclaimed=%d, want observed 800", loaded.VRAMObserved, loaded.ReclaimedVRAMMB)
	}
	if len(loaded.EvictedInstances) != 2 {
		t.Fatalf("instances = %d, want 2", len(loaded.EvictedInstances))
	}
	for _, inst := range loaded.EvictedInstances {
		if inst.VRAMFreedMB != 0 {
			t.Fatalf("per-instance freed = %d, want 0 when the delta is node-wide", inst.VRAMFreedMB)
		}
	}
}

func TestModelEvictFreezeIgnoresMeasuredDelta(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{
		evictResult: modellife.EvictResult{VRAMMeasured: true, ReclaimedVRAMMB: 800, Freeze: true},
	}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--mode", "freeze"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if !evictLineAcceptsOutput(buf.String()) {
		t.Fatalf("output = %q, want reclaimed 0 MiB", buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.VRAMObserved || loaded.ReclaimedVRAMMB != 0 {
		t.Fatalf("receipt observed=%v reclaimed=%d, want unobserved 0", loaded.VRAMObserved, loaded.ReclaimedVRAMMB)
	}
	if len(loaded.EvictedInstances) != 1 || loaded.EvictedInstances[0].VRAMFreedMB != 0 {
		t.Fatalf("instance freed = %+v, want 0", loaded.EvictedInstances)
	}
}

func TestModelEvictStopUnmeasuredDoesNotUseSnapshot(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", filepath.Join(tmpDir, ".axis"))
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--mode", "stop"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model evict failed: %v\n%s", err, buf.String())
	}
	if !strings.Contains(buf.String(), "VRAM unmeasured") {
		t.Fatalf("output = %q, want VRAM unmeasured", buf.String())
	}
	if reportsWeightAsReclaimed(buf.String()) || strings.Contains(buf.String(), "estimated") {
		t.Fatalf("unmeasured evict reused the snapshot size: %q", buf.String())
	}
	loaded := loadOnlyEvictionReceipt(t)
	if loaded.VRAMObserved || loaded.ReclaimedVRAMMB != 0 {
		t.Fatalf("receipt observed=%v reclaimed=%d, want unmeasured 0", loaded.VRAMObserved, loaded.ReclaimedVRAMMB)
	}
	if len(loaded.EvictedInstances) != 1 || loaded.EvictedInstances[0].VRAMFreedMB != 0 {
		t.Fatalf("instance freed = %+v, want 0", loaded.EvictedInstances)
	}
}

func TestModelEvictReceiptSaveFailureIsNotSuccess(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	blocked := filepath.Join(tmpDir, "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	origHome := os.Getenv("HOME")
	origAxis := os.Getenv("AXIS_HOME")
	os.Setenv("HOME", tmpDir)
	os.Setenv("AXIS_HOME", blocked)
	defer os.Setenv("HOME", origHome)
	defer os.Setenv("AXIS_HOME", origAxis)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected receipt save failure")
	}
	if strings.Contains(buf.String(), "evicted ") {
		t.Fatalf("save failure printed success: %q", buf.String())
	}
	if len(runner.evictedTargets) != 1 {
		t.Fatalf("evict calls = %d, want the stop to have been attempted", len(runner.evictedTargets))
	}
}

func TestModelEvictFailsWhenNoMatch(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	runner := &fakeModelRunner{}
	cmd := modelEvictCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"unknown-model", "--node", "lab-1"})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for unknown model")
	}
	if len(runner.evictedTargets) != 0 {
		t.Fatalf("unexpected eviction occurred: %+v", runner.evictedTargets)
	}
}

func TestModelResumeRejectsExpiredRuntime(t *testing.T) {
	snap := makeDualGPUSnapshot()
	snap.Nodes[0].RuntimeEvidence.ObservedAt = snap.Timestamp.Add(-models.RuntimeMaxAge)
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})
	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "current core and runtime evidence required") || len(runner.resumedReceipts) != 0 {
		t.Fatalf("resumed=%v err=%v", runner.resumedReceipts, err)
	}
}

func TestModelResumeByReceiptID(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	receipt := modellife.EvictionReceipt{
		ID:              "mo-test-receipt",
		Node:            "lab-1",
		Action:          "evict",
		Status:          models.ModelOperationCompleted,
		ReclaimedVRAMMB: 9842,
		EvictedInstances: []modellife.EvictedInstanceReceipt{
			{
				InstanceID:     "mi-lab-1-llama.cpp-8082",
				Model:          "llama-27b",
				SupervisorType: "systemd-user",
				SupervisorUnit: "llama-27b.service",
			},
		},
	}
	if _, err := modellife.SaveEvictionReceipt(receipt); err != nil {
		t.Fatalf("SaveEvictionReceipt failed: %v", err)
	}

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--receipt", "mo-test-receipt"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model resume failed: %v\n%s", err, buf.String())
	}

	if len(runner.resumedReceipts) != 1 {
		t.Fatalf("resumed receipts count = %d, want 1", len(runner.resumedReceipts))
	}
	if runner.resumedReceipts[0].ID != "mo-test-receipt" {
		t.Errorf("resumed receipt ID = %q, want mo-test-receipt", runner.resumedReceipts[0].ID)
	}
	if !strings.Contains(buf.String(), "resumed on lab-1") {
		t.Errorf("output does not report resume: %q", buf.String())
	}
}

func TestModelResumeAwaitsReceiptPort(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	receipt := modellife.EvictionReceipt{
		ID:   "mo-await-port",
		Node: "lab-1",
		EvictedInstances: []modellife.EvictedInstanceReceipt{
			{
				InstanceID:     "mi-lab-1-llama.cpp-8082",
				Model:          "llama-27b",
				Port:           8082,
				SupervisorType: "systemd-user",
				SupervisorUnit: "llama-27b.service",
			},
		},
	}
	if _, err := modellife.SaveEvictionReceipt(receipt); err != nil {
		t.Fatal(err)
	}

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--receipt", "mo-await-port", "--timeout", "45s"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model resume failed: %v\n%s", err, buf.String())
	}
	if len(runner.resumedReceipts) != 1 {
		t.Fatalf("resume calls = %d, want 1", len(runner.resumedReceipts))
	}
	if len(runner.awaitedPorts) != 1 || runner.awaitedPorts[0] != 8082 {
		t.Fatalf("awaited ports = %v, want [8082]", runner.awaitedPorts)
	}
	if len(runner.awaitTimeouts) != 1 || runner.awaitTimeouts[0] != 45*time.Second {
		t.Fatalf("await timeouts = %v, want 45s", runner.awaitTimeouts)
	}
}

func TestModelResumeSystemUnitStartsOnSystemBus(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	tmpDir := t.TempDir()
	drainModelEventsBeforeTempCleanup(t)
	origHome := os.Getenv("HOME")
	os.Setenv("HOME", tmpDir)
	defer os.Setenv("HOME", origHome)

	receipt := modellife.EvictionReceipt{
		ID:   "mo-system-unit",
		Node: "lab-1",
		EvictedInstances: []modellife.EvictedInstanceReceipt{
			{
				Model:          "llama-7b",
				Port:           8081,
				SupervisorType: "systemd-system",
				SupervisorUnit: "llama-7b.service",
			},
		},
	}
	if _, err := modellife.SaveEvictionReceipt(receipt); err != nil {
		t.Fatal(err)
	}

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"--receipt", "mo-system-unit"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("model resume failed: %v\n%s", err, buf.String())
	}
	if len(runner.resumedReceipts) != 1 {
		t.Fatalf("resume calls = %d, want 1", len(runner.resumedReceipts))
	}
	script := modellife.BuildResumeShellScript(runner.resumedReceipts[0])
	if strings.Contains(script, "--user") {
		t.Fatalf("system unit resume used the user bus: %s", script)
	}
	if !strings.Contains(script, `systemctl --system start -- "$_axis_unit_0"`) {
		t.Fatalf("system unit resume script = %s", script)
	}
}

func TestModelResumeUnitNameRequiresKnownSupervisor(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{"missing-unit", "--node", "lab-1"})

	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "supervisor type unknown") {
		t.Fatalf("error = %v, want supervisor type unknown\n%s", err, buf.String())
	}
	if len(runner.resumedReceipts) != 0 {
		t.Fatalf("resume ran without a supervisor: %+v", runner.resumedReceipts)
	}
}

func TestModelResumeUnitNameUsesSnapshotSupervisorAndPort(t *testing.T) {
	snap := makeDualGPUSnapshot()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "lab-1"}}})
	drainModelEventsBeforeTempCleanup(t)

	runner := &fakeModelRunner{}
	prevRunner := defaultModelRunner
	defaultModelRunner = runner
	defer func() { defaultModelRunner = prevRunner }()

	cmd := modelResumeCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"llama-27b", "--node", "lab-1", "--timeout", "15s"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("model resume failed: %v\n%s", err, buf.String())
	}
	if len(runner.resumedReceipts) != 1 {
		t.Fatalf("resume calls = %d, want 1", len(runner.resumedReceipts))
	}
	got := runner.resumedReceipts[0].EvictedInstances
	if len(got) != 1 || got[0].SupervisorType != "systemd-user" || got[0].Port != 8082 {
		t.Fatalf("resumed instance = %+v, want systemd-user port 8082", got)
	}
	if len(runner.awaitedPorts) != 1 || runner.awaitedPorts[0] != 8082 {
		t.Fatalf("awaited ports = %v, want [8082]", runner.awaitedPorts)
	}
	script := modellife.BuildResumeShellScript(runner.resumedReceipts[0])
	if !strings.Contains(script, `systemctl --user start -- "$_axis_unit_0"`) {
		t.Fatalf("unit resume script = %s", script)
	}
}

// reportsWeightAsReclaimed reports whether evict output presents the
// snapshot's 9842 MiB weight size as a VRAM figure. It matches the figure
// with its unit: the output also carries a random hex receipt ID, and a bare
// "9842" check failed whenever that ID happened to contain those digits.
func reportsWeightAsReclaimed(out string) bool {
	return strings.Contains(out, "9842 MiB")
}

func TestReportsWeightAsReclaimedIgnoresReceiptID(t *testing.T) {
	// Exact output from a CI run where the bare-digit check misfired.
	ok := "evicted llama-27b on lab-1 (reclaimed 0 MiB in 0ms) receipt mo-17e169a409842246\n"
	if reportsWeightAsReclaimed(ok) {
		t.Fatal("receipt ID digits mistaken for the weight size")
	}
	if !reportsWeightAsReclaimed("evicted llama-27b on lab-1 (reclaimed 9842 MiB in 3ms) receipt mo-1\n") {
		t.Fatal("weight size reported as reclaimed VRAM not detected")
	}
}
