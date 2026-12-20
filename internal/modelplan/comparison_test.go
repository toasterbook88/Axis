package modelplan

import (
	"strings"
	"testing"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

func TestCompareEligibleModes(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		mode string
	}{
		{name: "cpu", mode: "cpu"},
		{name: "accelerator", mode: "accelerator"},
		{name: "assisted", mode: "assisted"},
		{name: "group", mode: "group"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := compareInput(tt.mode, now)
			got, err := Compare(in, now, false)
			if err != nil {
				t.Fatalf("Compare() error = %v", err)
			}
			if got.Winner != "candidate-a" {
				t.Fatalf("winner = %q, want candidate-a (reason: %s)", got.Winner, got.Reason)
			}
			if len(got.Alternatives) != 1 || got.Alternatives[0].ID != "candidate-a" {
				t.Fatalf("alternatives = %#v, want candidate-a", got.Alternatives)
			}
		})
	}
}

func TestCompareRejectsMalformedRequest(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		change func(*Comparison)
	}{
		{name: "schema", change: func(in *Comparison) { in.Schema = "wrong" }},
		{name: "policy", change: func(in *Comparison) { in.Policy = "wrong" }},
		{name: "objective", change: func(in *Comparison) { in.Objective = "capacity" }},
		{name: "duplicate host id", change: func(in *Comparison) { in.Hosts = append(in.Hosts, in.Hosts[0]) }},
		{name: "case alias", change: func(in *Comparison) { in.Hosts[1].ID = strings.ToUpper(in.Hosts[0].ID) }},
		{name: "duplicate route id", change: func(in *Comparison) { in.Routes = append(in.Routes, in.Routes[0]) }},
		{name: "host-bound fingerprint reused", change: func(in *Comparison) {
			in.Hosts[1].Devices[0].ID = in.Hosts[0].Devices[0].ID
			in.Candidates[0].Profile.Workers[1].Device = in.Hosts[0].Devices[0].ID
		}},
		{name: "duplicate placement id", change: func(in *Comparison) { in.Candidates = append(in.Candidates, in.Candidates[0]) }},
		{name: "invalid allowed mode", change: func(in *Comparison) { in.AllowedModes = []string{"teleport"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := compareInput("group", now)
			tt.change(&in)
			if _, err := Compare(in, now, false); err == nil {
				t.Fatal("Compare() error = nil, want request validation error")
			}
		})
	}
}

