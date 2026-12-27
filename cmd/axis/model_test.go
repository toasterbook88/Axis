package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/models"
)

type fakeModelRunner struct {
	started         [][]string
	startErr        error
	probeErr        error
	stopped         []int
	stopTargets     []modellife.StopTarget
	probed          []int
	stopDisposition modelStopDisposition
	stopErr         error
	awaitErr        error
	awaitReceipt    *models.ModelOperationReceipt
	queryResult     *modellife.QueryResult
	queryErr        error
	queriedTargets  []string
	awaitedTargets  []string
	awaitedPorts    []int
	awaitTimeouts   []time.Duration
	evictedTargets  []modellife.EvictTarget
	evictResult     modellife.EvictResult
	evictErr        error
	resumedReceipts []modellife.EvictionReceipt
	resumeErr       error
}

func (f *fakeModelRunner) Evict(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, targets []modellife.EvictTarget, _ modellife.EvictMode) (modellife.EvictResult, error) {
	f.evictedTargets = append(f.evictedTargets, targets...)
	return f.evictResult, f.evictErr
}
func (f *fakeModelRunner) Resume(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, receipt modellife.EvictionReceipt) error {
	f.resumedReceipts = append(f.resumedReceipts, receipt)
	return f.resumeErr
}

func (f *fakeModelRunner) Start(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, plan modellife.StartPlan) error {
	f.started = append(f.started, append([]string(nil), plan.Argv...))
	return f.startErr
}
func (f *fakeModelRunner) Stop(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, target modellife.StopTarget) (modelStopDisposition, error) {
	f.stopped = append(f.stopped, target.Port)
	f.stopTargets = append(f.stopTargets, target)
	if f.stopDisposition != "" {
		return f.stopDisposition, f.stopErr
	}
	return modelStopStopped, f.stopErr
}
func (f *fakeModelRunner) Probe(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, port int) error {
	f.probed = append(f.probed, port)
	return f.probeErr
}
func (f *fakeModelRunner) Await(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, instance models.ModelInstance, opts modellife.AwaitOptions) (models.ModelOperationReceipt, error) {
	f.awaitedTargets = append(f.awaitedTargets, instance.ID)
	f.awaitedPorts = append(f.awaitedPorts, instance.Port)
	f.awaitTimeouts = append(f.awaitTimeouts, opts.Timeout)
	if f.awaitReceipt != nil {
		return *f.awaitReceipt, f.awaitErr
	}
	startedAt := time.Now().UTC()
	receipt := models.ModelOperationReceipt{
		Schema:       "axis.model-operation/v1",
		ID:           models.GenerateID("mo"),
		Action:       models.ModelOperationAwait,
		Status:       models.ModelOperationCompleted,
		Disposition:  "ready",
		InstanceID:   instance.ID,
		GenerationID: instance.GenerationID,
		Node:         instance.Node,
		Engine:       instance.Engine,
		Port:         instance.Port,
		Model:        instance.Model,
		StartedAt:    startedAt,
		CompletedAt:  time.Now().UTC(),
	}
	if f.awaitErr != nil {
		receipt.Status = models.ModelOperationFailed
		receipt.Disposition = "timeout"
		receipt.Error = f.awaitErr.Error()
	}
	return receipt, f.awaitErr
}
func (f *fakeModelRunner) Query(_ context.Context, _ models.NodeFacts, _ *config.NodeConfig, instance models.ModelInstance, req modellife.QueryRequest) (modellife.QueryResult, error) {
	f.queriedTargets = append(f.queriedTargets, instance.ID)
	if f.queryResult != nil {
		return *f.queryResult, f.queryErr
	}
	if f.queryErr != nil {
		return modellife.QueryResult{}, f.queryErr
	}
	return modellife.QueryResult{
		Model:            instance.Model,
		Content:          "mock response to: " + req.Prompt,
		PromptTokens:     10,
		CompletionTokens: 5,
		TotalTokens:      15,
		DurationMS:       42,
		Endpoint:         fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", instance.Port),
	}, nil
}

func isolateModelState(t *testing.T) {
	t.Helper()
	t.Setenv("AXIS_HOME", t.TempDir())
	prev := runLlamaServerSample
	runLlamaServerSample = func(context.Context, models.NodeFacts, *config.NodeConfig, string) (string, error) {
		return "", errors.New("llama-server sample not stubbed")
	}
	t.Cleanup(func() { runLlamaServerSample = prev })
}

func stubModelSnapshot(t *testing.T, snap *models.ClusterSnapshot) {
	t.Helper()
	isolateModelState(t)
	prevLive := loadModelSnapshot
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) { return snap, nil }
	prevFetch := fetchModelInventorySnapshot
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return snap, "daemon-cache", nil
	}
	t.Cleanup(func() {
		loadModelSnapshot = prevLive
		fetchModelInventorySnapshot = prevFetch
	})
}

func stubModelConfig(t *testing.T, cfg *config.Config) {
	t.Helper()
	isolateModelState(t)
	prev := loadModelConfig
	loadModelConfig = func() (*config.Config, error) { return cfg, nil }
	t.Cleanup(func() { loadModelConfig = prev })
}

func testSnap() *models.ClusterSnapshot {
	return &models.ClusterSnapshot{
		Nodes: []models.NodeFacts{{
			Name:        "storage",
			Status:      models.StatusComplete,
			CollectedAt: time.Now(), RuntimeEvidence: models.RuntimeEvidence{ObservedAt: time.Now(), Coverage: models.RuntimeObserved},
			Tools: []models.ToolInfo{
				{Name: "llama-server", Path: "/usr/local/bin/llama-server"},
			},
			Resources: &models.Resources{
				RAMTotalMB: 16384, RAMFreeMB: 8192,
				Volumes: []models.Volume{
					{Mount: "/mnt/models", Kind: "local"},
				},
			},
		}},
	}
}

