package facts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/toasterbook88/axis/internal/models"
)

var macHardwareTypes = []string{"SPHardwareDataType", "SPMemoryDataType", "SPDisplaysDataType", "SPStorageDataType", "SPNetworkDataType", "SPPowerDataType", "SPUSBDataType", "SPPCIDataType", "SPAudioDataType"}

var macHardwareSectionByType = map[string]string{
	"SPHardwareDataType": "System",
	"SPMemoryDataType":   "Memory",
	"SPDisplaysDataType": "GPU",
	"SPStorageDataType":  "Storage",
	"SPNetworkDataType":  "Network",
	"SPPowerDataType":    "Sensors",
	"SPUSBDataType":      "Devices",
	"SPPCIDataType":      "Devices",
	"SPAudioDataType":    "Devices",
}

// Explicit field selection prevents profiler serials, UUIDs, addresses and
// battery identifiers from escaping into the report.
var macHardwareFields = map[string]string{
	"machine_name": "model", "machine_model": "model identifier", "model_number": "model number",
	"chip_type": "chip", "number_processors": "processor configuration", "physical_memory": "installed memory",
	"boot_rom_version": "boot firmware", "os_loader_version": "OS loader firmware",
	"dimm_manufacturer": "manufacturer", "dimm_type": "memory type", "dimm_size": "capacity", "dimm_speed": "speed", "dimm_status": "status", "dimm_part_number": "part number",
	"ecc_enabled": "ECC", "sppci_model": "model", "sppci_vendor": "vendor", "spdisplays_vendor": "vendor",
	"sppci_bus": "bus", "sppci_cores": "GPU cores", "spdisplays_vram": "dedicated VRAM", "spdisplays_vram_shared": "shared graphics memory", "spdisplays_mtlgpufamilysupport": "Metal support",
	"spdisplays_refresh_rate": "refresh rate", "spdisplays_pixelresolution": "display resolution", "_spdisplays_resolution": "display resolution", "spdisplays_connection_type": "connection", "spdisplays_display_type": "display type",
	"bsd_name": "BSD device", "file_system": "filesystem", "size_in_bytes": "capacity", "mount_point": "mount",
	"device_name": "device", "media_name": "media", "medium_type": "medium type", "protocol": "protocol", "smart_status": "SMART status", "partition_map_type": "partition table", "is_internal_disk": "internal",
	"interface": "interface", "hardware": "hardware", "type": "type", "sppci_link_width": "PCIe width", "sppci_link_speed": "PCIe speed", "sppci_driver_installed": "driver installed",
	"sppower_battery_cycle_count": "battery cycles", "sppower_battery_health": "battery condition", "sppower_battery_health_maximum_capacity": "battery health",
	"sppower_ac_charger_watts": "charger capacity",
	"manufacturer":             "manufacturer", "bcd_device": "device revision", "bus_power": "available bus current", "device_speed": "link speed", "extra_current_used": "extra current",
	"coreaudio_device_manufacturer": "manufacturer", "coreaudio_device_srate": "sample rate", "coreaudio_device_transport": "transport",
}

// Keep the sample interval and at least a third of the remaining frame for
// sysctl, live counters and metrics. Even without a caller deadline the CLI's
// usual 30-second allowance must not turn into 8s + nine 3s attempts.
func (c *HardwareCollector) macProfilerInventory(ctx context.Context, r *models.HardwareReport, interval time.Duration) {
	budget := 20 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, max(0, time.Until(deadline)-interval)/3*2)
	}
	profile, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	probe := func(limit time.Duration, types ...string) error {
		probeCtx, stop := context.WithTimeout(profile, limit)
		defer stop()
		if err := probeCtx.Err(); err != nil {
			return err
		}
		args := append([]string{"-json", "-detailLevel", "mini"}, types...)
		raw, err := c.run(probeCtx, "system_profiler", args...)
		if probeCtx.Err() != nil {
			return probeCtx.Err()
		}
		if err != nil {
			return err
		}
		return c.parseMacHardwareInventory(raw, r)
	}

	err := probe(min(8*time.Second, budget/2), macHardwareTypes...)
	if err == nil {
		return
	}
	// A missing or forbidden executable cannot be repaired by isolating types.
	retry := errors.Is(err, errHardwareReadDenied) || (!errors.Is(err, exec.ErrNotFound) && !errors.Is(err, fs.ErrPermission))
	deadline, _ := profile.Deadline()
	for i, typ := range macHardwareTypes {
		if retry {
			// Let fast probes donate their unused time to the remaining types.
			share := time.Until(deadline) / time.Duration(len(macHardwareTypes)-i)
			err = probe(min(3*time.Second, share), typ)
		}
		if err != nil {
			d := hardwareDevice(strings.ToLower(typ), typ)
			d.Specs = append(d.Specs, c.unavailable("inventory", "system_profiler "+typ, err))
			s := hardwareSection(r, macHardwareSectionByType[typ])
			s.Devices = append(s.Devices, d)
		}
	}
}

