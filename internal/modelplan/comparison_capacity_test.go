package modelplan

import (
	"math"
	"strings"
	"testing"
)

func TestCapacityForHostAndDiscretePools(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*HostObservation, *Worker)
		mode   string
		status string
	}{
		{name: "exact fit", mutate: func(h *HostObservation, w *Worker) {
			*w.RAM = *budgetDemand(0, 762, 100, 20)
			*w.VRAM = *budgetDemand(400, 0, 70, 20)
		}, mode: "accelerator", status: "eligible"},
		{name: "one MiB over host", mutate: func(h *HostObservation, w *Worker) {
			*w.RAM = *budgetDemand(0, 763, 100, 20)
		}, mode: "accelerator", status: "excluded"},
		{name: "device hold", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].OutstandingMiB = budgetInt64(100)
		}, mode: "accelerator", status: "excluded"},
		{name: "missing device outstanding", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].OutstandingMiB = nil
		}, mode: "accelerator", status: "unknown"},
		{name: "missing host free", mutate: func(h *HostObservation, w *Worker) {
			h.FreeMiB = nil
		}, mode: "accelerator", status: "unknown"},
		{name: "negative RAM demand", mutate: func(h *HostObservation, w *Worker) {
			w.RAM.WeightsMiB = budgetInt64(-1)
		}, mode: "accelerator", status: "excluded"},
		{name: "zero host headroom", mutate: func(h *HostObservation, w *Worker) {
			w.RAM.HeadroomMiB = budgetInt64(0)
		}, mode: "accelerator", status: "excluded"},
		{name: "zero device free is observed", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].FreeMiB = budgetInt64(0)
		}, mode: "accelerator", status: "excluded"},
		{name: "duplicate index", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(0), Idle: budgetBool(true), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900), OutstandingMiB: budgetInt64(0)})
		}, mode: "accelerator", status: "excluded"},
		{name: "sibling capacity cannot be borrowed", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].FreeMiB = budgetInt64(100)
			h.Devices = append(h.Devices, DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(1), Idle: budgetBool(true), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(1000), OutstandingMiB: budgetInt64(0)})
		}, mode: "accelerator", status: "excluded"},
		{name: "blank fingerprint is unknown", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].ID = "  \t"
		}, mode: "accelerator", status: "unknown"},
		{name: "malformed fingerprint is excluded", mutate: func(h *HostObservation, w *Worker) {
			h.Devices[0].ID = "gpu-0"
		}, mode: "accelerator", status: "excluded"},
		{name: "unattributable sibling hold is unknown", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{Backend: "cuda", TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900), OutstandingMiB: budgetInt64(800)})
		}, mode: "accelerator", status: "unknown"},
		{name: "unattributable hold with missing backend is unknown", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{OutstandingMiB: budgetInt64(800)})
		}, mode: "accelerator", status: "unknown"},
		{name: "device backend conflicts with host topology", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{ID: "metal-0", Backend: "metal", Idle: budgetBool(true)})
		}, mode: "accelerator", status: "excluded"},
		{name: "sibling missing outstanding is unknown", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(1), Idle: budgetBool(false), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900)})
		}, mode: "accelerator", status: "unknown"},
		{name: "contradiction wins over missing evidence", mutate: func(h *HostObservation, w *Worker) {
			missing := DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(1), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900)}
			duplicateIndex := DeviceObservation{ID: budgetDigest("c"), Backend: "cuda", Index: budgetInt(0), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900), OutstandingMiB: budgetInt64(0)}
			h.Devices = append(h.Devices, missing, duplicateIndex)
		}, mode: "accelerator", status: "excluded"},
		{name: "negative sibling hold is excluded", mutate: func(h *HostObservation, w *Worker) {
			h.Devices = append(h.Devices, DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(1), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900), OutstandingMiB: budgetInt64(-1)})
		}, mode: "accelerator", status: "excluded"},
		{name: "checked KV multiplication", mutate: func(h *HostObservation, w *Worker) {
			w.RAM.KVPerRequestMiB = budgetInt64(math.MaxInt64)
		}, mode: "accelerator", status: "excluded"},
		{name: "missing explicit demand component", mutate: func(h *HostObservation, w *Worker) {
			w.RAM.WeightsMiB = nil
		}, mode: "accelerator", status: "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, w := budgetStandardCUDA()
			tt.mutate(&h, &w)
			budgets, status, _ := capacityFor(h, w, tt.mode, 2)
			if status != tt.status {
				t.Fatalf("capacityFor status = %q, want %q", status, tt.status)
			}
			if tt.name == "exact fit" && (len(budgets) != 2 || budgets[0].RemainingMiB != 0 || budgets[1].RemainingMiB != 0) {
				t.Fatalf("exact-fit budgets = %#v", budgets)
			}
		})
	}
}

