package modelplan

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/toasterbook88/axis/internal/models"
)

func comparisonID(s string) bool {
	return cleanIdentifier(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

func placementMode(s string) bool {
	return s == "cpu" || s == "accelerator" || s == "assisted" || s == "group"
}

func comparisonFile(name string) bool {
	return len(name) <= 4096 && name != "/" && path.IsAbs(name) && path.Clean(name) == name && !strings.ContainsFunc(name, unicode.IsControl)
}

// Compare evaluates a frozen input without consulting the clock or local state.
func Compare(in Comparison, now time.Time, replay bool) (ComparisonResult, error) {
	var out ComparisonResult
	w := in.Workload
	switch {
	case in.Schema != ComparisonSchema || in.Policy != ComparisonPolicy || in.Objective != "speed" || now.IsZero():
		return out, errors.New("unsupported comparison schema, policy, objective or clock")
	case !validDigest(w.ArtifactSHA256) || w.ArtifactBytes <= 0 || w.Layers <= 0 || !comparisonID(w.Quantization):
		return out, errors.New("invalid artifact identity or layer count")
	case w.Context <= 0 || w.Input <= 0 || w.Output <= 0 || w.Input > w.Context-w.Output || w.Concurrency <= 0 || (w.State != "warm" && w.State != "cold"):
		return out, errors.New("invalid workload shape or state")
	case len(in.AllowedModes) == 0 || !uniqueStrings(in.AllowedModes, placementMode) || len(in.Candidates) == 0:
		return out, errors.New("require candidates and unique permitted modes")
	}
	hosts := make(map[string]HostObservation)
	deviceOwners := make(map[string]string)
	for _, h := range in.Hosts {
		if !comparisonID(h.ID) || !cleanStableID(h.ID) || hosts[h.ID].ID != "" {
			return out, errors.New("invalid or duplicate host ID")
		}
		hosts[h.ID] = h
		for _, device := range h.Devices {
			if device.Backend != "cuda" || !validDigest(device.ID) {
				continue
			}
			if owner := deviceOwners[device.ID]; owner != "" && owner != h.ID {
				return out, errors.New("CUDA fingerprint claimed by multiple hosts")
			}
			deviceOwners[device.ID] = h.ID
		}
	}
	routes := make(map[string]RouteObservation)
	for _, r := range in.Routes {
		if !comparisonID(r.Hop.ID) || routes[r.Hop.ID].Hop.ID != "" {
			return out, errors.New("invalid or duplicate route ID")
		}
		routes[r.Hop.ID] = r
	}
	out = ComparisonResult{Schema: ComparisonResultSchema, Policy: in.Policy, AsOf: now.UTC(), Replay: replay, Workload: w, Objective: in.Objective, AllowedModes: slices.Clone(in.AllowedModes)}
	slices.Sort(out.AllowedModes)
	seen := map[string]bool{}
	for _, c := range in.Candidates {
		if !comparisonID(c.ID) || seen[c.ID] {
			return ComparisonResult{}, errors.New("invalid or duplicate candidate ID")
		}
		seen[c.ID] = true
		a := Alternative{ID: c.ID, Profile: c.Profile, Execution: "unsupported", Timing: TimingSummary{Basis: "unknown"}}
		if c.Profile.Mode == "group" {
			a.Execution = "benchmark-only"
		}
		a.Status, a.Reason = checkPlacement(&a, w, in.AllowedModes, hosts, routes, observationClock{now, replay})
		if a.Status == "eligible" {
			a.Timing = summarizeTiming(w, c.Profile, in.Samples, now)
		}
		out.Alternatives = append(out.Alternatives, a)
	}
	slices.SortFunc(out.Alternatives, func(a, b Alternative) int { return cmp.Compare(a.ID, b.ID) })
	out.Winner, out.Reason = choosePlacement(out.Alternatives)
	return out, nil
}

type observationClock struct {
	now    time.Time
	replay bool
}

func (c observationClock) fresh(t time.Time, limit time.Duration) bool {
	if !c.replay {
		return models.EvidenceCurrent(t, c.now, limit)
	}
	now := c.now
	return !t.IsZero() && !t.After(now) && now.Sub(t) <= 5*time.Minute
}

func (c observationClock) runtimeCurrent(r *models.RuntimeEvidence) bool {
	// Legacy replays share the already checked host timestamp.
	if r == nil {
		return c.replay
	}
	if !c.replay {
		return r.Current(c.now)
	}
	return r.Coverage == models.RuntimeObserved && c.fresh(r.ObservedAt, models.RuntimeMaxAge)
}

func checkPlacement(a *Alternative, w Workload, modes []string, hosts map[string]HostObservation, routes map[string]RouteObservation, clock observationClock) (string, string) {
	p := a.Profile
	switch {
	case !slices.Contains(modes, p.Mode):
		return "excluded", "mode is not permitted"
	case p.Context != w.Context || p.Concurrency != w.Concurrency:
		return "excluded", "context or concurrency differs from workload"
	case !validDigest(p.SettingsSHA256) || !comparisonFile(p.ArtifactPath):
		return "unknown", "profile requires a settings digest and absolute artifact path"
	case len(p.Workers) == 0 || (p.Mode == "group") != (len(p.Workers) > 1):
		return "excluded", "worker count conflicts with mode"
	case len(p.Hops) != len(p.Workers)-1:
		return "unknown", "require one directed hop per adjacent pair"
	}
	seen := map[string]bool{}
	remaining := w.Layers
	var weights int64
	for i, worker := range p.Workers {
		if seen[worker.Host] {
			return "excluded", "repeated worker host"
		}
		seen[worker.Host] = true
		if worker.CPULayers == nil || worker.AcceleratorLayers == nil {
			return "unknown", "incomplete layer assignment"
		}
		cpu, accel := *worker.CPULayers, *worker.AcceleratorLayers
		if cpu < 0 || accel < 0 || cpu > remaining || accel > remaining-cpu ||
			(cpu > 0) != (p.Mode == "cpu" || p.Mode == "assisted") || (accel > 0) != (p.Mode != "cpu") {
			return "excluded", "invalid layer assignment for " + worker.Host
		}
		remaining -= cpu + accel
		if i > 0 {
			hop := p.Hops[i-1]
			r, ok := routes[hop.ID]
			if !ok || r.Available == nil || !clock.fresh(r.ObservedAt, models.RuntimeMaxAge) ||
				!comparisonID(r.Hop.From) || !comparisonID(r.Hop.To) || !comparisonID(r.Hop.Transport) {
				return "unknown", fmt.Sprintf("missing or stale route for worker %d", i+1)
			}
			if hop.From != p.Workers[i-1].Host || hop.To != worker.Host || !comparisonID(hop.Transport) || hop != r.Hop || !*r.Available {
				return "excluded", fmt.Sprintf("route unavailable or mismatched for worker %d", i+1)
			}
		}
		h := hosts[worker.Host]
		if status, reason := checkWorker(h, worker, clock); status != "eligible" {
			return status, fmt.Sprintf("worker %d: %s", i+1, reason)
		}
		if i == 0 {
			if h.Artifact == nil || h.Artifact.Bytes == 0 || h.Artifact.Path == "" || h.Artifact.SHA256 == "" || h.Artifact.Quantization == "" {
				return "unknown", "coordinator artifact unobserved"
			}
			if *h.Artifact != (ObservedArtifact{p.ArtifactPath, w.ArtifactSHA256, w.ArtifactBytes, w.Quantization}) {
				return "excluded", "artifact path, digest, size or quantization differs"
			}
		}
		budgets, status, reason := capacityFor(h, worker, p.Mode, w.Concurrency)
		a.Budgets = append(a.Budgets, budgets...)
		if status != "eligible" {
			return status, worker.Host + ": " + reason
		}
		for _, d := range []*Demand{worker.RAM, worker.VRAM} {
			if d == nil {
				continue
			}
			if d.WeightsMiB == nil || *d.WeightsMiB < 0 || *d.WeightsMiB > math.MaxInt64-weights {
				return "excluded", "invalid weight sum"
			}
			weights += *d.WeightsMiB
		}
	}
	if remaining != 0 || weights < (w.ArtifactBytes-1)/(1<<20)+1 {
		return "excluded", "incomplete layer or weight coverage"
	}
	return "eligible", "all participants fit the supplied observations"
}

func checkWorker(h HostObservation, w Worker, clock observationClock) (string, string) {
	switch {
	case h.ID == "" || h.Status != "complete" || !clock.fresh(h.ObservedAt, models.CoreMaxAge):
		return "unknown", "missing, incomplete or stale host"
	case !h.LedgerAvailable || !clock.fresh(h.LedgerAt, models.CoreMaxAge):
		return "unknown", "unavailable or stale reservation ledger"
	case !clock.runtimeCurrent(h.RuntimeEvidence):
		return "unknown", "missing, unavailable or stale runtime evidence"
	case h.OS != "linux" && h.OS != "darwin":
		return "unknown", "unsupported host OS"
	case h.Thermal == "critical" || (h.PSIFullAvg10 != nil && *h.PSIFullAvg10 > 70):
		return "excluded", "critical temperature or memory pressure"
	case h.Thermal != "nominal" && h.Thermal != "fair" && h.Thermal != "serious":
		return "unknown", "invalid or missing thermal reading"
	case h.OS == "linux" && h.PSIFullAvg10 == nil || h.PSIFullAvg10 != nil && (*h.PSIFullAvg10 < 0 || math.IsNaN(*h.PSIFullAvg10)):
		return "unknown", "invalid or missing memory pressure reading"
	case w.Backend == "metal" && h.OS != "darwin" || w.Backend == "cuda" && h.OS != "linux":
		return "excluded", "backend incompatible with host OS"
	case w.Port < 1 || w.Port > 65535:
		return "excluded", "invalid port"
	case h.FreePorts == nil:
		return "unknown", "port availability unobserved"
	case !slices.Contains(h.FreePorts, w.Port):
		return "excluded", "port not available"
	case !comparisonFile(w.EnginePath) || !validDigest(w.EngineSHA256):
		return "unknown", "missing engine path or digest"
	}
	// Resolve contradictory file observations before classifying missing
	// or duplicate backend evidence. Input order must not determine the result.
	digests := make(map[string]string)
	if h.Artifact != nil && h.Artifact.Path != "" && !comparisonFile(h.Artifact.Path) {
		return "excluded", "noncanonical observed artifact path"
	}
	for _, e := range h.Engines {
		if e.Path != "" && !comparisonFile(e.Path) {
			return "excluded", "noncanonical observed engine path"
		}
	}
	if h.Artifact != nil && h.Artifact.Path != "" {
		digests[h.Artifact.Path] = h.Artifact.SHA256
	}
	var matches int
	var compatible *bool
	var incomplete, mismatch bool
	for _, e := range h.Engines {
		if e.Path != "" {
			prior := digests[e.Path]
			if prior != "" && e.SHA256 != "" && prior != e.SHA256 {
				return "excluded", "conflicting digests for one observed path"
			}
			if prior == "" {
				digests[e.Path] = e.SHA256
			}
		}
		if e.Path != w.EnginePath {
			continue
		}
		incomplete = incomplete || e.SHA256 == ""
		mismatch = mismatch || (e.SHA256 != "" && e.SHA256 != w.EngineSHA256)
		if e.Backend != w.Backend {
			continue
		}
		matches++
		compatible = e.Compatible
	}
	for name := range digests {
		for parent := path.Dir(name); parent != "/"; parent = path.Dir(parent) {
			if _, file := digests[parent]; file {
				return "excluded", "observed file is also a directory"
			}
		}
	}
	if h.Artifact != nil && h.Artifact.Path != "" {
		for _, e := range h.Engines {
			if e.Path == h.Artifact.Path {
				return "excluded", "artifact and engine share a path"
			}
		}
	}
	if mismatch {
		return "excluded", "engine digest differs"
	}
	if matches > 1 {
		return "unknown", "ambiguous engine observation"
	}
	if incomplete || compatible == nil {
		return "unknown", "compatible engine not established"
	}
	if !*compatible {
		return "excluded", "incompatible engine"
	}
	return "eligible", ""
}
