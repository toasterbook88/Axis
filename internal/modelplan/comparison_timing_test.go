package modelplan

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func timingPtr(v float64) *float64 { return &v }

func timingSample(w Workload, p Profile, now time.Time) TimingSample {
	return TimingSample{Protocol: "batch-v1", CapturedAt: now, Workload: w, Profile: p}
}

func TestMedianFiniteLimits(t *testing.T) {
	for _, x := range []float64{math.SmallestNonzeroFloat64, math.MaxFloat64} {
		if got := timingSummary("elapsed", []float64{x, x, x, x}); got.Median != x {
			t.Fatalf("median of four identical %g samples: %+v", x, got)
		}
	}
}

func TestSummarizeTimingThresholdAndEvenMedian(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	w := Workload{Input: 100, Output: 20, Concurrency: 4}
	p := Profile{Mode: "cpu"}
	samples := []TimingSample{}
	for _, seconds := range []float64{1, 4} {
		sample := timingSample(w, p, now)
		sample.ElapsedSeconds = timingPtr(seconds)
		samples = append(samples, sample)
	}
	rateSample := timingSample(w, p, now)
	rateSample.PromptRate, rateSample.DecodeRate = timingPtr(100), timingPtr(20)
	samples = append(samples, rateSample)

	summary := summarizeTiming(w, p, samples, now)
	if summary.Basis != "processing-only" || summary.Samples != 1 || summary.Median != 8 {
		t.Fatalf("two elapsed samples should retain the rate estimate: %+v", summary)
	}

	third := timingSample(w, p, now)
	third.ElapsedSeconds = timingPtr(6)
	samples = append(samples, third)
	summary = summarizeTiming(w, p, samples, now)
	if summary.Basis != "elapsed" || summary.Samples != 3 || summary.Median != 4 {
		t.Fatalf("third elapsed sample should switch basis and median: %+v", summary)
	}

	even := []TimingSample{}
	for _, seconds := range []float64{1, 4, 6, 9} {
		sample := timingSample(w, p, now)
		sample.ElapsedSeconds = timingPtr(seconds)
		even = append(even, sample)
	}
	summary = summarizeTiming(w, p, even, now)
	if summary.Median != 5 || summary.Min != 1 || summary.Max != 9 {
		t.Fatalf("expected ordinary even median 5 and range [1,9], got %+v", summary)
	}
}

func TestSummarizeTimingDiscardsMismatchedSamples(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	w := Workload{Input: 10, Output: 2, Concurrency: 1}
	p := Profile{Mode: "cpu"}
	bad := timingSample(w, p, now)
	bad.Protocol = "other-v1"
	bad.ElapsedSeconds = timingPtr(1)
	wrongProfile := timingSample(w, Profile{Mode: "assisted"}, now)
	wrongProfile.ElapsedSeconds = timingPtr(1)
	future := timingSample(w, p, now.Add(time.Second))
	future.ElapsedSeconds = timingPtr(1)
	stale := timingSample(w, p, now.Add(-8*24*time.Hour))
	stale.ElapsedSeconds = timingPtr(1)
	got := summarizeTiming(w, p, []TimingSample{bad, wrongProfile, future, stale}, now)
	if got.Basis != "unknown" || got.Samples != 0 {
		t.Fatalf("mismatched, future, stale, and protocol-invalid samples must be discarded: %+v", got)
	}

	// Keep the other identity and freshness fields valid so this proves the
	// protocol mismatch itself prevents a third elapsed sample from qualifying.
	valid := timingSample(w, p, now)
	valid.ElapsedSeconds = timingPtr(2)
	validTwo := timingSample(w, p, now)
	validTwo.ElapsedSeconds = timingPtr(3)
	protocolOnlyMismatch := timingSample(w, p, now)
	protocolOnlyMismatch.Protocol = "other-v1"
	protocolOnlyMismatch.ElapsedSeconds = timingPtr(1)
	got = summarizeTiming(w, p, []TimingSample{valid, validTwo, protocolOnlyMismatch}, now)
	if got.Basis != "unknown" || got.Samples != 0 {
		t.Fatalf("protocol mismatch must not complete the three-sample elapsed threshold: %+v", got)
	}
}