func TestModelCommandWiresInventoryAndLifecycleCommands(t *testing.T) {
	cmd := modelCmd()
	for _, name := range []string{"list", "inspect", "plan", "start", "stop", "await", "query"} {
		if _, _, err := cmd.Find([]string{name}); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
}

func TestModelListDefaultsToDaemonCacheAndWritesCanonicalInventory(t *testing.T) {
	previous := loadModelInventory
	t.Cleanup(func() { loadModelInventory = previous })
	var gotLive bool
	loadModelInventory = func(_ context.Context, live bool, _ string) (models.ModelInventory, error) {
		gotLive = live
		return models.ModelInventory{
			Source: "daemon-cache", PublicationID: "pub-test-1",
			Instances: []models.ModelInstance{{
				ID: "mi-abc", Model: "model-a", Engine: "llama.cpp", Node: "node-a",
				State: models.ModelInstanceResident, Port: 8080,
			}},
		}, nil
	}

	cmd := modelListCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if gotLive {
		t.Fatal("model list silently performed live discovery by default")
	}
	var got models.ModelInventory
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode output: %v\n%s", err, out.String())
	}
	if got.Source != "daemon-cache" || got.PublicationID != "pub-test-1" || len(got.Instances) != 1 || got.Instances[0].ID != "mi-abc" {
		t.Fatalf("output = %#v", got)
	}
}

func TestModelListLiveIsExplicit(t *testing.T) {
	previous := loadModelInventory
	t.Cleanup(func() { loadModelInventory = previous })
	var gotLive bool
	loadModelInventory = func(_ context.Context, live bool, _ string) (models.ModelInventory, error) {
		gotLive = live
		return models.ModelInventory{Instances: []models.ModelInstance{}}, nil
	}

	cmd := modelListCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"--live"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !gotLive {
		t.Fatal("--live did not select live discovery")
	}
}

func TestReadModelInventoryCacheFailureDoesNotHideLiveFallback(t *testing.T) {
	previousFetch := fetchModelInventorySnapshot
	previousLive := loadModelSnapshot
	t.Cleanup(func() {
		fetchModelInventorySnapshot = previousFetch
		loadModelSnapshot = previousLive
	})
	cacheErr := errors.New("cache unavailable")
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		return nil, "", cacheErr
	}
	liveCalled := false
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) {
		liveCalled = true
		return &models.ClusterSnapshot{}, nil
	}

	_, err := readModelInventory(context.Background(), false, "test.sock")
	if !errors.Is(err, cacheErr) || !strings.Contains(err.Error(), "use --live") {
		t.Fatalf("error = %v, want cache error with explicit live guidance", err)
	}
	if liveCalled {
		t.Fatal("cache failure silently fell back to expensive live discovery")
	}
}

func TestModelListTextPropagatesWriterFailure(t *testing.T) {
	previous := loadModelInventory
	t.Cleanup(func() { loadModelInventory = previous })
	loadModelInventory = func(context.Context, bool, string) (models.ModelInventory, error) {
		return models.ModelInventory{Source: "daemon-cache", Instances: []models.ModelInstance{}}, nil
	}
	wantErr := errors.New("writer unavailable")
	cmd := modelListCmd()
	cmd.SetOut(rejectingOutputWriter{err: wantErr})
	if err := cmd.Execute(); !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want writer failure", err)
	}
}

func TestModelInspectReturnsExactObservedInstance(t *testing.T) {
	previous := loadModelInventory
	t.Cleanup(func() { loadModelInventory = previous })
	loadModelInventory = func(context.Context, bool, string) (models.ModelInventory, error) {
		return models.ModelInventory{
			Source: "daemon-cache",
			Instances: []models.ModelInstance{
				{ID: "mi-first", Model: "first", State: models.ModelInstanceResident},
				{ID: "mi-target", Model: "target", Engine: "ollama", Node: "node-b", State: models.ModelInstanceResident, Port: 11434},
			},
		}, nil
	}

	cmd := modelInspectCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"mi-target", "--format", "json"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got models.ModelInspection
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode output: %v\n%s", err, out.String())
	}
	if got.Source != "daemon-cache" || got.Instance.ID != "mi-target" || got.Instance.Model != "target" {
		t.Fatalf("inspection = %#v", got)
	}
}

func TestModelInspectRejectsUnknownInstance(t *testing.T) {
	previous := loadModelInventory
	t.Cleanup(func() { loadModelInventory = previous })
	loadModelInventory = func(context.Context, bool, string) (models.ModelInventory, error) {
		return models.ModelInventory{Instances: []models.ModelInstance{}}, nil
	}

	cmd := modelInspectCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetArgs([]string{"mi-missing"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), `model instance "mi-missing" not found`) {
		t.Fatalf("error = %v", err)
	}
}

func TestUniqueCapacityPartialModelStart(t *testing.T) {
	s := testSnap()
	s.Nodes[0].Status = models.StatusPartial
	stubModelSnapshot(t, s)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	r := &fakeModelRunner{}
	err := runModelStart(t.Context(), modelStartCmd(), "storage", "/mnt/models/a.gguf", 8081, r)
	if err == nil || len(r.started) > 0 || len(r.probed) > 0 {
		t.Fatalf("partial start: %v, runner=%+v", err, r)
	}
}

func TestUniqueCapacityRejectsModelStartBeforeRunner(t *testing.T) {
	s := testSnap()
	s.Nodes[0].Identity = models.NewNodeIdentity("shared", "fixture")
	other := s.Nodes[0]
	other.Name = "other"
	s.Nodes = append(s.Nodes, other)
	stubModelSnapshot(t, s)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	r := &fakeModelRunner{}
	err := runModelStart(t.Context(), modelStartCmd(), "storage", "/mnt/models/a.gguf", 8081, r)
	if err == nil || !strings.Contains(err.Error(), "identity conflict") || len(r.started) > 0 || len(r.probed) > 0 {
		t.Fatalf("start: %v, runner=%+v", err, r)
	}
}