func TestCompareCandidateEligibility(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mode   string
		change func(*Comparison, time.Time)
	}{
		{name: "stale host", mode: "cpu", change: func(in *Comparison, now time.Time) { in.Hosts[0].ObservedAt = now.Add(-6 * time.Minute) }},
		{name: "future host", mode: "cpu", change: func(in *Comparison, now time.Time) { in.Hosts[0].ObservedAt = now.Add(time.Minute) }},
		{name: "unavailable ledger", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].LedgerAvailable = false }},
		{name: "incomplete host facts", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].Status = "partial" }},
		{name: "missing required linux psi", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].PSIFullAvg10 = nil }},
		{name: "critical thermal", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].Thermal = "critical" }},
		{name: "unsafe psi", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].PSIFullAvg10 = compareFloat(71) }},
		{name: "layer coverage gap", mode: "cpu", change: func(in *Comparison, _ time.Time) { *in.Candidates[0].Profile.Workers[0].CPULayers-- }},
		{name: "engine digest mismatch", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].Engines[0].SHA256 = compareHash('b') }},
		{name: "port unavailable", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].FreePorts = nil }},
		{name: "artifact mismatch", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].Artifact.SHA256 = compareHash('b') }},
		{name: "mode disallowed", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.AllowedModes = []string{"accelerator"} }},
		{name: "reversed group hop", mode: "group", change: func(in *Comparison, _ time.Time) { in.Candidates[0].Profile.Hops[0].From = "host-b" }},
		{name: "stale group route", mode: "group", change: func(in *Comparison, now time.Time) { in.Routes[0].ObservedAt = now.Add(-6 * time.Minute) }},
		{name: "group layer coverage gap", mode: "group", change: func(in *Comparison, _ time.Time) { *in.Candidates[0].Profile.Workers[1].AcceleratorLayers-- }},
		{name: "group worker has cpu layers", mode: "group", change: func(in *Comparison, _ time.Time) {
			w := &in.Candidates[0].Profile.Workers[0]
			*w.CPULayers = 1
			*w.AcceleratorLayers--
		}},
		{name: "cpu mode has accelerator layers", mode: "cpu", change: func(in *Comparison, _ time.Time) {
			w := &in.Candidates[0].Profile.Workers[0]
			*w.CPULayers--
			*w.AcceleratorLayers++
		}},
		{name: "accelerator mode has cpu layers", mode: "accelerator", change: func(in *Comparison, _ time.Time) {
			w := &in.Candidates[0].Profile.Workers[0]
			*w.AcceleratorLayers--
			*w.CPULayers++
		}},
		{name: "single worker labeled group", mode: "group", change: func(in *Comparison, _ time.Time) {
			in.Candidates[0].Profile.Workers = in.Candidates[0].Profile.Workers[:1]
		}},
		{name: "missing engine fact", mode: "cpu", change: func(in *Comparison, _ time.Time) { in.Hosts[0].Engines[0].Compatible = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := compareInput(tt.mode, now)
			tt.change(&in, now)
			got, err := Compare(in, now, false)
			if err != nil {
				t.Fatalf("Compare() error = %v; candidate-specific mismatch should be reported as an alternative", err)
			}
			if got.Winner != "" {
				t.Fatalf("winner = %q, want no winner", got.Winner)
			}
			if len(got.Alternatives) != 1 || (got.Alternatives[0].Status != "unknown" && got.Alternatives[0].Status != "excluded") {
				t.Fatalf("alternatives = %#v, want one unknown or excluded candidate", got.Alternatives)
			}
		})
	}
}

func compareInput(mode string, now time.Time) Comparison {
	ids := []string{"host-a"}
	if mode == "group" {
		ids = []string{"host-a", "host-b"}
	}
	in := Comparison{
		Schema: ComparisonSchema, Policy: ComparisonPolicy, Objective: "speed",
		AllowedModes: []string{"cpu", "accelerator", "assisted", "group"},
		Workload:     Workload{ArtifactSHA256: compareHash('a'), ArtifactBytes: 1 << 20, Quantization: "q4", Layers: 4, Context: 2048, Input: 32, Output: 16, Concurrency: 1, State: "warm"},
	}
	for _, id := range ids {
		compatible := true
		host := HostObservation{
			RuntimeEvidence: &models.RuntimeEvidence{Coverage: models.RuntimeObserved, ObservedAt: now},
			ID:              id, OS: "linux", Status: "complete", ObservedAt: now, LedgerAt: now, LedgerAvailable: true,
			Thermal: "nominal", PSIFullAvg10: compareFloat(0.2), Topology: "standard",
			TotalMiB: compareInt(4096), FreeMiB: compareInt(4096), SystemReserveMiB: compareInt(256),
			ReservedMiB: compareInt(0), AllocatableMiB: compareInt(3840), UnifiedOutstandingMiB: compareInt(0),
			Engines:   []ObservedEngine{{Path: "/engine/test", SHA256: compareHash('c'), Backend: "cpu", Compatible: &compatible}},
			FreePorts: []int{1234},
		}
		if id == ids[0] {
			host.Artifact = &ObservedArtifact{Path: "/models/test.gguf", SHA256: compareHash('a'), Bytes: 1 << 20, Quantization: "q4"}
		}
		if mode != "cpu" {
			idle := true
			host.Engines = append(host.Engines, ObservedEngine{Path: "/engine/test", SHA256: compareHash('c'), Backend: "cuda", Compatible: &compatible})
			host.Devices = []DeviceObservation{{
				ID: compareHash('e'), Backend: "cuda", Index: compareIntInt(0), Idle: &idle,
				TotalMiB: compareInt(8192), FreeMiB: compareInt(8192), OutstandingMiB: compareInt(0),
			}}
		}
		in.Hosts = append(in.Hosts, host)
	}

	profile := Profile{Mode: mode, SettingsSHA256: compareHash('d'), ArtifactPath: "/models/test.gguf", Context: 2048, Concurrency: 1}
	for i, id := range ids {
		worker := Worker{Host: id, Backend: "cpu", EnginePath: "/engine/test", EngineSHA256: compareHash('c'), Port: 1234}
		worker.RAM = compareDemand(1024, 1, 64, 32)
		switch mode {
		case "cpu":
			worker.CPULayers, worker.AcceleratorLayers = new(int64(4)), new(int64)
		case "accelerator":
			compareSetAcceleratorWorker(&worker, 4, 1024)
		case "assisted":
			compareSetAcceleratorWorker(&worker, 2, 512)
			worker.CPULayers = new(int64(2))
			worker.RAM.WeightsMiB = compareInt(512)
		case "group":
			compareSetAcceleratorWorker(&worker, 2, 512)
			worker.RAM.WeightsMiB = compareInt(0)
			if i > 0 {
				worker.Port = 1235
				worker.Device = compareHash('f')
				in.Hosts[i].Devices[0].ID = worker.Device
			}
		}
		profile.Workers = append(profile.Workers, worker)
	}
	if mode == "group" {
		profile.Hops = []Hop{{ID: "route-a", From: "host-a", To: "host-b", Transport: "tcp"}}
		available := true
		in.Routes = []RouteObservation{{Hop: profile.Hops[0], ObservedAt: now, Available: &available}}
		in.Hosts[1].FreePorts = []int{1235}
	}
	in.Candidates = []Placement{{ID: "candidate-a", Profile: profile}}
	return in
}