func (c *HardwareCollector) macHardwareInventory(ctx context.Context, r *models.HardwareReport, interval time.Duration) {
	c.macProfilerInventory(ctx, r, interval)
	d := hardwareDevice("cpu", "Processor")
	keys := []string{"machdep.cpu.brand_string", "hw.model", "hw.physicalcpu", "hw.logicalcpu", "hw.packages", "hw.cachelinesize", "hw.l1icachesize", "hw.l1dcachesize", "hw.l2cachesize", "hw.l3cachesize", "hw.cpufrequency", "hw.cpufrequency_min", "hw.cpufrequency_max", "machdep.cpu.features", "machdep.cpu.leaf7_features", "hw.perflevel0.physicalcpu", "hw.perflevel1.physicalcpu"}
	raw, probeErr := c.run(ctx, "sysctl", keys...)
	values := hardwareKeyValues(string(raw), ":")
	for _, key := range keys {
		if v := values[key]; v != "" {
			unit := ""
			var value any = v
			if n, ok := hardwareNumber(v); ok {
				value = n
				if strings.Contains(key, "cachesize") || strings.HasSuffix(key, "cachelinesize") {
					unit = "bytes"
				}
				if strings.Contains(key, "cpufrequency") {
					unit = "Hz"
				}
			}
			d.Specs = append(d.Specs, c.reading(key, value, unit, "sysctl "+key))
		} else {
			d.Specs = append(d.Specs, c.unavailable(key, "sysctl "+key, probeErr))
		}
	}
	hardwareSection(r, "CPU").Devices = append(hardwareSection(r, "CPU").Devices, d)
	mem := hardwareDevice("memory", "System memory")
	raw, e := c.run(ctx, "sysctl", "-n", "hw.memsize")
	if n, ok := hardwareNumber(string(raw)); e == nil && ok {
		mem.Specs = append(mem.Specs, c.reading("capacity", n, "bytes", "sysctl hw.memsize"))
	} else {
		mem.Specs = append(mem.Specs, c.unavailable("capacity", "sysctl hw.memsize", e))
	}
	raw, e = c.run(ctx, "sysctl", "-n", "hw.optional.arm64")
	if e == nil && strings.TrimSpace(string(raw)) == "1" {
		mem.Specs = append(mem.Specs, c.reading("topology", "unified CPU/GPU memory; no separate dedicated VRAM total", "", "sysctl hw.optional.arm64"))
	}
	hardwareSection(r, "Memory").Devices = append([]models.HardwareDevice{mem}, hardwareSection(r, "Memory").Devices...)
	sensors := hardwareDevice("sensors", "Thermal and power sensors")
	sensors.Specs = append(sensors.Specs, c.unavailable("temperatures, fan RPM, CPU/GPU watts", "macOS unprivileged interfaces", nil))
	hardwareSection(r, "Sensors").Devices = append(hardwareSection(r, "Sensors").Devices, sensors)
}

