package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/manageddeploy"
	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

func TestEngineIntentRootUsesOneStateFreePublication(t *testing.T) {
	root := shortSocketDir(t)
	t.Setenv(persist.AxisHomeEnv, root)
	t.Setenv("AXIS_API_TOKEN", "fixture-existing-token")
	t.Setenv("AXIS_CORTEX_URL", "https://cortex.example.invalid/mcp")
	path, snapshot := rootEngineIntentFixture(t, root)
	writeIntentFixture(t, filepath.Join(root, "nodes.yaml"), []byte("nodes:\n  - name: fixture\n    hostname: node.example.invalid\n    ssh_user: fixture\nwebhooks: [invalid-tripwire]\n"))
	writeIntentFixture(t, filepath.Join(root, "state.json"), []byte("{invalid"))

	var mu sync.Mutex
	var requests []string
	startEngineIntentSocket(t, root, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		requests = append(requests, req.URL.RequestURI())
		mu.Unlock()
		if req.Method != http.MethodGet || req.Header.Get("Authorization") != "Bearer fixture-existing-token" {
			t.Error("unexpected daemon request")
		}
		if req.URL.Path == "/snapshot" {
			_ = json.NewEncoder(w).Encode(snapshot)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"publication_id": snapshot.Publication.ID,
			"admission_digest": snapshot.Publication.Ledger.Admission.Digest})
	}))

	before := intentStateFiles(t, root)
	out, stderr, err := executePlannerRoot("model", "plan", "--intent", path)
	if err != nil || stderr != "" {
		t.Fatalf("stderr=%q err=%v", stderr, err)
	}
	var plan modelplan.EnginePlan
	if err := json.Unmarshal(out, &plan); err != nil || plan.Schema != modelplan.EnginePlanSchema || plan.Status != "qualified" ||
		plan.Selected == nil || plan.Selected.Profile.Accelerator != models.AcceleratorMetal || plan.Selected.Profile.Port != 8080 {
		t.Fatalf("plan = %s, %v", out, err)
	}
	mu.Lock()
	gotRequests := append([]string(nil), requests...)
	mu.Unlock()
	if !reflect.DeepEqual(gotRequests, []string{"/snapshot", "/snapshot/meta?intent=engine-selection"}) {
		t.Fatalf("daemon requests = %v", gotRequests)
	}
	if after := intentStateFiles(t, root); !reflect.DeepEqual(before, after) {
		t.Fatalf("planning changed private state: %v -> %v", before, after)
	}
	for _, object := range []any{plan, plan.Selected} {
		encoded, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := models.LoadModelRunProfile(encoded); err == nil {
			t.Fatal("legacy --from-plan accepted intent output")
		}
	}
	planPath, targetPath := filepath.Join(root, "plan.json"), filepath.Join(root, "target.json")
	writeIntentFixture(t, planPath, out)
	target := manageddeploy.Target{NodeID: plan.Selected.NodeID, UID: 1234, Supervisor: "launchd", Namespace: "fixture-managed",
		Bind: netip.MustParseAddr("192.0.2.8")}
	targetBytes, err := json.Marshal(target)
	if err != nil {
		t.Fatal(err)
	}
	writeIntentFixture(t, targetPath, targetBytes)
	before = intentStateFiles(t, root)
	manifestOutput, stderr, err := executePlannerRoot("model", "launch-manifest", "--plan", planPath, "--target", targetPath)
	var preview manageddeploy.ManifestPreview
	if err != nil || stderr != "" || json.Unmarshal(manifestOutput, &preview) != nil || preview.PlanID != plan.ID ||
		preview.Manifest.TotalContext != 1024 || preview.Manifest.Target != target || !strings.Contains(string(manifestOutput), "--parallel") {
		t.Fatalf("launch manifest = %s, %q, %v", manifestOutput, stderr, err)
	}
	mu.Lock()
	gotRequests = append([]string(nil), requests...)
	mu.Unlock()
	if after := intentStateFiles(t, root); !reflect.DeepEqual(before, after) || len(gotRequests) != 2 {
		t.Fatalf("offline launch preview changed state or contacted the daemon: %v, %v", after, gotRequests)
	}
}

