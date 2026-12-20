package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/modelplan"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/persist"
)

const comparisonExample = "testdata/model-comparison.json"
const comparisonClock = "2026-01-01T00:00:30Z"

func comparisonFixture(t *testing.T) modelplan.Comparison {
	t.Helper()
	data, err := os.ReadFile(comparisonExample)
	if err != nil {
		t.Fatal(err)
	}
	var in modelplan.Comparison
	if err := persist.DecodeStrictJSON(data, &in); err != nil {
		t.Fatal(err)
	}
	return in
}

func compareStdin(t *testing.T, in modelplan.Comparison, winner string) modelplan.ComparisonResult {
	t.Helper()
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var result modelplan.ComparisonResult
	for _, format := range []string{"json", "text"} {
		root := newRootCmd()
		var out, stderr bytes.Buffer
		root.SetIn(bytes.NewReader(data))
		root.SetOut(&out)
		root.SetErr(&stderr)
		err = executeRoot(root, []string{"model", "compare", "-", "--as-of", comparisonClock, "--format", format})
		if winner == "" {
			if err == nil || ExitCode(err) != ExitErrCommandFail {
				t.Fatalf("expected refusal, got %v", err)
			}
		} else if err != nil {
			t.Fatalf("%s: %v\n%s", format, err, out.String())
		}
		if stderr.Len() > 0 {
			t.Fatal(stderr.String())
		}
		if format == "json" {
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if !result.Replay || result.Winner != winner || result.Schema != modelplan.ComparisonResultSchema || len(result.Alternatives) != len(in.Candidates) {
				t.Fatalf("want %q: %s", winner, out.String())
			}
		} else {
			for _, item := range []string{result.Reason, result.Workload.ArtifactSHA256, winner} {
				if !strings.Contains(out.String(), item) {
					t.Fatalf("missing %q in %s", item, out.String())
				}
			}
			for _, a := range result.Alternatives {
				for _, item := range []string{a.ID, a.Status, a.Reason, a.Execution, a.Profile.Workers[0].EngineSHA256, a.Timing.Basis} {
					if !strings.Contains(out.String(), item) {
						t.Fatalf("missing %q in %s", item, out.String())
					}
				}
			}
		}
	}
	return result
}

func TestModelCompareOffline(t *testing.T) {
	home := t.TempDir()
	t.Setenv(persist.AxisHomeEnv, home)
	in := comparisonFixture(t)
	before := intentStateFiles(t, home)
	result := compareStdin(t, in, "local")
	if len(result.Alternatives[1].Budgets) != 2 || result.Alternatives[1].Execution != "benchmark-only" || result.Alternatives[1].Status != "eligible" {
		t.Fatal(result)
	}
	if !reflect.DeepEqual(before, intentStateFiles(t, home)) {
		t.Fatal("created state")
	}
	writeIntentFixture(t, filepath.Join(home, "state.json"), []byte(`{"version":0,"nodes":{}}`))
	writeIntentFixture(t, filepath.Join(home, "nodes.yaml"), []byte("invalid: ["))
	before = intentStateFiles(t, home)
	if err := os.Chmod(home, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(home, 0700)
	out, stderr, err := executePlannerRoot("model", "compare", comparisonExample, "--as-of", comparisonClock)
	if err != nil || stderr != "" || string(out) != comparisonText(result) {
		t.Fatalf("file replay: %v, %s\n%s", err, stderr, out)
	}
	in.AllowedModes = []string{"group"}
	in.Routes = nil
	compareStdin(t, in, "")
	if !reflect.DeepEqual(before, intentStateFiles(t, home)) {
		t.Fatal("changed migration-era files")
	}
}

func TestModelCompareInvalid(t *testing.T) {
	if _, _, err := executePlannerRoot("model", "compare", comparisonExample, "--as-of", "2026-01-02T00:00:30+24:00"); err == nil {
		t.Fatal("invalid offset normalized")
	}
	for _, input := range []string{"{", `{"schema":"one","Schema":"two"}`, `{"unknown":true}`, "{}{}", "{}", strings.Repeat(" ", (8<<20)+1)} {
		root := newRootCmd()
		root.SetIn(strings.NewReader(input))
		if executeRoot(root, []string{"model", "compare", "-"}) == nil {
			t.Fatal("invalid input accepted")
		}
	}
	for _, args := range [][]string{{comparisonExample, "--as-of", "bad"}, {comparisonExample, "--format", "yaml"}, {"."}, {"missing-file"}} {
		if _, _, err := executePlannerRoot(append([]string{"model", "compare"}, args...)...); err == nil {
			t.Fatal(args)
		}
	}
}

func TestModelCompareReplay(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output int64
		local, split  []float64
		want          string
	}{
		{"clear split", 128, 128, []float64{11, 12, 13}, []float64{7, 8, 9}, "split"},
		{"narrow split", 128, 128, []float64{9.95, 9.98, 10}, []float64{9.45, 9.46, 9.5}, "split"},
		{"overlap lower split median", 512, 64, []float64{7, 8, 9}, []float64{5, 6, 7.1}, "local"},
		{"overlap lower local median", 1024, 16, []float64{6, 7, 8}, []float64{7.5, 8, 9}, "local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := comparisonFixture(t)
			in.Workload.Input, in.Workload.Output = tc.input, tc.output
			add := func(p modelplan.Profile, values []float64) {
				for _, s := range values {
					in.Samples = append(in.Samples, modelplan.TimingSample{Protocol: "batch-v1", CapturedAt: in.Hosts[0].ObservedAt, Workload: in.Workload, Profile: p, ElapsedSeconds: &s})
				}
			}
			add(in.Candidates[0].Profile, tc.local)
			add(in.Candidates[1].Profile, tc.split)
			first := compareStdin(t, in, tc.want)
			if strings.HasPrefix(tc.name, "overlap") && !strings.Contains(first.Reason, "overlap") {
				t.Fatal(first.Reason)
			}
			slices.Reverse(in.Candidates)
			slices.Reverse(in.Samples)
			if again := compareStdin(t, in, tc.want); !reflect.DeepEqual(first, again) {
				t.Fatal("order changed result")
			}
		})
	}
}