func TestCapacityForMissingTopologyIsUnknown(t *testing.T) {
	h, w := budgetStandardCUDA()
	h.Topology = " \t"
	if _, status, _ := capacityFor(h, w, "accelerator", 1); status != "unknown" {
		t.Fatalf("missing topology status = %q, want unknown", status)
	}
}

func TestCapacityForDeviceEvidenceClassificationIsOrderIndependent(t *testing.T) {
	h, w := budgetStandardCUDA()
	missing := DeviceObservation{ID: budgetDigest("b"), Backend: "cuda", Index: budgetInt(1), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900)}
	duplicateIndex := DeviceObservation{ID: budgetDigest("c"), Backend: "cuda", Index: budgetInt(0), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(900), OutstandingMiB: budgetInt64(0)}
	h.Devices = append(h.Devices, missing, duplicateIndex)
	_, statusForward, reasonForward := capacityFor(h, w, "accelerator", 1)
	h.Devices[1], h.Devices[2] = h.Devices[2], h.Devices[1]
	_, statusReverse, reasonReverse := capacityFor(h, w, "accelerator", 1)
	if statusForward != "excluded" || statusReverse != statusForward || reasonReverse != reasonForward {
		t.Fatalf("forward %q %q; reverse %q %q", statusForward, reasonForward, statusReverse, reasonReverse)
	}
}

func TestCapacityForCPUAndAssistedShapes(t *testing.T) {
	h, w := budgetStandardCUDA()
	w.Backend, w.Device, w.VRAM = "cpu", "", nil
	w.RAM = budgetDemand(100, 20, 100, 20)
	if _, status, _ := capacityFor(h, w, "cpu", 2); status != "eligible" {
		t.Fatalf("CPU status = %q, want eligible", status)
	}
	if _, status, _ := capacityFor(h, w, "accelerator", 2); status != "excluded" {
		t.Fatalf("CPU accelerator mode status = %q, want excluded", status)
	}

	h, w = budgetStandardCUDA()
	w.RAM = budgetDemand(100, 1, 100, 20)
	if _, status, _ := capacityFor(h, w, "assisted", 2); status != "eligible" {
		t.Fatalf("assisted status = %q, want eligible", status)
	}
	w.RAM.WeightsMiB = budgetInt64(0)
	if _, status, _ := capacityFor(h, w, "assisted", 2); status != "excluded" {
		t.Fatalf("assisted without RAM weights status = %q, want excluded", status)
	}
}

func TestCapacityForUnifiedHostAndGroupShapes(t *testing.T) {
	h := budgetUnified()
	w := Worker{Host: h.ID, Backend: "metal", Device: "metal-0", RAM: budgetDemand(100, 10, 100, 20)}
	b, status, _ := capacityFor(h, w, "accelerator", 2)
	if status != "eligible" || len(b) != 1 || b[0].Pool != "ram" || b[0].AvailableMiB != 1490 || b[0].ReservedMiB != 254 {
		t.Fatalf("unified accelerator budgets/status = %#v, %q", b, status)
	}
	h.UnifiedOutstandingMiB = nil
	if _, status, _ = capacityFor(h, w, "cpu", 2); status != "unknown" {
		t.Fatalf("unified CPU without hold evidence status = %q, want unknown", status)
	}
	h.UnifiedOutstandingMiB = budgetInt64(154)
	h.Devices[0].TotalMiB = budgetInt64(500)
	if _, status, _ = capacityFor(h, w, "accelerator", 2); status != "excluded" {
		t.Fatalf("unified device with separate memory status = %q, want excluded", status)
	}

	h, w = budgetStandardCUDA()
	w.RAM = budgetDemand(0, 0, 100, 20)
	w.VRAM.KVPerRequestMiB = budgetInt64(1)
	if _, status, _ = capacityFor(h, w, "group", 2); status != "eligible" {
		t.Fatalf("discrete group worker status = %q, want eligible", status)
	}
	w.RAM.WeightsMiB = budgetInt64(1)
	if _, status, _ = capacityFor(h, w, "group", 2); status != "excluded" {
		t.Fatalf("group with host weights status = %q, want excluded", status)
	}
	w.Backend, w.Device, w.VRAM = "metal", "metal-0", nil
	h.Topology = "unified"
	h.UnifiedOutstandingMiB = budgetInt64(0)
	h.Devices = []DeviceObservation{{ID: "metal-0", Backend: "metal", Idle: budgetBool(true)}}
	w.RAM.KVPerRequestMiB = budgetInt64(1)
	if _, status, _ = capacityFor(h, w, "group", 2); status != "eligible" {
		t.Fatalf("unified group status = %q, want eligible", status)
	}
}

