package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/toasterbook88/axis/internal/config"
	"github.com/toasterbook88/axis/internal/modellife"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
)

// Exercise both phases of lookup without touching the snapshot sources.
func resolveModelSpec(raw string, snap *models.ClusterSnapshot) (models.ModelSpec, error) {
	input, err := inspectModelInput(raw)
	if err != nil {
		return models.ModelSpec{}, err
	}
	return input.resolve(modelplan.NewSingleNodeView(snap).Nodes)
}

func observeModelNodes(snap *models.ClusterSnapshot) {
	now := time.Now().UTC()
	for i := range snap.Nodes {
		snap.Nodes[i].CollectedAt = now
		snap.Nodes[i].RecordDirectRuntime(nil)
	}
}

func TestRunModelPlanFromDiskWeight(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Timestamp: time.Now().UTC(),
		Publication: &models.PublicationEnvelope{
			ID: "pub-plan-test-1",
		},
		Nodes: []models.NodeFacts{
			{
				Name:   "gpu-worker",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMFreeMB:  32000,
					RAMTotalMB: 64000,
					GPUs: []models.GPUInfo{
						{
							Model:        "NVIDIA GeForce RTX 4090",
							Vendor:       "nvidia",
							VRAMMB:       24576,
							Capabilities: []string{"cuda"},
						},
					},
				},
				DiskWeights: []models.DiskWeight{
					{
						Name:   "qwen2.5-7b",
						Path:   "/data/models/qwen2.5-7b.gguf",
						Bytes:  4 * 1024 * 1024 * 1024,
						Format: "gguf",
					},
				},
			},
			{
				Name:   "cpu-worker",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMFreeMB:  8000,
					RAMTotalMB: 16000,
				},
			},
		},
	}
	observeModelNodes(snap)
	stubModelSnapshot(t, snap)

	cmd := modelPlanCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{
		"qwen2.5-7b",
		"--format", "json",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	var plan modelplan.ModelPlacementPlan
	if err := json.Unmarshal(buf.Bytes(), &plan); err != nil {
		t.Fatalf("json unmarshal failed: %v\noutput=%s", err, buf.String())
	}

	if plan.Schema != "axis.model-plan/v1" {
		t.Errorf("plan.Schema = %q, want axis.model-plan/v1", plan.Schema)
	}
	if plan.Spec.Name != "qwen2.5-7b" {
		t.Errorf("plan.Spec.Name = %q, want qwen2.5-7b", plan.Spec.Name)
	}
	if plan.BestCandidate != "gpu-worker" {
		t.Errorf("plan.BestCandidate = %q, want gpu-worker", plan.BestCandidate)
	}
	if len(plan.Candidates) != 2 {
		t.Fatalf("candidates count = %d, want 2", len(plan.Candidates))
	}
	if plan.Candidates[0].Node != "gpu-worker" || !plan.Candidates[0].HasLocalWeights {
		t.Errorf("expected gpu-worker with local weights: %+v", plan.Candidates[0])
	}
}

func TestRunModelPlanFromSpecFile(t *testing.T) {
	spec := models.ModelSpec{
		Schema: "axis.model-spec/v1",
		ID:     "ms-custom-spec",
		Name:   "custom-llm",
		Format: models.ModelFormatGGUF,
		Memory: models.ModelMemoryRequirements{
			WeightSizeMB:      2048,
			ContextOverheadMB: 512,
			RuntimeOverheadMB: 256,
		},
		Accelerators: []models.AcceleratorType{models.AcceleratorCUDA, models.AcceleratorCPU},
	}

	tmpDir := t.TempDir()
	specFile := filepath.Join(tmpDir, "model-spec.json")
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(specFile, data, 0644); err != nil {
		t.Fatal(err)
	}

	snap := &models.ClusterSnapshot{
		Timestamp: time.Now().UTC(),
		Nodes: []models.NodeFacts{
			{
				Name:        "box1",
				Status:      models.StatusComplete,
				DiskWeights: []models.DiskWeight{{Name: "archive", Path: specFile, Format: "ollama", Bytes: 19}},
				Resources: &models.Resources{
					RAMFreeMB:  8000,
					RAMTotalMB: 16000,
				},
			},
		},
	}
	observeModelNodes(snap)
	stubModelSnapshot(t, snap)

	cmd := modelPlanCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{
		specFile,
		"--format", "yaml",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	var plan modelplan.ModelPlacementPlan
	if err := yaml.Unmarshal(buf.Bytes(), &plan); err != nil {
		t.Fatalf("yaml unmarshal failed: %v\noutput=%s", err, buf.String())
	}
	if plan.Spec.ID != "ms-custom-spec" || plan.Spec.Name != "custom-llm" {
		t.Errorf("plan spec mismatch: %+v", plan.Spec)
	}
	if plan.BestCandidate != "box1" {
		t.Errorf("plan.BestCandidate = %q, want box1", plan.BestCandidate)
	}
}

func TestRunModelPlanPortConflictExclusion(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Timestamp: time.Now().UTC(),
		Nodes: []models.NodeFacts{
			{
				Name:   "busy-node",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMFreeMB:  32000,
					RAMTotalMB: 64000,
				},
				ResidentModels: []models.ResidentModel{
					{
						Name:    "existing-llama",
						Runtime: "llama.cpp",
						Port:    8080,
					},
				},
			},
		},
	}
	observeModelNodes(snap)
	stubModelSnapshot(t, snap)

	cmd := modelPlanCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{
		"/models/test.gguf",
		"--port", "8080",
		"--format", "json",
	})

	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected exit error when no candidates are eligible")
	}
	if got := ExitCode(err); got != ExitErrCommandFail {
		t.Fatalf("ExitCode = %d, want %d", got, ExitErrCommandFail)
	}

	var plan modelplan.ModelPlacementPlan
	if err := json.Unmarshal(buf.Bytes(), &plan); err != nil {
		t.Fatalf("json parse failed: %v\noutput=%s", err, buf.String())
	}
	if len(plan.Candidates) != 0 {
		t.Fatalf("expected 0 candidates, got %d", len(plan.Candidates))
	}
	if len(plan.Excluded) != 1 || plan.Excluded[0].Node != "busy-node" {
		t.Fatalf("expected busy-node to be excluded: %+v", plan.Excluded)
	}
	if !strings.Contains(plan.Excluded[0].Reasons[0], "occupied by resident model") {
		t.Errorf("exclusion reason mismatch: %v", plan.Excluded[0].Reasons)
	}
}