func TestModelCompareAssistedAndGroup(t *testing.T) {
	in := comparisonFixture(t)
	in.Workload.Input, in.Workload.Output = 512, 64
	in.AllowedModes = []string{"assisted", "group"}
	h := &in.Hosts[0]
	h.OS, h.Topology = "linux", "standard"
	h.PSIFullAvg10 = new(float64)
	h.UnifiedOutstandingMiB = nil
	h.Engines[0].Backend = "cuda"
	h.Devices[0] = modelplan.DeviceObservation{ID: "sha256:" + strings.Repeat("e", 64), Backend: "cuda", Idle: new(true), Index: new(int), TotalMiB: new(int64(4096)), FreeMiB: new(int64(750)), OutstandingMiB: new(int64(0))}
	for i, c := range in.Candidates {
		p := &in.Candidates[i].Profile
		worker := &p.Workers[0]
		worker.Backend, worker.Device = "cuda", h.Devices[0].ID
		worker.VRAM = &modelplan.Demand{WeightsMiB: new(int64(256)), KVPerRequestMiB: new(int64(32)), WorkspaceMiB: new(int64(32)), HeadroomMiB: new(int64(128))}
		worker.RAM.WeightsMiB = new(int64(0))
		if c.ID == "local" {
			p.Mode = "assisted"
			worker.CPULayers, worker.AcceleratorLayers = new(int64(4)), new(int64(4))
			worker.RAM.WeightsMiB = new(int64(256))
		}
		in.Samples = append(in.Samples, modelplan.TimingSample{Protocol: "batch-v1", CapturedAt: h.ObservedAt, Workload: in.Workload, Profile: *p, PromptRate: new([]float64{320, 80}[i]), DecodeRate: new([]float64{16, 10}[i])})
	}
	r := compareStdin(t, in, "local")
	if r.Alternatives[0].Timing.Basis != "processing-only" || r.Alternatives[0].Timing.Median != 5.6 {
		t.Fatal(r)
	}
	in.Samples[0].DecodeRate = new(1.0)
	compareStdin(t, in, "split")
	in.Samples[0].DecodeRate = new(16.0)
	in.AllowedModes = []string{"group"}
	r = compareStdin(t, in, "split")
	if r.Alternatives[0].Status != "excluded" {
		t.Fatal("offload permitted")
	}
	in.Routes[0].Hop.Transport = "other"
	compareStdin(t, in, "")
}

type comparePipe func([]byte) (int, error)

func (read comparePipe) Read(b []byte) (int, error) { return read(b) }