func compareSetAcceleratorWorker(worker *Worker, layers, weights int64) {
	worker.Backend = "cuda"
	worker.Device = compareHash('e')
	worker.CPULayers = new(int64)
	worker.AcceleratorLayers = &layers
	worker.RAM = compareDemand(0, 0, 64, 32)
	worker.VRAM = compareDemand(weights, 1, 1, 32)
}

func compareDemand(weights, kv, workspace, headroom int64) *Demand {
	return &Demand{WeightsMiB: compareInt(weights), KVPerRequestMiB: compareInt(kv), WorkspaceMiB: compareInt(workspace), HeadroomMiB: compareInt(headroom)}
}

func compareInt(value int64) *int64       { return &value }
func compareIntInt(value int) *int        { return &value }
func compareFloat(value float64) *float64 { return &value }
func compareHash(char byte) string        { return "sha256:" + strings.Repeat(string(char), 64) }

func TestCompareWorkerIsolation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, mode := range []string{"cpu", "accelerator", "assisted"} {
		in := compareInput("group", now)
		in.AllowedModes = []string{mode}
		in.Candidates[0].Profile.Mode = mode
		r, err := Compare(in, now, true)
		if err != nil || r.Winner != "" || !strings.Contains(r.Alternatives[0].Reason, "worker count") {
			t.Fatalf("relabelled %s: %v %+v", mode, err, r)
		}
	}
	in := compareInput("group", now)
	second := &in.Hosts[1]
	second.FreeMiB, second.AllocatableMiB = new(int64(96)), new(int64(96))
	second.Devices[0].FreeMiB = new(int64(546))
	for _, tc := range []struct {
		name string
		free int64
		win  bool
	}{{"exact", 546, true}, {"one over", 545, false}} {
		second.Devices[0].FreeMiB = &tc.free
		r, err := Compare(in, now, true)
		if err != nil || (r.Winner != "") != tc.win {
			t.Fatalf("%s: %v %+v", tc.name, err, r)
		}
	}
	second.Devices[0].FreeMiB = new(int64(546))
	second.FreeMiB, second.AllocatableMiB = new(int64), new(int64)
	in.Candidates[0].Profile.Workers[1].RAM = compareDemand(0, 0, 0, 0)
	r, err := Compare(in, now, true)
	if err != nil || r.Winner != "" {
		t.Fatalf("missing worker-local runtime: %v %+v", err, r)
	}
}

