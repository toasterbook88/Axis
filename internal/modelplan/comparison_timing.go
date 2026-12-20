package modelplan

import (
	"math"
	"math/big"
	"reflect"
	"sort"
	"strconv"
	"time"
)

const comparisonTimingMaxAge = 7 * 24 * time.Hour

// summarizeTiming reduces only fresh samples that repeat the requested
// workload and profile. Timing evidence is advisory and never affects fit.
func summarizeTiming(w Workload, p Profile, samples []TimingSample, now time.Time) TimingSummary {
	var elapsed, measured, processing []float64
	for _, sample := range samples {
		if sample.Protocol != "batch-v1" || sample.CapturedAt.IsZero() || sample.CapturedAt.After(now) || now.Sub(sample.CapturedAt) > comparisonTimingMaxAge {
			continue
		}
		if sample.Workload != w || !sameTimingProfile(sample.Profile, p) {
			continue
		}
		// A record must describe one measurement method. Mixing elapsed time
		// with rates or coverage metadata leaves its scope ambiguous.
		if sample.ElapsedSeconds != nil && (sample.PromptRate != nil || sample.DecodeRate != nil || sample.UncoveredSeconds != nil || sample.OverheadKind != "") {
			continue
		}
		if sample.ElapsedSeconds != nil && positiveFinite(*sample.ElapsedSeconds) {
			elapsed = append(elapsed, *sample.ElapsedSeconds)
		}
		if sample.PromptRate == nil || sample.DecodeRate == nil || !positiveFinite(*sample.PromptRate) || !positiveFinite(*sample.DecodeRate) {
			continue
		}
		if sample.UncoveredSeconds != nil {
			if sample.OverheadKind != "non-transport-setup" || !finite(*sample.UncoveredSeconds) || *sample.UncoveredSeconds < 0 {
				continue
			}
		} else if sample.OverheadKind != "" {
			continue
		}
		estimate := batchSeconds(w, sample)
		if !positiveFinite(estimate) {
			continue
		}
		if sample.UncoveredSeconds != nil {
			measured = append(measured, estimate)
		} else {
			processing = append(processing, estimate)
		}
	}

	if len(elapsed) >= 3 {
		return timingSummary("elapsed", elapsed)
	}
	if len(measured) > 0 {
		return timingSummary("estimated", measured)
	}
	if len(processing) > 0 {
		return timingSummary("processing-only", processing)
	}
	return TimingSummary{Basis: "unknown"}
}

// sameTimingProfile treats omitted and empty routes as equivalent. JSON
// decoding preserves that distinction in slices, although both mean that the
// profile has no hops. Copying the structs before normalization leaves inputs
// untouched, and reflect.DeepEqual keeps all other profile fields strict.
func sameTimingProfile(a, b Profile) bool {
	if len(a.Hops) == 0 {
		a.Hops = nil
	}
	if len(b.Hops) == 0 {
		b.Hops = nil
	}
	return reflect.DeepEqual(a, b)
}

// Use the shortest round-trip decimal for each validated rate and round only
// the final total. Intermediate rounding can turn an exact tie into a speed win.
func batchSeconds(w Workload, s TimingSample) float64 {
	decimal := func(v float64) *big.Rat {
		r, _ := new(big.Rat).SetString(strconv.FormatFloat(v, 'g', -1, 64))
		return r
	}
	total := new(big.Rat).Quo(big.NewRat(w.Input, 1), decimal(*s.PromptRate))
	total.Add(total, new(big.Rat).Quo(big.NewRat(w.Output, 1), decimal(*s.DecodeRate)))
	total.Mul(total, big.NewRat(w.Concurrency, 1))
	if s.UncoveredSeconds != nil {
		total.Add(total, decimal(*s.UncoveredSeconds))
	}
	seconds, _ := total.Float64()
	return seconds
}

func timingSummary(basis string, values []float64) TimingSummary {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	return TimingSummary{
		Basis: basis, Samples: len(sorted), Median: median(sorted), Min: sorted[0], Max: sorted[len(sorted)-1],
	}
}

func median(sorted []float64) float64 {
	middle := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[middle]
	}
	a, b := sorted[middle-1], sorted[middle]
	// Add before halving to preserve subnormal samples unless the sum overflows.
	if sum := a + b; finite(sum) {
		return sum / 2
	}
	return a/2 + b/2
}

func positiveFinite(v float64) bool { return v > 0 && finite(v) }

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// choosePlacement ranks eligible alternatives. When comparable timing is
// unavailable or inconclusive, it uses the documented simplicity order.
func choosePlacement(options []Alternative) (winnerID string, reason string) {
	eligible := make([]Alternative, 0, len(options))
	for _, option := range options {
		if option.Status == "eligible" {
			eligible = append(eligible, option)
		}
	}
	if len(eligible) == 0 {
		return "", "no eligible placement"
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].ID < eligible[j].ID })
	if len(eligible) == 1 {
		return eligible[0].ID, "only eligible placement; no speed claim"
	}
	if !comparableTiming(eligible) {
		return simplePlacement(eligible), "timing evidence is missing or mixed; prefer the simpler placement"
	}

	bestMax := eligible[0].Timing.Max
	for _, option := range eligible[1:] {
		if option.Timing.Max < bestMax {
			bestMax = option.Timing.Max
		}
	}
	survivors := make([]Alternative, 0, len(eligible))
	for _, option := range eligible {
		if option.Timing.Min <= bestMax {
			survivors = append(survivors, option)
		}
	}
	winnerID = simplePlacement(survivors)
	if len(survivors) == 1 {
		return winnerID, "timing ranges are disjoint; this placement has the lowest range"
	}
	return winnerID, "timing ranges overlap; winner selected by simplicity because the speed order is unresolved"
}

func comparableTiming(options []Alternative) bool {
	if len(options) == 0 {
		return false
	}
	basis := options[0].Timing.Basis
	if basis != "elapsed" && basis != "estimated" && basis != "processing-only" {
		return false
	}
	for _, option := range options {
		t := option.Timing
		if t.Basis != basis || t.Samples < 1 || !positiveFinite(t.Median) || !positiveFinite(t.Min) || !positiveFinite(t.Max) || t.Min > t.Median || t.Median > t.Max {
			return false
		}
	}
	return true
}

func simplePlacement(options []Alternative) string {
	sort.Slice(options, func(i, j int) bool {
		leftHosts, leftAccelerators := placementComplexity(options[i].Profile)
		rightHosts, rightAccelerators := placementComplexity(options[j].Profile)
		if leftHosts != rightHosts {
			return leftHosts < rightHosts
		}
		if leftAccelerators != rightAccelerators {
			return leftAccelerators < rightAccelerators
		}
		return options[i].ID < options[j].ID
	})
	return options[0].ID
}

func placementComplexity(profile Profile) (hosts, accelerators int) {
	hosts = len(profile.Workers)
	for _, worker := range profile.Workers {
		if worker.Backend != "cpu" {
			accelerators++
		}
	}
	return hosts, accelerators
}