func TestRunModelStartUsesPlanAndRunner(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	r := &fakeModelRunner{}
	cmd := modelStartCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	if err := runModelStart(context.Background(), cmd, "storage", "/mnt/models/a.gguf", 8081, r); err != nil {
		t.Fatal(err)
	}
	if len(r.started) != 1 || len(r.probed) != 1 || r.probed[0] != 8081 {
		t.Fatalf("runner=%+v", r)
	}
	argv := strings.Join(r.started[0], " ")
	if !strings.Contains(argv, "--port 8081") || !strings.Contains(argv, "/mnt/models/a.gguf") {
		t.Fatalf("argv=%v", r.started[0])
	}
	if !strings.Contains(buf.String(), "started") {
		t.Fatalf("output=%q", buf.String())
	}
}

func TestRunModelStartWarnsWhenDaemonRefreshFails(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	prev := signalModelDaemonRefresh
	t.Cleanup(func() { signalModelDaemonRefresh = prev })
	signalModelDaemonRefresh = func(context.Context, string, string) error {
		return errors.New("refresh down")
	}
	cmd := modelStartCmd()
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	if err := runModelStart(context.Background(), cmd, "storage", "/mnt/models/a.gguf", 8081, &fakeModelRunner{}); err != nil {
		t.Fatalf("start should succeed when refresh fails, got %v", err)
	}
	if !strings.Contains(errBuf.String(), "daemon cache refresh failed") {
		t.Fatalf("expected refresh warning on stderr, got %q", errBuf.String())
	}
	if !strings.Contains(out.String(), "started") {
		t.Fatalf("expected start receipt, got %q", out.String())
	}
}

func TestRunModelStartPropagatesWriterFailureAfterStarting(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	runner := &fakeModelRunner{}
	wantErr := errors.New("writer unavailable")
	cmd := modelStartCmd()
	cmd.SetOut(rejectingOutputWriter{err: wantErr})

	err := runModelStart(context.Background(), cmd, "storage", "/mnt/models/a.gguf", 8081, runner)
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want writer failure", err)
	}
	if len(runner.started) != 1 || len(runner.probed) != 1 {
		t.Fatalf("model lifecycle did not complete before reporting failure: %+v", runner)
	}
}

func TestRunModelStartRefusesNetworkPath(t *testing.T) {
	snap := testSnap()
	snap.Nodes[0].Resources.Volumes = []models.Volume{{Mount: "/mnt/nas", Kind: "network"}}
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	err := runModelStart(context.Background(), modelStartCmd(), "storage", "/mnt/nas/a.gguf", 8081, &fakeModelRunner{})
	if err == nil || !strings.Contains(err.Error(), "named local volume") {
		t.Fatalf("got %v", err)
	}
}

func TestRunModelStopRequiresValidPort(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	for _, port := range []int{-1, 0, 65536} {
		runner := &fakeModelRunner{}
		err := runModelStop(context.Background(), modelStopCmd(), "storage", port, runner)
		if err == nil || !strings.Contains(err.Error(), "between 1 and 65535") {
			t.Fatalf("port %d error = %v, want valid range error", port, err)
		}
		if len(runner.stopped) != 0 {
			t.Fatalf("port %d reached runner: %#v", port, runner.stopped)
		}
	}
}

func TestRunModelStopPropagatesWriterFailureAfterStopping(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	runner := &fakeModelRunner{}
	wantErr := errors.New("writer unavailable")
	cmd := modelStopCmd()
	cmd.SetOut(rejectingOutputWriter{err: wantErr})

	err := runModelStop(context.Background(), cmd, "storage", 8081, runner)
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want writer failure", err)
	}
	if len(runner.stopped) != 1 || runner.stopped[0] != 8081 {
		t.Fatalf("model stop did not complete before reporting failure: %+v", runner)
	}
}

func TestShellStartRefusesOccupiedPort(t *testing.T) {
	dir := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(dir, "fuser"), `#!/bin/sh
printf '%s\n' 4242
`)

	cmd := exec.Command("/bin/sh", "-c", shellStartLabeled("llama-server", []string{"/bin/true"}, 8081))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("error = %v, output = %q", err, out)
	}
	if !strings.Contains(string(out), "port 8081 already has listener pid(s) 4242") {
		t.Fatalf("output = %q", out)
	}
}

func TestShellStartAllowsFreePort(t *testing.T) {
	dir := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(dir, "fuser"), `#!/bin/sh
exit 1
`)

	cmd := exec.Command("/bin/sh", "-c", shellStartLabeled("llama-server", []string{"/bin/true"}, 8082))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellStart: %v: %s", err, out)
	}
}

func TestShellStartFailsWithoutPortInspectionTool(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", shellStartLabeled("llama-server", []string{"/bin/true"}, 8083))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 127 {
		t.Fatalf("error = %v, output = %q", err, out)
	}
	if !strings.Contains(string(out), "requires fuser or lsof") {
		t.Fatalf("output = %q", out)
	}
}