func TestSummarizeTimingConcurrencyAndSetupReversal(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	w := Workload{Input: 100, Output: 20, Concurrency: 4}
	p := Profile{Mode: "assisted"}
	first := timingSample(w, p, now)
	first.PromptRate, first.DecodeRate, first.UncoveredSeconds = timingPtr(100), timingPtr(20), timingPtr(3)
	first.OverheadKind = "non-transport-setup"
	second := timingSample(w, p, now)
	second.PromptRate, second.DecodeRate = timingPtr(50), timingPtr(10)
	withSetup := summarizeTiming(w, p, []TimingSample{first, second}, now)
	if withSetup.Basis != "estimated" || withSetup.Median != 11 || withSetup.Min != 11 || withSetup.Max != 11 {
		t.Fatalf("expected 11 versus 16 seconds including uncovered setup: %+v", withSetup)
	}
	first.UncoveredSeconds = timingPtr(10)
	firstLongSetup := summarizeTiming(w, p, []TimingSample{first, second}, now)
	secondEstimate := summarizeTiming(w, p, []TimingSample{second}, now)
	if firstLongSetup.Median != 18 || secondEstimate.Median != 16 {
		t.Fatalf("expected concurrency estimate reversal 18 versus 16, got %+v and %+v", firstLongSetup, secondEstimate)
	}
	first.UncoveredSeconds = nil
	first.OverheadKind = ""
	processingOnly := summarizeTiming(w, p, []TimingSample{first}, now)
	if processingOnly.Basis != "processing-only" || processingOnly.Median != 8 {
		t.Fatalf("omitted setup must be processing-only (rate estimate 8): %+v", processingOnly)
	}
}

func TestCompareMeasuredSetupTimingAcrossCandidateAndSampleOrders(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		setupA     float64
		setupB     float64
		wantWinner string
	}{
		{name: "11 versus 16 seconds", setupA: 3, setupB: 0, wantWinner: "candidate-a"},
		{name: "18 versus 16 seconds", setupA: 10, setupB: 0, wantWinner: "candidate-b"},
	} {
		for _, reverse := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/forward", true: "/reversed"}[reverse], func(t *testing.T) {
				in, profileA, profileB := timingCompareInput(now)
				in.Workload.Input, in.Workload.Output, in.Workload.Concurrency = 100, 20, 4
				profileA.Concurrency, profileB.Concurrency = 4, 4
				profileA.Mode = "cpu"
				profileB.Mode = "accelerator"
				in.Candidates = []Placement{{ID: "candidate-a", Profile: profileA}, {ID: "candidate-b", Profile: profileB}}

				// With this workload, candidate A processes in 8 seconds and B in
				// 16 seconds. The setup values create 11/16 and 18/16 comparisons.
				a := timingMeasuredRate(in.Workload, profileA, now, 100, 20, tc.setupA)
				b := timingMeasuredRate(in.Workload, profileB, now, 50, 10, tc.setupB)
				// Low processing-only decoys must not be pooled with the measured
				// setup estimates when both are present.
				decoyA := timingProcessingRate(in.Workload, profileA, now, 1000, 1000)
				decoyB := timingProcessingRate(in.Workload, profileB, now, 1000, 1000)
				in.Samples = []TimingSample{a, b, decoyA, decoyB}
				if reverse {
					in.Candidates[0], in.Candidates[1] = in.Candidates[1], in.Candidates[0]
					for i, j := 0, len(in.Samples)-1; i < j; i, j = i+1, j-1 {
						in.Samples[i], in.Samples[j] = in.Samples[j], in.Samples[i]
					}
				}

				got, err := Compare(in, now, false)
				if err != nil {
					t.Fatalf("Compare() error = %v", err)
				}
				if got.Winner != tc.wantWinner {
					t.Fatalf("winner = %q, want %q (reason: %s)", got.Winner, tc.wantWinner, got.Reason)
				}
				for _, option := range got.Alternatives {
					if option.Timing.Basis != "estimated" || option.Timing.Samples != 1 {
						t.Fatalf("%s timing = %+v, want only measured setup estimate", option.ID, option.Timing)
					}
					wantMedian := 16.0
					if option.ID == "candidate-a" {
						wantMedian = 8 + tc.setupA
					}
					if option.Timing.Median != wantMedian {
						t.Fatalf("%s median = %v, want %v", option.ID, option.Timing.Median, wantMedian)
					}
				}
			})
		}
	}
}

