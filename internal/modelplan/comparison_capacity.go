package modelplan

import (
	"fmt"
	"math"
	"strings"

	"github.com/toasterbook88/axis/internal/models"
)

// capacityFor evaluates only the RAM and device-memory pools for one worker.
// Other comparison eligibility checks belong to the comparison evaluator.
func capacityFor(h HostObservation, w Worker, mode string, concurrency int64) (budgets []PoolBudget, status string, reason string) {
	unknown := func(why string) ([]PoolBudget, string, string) { return nil, "unknown", why }
	excluded := func(why string) ([]PoolBudget, string, string) { return nil, "excluded", why }

	if h.ID == "" || w.Host == "" || h.ID != w.Host {
		return excluded("worker host does not match the observed host")
	}
	if concurrency <= 0 {
		return excluded("concurrency must be positive")
	}
	if mode != "cpu" && mode != "accelerator" && mode != "assisted" && mode != "group" {
		return excluded("unsupported placement mode")
	}

	// Reject observed contradictions before treating absent fields as unknown.
	if strings.TrimSpace(h.Topology) == "" {
		return unknown("host topology is not observed")
	}
	if h.Topology != "standard" && h.Topology != "unified" {
		return excluded("host topology is invalid")
	}
	for _, v := range []*int64{h.TotalMiB, h.FreeMiB, h.SystemReserveMiB, h.ReservedMiB, h.AllocatableMiB, h.UnifiedOutstandingMiB} {
		if v != nil && *v < 0 {
			return excluded("host memory observation contains a negative value")
		}
	}
	if h.TotalMiB != nil && *h.TotalMiB == 0 {
		return excluded("host total memory must be positive")
	}
	if h.TotalMiB != nil && h.FreeMiB != nil && *h.FreeMiB > *h.TotalMiB {
		return excluded("host free memory exceeds total memory")
	}
	if h.Topology == "unified" && h.UnifiedOutstandingMiB == nil {
		return unknown("unified device commitments are not observed")
	}
	if h.Topology == "standard" && h.UnifiedOutstandingMiB != nil && *h.UnifiedOutstandingMiB != 0 {
		return excluded("standard host reports unified-device commitments")
	}
	if h.Topology == "standard" && w.Backend == "cpu" {
		for _, device := range h.Devices {
			if device.Backend == "metal" {
				return excluded("unified accelerator conflicts with standard host topology")
			}
		}
	}
	if h.TotalMiB == nil || h.FreeMiB == nil || h.SystemReserveMiB == nil || h.ReservedMiB == nil || h.AllocatableMiB == nil {
		return unknown("host memory budget is incomplete")
	}
	reservable := models.ReservableRAMMBWithConfig(*h.TotalMiB, *h.FreeMiB, *h.SystemReserveMiB)
	expected := reservable - *h.ReservedMiB
	if expected < 0 {
		expected = 0
	}
	if *h.AllocatableMiB != expected {
		return excluded("observed allocatable memory conflicts with total, free, reserve, and holds")
	}

	if why := budgetValidateShape(h, w, mode); why != "" {
		return excluded(why)
	}
	ram, ok, why := demandBudget(h.ID, "ram", *h.FreeMiB, *h.ReservedMiB, *h.AllocatableMiB, h.UnifiedOutstandingMiB, w.RAM, concurrency, true)
	if why != "" {
		if ok {
			return unknown(why)
		}
		return excluded(why)
	}
	budgets = append(budgets, ram)

	if w.Backend == "cuda" {
		devices, deviceStatus, deviceReason := budgetCUDADevices(h.Devices)
		if deviceStatus != "" {
			return nil, deviceStatus, deviceReason
		}
		device, found := devices[w.Device]
		if !found {
			return unknown("selected accelerator is not observed")
		}
		if device.Idle == nil {
			return unknown("selected accelerator memory observation is incomplete")
		}
		if !*device.Idle {
			return excluded("selected accelerator is busy")
		}
		vram, valid, vwhy := demandBudget(h.ID, "vram", *device.FreeMiB, *device.OutstandingMiB, *device.FreeMiB, nil, w.VRAM, concurrency, false)
		if vwhy != "" {
			if valid {
				return unknown(vwhy)
			}
			return excluded(vwhy)
		}
		budgets = append(budgets, vram)
	} else if h.Topology == "unified" {
		device, found, deviceStatus, deviceReason := budgetUnifiedDevice(h.Devices, w.Device)
		if deviceStatus != "" {
			return nil, deviceStatus, deviceReason
		}
		if w.Backend == "metal" {
			if !found {
				return unknown("selected unified accelerator is not observed")
			}
			if device.Idle == nil {
				return unknown("selected unified accelerator state is not observed")
			}
			if !*device.Idle {
				return excluded("selected unified accelerator is busy")
			}
		}
	}
	if *w.RAM.KVPerRequestMiB <= 0 && (w.VRAM == nil || *w.VRAM.KVPerRequestMiB <= 0) {
		return excluded("worker requires positive KV on at least one pool")
	}

	for _, budget := range budgets {
		if budget.RemainingMiB < 0 {
			return budgets, "excluded", fmt.Sprintf("%s pool does not fit (short by %d MiB)", budget.Pool, -budget.RemainingMiB)
		}
	}
	return budgets, "eligible", "memory pools fit"
}