func TestRunModelPlanTextOutput(t *testing.T) {
	snap := &models.ClusterSnapshot{
		Timestamp: time.Now().UTC(),
		Publication: &models.PublicationEnvelope{
			ID: "pub-text-out-test",
		},
		Nodes: []models.NodeFacts{
			{
				Name:   "worker1",
				Status: models.StatusComplete,
				Resources: &models.Resources{
					RAMFreeMB:  16000,
					RAMTotalMB: 32000,
				},
			},
		},
	}
	observeModelNodes(snap)
	stubModelSnapshot(t, snap)

	cmd := modelPlanCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{
		"/data/weights/model.gguf",
		"--format", "text",
	})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("execute failed: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "MODEL PLACEMENT PLAN: model") {
		t.Errorf("output missing title: %s", out)
	}
	if !strings.Contains(out, "worker1") {
		t.Errorf("output missing worker1: %s", out)
	}
	if !strings.Contains(out, "Recommended Placement: worker1") {
		t.Errorf("output missing recommendation: %s", out)
	}
}

func nativeTestNode(name, mount string, rows ...models.DiskWeight) models.NodeFacts {
	return models.NodeFacts{
		Name: name, Status: models.StatusComplete,
		Resources: &models.Resources{
			RAMFreeMB: 8192, RAMTotalMB: 8192,
			Volumes: []models.Volume{{Mount: mount, Kind: "local"}},
		},
		Tools:       []models.ToolInfo{{Name: models.ToolLlamaServer}},
		DiskWeights: rows,
	}
}

func TestNativeResidentEligibility(t *testing.T) {
	for _, name := range []string{"fixture", "team/fixture:latest"} {
		n := nativeTestNode("worker", "/weights")
		n.ResidentModels = []models.ResidentModel{{Name: name, Runtime: "ollama", WeightSizeMB: 1024}}
		snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{n}}
		observeModelNodes(snap)
		spec, err := resolveModelSpec(name, snap)
		wantID := models.ModelSpecID(name, models.ModelFormatOllama, 1024)
		if err != nil || spec.Format != models.ModelFormatOllama || spec.ID != wantID ||
			strings.Join(spec.SupportedEngines, ",") != "ollama" {
			t.Errorf("lost runtime for %q: %+v %v", name, spec, err)
		}
		for _, listening := range []bool{false, true} {
			snap.Nodes[0].Ollama = &models.OllamaInfo{Listening: listening}
			plan, err := modelplan.PlanSingleNode(snap, spec, 12345)
			if err != nil || len(plan.Candidates) != 0 || plan.Selected != nil || len(plan.Excluded) != 1 {
				t.Errorf("accepted resident: %+v %v", plan, err)
			}
		}
	}
}

func TestNativeQualifiedArchiveName(t *testing.T) {
	row := models.DiskWeight{Name: "team/fixture:latest", Path: "/weights/archive", Source: "ollama-manifest", Bytes: 128}
	n := nativeTestNode("worker", "/weights", row)
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{n}}
	observeModelNodes(snap)
	spec, err := resolveModelSpec(row.Name, snap)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := modelplan.PlanSingleNode(snap, spec, 12345)
	if err != nil || plan.Selected != nil || len(plan.Candidates) > 0 {
		t.Errorf("archive interpreted as a file: %+v %v", plan.Selected, err)
	}
}