func TestModelCompareEvaluatesAfterStdin(t *testing.T) {
	for _, expired := range []bool{false, true} {
		root := newRootCmd()
		var data *bytes.Reader
		var delivery time.Time
		root.SetIn(comparePipe(func(buf []byte) (int, error) {
			if data == nil {
				in := comparisonFixture(t)
				delivery = time.Now().UTC()
				stamp := delivery
				if expired {
					stamp = stamp.Add(-5*time.Minute - time.Nanosecond)
				}
				for i := range in.Hosts {
					in.Hosts[i].ObservedAt = stamp
					in.Hosts[i].LedgerAt = stamp
					in.Hosts[i].RuntimeEvidence = &models.RuntimeEvidence{Coverage: models.RuntimeObserved, ObservedAt: stamp}
				}
				in.Routes[0].ObservedAt = stamp
				encoded, err := json.Marshal(in)
				if err != nil {
					return 0, err
				}
				data = bytes.NewReader(encoded)
			}
			return data.Read(buf)
		}))
		var out bytes.Buffer
		root.SetOut(&out)
		err := executeRoot(root, []string{"model", "compare", "-", "--format", "json"})
		var r modelplan.ComparisonResult
		if json.Unmarshal(out.Bytes(), &r) != nil || r.AsOf.Before(delivery) || r.Replay || (err != nil) != expired || (r.Winner == "") != expired {
			t.Fatalf("expired %t at %v, got %v: %s", expired, delivery, err, out.String())
		}
	}
}

func TestModelCompareRequiresExplicitLayerAssignments(t *testing.T) {
	for _, field := range []string{"cpu_layers", "accelerator_layers"} {
		for _, missing := range []string{"null", "omitted"} {
			in := comparisonFixture(t)
			data, err := json.Marshal(in.Candidates[0].Profile)
			if err != nil {
				t.Fatal(err)
			}
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatal(err)
			}
			w := raw["workers"].([]any)[0].(map[string]any)
			if missing == "null" {
				w[field] = nil
			} else {
				delete(w, field)
			}
			data, err = json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			var incomplete modelplan.Profile
			if err := persist.DecodeStrictJSON(data, &incomplete); err != nil {
				t.Fatal(err)
			}
			in.Samples = []modelplan.TimingSample{{Profile: incomplete, Workload: in.Workload, Protocol: "batch-v1", CapturedAt: in.Hosts[0].ObservedAt, PromptRate: new(100.0), DecodeRate: new(10.0)}}
			if report := compareStdin(t, in, "local"); report.Alternatives[0].Timing.Basis != "unknown" {
				t.Fatalf("%s %s accepted as measurement", missing, field)
			}
			in.Candidates[0].Profile = incomplete
			if report := compareStdin(t, in, "split"); report.Alternatives[0].Status != "unknown" {
				t.Fatalf("%s %s accepted as profile", missing, field)
			}
		}
	}
}

func TestModelCompareCrossesExpiryDuringRead(t *testing.T) {
	in := comparisonFixture(t)
	at := in.Hosts[0].ObservedAt
	for i := range in.Hosts {
		in.Hosts[i].RuntimeEvidence = &models.RuntimeEvidence{ObservedAt: at, Coverage: models.RuntimeObserved}
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, replay := range []bool{false, true} {
		now := at.Add(89 * time.Second)
		cmd := modelCompareWithClock(func() time.Time { return now })
		reader := bytes.NewReader(raw)
		cmd.SetIn(comparePipe(func(b []byte) (int, error) {
			n, err := reader.Read(b)
			if err != nil {
				now = at.Add(91 * time.Second)
			}
			return n, err
		}))
		args := []string{"-", "--format", "json"}
		if replay {
			args = append(args, "--as-of", comparisonClock)
		}
		cmd.SetArgs(args)
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SilenceErrors = true
		cmd.SilenceUsage = true
		err := cmd.Execute()
		var result modelplan.ComparisonResult
		if json.Unmarshal(out.Bytes(), &result) != nil || result.Replay != replay || (err == nil) != replay || (result.Winner != "") != replay || (!replay && !result.AsOf.Equal(now)) || (replay && result.AsOf.Format(time.RFC3339) != comparisonClock) {
			t.Fatalf("replay=%t got %s err=%v", replay, out.String(), err)
		}
	}
}