// demandBudget returns valid=false for contradictions and valid=true for missing evidence.
func demandBudget(host, pool string, free, held, allocatable int64, extraHold *int64, d *Demand, concurrency int64, ram bool) (PoolBudget, bool, string) {
	if d == nil || d.WeightsMiB == nil || d.KVPerRequestMiB == nil || d.WorkspaceMiB == nil || d.HeadroomMiB == nil {
		return PoolBudget{}, true, pool + " demand is incomplete"
	}
	values := []*int64{d.WeightsMiB, d.KVPerRequestMiB, d.WorkspaceMiB, d.HeadroomMiB}
	for _, v := range values {
		if *v < 0 {
			return PoolBudget{}, false, pool + " demand contains a negative value"
		}
	}
	if *d.HeadroomMiB <= 0 {
		return PoolBudget{}, false, pool + " headroom must be positive"
	}
	kv, ok := checkedMul(*d.KVPerRequestMiB, concurrency)
	if !ok {
		return PoolBudget{}, false, pool + " demand overflows memory arithmetic"
	}
	required, ok := checkedAdd(*d.WeightsMiB, kv)
	if ok {
		required, ok = checkedAdd(required, *d.WorkspaceMiB)
	}
	if ok {
		required, ok = checkedAdd(required, *d.HeadroomMiB)
	}
	if !ok {
		return PoolBudget{}, false, pool + " demand overflows memory arithmetic"
	}
	reserved := held
	available := allocatable
	if ram {
		if extraHold != nil {
			reserved, ok = checkedAdd(reserved, *extraHold)
			if !ok {
				return PoolBudget{}, false, pool + " holds overflow memory arithmetic"
			}
			available = allocatable - *extraHold
			if available < 0 {
				available = 0
			}
		}
	} else {
		available = allocatable - held
		if available < 0 {
			available = 0
		}
	}
	remaining := available - required
	return PoolBudget{Host: host, Pool: pool, FreeMiB: free, ReservedMiB: reserved, AvailableMiB: available, RequiredMiB: required, RemainingMiB: remaining}, false, ""
}

func budgetValidateShape(h HostObservation, w Worker, mode string) string {
	if w.RAM == nil {
		return "host RAM demand is required"
	}
	if w.RAM.WorkspaceMiB != nil && *w.RAM.WorkspaceMiB <= 0 {
		return "host workspace must be positive"
	}
	if w.RAM.HeadroomMiB != nil && *w.RAM.HeadroomMiB <= 0 {
		return "ram headroom must be positive"
	}
	switch w.Backend {
	case "cpu":
		if mode != "cpu" || w.Device != "" || w.VRAM != nil || w.RAM.WeightsMiB != nil && *w.RAM.WeightsMiB <= 0 {
			return "CPU workers require CPU mode, positive RAM weights, and no device or VRAM demand"
		}
	case "cuda":
		if h.Topology != "standard" || !validDigest(w.Device) || w.VRAM == nil || (mode != "accelerator" && mode != "assisted" && mode != "group") {
			return "CUDA workers require a standard host, selected device, VRAM demand, and a compatible mode"
		}
		if w.VRAM.WeightsMiB != nil && *w.VRAM.WeightsMiB <= 0 {
			return "CUDA device weights must be positive"
		}
		if mode == "accelerator" || mode == "group" {
			if w.RAM.WeightsMiB != nil && *w.RAM.WeightsMiB != 0 {
				return "accelerator and group workers require zero host weights"
			}
		} else if w.RAM.WeightsMiB != nil && *w.RAM.WeightsMiB <= 0 {
			return "assisted workers require positive host weights"
		}
	case "metal":
		if h.Topology != "unified" || (mode != "accelerator" && mode != "group") || !comparisonID(w.Device) || w.VRAM != nil || w.RAM.WeightsMiB != nil && *w.RAM.WeightsMiB <= 0 {
			return "Metal unified workers require accelerator or group mode, positive host weights, and no VRAM demand"
		}
	default:
		return "worker backend is invalid"
	}
	if w.VRAM != nil {
		if w.VRAM.HeadroomMiB != nil && *w.VRAM.HeadroomMiB <= 0 {
			return "vram headroom must be positive"
		}
	}
	return ""
}