func TestCapacityForChecksArithmeticAndHostConsistency(t *testing.T) {
	h, w := budgetStandardCUDA()
	w.RAM = budgetDemand(math.MaxInt64, 0, 1, 1)
	if _, status, _ := capacityFor(h, w, "accelerator", 1); status != "excluded" {
		t.Fatalf("demand sum overflow status = %q, want excluded", status)
	}
	h, w = budgetStandardCUDA()
	*h.AllocatableMiB++
	if _, status, _ := capacityFor(h, w, "accelerator", 1); status != "excluded" {
		t.Fatalf("inconsistent allocatable status = %q, want excluded", status)
	}
}

func budgetStandardCUDA() (HostObservation, Worker) {
	h := HostObservation{ID: "host.example", Topology: "standard", TotalMiB: budgetInt64(2000), FreeMiB: budgetInt64(1800), SystemReserveMiB: budgetInt64(256), ReservedMiB: budgetInt64(100), AllocatableMiB: budgetInt64(1644), Devices: []DeviceObservation{{ID: budgetDigest("a"), Backend: "cuda", Index: budgetInt(0), Idle: budgetBool(true), TotalMiB: budgetInt64(1000), FreeMiB: budgetInt64(500), OutstandingMiB: budgetInt64(10)}}}
	w := Worker{Host: h.ID, Backend: "cuda", Device: budgetDigest("a"), RAM: budgetDemand(0, 0, 100, 20), VRAM: budgetDemand(400, 0, 0, 20)}
	return h, w
}

func budgetUnified() HostObservation {
	return HostObservation{ID: "unified.example", Topology: "unified", TotalMiB: budgetInt64(2000), FreeMiB: budgetInt64(1800), SystemReserveMiB: budgetInt64(256), ReservedMiB: budgetInt64(100), AllocatableMiB: budgetInt64(1644), UnifiedOutstandingMiB: budgetInt64(154), Devices: []DeviceObservation{{ID: "metal-0", Backend: "metal", Idle: budgetBool(true)}}}
}

func budgetDigest(ch string) string { return "sha256:" + strings.Repeat(ch, 64) }

func budgetDemand(weights, kv, workspace, headroom int64) *Demand {
	return &Demand{WeightsMiB: budgetInt64(weights), KVPerRequestMiB: budgetInt64(kv), WorkspaceMiB: budgetInt64(workspace), HeadroomMiB: budgetInt64(headroom)}
}

func budgetInt64(v int64) *int64 { return &v }
func budgetInt(v int) *int       { return &v }
func budgetBool(v bool) *bool    { return &v }

func TestUnifiedHoldsExactFit(t *testing.T) {
	for _, backend := range []string{"cpu", "metal"} {
		h := budgetUnified()
		w := Worker{Host: h.ID, Backend: backend, RAM: budgetDemand(1350, 10, 100, 20)}
		mode := "cpu"
		if backend == "metal" {
			mode, w.Device = "accelerator", "metal-0"
		}
		b, status, reason := capacityFor(h, w, mode, 2)
		if status != "eligible" || len(b) != 1 || b[0].RemainingMiB != 0 {
			t.Fatalf("%s: %s %+v", backend, reason, b)
		}
		*h.UnifiedOutstandingMiB++
		b, status, reason = capacityFor(h, w, mode, 2)
		if status != "excluded" || len(b) != 1 || b[0].RemainingMiB != -1 {
			t.Fatalf("%s: %s %+v", backend, reason, b)
		}
	}
}

func TestSiblingCannotLendVRAM(t *testing.T) {
	h, w := budgetStandardCUDA()
	w.VRAM.KVPerRequestMiB = new(int64(1))
	sibling := h.Devices[0]
	sibling.ID, sibling.Index, sibling.Idle = budgetDigest("b"), new(1), new(false)
	h.Devices = append([]DeviceObservation{sibling}, h.Devices...)
	if _, s, r := capacityFor(h, w, "accelerator", 1); s != "eligible" {
		t.Fatal(s, r)
	}
	h.Devices[1].FreeMiB = new(int64(100))
	if _, s, r := capacityFor(h, w, "accelerator", 1); s != "excluded" {
		t.Fatal(s, r)
	}
	w.Device = sibling.ID
	if _, s, r := capacityFor(h, w, "accelerator", 1); s != "excluded" || r != "selected accelerator is busy" {
		t.Fatal(s, r)
	}
}

func TestUnifiedCPUConflict(t *testing.T) {
	h := budgetUnified()
	w := Worker{Host: h.ID, Backend: "cpu", RAM: budgetDemand(100, 10, 100, 20)}
	h.Devices[0].Idle = new(false)
	if _, s, r := capacityFor(h, w, "cpu", 1); s != "eligible" {
		t.Fatalf("idle irrelevant for CPU: %s %s", s, r)
	}
	h.Devices[0].OutstandingMiB = new(int64(3500))
	if _, s, r := capacityFor(h, w, "cpu", 1); s != "excluded" {
		t.Fatalf("inconsistent hold: %s %s", s, r)
	}
}