func (c *HardwareCollector) parseMacHardwareInventory(raw []byte, r *models.HardwareReport) error {
	var tree map[string][]map[string]any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return err
	}
	section := macHardwareSectionByType
	for _, typ := range macHardwareTypes {
		nextID := 0
		var walk func(map[string]any, string, string)
		walk = func(n map[string]any, parent, recordKey string) {
			name, _ := n["_name"].(string)
			if name == "" {
				name = typ
			}
			if model, ok := n["sppci_model"].(string); ok && model != "" {
				name = model
			}
			if model, ok := n["machine_name"].(string); ok && model != "" {
				name = model
			}
			storageDescription := typ == "SPStorageDataType" && recordKey == "physical_drive"
			if storageDescription {
				name, _ = n["device_name"].(string)
				name = strings.TrimSpace(name)
				if name == "" {
					name, _ = n["media_name"].(string)
					name = strings.TrimSpace(name)
				}
				if name == "" {
					name = "Unidentified backing device"
				}
			}
			s := hardwareSection(r, section[typ])
			d := hardwareDevice(fmt.Sprintf("%s-%d", typ, nextID), name)
			nextID++
			if id, ok := n["bsd_name"].(string); ok && strings.TrimSpace(id) != "" {
				d.ID = strings.TrimSpace(id)
			}
			// Network metrics join by the local interface name, not service order.
			if id, ok := n["interface"].(string); ok && strings.TrimSpace(id) != "" {
				d.ID = strings.TrimSpace(id)
			}
			if storageDescription && parent != "" && d.ID == parent {
				// A nested identity equal to its containing volume cannot establish
				// a parent edge or safely reuse the volume's report record.
				d.ID = fmt.Sprintf("%s-%d", typ, nextID-1)
			}
			for _, key := range slices.Sorted(maps.Keys(n)) {
				value := n[key]
				if label, ok := macHardwareFields[key]; ok {
					switch value.(type) {
					case string, float64, bool:
						unit := ""
						if strings.HasSuffix(key, "_in_bytes") {
							unit = "bytes"
						}
						d.Specs = append(d.Specs, c.reading(label, value, unit, "system_profiler "+typ))
					}
				}
			}
			if len(d.Specs) > 0 || storageDescription {
				if parent != "" && parent != d.ID {
					parentName := "parent"
					if typ == "SPStorageDataType" {
						parentName = "profiler parent"
					}
					d.Specs = append(d.Specs, c.reading(parentName, parent, "", "system_profiler "+typ))
				} else if typ == "SPStorageDataType" && parent == "" {
					backingID, ok := macStorageBackingBSDName(n)
					if ok && backingID != d.ID {
						d.Specs = append(d.Specs, c.reading("parent", backingID, "", "system_profiler "+typ))
					} else {
						d.Specs = append(d.Specs, c.unavailable("parent", "system_profiler "+typ, hardwareIssue("backing device not identified by system_profiler")))
					}
				}
				index := slices.IndexFunc(s.Devices, func(existing models.HardwareDevice) bool { return existing.ID == d.ID })
				if index < 0 {
					s.Devices = append(s.Devices, d)
				} else {
					s.Devices[index].Specs = append(s.Devices[index].Specs, d.Specs...)
				}
				parent = d.ID
			}
			for _, key := range slices.Sorted(maps.Keys(n)) {
				switch x := n[key].(type) {
				case map[string]any:
					walk(x, parent, key)
				case []any:
					for _, v := range x {
						if child, ok := v.(map[string]any); ok {
							walk(child, parent, key)
						}
					}
				}
			}
		}
		for _, n := range tree[typ] {
			walk(n, "", "")
		}
	}
	return nil
}

// macStorageBackingBSDName accepts only a device identity attached directly to
// the nested physical_drive record. Model and media descriptions are not IDs.
func macStorageBackingBSDName(volume map[string]any) (string, bool) {
	drive, ok := volume["physical_drive"].(map[string]any)
	if !ok {
		return "", false
	}
	id, ok := drive["bsd_name"].(string)
	id = strings.TrimSpace(id)
	return id, ok && id != ""
}

var macCPUUsage = regexp.MustCompile(`CPU usage:\s*([\d.]+)% user,\s*([\d.]+)% sys,\s*([\d.]+)% idle`)
var macVMPageSize = regexp.MustCompile(`page size of (\d+) bytes`)

func parseMacVM(raw string) map[string]uint64 {
	result := map[string]uint64{}
	match := macVMPageSize.FindStringSubmatch(raw)
	if len(match) != 2 {
		return result
	}
	size, err := strconv.ParseUint(match[1], 10, 64)
	if err != nil || size < 1024 || size&(size-1) != 0 {
		return result
	}
	for key, v := range hardwareKeyValues(raw, ":") {
		n, err := strconv.ParseUint(strings.TrimSuffix(v, "."), 10, 64)
		if err == nil && n <= math.MaxUint64/size {
			result[key] = n * size
		}
	}
	return result
}