func TestEngineIntentRootRefusesBeforeCreatingCredentials(t *testing.T) {
	root := shortSocketDir(t)
	t.Setenv(persist.AxisHomeEnv, root)
	t.Setenv("AXIS_API_TOKEN", "")
	path, _ := rootEngineIntentFixture(t, root)

	_, _, err := executePlannerRoot("model", "plan", "--intent", path)
	if ExitCode(err) != ExitErrIO {
		t.Fatalf("no existing credentials: got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "token")); !os.IsNotExist(err) {
		t.Fatalf("planner created daemon credentials: %v", err)
	}
	for _, flag := range []string{"--cache-addr=localhost:1", "--port=8080", "--live=false", "--write-profile=profile.json", "--format=text", "weights.gguf"} {
		_, _, err := executePlannerRoot("model", "plan", "--intent", path, flag)
		if ExitCode(err) != ExitErrGeneric {
			t.Fatalf("flag %q: want exit 1, got %v", flag, err)
		}
	}
	writeIntentFixture(t, path, []byte(`{"schema":"axis.model-intent/unknown"}`))
	_, _, err = executePlannerRoot("model", "plan", "--intent", path)
	if ExitCode(err) != ExitErrConfigLoad {
		t.Fatalf("invalid intent must be configuration error before daemon access: %v", err)
	}
}

func TestEngineIntentRootFailsClosedOnSnapshotMismatch(t *testing.T) {
	root := shortSocketDir(t)
	t.Setenv(persist.AxisHomeEnv, root)
	t.Setenv("AXIS_API_TOKEN", "fixture-token")
	intent, snapshot := rootEngineIntentFixture(t, root)
	startEngineIntentSocket(t, root, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/snapshot" {
			_ = json.NewEncoder(w).Encode(snapshot)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"publication_id": "changed", "admission_digest": snapshot.Publication.Ledger.Admission.Digest})
	}))
	out, _, err := executePlannerRoot("model", "plan", "--intent", intent)
	if ExitCode(err) != ExitErrIO || out != nil || !strings.Contains(err.Error(), "changed during read") {
		t.Fatalf("publication mismatch: stdout=%q err=%v", out, err)
	}
}

func executePlannerRoot(args ...string) ([]byte, string, error) {
	root := newRootCmd()
	var out, stderr bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&stderr)
	err := executeRoot(root, args)
	return out.Bytes(), stderr.String(), err
}

func startEngineIntentSocket(t *testing.T, root string, handler http.Handler) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(root, "axis.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
}