func TestShellProbeRequiresLlamaServerOwnerAndHealth(t *testing.T) {
	dir := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(dir, "lsof"), `#!/bin/sh
printf '%s\n' 4242
`)
	writeModelTestExecutable(t, filepath.Join(dir, "ps"), `#!/bin/sh
printf '%s\n' "$AXIS_TEST_OWNER"
`)
	writeModelTestExecutable(t, filepath.Join(dir, "curl"), `#!/bin/sh
printf '%s\n' "$*" >> "$AXIS_TEST_LOG"
case "$*" in
  */health) printf %s "$AXIS_TEST_HEALTH" ;;
  */v1/models) printf %s "$AXIS_TEST_MODELS" ;;
  *) exit 1 ;;
esac
exit "$AXIS_TEST_EXIT"
`)

	for _, tc := range []struct {
		name, owner, health, models string
		exit, calls                 int
		ready                       bool
	}{
		{"ready", "llama-server", "200", "401", 0, 1, true},
		{"loading", "llama-server", "503", "200", 0, 1, false},
		{"redirect", "llama-server", "302", "200", 0, 1, false},
		{"unauthorized", "llama-server", "401", "200", 0, 1, false},
		{"transport error", "llama-server", "200", "200", 28, 1, false},
		{"legacy missing", "llama-server", "404", "200", 0, 2, true},
		{"legacy unsupported", "llama-server", "405", "200", 0, 2, true},
		{"legacy redirect", "llama-server", "404", "301", 0, 2, false},
		{"wrong owner", "other", "200", "200", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			curlLog := filepath.Join(t.TempDir(), "curl.log")
			cmd := exec.Command("/bin/sh", "-c", shellProbe(8084))
			cmd.Env = []string{"PATH=" + dir, "AXIS_TEST_LOG=" + curlLog,
				"AXIS_TEST_OWNER=" + tc.owner, "AXIS_TEST_HEALTH=" + tc.health,
				"AXIS_TEST_MODELS=" + tc.models, "AXIS_TEST_EXIT=" + strconv.Itoa(tc.exit)}
			if out, err := cmd.CombinedOutput(); (err == nil) != tc.ready {
				t.Fatalf("want ready=%t, got err=%v, output=%s", tc.ready, err, out)
			}
			data, err := os.ReadFile(curlLog)
			if tc.calls == 0 && os.IsNotExist(err) {
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			calls := strings.Split(strings.TrimSpace(string(data)), "\n")
			if len(calls) != tc.calls {
				t.Fatalf("want %d curl calls, got %q", tc.calls, calls)
			}
			for i, call := range calls {
				path := []string{"/health", "/v1/models"}[i]
				if !strings.HasSuffix(call, "http://127.0.0.1:8084"+path) ||
					!strings.HasPrefix(call, "-q ") || !strings.Contains(call, "--noproxy *") ||
					!strings.Contains(call, "--max-time 5") || !strings.Contains(call, "%{http_code}") ||
					strings.Contains(call, "--location") || strings.Contains(call, "-L") {
					t.Fatalf("unexpected curl arguments %q", call)
				}
			}
		})
	}
}

func TestShellProbeRefusesMissingListener(t *testing.T) {
	dir := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(dir, "lsof"), `#!/bin/sh
exit 1
`)

	cmd := exec.Command("/bin/sh", "-c", shellProbe(8085))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("error = %v, output = %q", err, out)
	}
	if !strings.Contains(string(out), "no listener on port 8085") {
		t.Fatalf("output = %q", out)
	}
}

func TestShellStopUsesFuserWhenAvailable(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "fuser.log")
	writeModelTestExecutable(t, filepath.Join(dir, "fuser"), `#!/bin/sh
printf '%s\n' "$*" >> "$AXIS_TEST_LOG"
printf '%s\n' "$AXIS_TEST_PID"
exit 0
`)
	writeModelTestExecutable(t, filepath.Join(dir, "lsof"), `#!/bin/sh
exit 99
`)
	writeModelTestExecutable(t, filepath.Join(dir, "ps"), `#!/bin/sh
printf '%s\n' llama-server
`)

	for _, tool := range []string{"uname", "cat", "awk"} {
		program, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(program, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}

	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = sleeper.Process.Kill()
			_ = sleeper.Wait()
		}
	})

	cmd := exec.Command("/bin/sh", "-c", shellStopTarget(modellife.StopTarget{Port: 8081}))
	cmd.Env = []string{
		"PATH=" + dir,
		"AXIS_TEST_LOG=" + logPath,
		"AXIS_TEST_PID=" + strconv.Itoa(sleeper.Process.Pid),
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellStop: %v: %s", err, out)
	}
	if err := sleeper.Wait(); err == nil {
		t.Fatal("expected listener process to be killed")
	}
	waited = true
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !strings.Contains(got, "8081/tcp") {
		t.Fatalf("fuser calls = %q", got)
	}
}

func TestShellStopFallsBackToLsof(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "lsof.log")
	writeModelTestExecutable(t, filepath.Join(dir, "lsof"), `#!/bin/sh
printf '%s\n' "$*" > "$AXIS_TEST_LOG"
exit 1
`)

	cmd := exec.Command("/bin/sh", "-c", shellStopTarget(modellife.StopTarget{Port: 8082}))
	cmd.Env = []string{"PATH=" + dir, "AXIS_TEST_LOG=" + logPath}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("shellStop: %v: %s", err, out)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !strings.Contains(got, "-tiTCP:8082 -sTCP:LISTEN") {
		t.Fatalf("lsof call = %q", got)
	}
}

func TestShellStopFailsWhenNoPortToolExists(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", shellStopTarget(modellife.StopTarget{Port: 8083}))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 127 {
		t.Fatalf("error = %v, output = %q", err, out)
	}
	if !strings.Contains(string(out), "requires fuser or lsof") {
		t.Fatalf("output = %q", out)
	}
}

func TestShellStopRefusesNonLlamaServerListener(t *testing.T) {
	dir := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(dir, "uname"), "#!/bin/sh\nprintf '%s\\n' Darwin\n")
	writeModelTestExecutable(t, filepath.Join(dir, "lsof"), `#!/bin/sh
printf '%s\n' 4242
`)
	writeModelTestExecutable(t, filepath.Join(dir, "ps"), `#!/bin/sh
printf '%s\n' postgres
`)

	cmd := exec.Command("/bin/sh", "-c", shellStopTarget(modellife.StopTarget{Port: 5432}))
	cmd.Env = []string{"PATH=" + dir}
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if err == nil || !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("error = %v, output = %q", err, out)
	}
	if !strings.Contains(string(out), "not llama-server") || !strings.Contains(string(out), "postgres") {
		t.Fatalf("output = %q", out)
	}
}

func writeModelTestExecutable(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
}

func TestResolveModelNodeRefusesUnconfiguredRemoteNode(t *testing.T) {
	stubModelConfig(t, &config.Config{})

	_, _, err := resolveModelNodeFromSnapshot(testSnap(), "storage")
	if err == nil || !strings.Contains(err.Error(), "no configuration entry") {
		t.Fatalf("expected unconfigured remote-node error, got %v", err)
	}
}