func (c *HardwareCollector) macHardwareMetrics(ctx context.Context, r *models.HardwareReport) {
	c.macCPUMetrics(ctx, r)
	c.macMemoryMetrics(ctx, r)
	c.macPowerMetrics(ctx, r)
	c.hardwareVolumes(ctx, r)
	c.macNetworkMetrics(ctx, r)
	c.macGPUMetrics(ctx, r)
}

func (c *HardwareCollector) macCPUMetrics(ctx context.Context, r *models.HardwareReport) {
	raw, err := c.run(ctx, "top", "-l", "2", "-s", "1", "-n", "0")
	cpu := &hardwareSection(r, "CPU").Devices[0]
	matches := macCPUUsage.FindAllStringSubmatch(string(raw), -1)
	values := []float64{}
	if err == nil && len(matches) >= 2 {
		for _, text := range matches[len(matches)-1][1:] {
			n, ok := hardwareNumber(text)
			if !ok || n < 0 || n > 100 {
				values = nil
				break
			}
			values = append(values, n)
		}
	}
	if len(values) == 3 && math.Abs(values[0]+values[1]+values[2]-100) <= 1 {
		for i, key := range []string{"user", "system", "idle"} {
			v := c.reading(key, values[i], "%", "top -l 2 -s 1 (second frame, 1s sample)")
			v.SampleSeconds = 1
			cpu.Metrics = append(cpu.Metrics, v)
		}
	} else {
		cpu.Metrics = append(cpu.Metrics, c.unavailable("CPU utilization", "top -l 2 -s 1", err))
	}
	cpu.Metrics = append(cpu.Metrics, c.unavailable("per-core utilization and current clocks", "macOS unprivileged interfaces", nil))
}

var macSwapUsage = regexp.MustCompile(`(total|used|free) =\s*([\d.]+)([KMGTP])`)

func (c *HardwareCollector) macMemoryMetrics(ctx context.Context, r *models.HardwareReport) {
	mem := &hardwareSection(r, "Memory").Devices[0]
	raw, err := c.run(ctx, "vm_stat")
	values := map[string]uint64{}
	if err == nil {
		values = parseMacVM(string(raw))
	}
	for _, key := range []string{"Pages free", "Pages active", "Pages inactive", "Pages speculative", "Pages wired down", "Pages purgeable", "Pages occupied by compressor"} {
		if value, ok := values[key]; ok {
			mem.Metrics = append(mem.Metrics, c.reading(key, value, "bytes", "vm_stat"))
		} else {
			mem.Metrics = append(mem.Metrics, c.unavailable(key, "vm_stat", err))
		}
	}
	raw, err = c.run(ctx, "sysctl", "vm.swapusage")
	swap := map[string]float64{}
	if err == nil {
		for _, m := range macSwapUsage.FindAllStringSubmatch(string(raw), -1) {
			n, ok := hardwareNumber(m[2])
			if !ok || n < 0 {
				continue
			}
			power := strings.Index("KMGTP", m[3]) + 1
			value := n * math.Pow(1024, float64(power))
			if !math.IsInf(value, 0) {
				swap[m[1]] = value
			}
		}
	}
	for _, key := range []string{"total", "used", "free"} {
		if value, ok := swap[key]; ok {
			mem.Metrics = append(mem.Metrics, c.reading("swap "+key, value, "bytes", "sysctl vm.swapusage"))
		} else {
			mem.Metrics = append(mem.Metrics, c.unavailable("swap "+key, "sysctl vm.swapusage", err))
		}
	}
}

var macBatteryPercent = regexp.MustCompile(`(\d+)%`)