func TestCompareElapsedThresholdChangesWinnerAgainstRates(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for _, count := range []int{1, 2, 3} {
		in, profileA, profileB := timingCompareInput(now)
		profileA.Mode, profileB.Mode = "cpu", "accelerator"
		in.Candidates = []Placement{{ID: "candidate-a", Profile: profileA}, {ID: "candidate-b", Profile: profileB}}
		// Rates favor A: A takes about 1 second; B takes about 16 seconds.
		in.Samples = []TimingSample{
			timingProcessingRate(in.Workload, profileA, now, 100, 16),
			timingProcessingRate(in.Workload, profileB, now, 4, 2),
		}
		for i := 0; i < count; i++ {
			a := timingSample(in.Workload, profileA, now)
			a.ElapsedSeconds = timingPtr(30 + float64(i))
			b := timingSample(in.Workload, profileB, now)
			b.ElapsedSeconds = timingPtr(5 + float64(i))
			in.Samples = append(in.Samples, a, b)
		}
		got, err := Compare(in, now, false)
		if err != nil {
			t.Fatalf("%d elapsed samples: Compare() error = %v", count, err)
		}
		want := "candidate-a"
		if count == 3 {
			want = "candidate-b"
		}
		if got.Winner != want {
			t.Fatalf("%d elapsed samples: winner = %q, want %q (reason: %s)", count, got.Winner, want, got.Reason)
		}
	}
}

func TestCompareElapsedTimingMatchesAbsentAndEmptyHops(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	for _, candidateEmpty := range []bool{false, true} {
		for _, sampleEmpty := range []bool{false, true} {
			t.Run(fmt.Sprintf("candidate_empty_%t_sample_empty_%t", candidateEmpty, sampleEmpty), func(t *testing.T) {
				in := compareInput("group", now)
				split := in.Candidates[0].Profile
				local := decodeTimingProfile(t, compareInput("cpu", now).Candidates[0].Profile, candidateEmpty)
				in.Candidates = []Placement{{ID: "local", Profile: local}, {ID: "split", Profile: split}}
				for _, sample := range []struct {
					profile Profile
					seconds []float64
					variant bool
				}{{local, []float64{10, 10.1, 10.2}, true}, {split, []float64{9.5, 9.6, 9.7}, false}} {
					for _, seconds := range sample.seconds {
						profile := sample.profile
						if sample.variant {
							profile = decodeTimingProfile(t, profile, sampleEmpty)
						}
						row := timingSample(in.Workload, profile, now)
						row.ElapsedSeconds = timingPtr(seconds)
						in.Samples = append(in.Samples, row)
					}
				}

				got, err := Compare(in, now, false)
				if err != nil {
					t.Fatalf("Compare() error = %v", err)
				}
				withoutTiming := in
				withoutTiming.Samples = nil
				if base, err := Compare(withoutTiming, now, false); err != nil || base.Winner != "local" {
					t.Fatalf("without timing, simpler local placement should win: winner=%q err=%v", base.Winner, err)
				}
				if got.Winner != "split" {
					t.Fatalf("winner = %q, want split (reason: %s)", got.Winner, got.Reason)
				}
				for _, option := range got.Alternatives {
					if option.Timing.Basis != "elapsed" || option.Timing.Samples != 3 {
						t.Fatalf("%s timing = %+v, want 3 retained elapsed samples", option.ID, option.Timing)
					}
				}
				localMedian, splitMedian := got.Alternatives[0].Timing.Median, got.Alternatives[1].Timing.Median
				if (localMedian-splitMedian)/localMedian >= 0.1 {
					t.Fatalf("fixture must stay below a 10%% deadband: local=%v split=%v", localMedian, splitMedian)
				}
				if (in.Candidates[0].Profile.Hops != nil) != candidateEmpty || (in.Samples[0].Profile.Hops != nil) != sampleEmpty || len(in.Candidates[1].Profile.Hops) != 1 || len(in.Samples[3].Profile.Hops) != 1 {
					t.Fatal("comparison mutated candidate or sample profile hops")
				}
			})
		}
	}
}