func budgetCUDADevices(devices []DeviceObservation) (map[string]DeviceObservation, string, string) {
	ids := make(map[string]struct{}, len(devices))
	indices := make(map[int]struct{}, len(devices))
	byID := make(map[string]DeviceObservation, len(devices))
	unknown, contradictory := false, false
	for _, d := range devices {
		if d.Backend == "" {
			unknown = true
			if d.OutstandingMiB != nil && *d.OutstandingMiB < 0 {
				contradictory = true
			}
			continue
		}
		if d.Backend != "cuda" {
			contradictory = true
			continue
		}
		if strings.TrimSpace(d.ID) == "" {
			unknown = true
		} else if !validDigest(d.ID) {
			contradictory = true
		} else {
			if _, ok := ids[d.ID]; ok {
				contradictory = true
			}
			ids[d.ID] = struct{}{}
			byID[d.ID] = d
		}
		if d.Index == nil {
			unknown = true
		} else if *d.Index < 0 {
			contradictory = true
		} else {
			if _, ok := indices[*d.Index]; ok {
				contradictory = true
			}
			indices[*d.Index] = struct{}{}
		}
		if d.TotalMiB == nil || d.FreeMiB == nil || d.OutstandingMiB == nil {
			unknown = true
		}
		if d.TotalMiB != nil && *d.TotalMiB <= 0 || d.FreeMiB != nil && *d.FreeMiB < 0 || d.OutstandingMiB != nil && *d.OutstandingMiB < 0 || d.TotalMiB != nil && d.FreeMiB != nil && *d.FreeMiB > *d.TotalMiB {
			contradictory = true
		}
	}
	if contradictory {
		return nil, "excluded", "host has contradictory discrete-device evidence"
	}
	if unknown {
		return nil, "unknown", "host discrete-device evidence is incomplete or unattributable"
	}
	return byID, "", ""
}

func budgetUnifiedDevice(devices []DeviceObservation, selectedID string) (DeviceObservation, bool, string, string) {
	ids := make(map[string]struct{}, len(devices))
	var selected DeviceObservation
	found := false
	unknown, contradictory := false, false
	for _, d := range devices {
		if d.Index != nil || d.TotalMiB != nil || d.FreeMiB != nil || d.OutstandingMiB != nil {
			contradictory = true
		}
		if d.Backend == "" {
			unknown = true
			if d.OutstandingMiB != nil && *d.OutstandingMiB < 0 {
				contradictory = true
			}
			continue
		}
		if d.Backend != "metal" {
			contradictory = true
			continue
		}
		if strings.TrimSpace(d.ID) == "" {
			unknown = true
		} else if !comparisonID(d.ID) {
			contradictory = true
		} else {
			if _, ok := ids[d.ID]; ok {
				contradictory = true
			}
			ids[d.ID] = struct{}{}
			if d.ID == selectedID {
				selected, found = d, true
			}
		}
	}
	if contradictory {
		return DeviceObservation{}, false, "excluded", "unified accelerator reports duplicate identity or a separate memory pool"
	}
	if unknown {
		return DeviceObservation{}, false, "unknown", "unified accelerator identity is incomplete"
	}
	return selected, found, "", ""
}

func checkedAdd(a, b int64) (int64, bool) {
	if a < 0 || b < 0 || a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func checkedMul(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a < 0 || b < 0 || a > math.MaxInt64/b {
		return 0, false
	}
	return a * b, true
}