func TestCompareEvidenceBinding(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := compareInput("group", now)
	for _, tc := range []struct {
		name   string
		change func(*TimingSample)
	}{
		{"digest", func(s *TimingSample) { s.Workload.ArtifactSHA256 = compareHash('e') }},
		{"quantization", func(s *TimingSample) { s.Workload.Quantization = "other" }},
		{"cold", func(s *TimingSample) { s.Workload.State = "cold" }},
		{"concurrency", func(s *TimingSample) { s.Workload.Concurrency++ }},
		{"context", func(s *TimingSample) { s.Workload.Context++ }},
		{"engine", func(s *TimingSample) { s.Profile.Workers[1].EngineSHA256 = compareHash('e') }},
		{"engine path", func(s *TimingSample) { s.Profile.Workers[1].EnginePath = "/other/engine" }},
		{"artifact path", func(s *TimingSample) { s.Profile.ArtifactPath = "/other/file" }},
		{"missing layer count", func(s *TimingSample) { s.Profile.Workers[1].CPULayers = nil }},
		{"device", func(s *TimingSample) { s.Profile.Workers[0].Device = "other" }},
		{"order", func(s *TimingSample) { w := s.Profile.Workers; w[0], w[1] = w[1], w[0] }},
		{"transport", func(s *TimingSample) { s.Profile.Hops[0].Transport = "other" }},
		{"settings", func(s *TimingSample) { s.Profile.SettingsSHA256 = compareHash('e') }},
		{"coverage", func(s *TimingSample) { s.OverheadKind = "transport"; s.UncoveredSeconds = new(0.1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copyIn := compareInput("group", now)
			sample := TimingSample{Protocol: "batch-v1", CapturedAt: now, Workload: copyIn.Workload, Profile: copyIn.Candidates[0].Profile, PromptRate: new(10.0), DecodeRate: new(5.0)}
			tc.change(&sample)
			in.Samples = []TimingSample{sample}
			r, err := Compare(in, now, true)
			if err != nil || r.Winner == "" || r.Alternatives[0].Timing.Basis != "unknown" {
				t.Fatalf("%v %+v", err, r)
			}
		})
	}
}

func TestCompareConflictingObservations(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name, status, reason string
		change               func(*Comparison)
	}{
		{"stale ledger", "unknown", "stale reservation", func(in *Comparison) { in.Hosts[0].LedgerAt = now.Add(-6 * time.Minute) }},
		{"occupied port", "excluded", "port not available", func(in *Comparison) { in.Hosts[0].FreePorts = []int{4321} }},
		{"missing size", "unknown", "artifact unobserved", func(in *Comparison) { in.Hosts[0].Artifact.Bytes = 0 }},
		{"missing digest", "unknown", "engine not established", func(in *Comparison) { in.Hosts[0].Engines[0].SHA256 = "" }},
		{"underweight", "excluded", "weight coverage", func(in *Comparison) {
			in.Workload.ArtifactBytes = 1024<<20 + 1
			in.Hosts[0].Artifact.Bytes = in.Workload.ArtifactBytes
		}},
		{"same path", "excluded", "conflicting digests", func(in *Comparison) {
			in.Hosts[0].Artifact.Path = in.Hosts[0].Engines[0].Path
			in.Candidates[0].Profile.ArtifactPath = in.Hosts[0].Artifact.Path
		}},
		{"path alias", "excluded", "noncanonical", func(in *Comparison) {
			e := in.Hosts[0].Engines[0]
			e.Path, e.SHA256 = "/engine/./test", compareHash('f')
			in.Hosts[0].Engines = append(in.Hosts[0].Engines, e)
		}},
		{"conflicting duplicate", "excluded", "conflicting digests", func(in *Comparison) {
			e := in.Hosts[0].Engines[0]
			bad := e
			bad.SHA256 = compareHash('b')
			in.Hosts[0].Engines = []ObservedEngine{e, e, bad}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := compareInput("cpu", now)
			tc.change(&in)
			for range 2 {
				r, err := Compare(in, now, true)
				if err != nil || r.Winner != "" || r.Alternatives[0].Status != tc.status || !strings.Contains(r.Alternatives[0].Reason, tc.reason) {
					t.Fatalf("got %v %+v", err, r)
				}
				es := in.Hosts[0].Engines
				es[0], es[len(es)-1] = es[len(es)-1], es[0]
			}
		})
	}
}