func (c *HardwareCollector) macPowerMetrics(ctx context.Context, r *models.HardwareReport) {
	raw, err := c.run(ctx, "pmset", "-g", "batt")
	power := hardwareDevice("power", "Power source")
	source := ""
	if err == nil {
		if strings.Contains(string(raw), "'AC Power'") {
			source = "AC"
		}
		if strings.Contains(string(raw), "'Battery Power'") {
			source = "battery"
		}
	}
	if source != "" {
		power.Metrics = append(power.Metrics, c.reading("source", source, "", "pmset -g batt"))
	} else {
		power.Metrics = append(power.Metrics, c.unavailable("power source", "pmset -g batt", err))
	}
	if match := macBatteryPercent.FindStringSubmatch(string(raw)); err == nil && len(match) == 2 {
		value, e := strconv.ParseUint(match[1], 10, 64)
		if e == nil && value <= 100 {
			power.Metrics = append(power.Metrics, c.reading("charge", value, "%", "pmset -g batt"))
		} else {
			power.Metrics = append(power.Metrics, c.unavailable("charge", "pmset -g batt", hardwareIssue("invalid battery percentage")))
		}
	}
	hardwareSection(r, "Sensors").Devices = append(hardwareSection(r, "Sensors").Devices, power)
}

var macGPUCounter = regexp.MustCompile(`"(Device Utilization %|Renderer Utilization %|Tiler Utilization %|In use system memory|Alloc system memory)"=(\d+)`)

func (c *HardwareCollector) macGPUMetrics(ctx context.Context, r *models.HardwareReport) {
	raw, err := c.run(ctx, "ioreg", "-r", "-c", "IOAccelerator", "-d", "1", "-l", "-w", "0")
	found := false
	if err != nil {
		raw = nil
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		if !strings.Contains(line, `"PerformanceStatistics"`) {
			continue
		}
		matches := macGPUCounter.FindAllStringSubmatch(line, -1)
		if len(matches) == 0 {
			continue
		}
		found = true
		d := hardwareDevice(fmt.Sprintf("accelerator-%d", len(hardwareSection(r, "GPU").Devices)), "GPU accelerator (driver counters)")
		for _, m := range matches {
			n, e := strconv.ParseUint(m[2], 10, 64)
			unit := "bytes"
			if strings.HasSuffix(m[1], "%") {
				unit = "%"
			}
			if e == nil && (unit != "%" || n <= 100) {
				d.Metrics = append(d.Metrics, c.reading(m[1], n, unit, "ioreg IOAccelerator PerformanceStatistics"))
			} else {
				d.Metrics = append(d.Metrics, c.unavailable(m[1], "ioreg IOAccelerator PerformanceStatistics", hardwareIssue("invalid GPU driver counter")))
			}
		}
		d.Metrics = append(d.Metrics, c.unavailable("GPU clocks and power", "macOS unprivileged interfaces", nil))
		hardwareSection(r, "GPU").Devices = append(hardwareSection(r, "GPU").Devices, d)
	}
	if !found {
		hardwareSection(r, "GPU").Devices[0].Metrics = append(hardwareSection(r, "GPU").Devices[0].Metrics, c.unavailable("GPU utilization and memory activity", "ioreg IOAccelerator", err))
	}
}

// Only link characteristics are retained from ifconfig; hardware addresses and
// IPv4/IPv6 addresses are deliberately excluded.
func (c *HardwareCollector) macNetworkMetrics(ctx context.Context, r *models.HardwareReport) {
	raw, err := c.run(ctx, "ifconfig", "-a")
	if err != nil {
		hardwareSection(r, "Network").Devices[0].Metrics = append(hardwareSection(r, "Network").Devices[0].Metrics, c.unavailable("link characteristics", "ifconfig -a", err))
		return
	}
	links := map[string]map[string]string{}
	current := ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		if line != "" && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, " ") {
			name, _, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			current = name
			links[current] = map[string]string{}
			f := strings.Fields(line)
			for i := range f {
				if f[i] == "mtu" && i+1 < len(f) {
					links[current]["MTU"] = f[i+1]
				}
			}
			continue
		}
		if current == "" {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if ok && (k == "media" || k == "status") {
			links[current][k] = strings.TrimSpace(v)
		}
	}
	s := hardwareSection(r, "Network")
	for i := range s.Devices {
		d := &s.Devices[i]
		for _, key := range []string{"MTU", "media", "status"} {
			if value := links[d.ID][key]; value != "" {
				d.Metrics = append(d.Metrics, c.reading(key, value, "", "ifconfig -a"))
			}
		}
	}
}