func TestNativeLookupPreservesInput(t *testing.T) {
	dir := t.TempDir()
	weights := filepath.Join(dir, "item.gguf")
	canonical := filepath.Join(dir, ".ollama/models/manifests/registry.example/library/item/latest")
	if err := os.WriteFile(weights, []byte(`{"schemaVersion":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	native := models.DiskWeight{Path: weights, Name: "item", Format: "gguf", Bytes: 4096 << 20}
	other := native
	other.Path = filepath.Join(dir, "other/item.gguf")
	other.Bytes = 1 << 20
	shadow := other
	shadow.Path = filepath.Join(dir, "other/latest")
	archive := models.DiskWeight{Path: dir + "/./item.gguf", Name: "item", Source: "ollama-manifest", Bytes: 19}
	archived := nativeTestNode("archive", dir, archive)
	unrelated := nativeTestNode("other", dir, other, shadow)
	target := nativeTestNode("target", dir, native)
	for _, rows := range [][]models.NodeFacts{{archived, unrelated, target}, {target, unrelated, archived}} {
		snap := &models.ClusterSnapshot{Nodes: rows}
		observeModelNodes(snap)
		if s, err := resolveModelSpec(canonical, snap); err == nil {
			t.Errorf("manifest resolved as %q", s.WeightsPath)
		}
		for _, input := range []string{weights, dir + "/./item.gguf"} {
			spec, err := resolveModelSpec(input, snap)
			if err != nil || spec.WeightsPath != weights || spec.Memory.WeightSizeMB != 4096 {
				t.Errorf("wrong weights for %q: %+v %v", input, spec, err)
			}
			plan, err := modelplan.PlanSingleNode(snap, spec, 12345)
			if err != nil || plan.Selected == nil || plan.Selected.Node != "target" || plan.Selected.WeightsPath != weights {
				t.Errorf("selection for %q: %+v %v", input, plan.Selected, err)
			}
			if len(plan.Candidates) != 2 || !plan.Candidates[0].HasLocalWeights || plan.Candidates[1].HasLocalWeights {
				t.Errorf("locality for %q: %+v", input, plan.Candidates)
			}
		}
	}
	target.Resources.RAMFreeMB = 3000
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{archived, target}}
	observeModelNodes(snap)
	spec, err := resolveModelSpec(weights, snap)
	if err != nil {
		t.Fatal(err)
	}
	if plan, err := modelplan.PlanSingleNode(snap, spec, 12345); err != nil || plan.Selected != nil {
		t.Errorf("undersized target selected: %+v %v", plan.Selected, err)
	}
}

func TestNativeParentAfterSymlink(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/archive/sub", 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir+"/archive/sub", dir+"/alias"); err != nil {
		t.Fatal(err)
	}
	raw := dir + "/alias/../item.gguf"
	if err := os.WriteFile(raw, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	clean := filepath.Clean(raw)
	if err := os.WriteFile(clean, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	n := nativeTestNode("target", dir)
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{n}}
	observeModelNodes(snap)
	if _, err := resolveModelSpec(raw, snap); err == nil {
		t.Error("parent component accepted during lookup")
	}
	s := models.ModelSpecFromPath(raw, 1<<20)
	if plan, err := modelplan.PlanSingleNode(snap, s, 12345); err == nil && (plan.Selected != nil || len(plan.Candidates) != 0) {
		t.Error("parent component accepted during planning")
	}
	p := models.NewPlanProfile(n, models.ModelSpecFromPath(clean, 1<<20), 12345, "")
	p.PortSource = models.PortSourceExplicit
	c := modelStartCmd()
	if err := c.Flags().Set("from-plan", writeProfile(t, p)); err != nil {
		t.Fatal(err)
	}
	if err := c.Flags().Set("weights", raw); err != nil {
		t.Fatal(err)
	}
	if _, err := profileForModelStart(c, "", raw, 0); err == nil {
		t.Error("parent component accepted in override")
	}
}

func TestNativeBoundaryWhitespace(t *testing.T) {
	p := filepath.Join(t.TempDir(), "item.gguf")
	if err := os.WriteFile(p, []byte("GGUF"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p+" ", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, err := resolveModelSpec(p+" ", nil); err == nil {
		t.Errorf("changed path to %q", s.WeightsPath)
	}
	n := nativeTestNode("target", filepath.Dir(p))
	profile := models.ModelRunProfile{WeightsPath: p + " ", Port: 12345, PortSource: models.PortSourceExplicit}
	if plan, err := modellife.PlanStartProfile(n, profile); err == nil || len(plan.Argv) > 0 {
		t.Errorf("changed path to %v", plan.Argv)
	}
}

func TestNativeLookupSkipsPipe(t *testing.T) {
	p := filepath.Join(t.TempDir(), "item.gguf")
	if err := exec.Command("mkfifo", p).Run(); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	row := models.DiskWeight{Path: p, Name: "item", Format: "gguf", Bytes: 1 << 30}
	results := make(chan models.ModelSpec, 1)
	go func() {
		spec, _ := resolveModelSpec(p, &models.ClusterSnapshot{Nodes: []models.NodeFacts{{DiskWeights: []models.DiskWeight{row}}}})
		results <- spec
	}()
	select {
	case spec := <-results:
		if spec.Memory.WeightSizeMB != 1024 {
			t.Errorf("expected inventory size, got %+v", spec)
		}
	case <-time.After(2 * time.Second):
		// Unblock an accidental read on the regression path.
		if f, err := os.OpenFile(p, os.O_RDWR, 0); err == nil {
			_ = f.Close()
		}
		t.Fatal("blocked on local pipe")
	}
}

func TestNativeConflictingSizes(t *testing.T) {
	row := models.DiskWeight{Path: "/weights/item.gguf", Name: "item", Format: "gguf", Bytes: 1 << 30}
	small := nativeTestNode("small", "/weights", row)
	small.ResidentModels = []models.ResidentModel{{Port: 12345}}
	row.Bytes = 12 << 30
	large := nativeTestNode("large", "/weights", row)
	for _, order := range [][]models.NodeFacts{{small, large}, {large, small}} {
		snap := &models.ClusterSnapshot{Nodes: order}
		observeModelNodes(snap)
		for _, q := range []string{row.Path, row.Name, "item.gguf"} {
			if s, err := resolveModelSpec(q, snap); err == nil || !strings.Contains(err.Error(), "conflicting native") {
				t.Errorf("expected conflict for %q, got %+v %v", q, s, err)
			}
		}
	}
}

func TestNativeExactPathBeforeResidentName(t *testing.T) {
	const key = "team/fixture:latest"
	row := models.DiskWeight{Path: key, Name: "fixture", Format: "gguf", Bytes: 1 << 30}
	n := nativeTestNode("native", "/weights", row)
	n.ResidentModels = []models.ResidentModel{{Name: key, Runtime: "ollama", WeightSizeMB: 4096}}
	s, err := resolveModelSpec(key, &models.ClusterSnapshot{Nodes: []models.NodeFacts{n}})
	if err != nil || s.WeightsPath != key || s.Format != models.ModelFormatGGUF || s.Memory.WeightSizeMB != 1024 {
		t.Fatalf("exact inventory lost: %+v %v", s, err)
	}
}

func TestNativeFormatConflictUsesSpecDefaults(t *testing.T) {
	row := models.DiskWeight{Path: "/weights/item.gguf", Name: "item", Bytes: 1 << 30}
	original := nativeTestNode("default", "/weights", row)
	for _, format := range []string{"GGUF", "safetensors"} {
		row.Format = format
		explicit := nativeTestNode("explicit", "/weights", row)
		for _, order := range [][]models.NodeFacts{{original, explicit}, {explicit, original}} {
			s, err := resolveModelSpec(row.Path, &models.ClusterSnapshot{Nodes: order})
			if format == "GGUF" && (err != nil || s.Format != models.ModelFormatGGUF) {
				t.Errorf("lost GGUF default: %+v %v", s, err)
			}
			if format == "safetensors" && (err == nil || !strings.Contains(err.Error(), "conflicting native")) {
				t.Errorf("conflicting formats accepted: %+v %v", s, err)
			}
		}
	}
}

func TestNativeResidentBeforeNameFallbacks(t *testing.T) {
	const name = "sample:latest"
	resident := nativeTestNode("resident", "/weights")
	resident.ResidentModels = []models.ResidentModel{{Name: name, Runtime: models.EngineOllama, WeightSizeMB: 1024}}
	for _, row := range []models.DiskWeight{
		{Name: name, Path: "/weights/archive/latest", Source: "ollama-manifest", Format: "ollama", Bytes: 411},
		{Name: "other", Path: "/weights/other/" + name, Format: "gguf", Bytes: 2 << 30},
		{Name: name, Path: "/weights/other.gguf", Format: "gguf", Bytes: 2 << 30},
	} {
		disk := nativeTestNode("disk", "/weights", row)
		for _, nodes := range [][]models.NodeFacts{{resident, disk}, {disk, resident}} {
			s, err := resolveModelSpec(name, &models.ClusterSnapshot{Nodes: nodes})
			if err != nil || s.ID != models.ModelSpecID(name, models.ModelFormatOllama, 1024) ||
				s.Memory.WeightSizeMB != 1024 || s.Source != "resident-model" || s.WeightsPath != "" {
				t.Errorf("lost resident to %q: %+v, %v", row.Path, s, err)
			}
		}
	}
}

func TestNativeAmbiguousResidentName(t *testing.T) {
	for _, name := range []string{"sample:latest", "team/sample:latest"} {
		a := nativeTestNode("one", "/weights")
		b := nativeTestNode("two", "/weights")
		a.ResidentModels = []models.ResidentModel{{Name: name, Runtime: models.EngineOllama}}
		b.ResidentModels = []models.ResidentModel{{Name: name, Runtime: models.EngineLlamaCpp}}
		for _, nodes := range [][]models.NodeFacts{{a, b}, {b, a}} {
			if s, err := resolveModelSpec(name, &models.ClusterSnapshot{Nodes: nodes}); err == nil || !strings.Contains(err.Error(), "ambiguous resident") {
				t.Errorf("expected explicit input requirement, got %+v, %v", s, err)
			}
		}
	}
}

func TestNativeEngineRestrictions(t *testing.T) {
	snap := testSnap()
	stubModelSnapshot(t, snap)
	stubModelConfig(t, &config.Config{Nodes: []config.NodeConfig{{Name: "storage"}}})
	for _, tc := range []struct {
		name    string
		engines []string
		allowed bool
	}{
		{"exclusive", []string{models.EngineOllama}, false},
		{"empty", []string{}, false},
		{"mixed", []string{models.EngineOllama, models.EngineLlamaCpp}, true},
		{"omitted", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := models.ModelSpecFromPath("/mnt/models/sample.gguf", 1<<30)
			spec.SupportedEngines = tc.engines
			node := snap.Nodes[0]
			direct := models.NewPlanProfile(node, spec, 12345, "")
			direct.PortSource = models.PortSourceExplicit
			start, err := modellife.PlanStartProfile(node, direct)
			if (err == nil) != tc.allowed || (len(start.Argv) != 0) != tc.allowed {
				t.Errorf("direct profile argv %q, error %v", start.Argv, err)
			}
			// Feed the emitted spec back into the CLI. Both encodings must
			// distinguish a missing list from an explicit empty list.
			for _, format := range []string{"json", "yaml"} {
				t.Run(format, func(t *testing.T) {
					dir := t.TempDir()
					input := filepath.Join(dir, "spec.json")
					data, err := json.Marshal(spec)
					if err != nil {
						t.Fatal(err)
					}
					if bytes.Contains(data, []byte("supported_engines")) != (tc.engines != nil) {
						t.Fatalf("lost engine list presence: %s", data)
					}
					for round := 0; round < 2; round++ {
						out := filepath.Join(t.TempDir(), "profile.json")
						if err := os.WriteFile(input, data, 0600); err != nil {
							t.Fatal(err)
						}
						cmd := modelPlanCmd()
						var buf bytes.Buffer
						cmd.SetOut(&buf)
						cmd.SetErr(&bytes.Buffer{})
						cmd.SetArgs([]string{input, "--port", "12345", "--format", format, "--write-profile", out})
						planErr := cmd.Execute()
						_, fileErr := os.Stat(out)
						if (planErr == nil) != tc.allowed || (fileErr == nil) != tc.allowed || (!tc.allowed && !os.IsNotExist(fileErr)) {
							t.Fatalf("round %d: plan=%v profile=%v", round, planErr, fileErr)
						}
						var doc map[string]any
						if format == "json" {
							if err := json.Unmarshal(buf.Bytes(), &doc); err != nil {
								t.Fatal(err)
							}
							data, err = json.Marshal(doc["spec"])
						} else {
							if err := yaml.Unmarshal(buf.Bytes(), &doc); err != nil {
								t.Fatal(err)
							}
							data, err = yaml.Marshal(doc["spec"])
						}
						if err != nil || bytes.Contains(data, []byte("supported_engines")) != (tc.engines != nil) {
							t.Fatalf("round %d: %s, %v", round, data, err)
						}
						if !tc.allowed {
							continue
						}
						c := modelStartCmd()
						c.SetOut(&bytes.Buffer{})
						if err := c.Flags().Set("from-plan", out); err != nil {
							t.Fatal(err)
						}
						r := &fakeModelRunner{startErr: os.ErrInvalid}
						if err := runModelStart(t.Context(), c, "", "", 0, r); err == nil || len(r.started) != 1 || len(r.started[0]) < 3 || r.started[0][2] != spec.WeightsPath {
							t.Fatalf("round %d: %v, argv %q", round, err, r.started)
						}
					}
				})
			}
		})
	}
}

func TestNativeSpecPathSeparateFromWeights(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(dir, "child"))
	stubModelSnapshot(t, testSnap())
	for _, tc := range []struct {
		weights, engines string
		allowed          bool
	}{
		{"/mnt/models/sample.gguf", "[llama.cpp]", true},
		{"/mnt/models/alias/../sample.gguf", "[llama.cpp]", false},
		{"/mnt/models/sample.gguf", "[]", false},
	} {
		const file = "../model.yaml"
		spec := "schema: axis.model-spec/v1\nid: example\nname: sample\nformat: gguf\nmemory:\n  weight_size_mb: 128\nweights_path: " + tc.weights + "\nsupported_engines: " + tc.engines + "\n"
		if err := os.WriteFile(file, []byte(spec), 0600); err != nil {
			t.Fatal(err)
		}
		c := modelPlanCmd()
		var buf bytes.Buffer
		c.SetOut(&buf)
		c.SetErr(&buf)
		output := filepath.Join(t.TempDir(), "profile.json")
		c.SetArgs([]string{file, "--port", "12345", "--write-profile", output})
		err := c.Execute()
		data, readErr := os.ReadFile(output)
		if tc.allowed {
			profile, parseErr := models.LoadModelRunProfile(data)
			if err != nil || readErr != nil || parseErr != nil || profile.WeightsPath != tc.weights {
				t.Fatalf("lost spec under parent directory: %v %v %v, %s", err, readErr, parseErr, buf.String())
			}
		} else if err == nil || !os.IsNotExist(readErr) {
			t.Errorf("saved invalid profile for %+v: %v %v", tc, err, readErr)
		}
	}
}

func TestNativeBinaryWeightsSkipSpecRead(t *testing.T) {
	for _, header := range []string{"GGUF\x03\x00\x00\x00", "\x48\x00\x00\x00\x00\x00\x00\x00", "\xff\xfe\x00\x00\x00\x00\x00\x00{"} {
		r := strings.NewReader(header + strings.Repeat("x", 16384))
		if data, err := readSpecContent(r); err != nil || data != nil || r.Len() == 0 {
			t.Fatalf("read binary weights as a spec: %d bytes remaining, error %v", r.Len(), err)
		}
	}
	text := "GGUF: text field\nname: sample\n"
	if data, err := readSpecContent(strings.NewReader(text)); err != nil || string(data) != text {
		t.Fatalf("text spec lost: %q %v", data, err)
	}
}

func TestNativeInvalidOverrideBeforeProfileRead(t *testing.T) {
	for _, weights := range []string{"/weights/a/../b.gguf", "/weights/b.gguf ", ""} {
		c := modelStartCmd()
		if err := c.Flags().Set("from-plan", filepath.Join(t.TempDir(), "missing")); err != nil {
			t.Fatal(err)
		}
		if err := c.Flags().Set("weights", weights); err != nil {
			t.Fatal(err)
		}
		if _, err := profileForModelStart(c, "", weights, 0); err == nil || !strings.Contains(err.Error(), "weights path") {
			t.Errorf("%q should fail before reading the profile, got %v", weights, err)
		}
	}
}

func TestNativeInventoryDoesNotExportLossyPath(t *testing.T) {
	snap := testSnap()
	snap.Nodes[0].DiskWeights = []models.DiskWeight{{Name: "fixture", Path: "/weights/bad-\xff/a.gguf", Bytes: 1 << 30, Format: "gguf"}}
	wire, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	var cache models.ClusterSnapshot
	if err := json.Unmarshal(wire, &cache); err != nil {
		t.Fatal(err)
	}
	for _, current := range []*models.ClusterSnapshot{snap, &cache} {
		if s, err := resolveModelSpec("fixture", current); err == nil {
			t.Errorf("exported invalid path %q", s.WeightsPath)
		}
	}
}

func TestNativeRestrictionSurvivesDocumentPrefix(t *testing.T) {
	file := filepath.Join(t.TempDir(), "model")
	for _, prefix := range []string{"", "\ufeff", "\n\ufeff", "\ufeff\ufeff", "---\n", "# exported\n", "\ufeff---\n"} {
		for _, fields := range []string{`"supported_engines":null`, `"SUPPORTED_ENGINES":[]`, `"SUPPORTED_ENGINES":[],"supported_engines":["llama.cpp"]`, `"supported_engines":[]`} {
			data := prefix + `{"schema":"axis.model-spec/v1","id":"sample","name":"sample","format":"gguf","memory":{"weight_size_mb":1},"weights_path":"/weights/sample.gguf",` + fields + "}"
			if err := os.WriteFile(file, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			s, err := resolveModelSpec(file, nil)
			if err == nil && s.CheckNativeWeights() == nil {
				t.Errorf("lost restriction in %q %s", prefix, fields)
			}
		}
	}
}

func TestNativeSerializationNeverSubstitutesPath(t *testing.T) {
	for _, suffix := range []string{"\xff", "\ufffd"} {
		p := "/weights/item-" + suffix + ".gguf"
		for _, value := range []any{models.ModelSpecFromPath(p, 1<<30), models.ModelRunProfile{WeightsPath: p}} {
			data, err := json.Marshal(value)
			if suffix == "\xff" && err == nil {
				t.Errorf("lossy %T export: %q", value, data)
			}
			if suffix == "\ufffd" && (err != nil || !bytes.Contains(data, []byte(p))) {
				t.Errorf("lost real Unicode filename in %T: %v", value, err)
			}
		}
	}
}

func TestNativeCheckAfterEngineOverride(t *testing.T) {
	for flag, value := range map[string]string{"ollama-model": "demo:latest", "mlx-model": "/weights/demo"} {
		p := models.ModelRunProfile{Schema: models.ModelRunSchema, Node: "target", Engine: models.EngineLlamaCpp,
			WeightsPath: "/weights/.ollama/models/manifests/registry.example/library/demo/latest",
			BindHost:    "127.0.0.1", Port: 12345, PortSource: models.PortSourceExplicit}
		c := modelStartCmd()
		if err := c.Flags().Set("from-plan", writeProfile(t, p)); err != nil {
			t.Fatal(err)
		}
		if err := c.Flags().Set(flag, value); err != nil {
			t.Fatal(err)
		}
		result, err := profileForModelStart(c, "", "", 0)
		if err != nil || result.Validate() != nil || result.WeightsPath != "" || result.Engine == models.EngineLlamaCpp {
			t.Errorf("failed %s override: %v %v", flag, err, result.Validate())
		}
	}
}

func TestNativeDecodeNeverSubstitutesPath(t *testing.T) {
	for _, input := range []string{"\xff", `\udfff`, `\ud811`, `a","WEIGHTS_PATH":"b`} {
		data := []byte(`{"weights_path":"` + input + `"}`)
		for _, dst := range []any{&models.ModelSpec{}, &models.ModelRunProfile{}} {
			if err := json.Unmarshal(data, dst); err == nil {
				t.Errorf("ambiguous %T accepted %q", dst, data)
			}
		}
	}
}

func TestNativeSpecYAMLReferences(t *testing.T) {
	file := filepath.Join(t.TempDir(), "spec.yaml")
	for _, engines := range []string{"[llama.cpp]", "[]"} {
		data := "defaults: &defaults\n  weights_path: /weights/a.gguf\n  supported_engines: &engines " + engines + "\n" +
			"<<: *defaults\nschema: axis.model-spec/v1\nid: demo\nname: demo\nformat: gguf\n" +
			"memory:\n  weight_size_mb: 128\nsupported_engines: *engines\n"
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		s, err := resolveModelSpec(file, nil)
		if err != nil || s.WeightsPath != "/weights/a.gguf" || (s.CheckNativeWeights() == nil) != (engines != "[]") {
			t.Errorf("YAML references changed the model or engine list for %s: %v", engines, err)
		}
	}
}

func TestNativeCollectedManifestNames(t *testing.T) {
	row := models.DiskWeight{Path: "/archive/.ollama/models/manifests/registry.example/team/fixture/latest", Name: "fixture:latest", Bytes: 123, Format: "ollama", Source: "ollama-manifest", Kind: "model"}
	checkCollectedNames(t, row, "team/fixture")
	row.Path = "/archive/.ollama/models/manifests/registry.example/team/fixture"
	row.Name = "team:fixture"
	checkCollectedNames(t, row, "team/fixture")
	row.Path = "/archive/.ollama/models/manifests/registry.example/library/fixture"
	row.Name = "fixture"
	checkCollectedNames(t, row, "library/fixture")
	row.Path = "/archive/.ollama/models/manifests/registry.example/team/library/latest"
	row.Name = "latest"
	checkCollectedNames(t, row, "team/library")
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", "/weights", row)}}
	observeModelNodes(snap)
	stubModelSnapshot(t, snap)
	profile := filepath.Join(t.TempDir(), "launch.json")
	cmd := modelPlanCmd()
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"team/library:latest", "--port", "12345", "--write-profile", profile})
	if err := cmd.Execute(); err == nil {
		t.Error("archived model accepted")
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Errorf("unexpected archive profile: %v", err)
	}
}

func checkCollectedNames(t *testing.T, row models.DiskWeight, qualified string) {
	t.Helper()
	short := filepath.Base(qualified)
	for _, input := range []string{short + ":latest", short, qualified + ":latest", qualified, "registry.example/" + qualified + ":latest", "registry.example/" + qualified} {
		worker := nativeTestNode("worker", "/weights", row)
		snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{worker}}
		observeModelNodes(snap)
		s, err := resolveModelSpec(input, snap)
		if err != nil || s.WeightsPath != row.Path || s.CheckNativeWeights() == nil {
			t.Errorf("lost collected label %q: %+v %v", input, s, err)
			continue
		}
		plan, err := modelplan.PlanSingleNode(snap, s, 12345)
		if err != nil || plan.Selected != nil || len(plan.Candidates) != 0 {
			t.Errorf("ranked archive %q: %+v %v", input, plan, err)
		}
		exact := models.DiskWeight{Path: input, Name: "native", Format: "gguf", Bytes: 1 << 30}
		snap.Nodes[0].DiskWeights = append(snap.Nodes[0].DiskWeights, exact)
		s, err = resolveModelSpec(input, snap)
		if err != nil || s.WeightsPath != input || s.CheckNativeWeights() != nil {
			t.Errorf("lost exact native file %q: %+v %v", input, s, err)
		}
	}
}

func TestNativeNameTiesNeedAPath(t *testing.T) {
	a := nativeTestNode("a", "/weights", models.DiskWeight{Name: "sample", Path: "/weights/a/sample.gguf", Format: "gguf", Bytes: 1 << 30})
	b := nativeTestNode("b", "/weights", models.DiskWeight{Name: "sample", Path: "/weights/b/sample.gguf", Format: "gguf", Bytes: 12 << 30})
	for _, nodes := range [][]models.NodeFacts{{a, b}, {b, a}} {
		snap := &models.ClusterSnapshot{Nodes: nodes}
		for _, in := range []string{"sample", "sample.gguf"} {
			if _, err := resolveModelSpec(in, snap); err == nil || !strings.Contains(err.Error(), "ambiguous") {
				t.Errorf("chose one of two native paths for %q: %v", in, err)
			}
		}
		const exact = "/weights/a/sample.gguf"
		if s, err := resolveModelSpec(exact, snap); err != nil || s.WeightsPath != exact || s.Memory.WeightSizeMB != 1024 {
			t.Errorf("explicit path failed: %+v %v", s, err)
		}
	}
}

func TestNativeArchiveAndWideText(t *testing.T) {
	file := filepath.Join(t.TempDir(), "model.gguf")
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", filepath.Dir(file),
		models.DiskWeight{Name: "model", Path: file, Bytes: 1 << 30, Format: "gguf"})}}
	for _, member := range []string{"metadata.json", "fixture:latest/metadata.json", "registry.example:5000/team/fixture/latest", "[files]/{metadata}.json"} {
		var archive bytes.Buffer
		writer := tar.NewWriter(&archive)
		payload := `{"schemaVersion":2}`
		if err := writer.WriteHeader(&tar.Header{Name: member, Mode: 0600, Size: int64(len(payload)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, archive.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if spec, err := resolveModelSpec(file, snap); err != nil || spec.Memory.WeightSizeMB != 1024 {
			t.Fatalf("local tar blocked exact inventory: %+v, %v", spec, err)
		}
	}
	for _, stamp := range []int64{0, 0x6759403a} {
		var archive bytes.Buffer
		writer := gzip.NewWriter(&archive)
		writer.Name = "metadata.json"
		writer.ModTime = time.Unix(stamp, 0)
		if _, err := writer.Write([]byte("{}")); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, archive.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if spec, err := resolveModelSpec(file, snap); err != nil || spec.Memory.WeightSizeMB != 1024 {
			t.Fatalf("gzip timestamp %d blocked inventory: %+v, %v", stamp, spec, err)
		}
	}
	// NULs in UTF-16 must not turn a spec into a file request.
	for _, prefix := range []string{"", " ", "\n", "\t\xef\xbb\xbf \n", "\u00a0"} {
		for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
			for _, suffix := range []string{"[]\n", "["} {
				wide := order.AppendUint16([]byte(prefix), 0xfeff)
				// With one leading space this comment puts two NULs and
				// an opening brace at the end of the binary length field.
				for _, c := range "#Ā{\nid: demo\nname: demo\nformat: gguf\nmemory: {weight_size_mb: 1}\nweights_path: /weights/model.gguf\nsupported_engines: " + suffix {
					wide = order.AppendUint16(wide, uint16(c))
				}
				if err := os.WriteFile(file, wide, 0600); err != nil {
					t.Fatal(err)
				}
				spec, err := resolveModelSpec(file, snap)
				if suffix == "[" {
					if err == nil {
						t.Errorf("accepted truncated %s spec", order)
					}
				} else if err != nil || spec.SupportedEngines == nil || spec.CheckNativeWeights() == nil {
					t.Errorf("%s lost explicit engine restriction: %+v, %v", order, spec, err)
				}
			}
		}
	}
}

func TestNativeLocalDocumentIdentity(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sample.gguf")
	row := models.DiskWeight{Name: "sample", Path: file, Format: "gguf", Bytes: 1 << 30}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", dir, row)}}
	for _, doc := range []string{`{"id":17,"schemaVersion":2,"layers":[]}`, `{"source":{"type":"archive"},"memory":1}`, "schema: archive/v1\nformat: {version: 1}\n", "FORMAT: {version: 1}\nSOURCE: {type: archive}\n",
		`{"schemaVersion":2,"labels":{"Id":1,"id":2}}`, "id: 12\n---\narchive: 1\n",
		"? [one, two]\n: archive\nid: 2\n", "# archive\n\x00\x01{\xff\n",
		"- id: 42\n  name: archive\n  weights_path: reference\n"} {
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if s, err := resolveModelSpec(file, snap); err != nil || s.Memory.WeightSizeMB != 1024 || s.WeightsPath != file {
			t.Errorf("archive %q suppressed exact inventory: %+v %v", doc, s, err)
		}
	}
	for _, doc := range []string{`{"schema":"axis.model-spec/v1","id":17}`, `{"id":17,"weights_path":"/weights/a"}`, `{"id":17,"supported_engines":[]}`, "schema: axis.model-spec/v1\nformat: {version: 1}\n", "supported_engines: []\nformat: {version: 1}\n",
		"? [one, two]\n: archive\nsupported_engines: []\n",
		"? [one, two]\n: archive\ndefaults: &base {supported_engines: []}\n<<: *base\n"} {
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveModelSpec(file, snap); err == nil {
			t.Errorf("malformed spec ignored: %q", doc)
		}
	}
}

func TestNativeRejectsDirectorySuffixes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.gguf")
	node := nativeTestNode("worker", dir, models.DiskWeight{Path: path, Name: "a", Format: "gguf", Bytes: 1 << 30})
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{node}}
	for _, suffix := range []string{"/", "/."} {
		input := path + suffix
		if _, err := resolveModelSpec(input, snap); err == nil {
			t.Errorf("cleaned directory path %q", input)
		}
		profile := models.ModelRunProfile{WeightsPath: input, Port: 12345, PortSource: models.PortSourceExplicit}
		if p, err := modellife.PlanStartProfile(node, profile); err == nil || len(p.Argv) != 0 {
			t.Errorf("changed path %q: %v %v", input, p.Argv, err)
		}
	}
	if s, err := resolveModelSpec(dir+"//./a.gguf", snap); err != nil || s.WeightsPath != path {
		t.Errorf("interior separators: %+v %v", s, err)
	}
}

func TestNativeSavedProfileRequiresRegularFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "profile")
	if err := exec.Command("mkfifo", f).Run(); err != nil {
		t.Skip(err)
	}
	for _, weights := range []string{"", "/weights/sample.gguf"} {
		c := modelStartCmd()
		if err := c.Flags().Set("from-plan", f); err != nil {
			t.Fatal(err)
		}
		if weights != "" {
			if err := c.Flags().Set("weights", weights); err != nil {
				t.Fatal(err)
			}
		}
		done := make(chan error, 1)
		go func() { _, err := profileForModelStart(c, "", weights, 0); done <- err }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "regular file") {
				t.Errorf("pipe accepted or unclear error: %v", err)
			}
		case <-time.After(2 * time.Second):
			if w, err := os.OpenFile(f, os.O_RDWR, 0); err == nil {
				_ = w.Close()
			}
			t.Fatal("opening a saved profile blocked on a pipe")
		}
	}
}

func TestNativePartialDeclarationNeverBecomesAFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "item")
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", dir, models.DiskWeight{Path: file, Name: "item", Format: "gguf", Bytes: 1 << 30})}}
	for _, doc := range []string{`{"schema":"axis.model-spec/v1","supported_engines":[],`, "schema: axis.model-spec/v1\nsupported_engines: []\nid: [", `{"source":"ollama-manifest"}`, `{"format":"ollama"}`, "format: Ollama\n", "source: ollama-manifest\n",
		"format: !!binary b2xsYW1h\n", "source: !!binary b2xsYW1hLW1hbmlmZXN0\n",
		`{"id":"item","name":"demo","format":"gguf","memory":{"weight_size_mb":1}`,
		`{"supported\u005fengines":[],`, `{"source":" ollama-manifest ",`,
		"id: item\nname: demo\nformat: gguf\nmemory: [", "id: 12\n---\nschema: axis.model-spec/v1\nsupported_engines: []\n"} {
		if err := os.WriteFile(file, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if s, err := resolveModelSpec(file, snap); err == nil && s.CheckNativeWeights() == nil {
			t.Errorf("inferred file for %q", doc)
		}
	}
}

func TestNativeImplicitResidentTag(t *testing.T) {
	for _, input := range []string{"case", "team/case", "registry.example:5000/team/case"} {
		node := nativeTestNode("worker", "/weights", models.DiskWeight{Name: input, Path: "/weights/case.gguf", Format: "gguf", Bytes: 1 << 30})
		res := models.ResidentModel{Name: input + ":latest", Runtime: models.EngineOllama, WeightSizeMB: 2048}
		node.ResidentModels = []models.ResidentModel{res}
		snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{node}}
		if s, err := resolveModelSpec(input, snap); err != nil || s.Name != res.Name || s.Format != models.ModelFormatOllama {
			t.Errorf("lost %s: %+v %v", res.Name, s, err)
		}
		if s, err := resolveModelSpec(input+":other", snap); err == nil && s.Name == res.Name {
			t.Error("different tag matched")
		}
		res.WeightSizeMB++
		snap.Nodes[0].ResidentModels = append(snap.Nodes[0].ResidentModels, res)
		if _, err := resolveModelSpec(input, snap); err == nil {
			t.Errorf("ambiguous %q accepted", input)
		}
	}
}

func TestNativeExplicitSpecTargetConflict(t *testing.T) {
	row := models.DiskWeight{Path: "/weights/model.gguf", Name: "sample", Format: "gguf", Bytes: 1 << 30}
	spec := models.ModelSpecFromDiskWeight(row)
	spec.Memory.WeightSizeMB = 512 // Memory estimates cannot identify a file.
	good := nativeTestNode("b-match", "/weights", row)
	for _, conflict := range []string{"safetensors", "gguf"} {
		other := row
		other.Format = conflict
		if conflict == "gguf" {
			other.Bytes = 8 << 30
		}
		bad := nativeTestNode("a-other", "/weights", other)
		bad.Resources.RAMFreeMB += 1024
		for _, nodes := range [][]models.NodeFacts{{good, bad}, {bad, good}} {
			plan, err := modelplan.PlanSingleNode(&models.ClusterSnapshot{Nodes: nodes}, spec, 12345)
			if err != nil {
				t.Fatal(err)
			}
			if conflict == "gguf" {
				if plan.Selected != nil || len(plan.Candidates) > 0 {
					t.Error("ambiguous sizes ranked as identical")
				}
				continue
			}
			if plan.Selected == nil || plan.Selected.Node != good.Name || len(plan.Candidates) != 1 {
				t.Fatalf("conflicting format ranked: %+v", plan)
			}
			profile := *plan.Selected
			profile.Node = bad.Name
			profile.PortSource = models.PortSourceExplicit
			if start, err := modellife.PlanStartProfile(bad, profile); err == nil || len(start.Argv) > 0 {
				t.Errorf("conflicting target allowed: %v %v", start.Argv, err)
			}
		}
	}
}

func TestNativeExpiryDoesNotBlockCurrentTarget(t *testing.T) {
	row := models.DiskWeight{Path: "/weights/item.gguf", Name: "item", Format: "gguf", Bytes: 1 << 30}
	good := nativeTestNode("good", "/weights", row)
	spec := models.ModelSpecFromDiskWeight(row)
	row.Bytes = 2 << 30
	old := nativeTestNode("old", "/weights", row)
	snap := &models.ClusterSnapshot{Timestamp: time.Now(), Nodes: []models.NodeFacts{good, old}}
	observeModelNodes(snap)
	if plan, err := modelplan.PlanSingleNode(snap, spec, 12345); err != nil || plan.Selected != nil {
		t.Fatalf("two current sizes must conflict: %v %+v", err, plan.Selected)
	}
	expired := time.Now().Add(-models.RuntimeMaxAge - time.Second)
	snap.Nodes[1].RuntimeEvidence.ObservedAt = expired
	snap.Nodes[1].CollectedAt = expired
	snap.Nodes[1].ResidentModels = []models.ResidentModel{{Name: "item", Runtime: models.EngineOllama}}
	for _, input := range []string{row.Path, row.Name} {
		s, err := resolveModelSpec(input, snap)
		if err != nil || s.WeightsPath != row.Path || s.Memory.WeightSizeMB != 1024 {
			t.Errorf("expired lookup: %v %+v", err, s)
		}
	}
	plan, err := modelplan.PlanSingleNode(snap, spec, 12345)
	if err != nil || plan.BestCandidate != "good" || len(snap.Nodes[1].DiskWeights) != 1 {
		t.Fatalf("expired row changed placement or snapshot: %v %+v", err, plan)
	}
}

func TestNativeUnreadableSpecNeverBecomesWeights(t *testing.T) {
	if _, err := readSpecContent(iotest.ErrReader(os.ErrPermission)); !os.IsPermission(err) {
		t.Fatalf("lost read error: %v", err)
	}
	file := filepath.Join(t.TempDir(), "spec")
	if err := os.WriteFile(file, []byte("supported_engines: []\n"), 0000); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(file); err == nil && len(data) > 0 {
		t.Skip("caller can read files with mode 0000")
	}
	row := models.DiskWeight{Path: file, Name: "other", Format: "gguf", Bytes: 1 << 30}
	snap := &models.ClusterSnapshot{Nodes: []models.NodeFacts{nativeTestNode("worker", filepath.Dir(file), row)}}
	for _, inventory := range []*models.ClusterSnapshot{nil, snap} {
		if _, err := resolveModelSpec(file, inventory); err == nil {
			t.Error("unreadable spec treated as weights")
		}
	}
}

func TestNativeEngineListItems(t *testing.T) {
	const yamlPrefix = "id: demo\nname: demo\nformat: gguf\nmemory: {weight_size_mb: 1}\nengine: &alias null\nsupported_engines: "
	for _, input := range []string{
		`{"id":"demo","name":"demo","format":"gguf","memory":{"weight_size_mb":1},"supported_engines":[null,"llama.cpp"]}`,
		yamlPrefix + "[null, llama.cpp]", yamlPrefix + "[*alias, llama.cpp]",
		yamlPrefix + "[17, llama.cpp]", yamlPrefix + "[true, llama.cpp]",
	} {
		var spec models.ModelSpec
		if _, err := decodeModelDocument([]byte(input), &spec); err == nil {
			t.Errorf("accepted non-string engine in %q", input)
		}
	}
	var spec models.ModelSpec
	declared, err := decodeModelDocument([]byte(yamlPrefix+"[&name llama.cpp, *name]"), &spec)
	if err != nil || !declared || len(spec.SupportedEngines) != 2 || spec.SupportedEngines[1] != models.EngineLlamaCpp {
		t.Errorf("valid alias: %+v, %v", spec.SupportedEngines, err)
	}
}