func rootEngineIntentFixture(t *testing.T, root string) (string, models.ClusterSnapshot) {
	t.Helper()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	digest := func(char string) string { return "sha256:" + strings.Repeat(char, 64) }
	now := time.Now().UTC().Add(-2 * time.Second)
	policy := modelplan.EnginePolicy{
		Revision: "fixture", HeadroomBasisPoints: new(int64(1000)), PublicationMaxAgeSeconds: 60,
		ReceiptMaxAgeSeconds: 60, DeviceMeasurementMaxAgeSeconds: 60, MaxTTFTMS: 500,
		MinDecodeTokensPerSec: 20, BenchmarkProtocolSHA256: digest("a"),
	}
	policyData, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(policyData)
	r := modelplan.ProfileReceipt{
		ID: "receipt", NodeID: "fixture-target", CapturedAt: now, ExpiresAt: now.Add(time.Minute),
		PolicyDigest: "sha256:" + hex.EncodeToString(hash[:]),
		Artifact:     modelplan.IntentArtifact{SHA256: digest("b"), Path: "/models/fixture.gguf", Bytes: 1024 * 1024, Volume: "/models"},
		Engine:       modelplan.IntentEngine{Name: "llama.cpp", Path: "/opt/llama-server", Version: "version: 1.1.1 (fixture build)", SHA256: digest("c")},
		Profile: modelplan.IntentLaunchProfile{
			ID: "metal", Accelerator: models.AcceleratorMetal, ContextPerSlot: 1024, Slots: 1, GPULayers: 99,
			Supervisor: "launchd", Port: 8080, BatchSize: 512, MicroBatchSize: 128,
		},
		Capabilities: []string{"chat"}, PeakRAMMB: 2048, KVCacheMB: 128, RuntimeScratchMB: 128,
		Performance: &modelplan.ProfilePerformance{BenchmarkProtocolSHA256: digest("a"), TTFTMS: 300, DecodeTokensPerSec: 50},
	}
	bundle, err := json.Marshal(modelplan.Evidence{Schema: modelplan.EngineEvidenceSchema, Policy: policy, Receipts: []modelplan.ProfileReceipt{r}})
	if err != nil {
		t.Fatal(err)
	}
	writeIntentFixture(t, filepath.Join(root, "engine-evidence.json"), bundle)
	intent, err := json.Marshal(modelplan.Intent{Schema: modelplan.ModelIntentSchema, ArtifactDigests: []string{digest("b")},
		ContextTokensPerRequest: 1024, RequiredCapabilities: []string{"chat"}, PolicyRevision: "fixture", ConcurrentRequests: 1})
	if err != nil {
		t.Fatal(err)
	}
	intentPath := filepath.Join(root, "intent.json")
	writeIntentFixture(t, intentPath, intent)
	commitments := map[string]models.NodeAdmissionCommitment{}
	admissionDigest, err := models.FingerprintAdmission(commitments)
	if err != nil {
		t.Fatal(err)
	}
	return intentPath, models.ClusterSnapshot{
		Publication: &models.PublicationEnvelope{
			ID: "fixture-snapshot", Source: "daemon-cache", AssembledAt: now,
			Facts: models.PublicationFactsEvidence{Available: true, ObservedAt: now},
			Ledger: models.PublicationLedgerEvidence{Available: true, Digest: digest("d"),
				Admission: &models.PublicationAdmission{Digest: admissionDigest, Nodes: commitments}},
		},
		Nodes: []models.NodeFacts{{
			Name: "fixture-node", Status: models.StatusComplete, OS: "darwin", CollectedAt: now,
			RuntimeEvidence: models.RuntimeEvidence{ObservedAt: now, Coverage: models.RuntimeObserved},
			Identity:        &models.NodeIdentity{StableID: "fixture-target"}, ReservationTargetID: "fixture-target",
			Resources: &models.Resources{RAMTotalMB: 16384, RAMFreeMB: 8192, MemoryTopology: models.MemoryTopologyUnified,
				Volumes: []models.Volume{{Mount: "/models", Kind: "local"}},
				GPUs:    []models.GPUInfo{{Vendor: "apple", Capabilities: []string{"metal"}}}},
			Tools: []models.ToolInfo{{
				Name: "llama-server", Path: r.Engine.Path, Version: "1.1.1",
				ResolvedPath: r.Engine.Path, VersionLine: r.Engine.Version,
			}},
			DiskWeights: []models.DiskWeight{{Path: r.Artifact.Path, Volume: "/models", Bytes: r.Artifact.Bytes, Format: "gguf"}},
		}},
	}
}

func writeIntentFixture(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
}

func intentStateFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	result := make(map[string]string)
	files, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil {
			t.Fatal(err)
		}
		sum := ""
		if info.Mode().IsRegular() {
			data, err := os.ReadFile(filepath.Join(root, file.Name()))
			if err != nil {
				t.Fatal(err)
			}
			sum = fmt.Sprintf("%x", sha256.Sum256(data))
		}
		result[file.Name()] = fmt.Sprintf("%s %s", info.Mode(), sum)
	}
	return result
}