func decodeTimingProfile(t *testing.T, profile Profile, emptyHops bool) Profile {
	t.Helper()
	data, err := json.Marshal(profile)
	if err != nil {
		t.Fatalf("marshal profile: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode profile object: %v", err)
	}
	if emptyHops {
		fields["hops"] = json.RawMessage("[]")
	} else {
		delete(fields, "hops")
	}
	data, err = json.Marshal(fields)
	if err != nil {
		t.Fatalf("marshal profile object: %v", err)
	}
	var decoded Profile
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode profile: %v", err)
	}
	return decoded
}

func TestSummarizeTimingRejectsDifferentNonEmptyRoutes(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	w := Workload{Input: 10, Output: 2, Concurrency: 1}
	p := Profile{Mode: "group", Hops: []Hop{{ID: "route-a", From: "one", To: "two", Transport: "tcp"}}}
	sampleProfile := p
	sampleProfile.Hops = []Hop{{ID: "route-b", From: "one", To: "two", Transport: "tcp"}}
	var samples []TimingSample
	for _, elapsed := range []float64{1, 1.1, 1.2} {
		sample := timingSample(w, sampleProfile, now)
		sample.ElapsedSeconds = timingPtr(elapsed)
		samples = append(samples, sample)
	}
	if got := summarizeTiming(w, p, samples, now); got.Basis != "unknown" || got.Samples != 0 {
		t.Fatalf("different non-empty routes must not match: %+v", got)
	}
}

func timingCompareInput(now time.Time) (Comparison, Profile, Profile) {
	in := compareInput("accelerator", now)
	profileB := in.Candidates[0].Profile
	profileA := compareInput("cpu", now).Candidates[0].Profile
	return in, profileA, profileB
}

func timingMeasuredRate(w Workload, p Profile, now time.Time, prompt, decode, uncovered float64) TimingSample {
	sample := timingSample(w, p, now)
	sample.PromptRate, sample.DecodeRate = timingPtr(prompt), timingPtr(decode)
	sample.UncoveredSeconds = timingPtr(uncovered)
	sample.OverheadKind = "non-transport-setup"
	return sample
}

func timingProcessingRate(w Workload, p Profile, now time.Time, prompt, decode float64) TimingSample {
	sample := timingSample(w, p, now)
	sample.PromptRate, sample.DecodeRate = timingPtr(prompt), timingPtr(decode)
	return sample
}

func TestSummarizeTimingRejectsMixedMeasurementMethods(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	w := Workload{Input: 10, Output: 2, Concurrency: 1}
	p := Profile{Mode: "cpu"}
	mixed := timingSample(w, p, now)
	mixed.ElapsedSeconds = timingPtr(1)
	mixed.PromptRate, mixed.DecodeRate = timingPtr(10), timingPtr(2)
	if got := summarizeTiming(w, p, []TimingSample{mixed}, now); got.Basis != "unknown" {
		t.Fatalf("elapsed plus rate coverage is ambiguous and must be discarded: %+v", got)
	}
	mixed.PromptRate, mixed.DecodeRate = nil, nil
	mixed.OverheadKind = "non-transport-setup"
	if got := summarizeTiming(w, p, []TimingSample{mixed}, now); got.Basis != "unknown" {
		t.Fatalf("elapsed plus overhead metadata is ambiguous and must be discarded: %+v", got)
	}
}

func TestPlacementEqualRateEstimates(t *testing.T) {
	now := time.Unix(1234, 0)
	w := Workload{Input: 100, Output: 20, Concurrency: 1}
	local := timingAlternative("local", "accelerator", 1, 0, 0, 0)
	split := timingAlternative("split", "group", 2, 0, 0, 0)
	rates := func(a Alternative, prompt, decode float64, setup *float64) TimingSummary {
		s := timingSample(w, a.Profile, now)
		s.PromptRate, s.DecodeRate = &prompt, &decode
		if setup != nil {
			s.OverheadKind, s.UncoveredSeconds = "non-transport-setup", setup
		}
		return summarizeTiming(w, a.Profile, []TimingSample{s}, now)
	}
	for _, setup := range []*float64{nil, timingPtr(0)} {
		local.Timing = rates(local, 1000, 100, setup)
		split.Timing = rates(split, 400, 400, setup)
		for _, order := range [][]Alternative{{local, split}, {split, local}} {
			if got, why := choosePlacement(order); got != "local" || !strings.Contains(why, "overlap") {
				t.Fatalf("equal 0.3 s estimates: %s %s (%v vs %v)", got, why, local.Timing, split.Timing)
			}
		}
		split.Timing = rates(split, 400.000001, 400, setup)
		if got, _ := choosePlacement([]Alternative{local, split}); got != "split" {
			t.Fatal("a genuine narrow advantage must remain distinguishable")
		}
	}
}