func TestResolveModelNodeAllowsUnconfiguredLocalNode(t *testing.T) {
	snap := testSnap()
	snap.Nodes[0].Hostname = "127.0.0.1"
	stubModelConfig(t, &config.Config{})

	node, cfgNode, err := resolveModelNodeFromSnapshot(snap, "storage")
	if err != nil {
		t.Fatalf("resolve local node: %v", err)
	}
	if node.Name != "storage" || cfgNode != nil {
		t.Fatalf("node=%+v cfgNode=%+v", node, cfgNode)
	}
}

func TestRunOnNodeRefusesUnconfiguredRemoteNode(t *testing.T) {
	node := models.NodeFacts{Name: "remote-node", Hostname: "remote-node.invalid"}

	err := runOnNode(context.Background(), node, nil, "true")
	if err == nil || !strings.Contains(err.Error(), "no configuration entry") {
		t.Fatalf("expected unconfigured remote-node error, got %v", err)
	}
}

func TestRunOnNodeAllowsUnconfiguredLocalNode(t *testing.T) {
	node := models.NodeFacts{Name: "local-node", Hostname: "127.0.0.1"}

	if err := runOnNode(context.Background(), node, nil, "true"); err != nil {
		t.Fatalf("run local node: %v", err)
	}
}

func TestModelRefreshHonorsOperationBudget(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	prev := signalModelDaemonRefresh
	t.Cleanup(func() { signalModelDaemonRefresh = prev })
	for _, budget := range []time.Duration{time.Second, time.Minute} {
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		called := false
		signalModelDaemonRefresh = func(refresh context.Context, _, _ string) error {
			called = true
			deadline, ok := refresh.Deadline()
			limit, _ := ctx.Deadline()
			if !ok || deadline.After(limit) || time.Until(deadline) > 5*time.Second {
				t.Errorf("operation budget %s, unexpected refresh deadline %v", budget, deadline)
			}
			cancel()
			if !errors.Is(refresh.Err(), context.Canceled) {
				t.Error("refresh detached from operation cancellation")
			}
			return nil
		}
		cmd := modelStartCmd()
		cmd.SetOut(&bytes.Buffer{})
		err := runModelStart(ctx, cmd, "storage", "/mnt/models/a.gguf", 12345, &fakeModelRunner{})
		cancel()
		if err != nil || !called {
			t.Fatalf("refresh called=%t err=%v", called, err)
		}
	}
}

func TestNativeFailurePhase(t *testing.T) {
	stubModelSnapshot(t, testSnap())
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	for _, tc := range []struct {
		startErr   error
		wantProbes int
		phase      string
	}{
		{context.DeadlineExceeded, 0, "model start failed"},
		{nil, 1, "readiness probe failed after dispatch"},
	} {
		r := &fakeModelRunner{startErr: tc.startErr, probeErr: context.DeadlineExceeded}
		c := modelStartCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		if err := c.Flags().Set("format", "json"); err != nil {
			t.Fatal(err)
		}
		err := runModelStart(t.Context(), c, "storage", "/mnt/models/archive.gguf", 12345, r)
		if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), tc.phase) || len(r.probed) != tc.wantProbes {
			t.Fatalf("unexpected launch result: %v, probes %v", err, r.probed)
		}
		var receipt models.ModelOperationReceipt
		if json.Unmarshal(buf.Bytes(), &receipt) != nil || receipt.Status != models.ModelOperationFailed ||
			receipt.Disposition != "failed" || receipt.Error != err.Error() {
			t.Errorf("wrong failure phase: %v %s", err, buf.String())
		}
	}
}