func TestCompareFileAndRouteEvidence(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, name := range []string{"/", "/engine", "/engine/test/model", "/engine/test", "/engine/model", "/engine/test-weights"} {
		in := compareInput("cpu", now)
		in.Hosts[0].Artifact.Path = name
		in.Candidates[0].Profile.ArtifactPath = name
		want := name == "/engine/model" || name == "/engine/test-weights"
		r, err := Compare(in, now, true)
		if err != nil || (r.Winner != "") != want {
			t.Fatalf("%q: %+v, %v", name, r, err)
		}
	}
	for _, field := range []string{"from", "to", "transport"} {
		in := compareInput("group", now)
		hop := &in.Routes[0].Hop
		switch field {
		case "from":
			hop.From = ""
		case "to":
			hop.To = ""
		case "transport":
			hop.Transport = ""
		}
		r, err := Compare(in, now, true)
		if err != nil || r.Winner != "" || r.Alternatives[0].Status != "unknown" {
			t.Fatalf("missing %s: %+v %v", field, r, err)
		}
	}
	in := compareInput("cpu", now)
	in.Hosts[0].Devices = []DeviceObservation{{Backend: "metal", OutstandingMiB: new(int64(5000))}}
	r, err := Compare(in, now, true)
	if err != nil || r.Winner != "" || r.Alternatives[0].Status != "excluded" {
		t.Fatalf("contradictory host: %+v, %v", r, err)
	}
	in.Hosts[0].Devices = []DeviceObservation{{Backend: "cuda", Idle: new(false)}}
	r, err = Compare(in, now, true)
	if err != nil || r.Winner == "" {
		t.Fatalf("unrelated discrete device: %+v, %v", r, err)
	}
}

func TestCompareObservationWindows(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	check := func(in Comparison, replay, eligible bool) {
		t.Helper()
		got, err := Compare(in, now, replay)
		if err != nil || got.Replay != replay || (got.Winner != "") != eligible || (!eligible && got.Alternatives[0].Status != "unknown") {
			t.Fatalf("want eligible=%t replay=%t, got %+v err=%v", eligible, replay, got, err)
		}
	}
	for _, tc := range []struct {
		name  string
		limit time.Duration
		set   func(Comparison, time.Time)
	}{
		{"core", 90 * time.Second, func(c Comparison, v time.Time) { c.Hosts[1].ObservedAt = v }},
		{"ledger", 90 * time.Second, func(c Comparison, v time.Time) { c.Hosts[1].LedgerAt = v }},
		{"runtime", 120 * time.Second, func(c Comparison, v time.Time) { c.Hosts[1].RuntimeEvidence.ObservedAt = v }},
		{"route", 120 * time.Second, func(c Comparison, v time.Time) { c.Routes[0].ObservedAt = v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := compareInput("group", now)
			for _, age := range []time.Duration{-1, 0, tc.limit - 1, tc.limit, tc.limit + 1, 300 * time.Second, 301 * time.Second} {
				tc.set(in, now.Add(-age))
				check(in, false, age >= 0 && age < tc.limit)
				check(in, true, age >= 0 && age <= 5*time.Minute)
			}
			tc.set(in, time.Time{})
			check(in, false, false)
			check(in, true, false)
		})
	}
	in := compareInput("group", now)
	in.Hosts[0].RuntimeEvidence.Coverage = models.RuntimeUnavailable
	check(in, false, false)
	check(in, true, false)
	in.Hosts[0].RuntimeEvidence = nil
	check(in, false, false)
	check(in, true, true)
}