func TestChoosePlacementDisjointAndDominatedRanges(t *testing.T) {
	options := []Alternative{
		timingAlternative("group", "group", 3, 1, 2, 1),
		timingAlternative("accelerator", "accelerator", 1, 3, 4, 3.5),
		timingAlternative("cpu", "cpu", 1, 10, 11, 10.5),
	}
	winner, reason := choosePlacement(options)
	if winner != "group" || reason == "" {
		t.Fatalf("narrow disjoint interval should win: winner=%q reason=%q", winner, reason)
	}

	options = []Alternative{
		timingAlternative("group", "group", 3, 1, 100, 2),
		timingAlternative("accelerator", "accelerator", 1, 3, 5, 4),
		timingAlternative("cpu", "cpu", 1, 89, 91, 90),
	}
	for _, order := range [][3]int{{0, 1, 2}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		winner, reason = choosePlacement([]Alternative{options[order[0]], options[order[1]], options[order[2]]})
		if winner != "accelerator" || !strings.Contains(reason, "overlap") {
			t.Fatalf("order %v: winner=%q reason=%q", order, winner, reason)
		}
	}
}

func TestChoosePlacementOverlapAndMixedEvidence(t *testing.T) {
	options := []Alternative{
		timingAlternative("complex", "group", 2, 1, 8, 2),
		timingAlternative("simple", "cpu", 1, 4, 9, 6),
	}
	winner, reason := choosePlacement(options)
	if winner != "simple" || !containsTiming(reason, "overlap") {
		t.Fatalf("overlap should be explicit and resolve by simplicity: winner=%q reason=%q", winner, reason)
	}
	options[1].Timing.Basis = "processing-only"
	winner, reason = choosePlacement(options)
	if winner != "simple" || !containsTiming(reason, "missing or mixed") {
		t.Fatalf("mixed basis must make no speed claim: winner=%q reason=%q", winner, reason)
	}
}

func TestChoosePlacementRefusalAndOneEligible(t *testing.T) {
	if winner, reason := choosePlacement([]Alternative{{ID: "x", Status: "unknown"}}); winner != "" || reason == "" {
		t.Fatalf("expected explanatory refusal, got %q / %q", winner, reason)
	}
	option := timingAlternative("only", "cpu", 1, 0, 0, 0)
	option.Status = "eligible"
	winner, reason := choosePlacement([]Alternative{option})
	if winner != "only" || !containsTiming(reason, "no speed claim") {
		t.Fatalf("one eligible option may win without speed evidence: %q / %q", winner, reason)
	}
}

func timingAlternative(id, mode string, hosts int, min, max, med float64) Alternative {
	workers := make([]Worker, hosts)
	for i := range workers {
		workers[i].Backend = "cpu"
	}
	if mode == "accelerator" && len(workers) > 0 {
		workers[0].Backend = "cuda"
	}
	return Alternative{ID: id, Status: "eligible", Profile: Profile{Mode: mode, Workers: workers}, Timing: TimingSummary{Basis: "elapsed", Samples: 3, Min: min, Max: max, Median: med}}
}

func containsTiming(s, part string) bool {
	for i := 0; i+len(part) <= len(s); i++ {
		if s[i:i+len(part)] == part {
			return true
		}
	}
	return false
}

func TestTimingPositiveFiniteRejectsInvalid(t *testing.T) {
	for _, value := range []float64{0, -1, math.NaN(), math.Inf(1)} {
		if positiveFinite(value) {
			t.Errorf("positiveFinite(%v) = true", value)
		}
	}
}