func TestNativeTargetInput(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		launch        bool
	}{
		{"json", `{"schemaVersion":2}`, false},
		{"symlink", "{}", false},
		{"native link", "GGUF", true},
		{"archive link", "GGUF", false},
		{"archive directory link", "GGUF", false},
		{"relocated store", "GGUF", false},
		{"relocated parent", "GGUF", false},
		{"relocated alias", "GGUF", false},
		{"relocated sibling", "GGUF", true},
		{"short", "GGU", false},
		{"directory", "", false},
		{"missing", "", false},
		{"read error", "GGUF", false},
		{"valid prefix", "GGUF\x03\x00\x00\x00", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			w := filepath.Join(dir, "manifests/a/b/c/quoted ' entry")
			if err := os.MkdirAll(filepath.Dir(w), 0700); err != nil {
				t.Fatal(err)
			}
			switch tc.name {
			case "missing":
			case "directory":
				w = filepath.Dir(w)
			case "relocated alias", "relocated sibling":
				store := filepath.Join(dir, "store ' root", "models")
				for _, name := range []string{"manifests", "other/manifests"} {
					if err := os.MkdirAll(filepath.Join(store, name), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(store, name, "item"), []byte(tc.content), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Symlink(filepath.Dir(store), filepath.Join(dir, ".ollama")); err != nil {
					t.Fatal(err)
				}
				dest := "manifests"
				if tc.launch {
					dest = "other/manifests"
				}
				if err := os.Symlink(dest, filepath.Join(store, "alias")); err != nil {
					t.Fatal(err)
				}
				w = filepath.Join(dir, ".ollama/models/alias/item")
				if err := checkLocalModelPath(w); (err == nil) != tc.launch {
					t.Errorf("wrong local decision for %s: %v", w, err)
				}
			case "relocated parent":
				archive := filepath.Join(dir, ".ollama/models/manifests")
				store := filepath.Join(dir, "store")
				for _, d := range []string{filepath.Dir(archive), filepath.Join(store, "nested/child")} {
					if err := os.MkdirAll(d, 0700); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(store, "file"), []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
				for link, dest := range map[string]string{archive: store, filepath.Join(store, "deep"): "nested/child", w: archive + "/deep/../../file"} {
					if err := os.Symlink(dest, link); err != nil {
						t.Fatal(err)
					}
				}
				if err := checkLocalModelPath(w); err == nil {
					t.Error("parent navigation erased manifest prefix")
				}
			case "relocated store":
				real := filepath.Join(dir, "store/models/manifests/item")
				if err := os.MkdirAll(filepath.Dir(real), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(real, []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("store", filepath.Join(dir, ".ollama")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(dir+"/.ollama/./models//manifests/item", w); err != nil {
					t.Fatal(err)
				}
			case "archive link", "archive directory link":
				archive := filepath.Join(dir, ".ollama", "models", "manifests", "registry.example", "library", "item")
				if err := os.MkdirAll(archive, 0700); err != nil {
					t.Fatal(err)
				}
				actual := filepath.Join(dir, "native.gguf")
				if err := os.WriteFile(actual, []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(actual, filepath.Join(archive, "latest")); err != nil {
					t.Fatal(err)
				}
				if tc.name == "archive link" {
					if err := os.Symlink(filepath.Join(archive, "latest"), w); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := os.Symlink(archive, w); err != nil {
						t.Fatal(err)
					}
					w = filepath.Join(w, "latest")
				}
			case "native link", "symlink":
				if err := os.WriteFile(w+".json", []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(w+".json", w); err != nil {
					t.Fatal(err)
				}
			default:
				if err := os.WriteFile(w, []byte(tc.content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "read error" {
				writeModelTestExecutable(t, filepath.Join(dir, "head"), "#!/bin/sh\nprintf GGUF\nexit 1\n")
			}
			writeModelTestExecutable(t, filepath.Join(dir, "fuser"), "#!/bin/sh\nexit 1\n")
			writeModelTestExecutable(t, filepath.Join(dir, "nohup"), "#!/bin/sh\nprintf '%s' \"$3\" > \"$MARKER\"\n")
			marker := filepath.Join(dir, "launched")
			cmd := exec.Command("/bin/sh", "-c", shellStart([]string{"/bin/true", "-m", w}, 12345)+"\nwait")
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "MARKER=" + marker}
			out, err := cmd.CombinedOutput()
			got, readErr := os.ReadFile(marker)
			if tc.launch {
				if err != nil || readErr != nil || string(got) != w {
					t.Fatalf("expected %q, got %q (%v, %v) %s", w, got, err, readErr, out)
				}
			} else if err == nil || !strings.Contains(string(out), "GGUF") || !os.IsNotExist(readErr) {
				t.Fatalf("expected rejection before launch: %s %v marker=%q (%v)", out, err, got, readErr)
			}
		})
	}
}

type nativeScriptRunner struct{ fakeModelRunner }

func (*nativeScriptRunner) Start(ctx context.Context, _ models.NodeFacts, _ *config.NodeConfig, plan modellife.StartPlan) error {
	return exec.CommandContext(ctx, "/bin/sh", "-c", shellStart(plan.Argv, plan.Port)+"\nwait").Run()
}

func TestNativeMissingExecutableFailsBeforeProbe(t *testing.T) {
	dir := t.TempDir()
	weights := filepath.Join(dir, "item.gguf")
	if err := os.WriteFile(weights, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	writeModelTestExecutable(t, filepath.Join(dir, "head"), "#!/bin/sh\nprintf GGUF\n")
	writeModelTestExecutable(t, filepath.Join(dir, "fuser"), "#!/bin/sh\nexit 1\n")
	tools := t.TempDir()
	writeModelTestExecutable(t, filepath.Join(tools, "nohup"), "#!/bin/sh\nexit 0\n")
	snap := testSnap()
	snap.Nodes[0].Resources.Volumes[0].Mount = dir
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	for _, binary := range []string{"/bin/true", filepath.Join(dir, "missing server"), dir, weights, "missing-server"} {
		searchPath := dir
		if binary != "/bin/true" {
			searchPath += ":" + tools
		}
		t.Setenv("PATH", searchPath)
		snap.Nodes[0].Tools[0].Path = binary
		c := modelStartCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		if err := c.Flags().Set("format", "json"); err != nil {
			t.Fatal(err)
		}
		r := &nativeScriptRunner{fakeModelRunner{probeErr: context.DeadlineExceeded}}
		err := runModelStart(t.Context(), c, "storage", weights, 12345, r)
		var receipt models.ModelOperationReceipt
		if decodeErr := json.Unmarshal(buf.Bytes(), &receipt); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		if err == nil || !strings.Contains(err.Error(), "model start failed") || len(r.probed) != 0 ||
			receipt.Status != models.ModelOperationFailed || receipt.Error != err.Error() {
			t.Errorf("binary %q: err %v probes %v receipt %q", binary, err, r.probed, receipt.Error)
		}
	}
}

func TestNativeManifestRejectedBeforeInventory(t *testing.T) {
	stubModelSnapshot(t, nil)
	cached, live := 0, 0
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		cached++
		return nil, "", errors.New("cache offline")
	}
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) {
		live++
		return nil, errors.New("live offline")
	}
	const manifest = "/weights/.ollama/models/manifests/registry.example/library/item/latest"
	plan := modelPlanCmd()
	plan.SetArgs([]string{manifest})
	plan.SetErr(&bytes.Buffer{})
	err := plan.Execute()
	var exit ExitCodeError
	if !errors.As(err, &exit) || exit.Code != ExitErrNoNodesFit || !strings.Contains(err.Error(), "Ollama") {
		t.Errorf("expected manifest refusal, got %v", err)
	}
	start := modelStartCmd()
	start.SetArgs([]string{"--node", "worker", "--weights", manifest, "--port", "12345", "--live"})
	start.SetErr(&bytes.Buffer{})
	if err := start.Execute(); err == nil || !strings.Contains(err.Error(), "Ollama") {
		t.Errorf("unexpected start result: %v", err)
	}
	for _, args := range [][]string{
		{"--from-plan", manifest},
		{"--from-plan", filepath.Join(t.TempDir(), "missing"), "--weights", manifest},
	} {
		c := modelStartCmd()
		c.SetErr(&bytes.Buffer{})
		c.SetArgs(args)
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "Ollama") {
			t.Errorf("expected manifest refusal before opening profile: %v", err)
		}
	}
	for _, kind := range []string{models.ArtifactMLXModelDir, models.ArtifactOllamaModelName, "ollama-model-name ", "OLLAMA-MODEL-NAME"} {
		saved := writeProfile(t, models.ModelRunProfile{
			Schema: models.ModelRunSchema, Engine: models.EngineLlamaCpp, Node: "worker",
			WeightsPath: "/weights/item.gguf", ArtifactKind: kind,
		})
		fromPlan := modelStartCmd()
		fromPlan.SetArgs([]string{"--from-plan", saved})
		fromPlan.SetErr(&bytes.Buffer{})
		if err := fromPlan.Execute(); err == nil || !strings.Contains(err.Error(), models.ArtifactWeightsPath) {
			t.Errorf("unexpected result for artifact kind %q: %v", kind, err)
		}
	}
	if cached != 0 || live != 0 {
		t.Errorf("invalid inputs reached inventory: cache=%d live=%d", cached, live)
	}
}

func TestNativeLocalStartDiagnostics(t *testing.T) {
	dir := t.TempDir()
	weights := filepath.Join(dir, "input.gguf")
	snap := testSnap()
	snap.Nodes[0].Hostname = "localhost"
	snap.Nodes[0].Resources.Volumes[0].Mount = dir
	snap.Nodes[0].Tools[0].Path = filepath.Join(dir, "missing-server")
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	for _, tc := range []struct{ content, want string }{
		{"{}", "GGUF magic"},
		{"GGUF", "llama-server executable"},
	} {
		if err := os.WriteFile(weights, []byte(tc.content), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := modelStartCmd()
		if err := cmd.Flags().Set("format", "json"); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		err := runModelStart(t.Context(), cmd, "storage", weights, 12345, liveModelRunner{})
		var receipt models.ModelOperationReceipt
		if decodeErr := json.Unmarshal(buf.Bytes(), &receipt); decodeErr != nil {
			t.Fatal(decodeErr)
		}
		var exit *exec.ExitError
		if !errors.As(err, &exit) || receipt.Error != err.Error() || !strings.Contains(receipt.Error, tc.want) ||
			strings.Contains(receipt.Error, "head -c") || strings.Contains(receipt.Error, dir) {
			t.Errorf("expected concise %q failure, got %q", tc.want, receipt.Error)
		}
	}
}

func TestNativeLocalManifestBeforeDiscovery(t *testing.T) {
	t.Run("direct", func(t *testing.T) { checkNativeLocalManifest(t, false) })
	t.Run("logical directory", func(t *testing.T) { checkNativeLocalManifest(t, true) })
}

func checkNativeLocalManifest(t *testing.T, logical bool) {
	snap := testSnap()
	stubModelSnapshot(t, snap)
	calls := 0
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		calls++
		return snap, "cache", nil
	}
	loadModelSnapshot = func(context.Context) (*models.ClusterSnapshot, error) { calls++; return snap, nil }
	root := t.TempDir()
	dir := filepath.Join(root, ".ollama", "models")
	rel := "manifests/registry.example/library/item/latest"
	full := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
		t.Fatal(err)
	}
	if logical {
		cwd := filepath.Join(root, "here")
		if err := os.Symlink(filepath.Dir(full), cwd); err != nil {
			t.Fatal(err)
		}
		dir, rel = cwd, filepath.Base(full)
	}
	t.Chdir(dir)
	t.Setenv("PWD", dir)
	alias := filepath.Join(root, "profile.json")
	if err := os.Symlink(full, alias); err != nil {
		t.Fatal(err)
	}
	profile := models.NewPlanProfile(snap.Nodes[0], models.ModelSpecFromPath("/mnt/models/sample.gguf", 1<<30), 12345, "")
	profile.PortSource = models.PortSourceExplicit
	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{rel, full, alias} {
		c := modelStartCmd()
		c.SetOut(&bytes.Buffer{})
		if err := c.Flags().Set("from-plan", name); err != nil {
			t.Fatal(err)
		}
		r := &fakeModelRunner{startErr: os.ErrInvalid}
		err := runModelStart(t.Context(), c, "", "", 0, r)
		if err == nil || !strings.Contains(err.Error(), "Ollama") || len(r.started) != 0 || calls != 0 {
			t.Errorf("saved input %q: %v starts=%d inventory=%d", name, err, len(r.started), calls)
		}
	}
	data, err = json.Marshal(models.ModelSpecFromPath("/mnt/models/sample.gguf", 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0600); err != nil {
		t.Fatal(err)
	}
	profile.WeightsPath = alias
	saved := writeProfile(t, profile)
	for _, tc := range []struct{ plan, weights string }{{"", alias}, {saved, ""}, {filepath.Join(root, "missing"), alias}} {
		c := modelStartCmd()
		c.SetOut(&bytes.Buffer{})
		for flag, value := range map[string]string{"from-plan": tc.plan, "weights": tc.weights} {
			if value != "" {
				if err := c.Flags().Set(flag, value); err != nil {
					t.Fatal(err)
				}
			}
		}
		r := &fakeModelRunner{startErr: os.ErrInvalid}
		err := runModelStart(t.Context(), c, profile.Node, tc.weights, 12345, r)
		if err == nil || !strings.Contains(err.Error(), "Ollama") || calls != 0 || len(r.started) != 0 {
			t.Errorf("alias should fail before inventory: %v calls=%d starts=%d", err, calls, len(r.started))
		}
	}
	specFile := filepath.Join(root, "spec.json")
	data, err = json.Marshal(models.ModelSpecFromPath(alias, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{rel, full, alias, specFile} {
		c := modelPlanCmd()
		c.SetOut(&bytes.Buffer{})
		c.SetErr(&bytes.Buffer{})
		output := filepath.Join(t.TempDir(), "profile.json")
		c.SetArgs([]string{name, "--write-profile", output})
		err := c.Execute()
		_, statErr := os.Stat(output)
		if err == nil || !strings.Contains(err.Error(), "Ollama") || calls != 0 || !os.IsNotExist(statErr) {
			t.Errorf("plan input %q: %v inventory=%d profile=%v", name, err, calls, statErr)
		}
	}
}

func TestNativeSpecParsedOnceBeforeDiscovery(t *testing.T) {
	snap := testSnap()
	stubModelSnapshot(t, snap)
	dir := t.TempDir()
	input := filepath.Join(dir, "spec.json")
	out := filepath.Join(dir, "profile.json")
	writeSpec := func(weights string) {
		t.Helper()
		data, err := json.Marshal(models.ModelSpecFromPath(weights, 1<<30))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(input, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const expected = "/mnt/models/first.gguf"
	writeSpec(expected)
	fetchModelInventorySnapshot = func(context.Context, string) (*models.ClusterSnapshot, string, error) {
		writeSpec("/mnt/models/second.gguf")
		return snap, "cache", nil
	}
	c := modelPlanCmd()
	c.SetOut(&bytes.Buffer{})
	c.SetArgs([]string{input, "--port", "12345", "--write-profile", out})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	profile, err := models.LoadModelRunProfile(data)
	if err != nil || profile.WeightsPath != expected {
		t.Fatalf("unexpected profile: %q %v", profile.WeightsPath, err)
	}
}

func TestNativeManifestUnderLogicalWorkingDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".ollama", "models", "manifests", "registry.example", "library", "sample")
	if err := os.MkdirAll(filepath.Join(dir, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(dir, alias); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "latest"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "latest"), filepath.Join(root, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "regular"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "regular"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(alias)
	t.Setenv("PWD", alias)
	for _, input := range []string{"latest", "child/../latest", alias + "/latest", "link", filepath.Join(root, "outside")} {
		if err := checkLocalModelPath(input); err == nil || !strings.Contains(err.Error(), "Ollama") {
			t.Errorf("missed canonical input %q: %v", input, err)
		}
	}
}

func TestNativeIntermediateManifestLinks(t *testing.T) {
	root := t.TempDir()
	if err := os.Symlink("storage", filepath.Join(root, ".ollama")); err != nil {
		t.Fatal(err)
	}
	dir := "models/manifests/registry.example/library/item"
	if err := os.MkdirAll(filepath.Join(root, "storage", dir), 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "data")
	if err := os.WriteFile(outside, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(".ollama", dir, "latest")
	for name, target := range map[string]string{p: outside, "archive": "./.ollama", "link": p, "copy": "link"} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"link", "copy", filepath.Join("archive", dir, "latest")} {
		if _, err := inspectModelInput(filepath.Join(root, name)); err == nil || !strings.Contains(err.Error(), "Ollama") {
			t.Errorf("alias %q: %v", name, err)
		}
	}
}

func TestNativePathSurvivesJSON(t *testing.T) {
	dir := t.TempDir()
	raw, corrected := filepath.Join(dir, "item-\xff.gguf"), filepath.Join(dir, "item-\ufffd.gguf")
	if err := os.WriteFile(raw, []byte("{}"), 0600); err != nil {
		t.Skipf("non-UTF-8 path unavailable: %v", err)
	}
	if err := os.WriteFile(corrected, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	snap := testSnap()
	snap.Nodes[0].Resources.Volumes[0].Mount = dir
	stubModelSnapshot(t, snap)
	out := filepath.Join(dir, "profile.json")
	c := modelPlanCmd()
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{raw, "--write-profile", out, "--port", "12345"})
	err := c.Execute()
	if _, statErr := os.Stat(out); err == nil || !os.IsNotExist(statErr) {
		t.Errorf("saved lossy path: %v %v", err, statErr)
	}
	valid := models.ModelSpecFromPath(corrected, 1<<30)
	spec, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(models.NewPlanProfile(snap.Nodes[0], valid, 12345, ""))
	if err != nil {
		t.Fatal(err)
	}
	if profile, err := models.LoadModelRunProfile(p); err != nil || profile.WeightsPath != corrected {
		t.Fatalf("legitimate Unicode path: %v %q", err, profile.WeightsPath)
	}
	for _, invalid := range []string{"\xff", `\ud800`, `\udfff`} {
		bad := func(data []byte) []byte { return bytes.ReplaceAll(data, []byte("\ufffd"), []byte(invalid)) }
		if _, err := models.LoadModelRunProfile(bad(p)); err == nil {
			t.Errorf("lossy saved profile: %q", invalid)
		}
		f := filepath.Join(dir, "spec.json")
		if err := os.WriteFile(f, bad(spec), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := inspectModelInput(f); err == nil {
			t.Errorf("lossy spec: %q", invalid)
		}
	}
}

func TestNativeAmbiguousSpecFields(t *testing.T) {
	f := filepath.Join(t.TempDir(), "spec.json")
	data := []byte(`{"schema":"axis.model-spec/v1","id":"item","name":"item","format":"gguf","weights_path":"/weights/item.gguf","memory":{"weight_size_mb":1},"supported_engines":["ollama"],"SUPPORTED_ENGINES":["llama.cpp"]}`)
	for _, raw := range [][]byte{data,
		bytes.ReplaceAll(data, []byte("SUPPORTED_ENGINES"), []byte("supported_engines")),
		bytes.ReplaceAll(data, []byte(`["ollama"],"SUPPORTED_ENGINES":["llama.cpp"]`), []byte(`["llama.cpp"],"SUPPORTED_ENGINES":[]`)),
	} {
		if err := os.WriteFile(f, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := inspectModelInput(f); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("accepted conflicting engine lists: %v", err)
		}
	}
}

func TestNativeJSONSpecRetainsTypeErrors(t *testing.T) {
	f := filepath.Join(t.TempDir(), "input")
	for _, bad := range []string{`"parameter_count":7`, `"quantization":9`, `"weights_path":false`} {
		data := []byte(`{"schema":"axis.model-spec/v1","id":"item","name":"item","format":"gguf","memory":{"weight_size_mb":1},"SUPPORTED_ENGINES":[],` + bad + `}`)
		if err := os.WriteFile(f, data, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := inspectModelInput(f); err == nil {
			t.Errorf("reinterpreted invalid JSON field %s as YAML", bad)
		}
	}
}
