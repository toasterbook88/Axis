package facts

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"al.essio.dev/pkg/shellescape"
	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/transport"
)

// RemoteCollector collects facts from a remote node via SSH.
// The Executor interface keeps the collection path decoupled from the current
// transport implementation.
type RemoteCollector struct {
	NodeName string
	Role     string
	Hostname string
	Exec     transport.Executor
	// Labels carries operator-declared capability tags from NodeConfig;
	// assigned state, propagated verbatim into NodeFacts.Labels.
	Labels map[string]string
}

// NewRemoteCollector creates a remote fact collector.
func NewRemoteCollector(name, role, hostname string, exec transport.Executor) *RemoteCollector {
	return &RemoteCollector{NodeName: name, Role: role, Hostname: hostname, Exec: exec}
}

// Collect gathers facts from the remote node.
// Maps failures precisely:
//   - connect/first-command fail → unreachable
//   - subsequent command fail → partial
//
// Collection strategy:
//  1. Force bash for all remote probes (avoids non-POSIX login shells for scripts).
//  2. Run a one-shot fact bundle (one SSH session worth of shell work).
//  3. Always run best-effort AI resident discovery (ollama/llama/mlx) + TurboQuant.
func (c *RemoteCollector) Collect(ctx context.Context) (*models.NodeFacts, error) {
	facts := &models.NodeFacts{
		Name: c.NodeName,
		Role: c.Role,
		// SSHTarget is the configured dial address. Hostname is overwritten below
		// with the observed machine hostname after connect; classification must
		// keep using SSHTarget for the route in use.
		SSHTarget:   c.Hostname,
		Hostname:    c.Hostname, // fallback until observed hostname is collected
		Status:      models.StatusComplete,
		CollectedAt: time.Now().UTC(),
	}
	facts.Labels = c.Labels

	// Wrap executor so every Run uses bash --noprofile --norc (bundle + legacy).
	// Shared transport wrapper — the same fish-safe launcher the guarded
	// execution path applies.
	c.Exec = transport.WithBashForced(c.Exec)

	if err := c.Exec.Connect(ctx); err != nil {
		facts.Status = models.StatusUnreachable
		facts.Error = err.Error()
		return facts, nil
	}
	defer c.Exec.Close()

	if exposer, ok := c.Exec.(interface{ HandshakeLatencyMs() int64 }); ok {
		facts.SSHHandshakeLatencyMs = exposer.HandshakeLatencyMs()
	}
	// Prefer the host that actually connected (may be an endpoint fallback).
	if ch, ok := c.Exec.(interface{ ConnectedHost() string }); ok {
		if host := strings.TrimSpace(ch.ConnectedHost()); host != "" {
			facts.SSHTarget = host
		}
	}

	// Single remote bash script for core facts. Bundle failure falls back to the legacy
	// multi-Run collector so the node still contributes partial field data to placement,
	// unless the context expired (timeout or cancellation), where running legacy probes would stall.
	if !c.tryBundleCollect(ctx, facts) {
		if ctx.Err() != nil {
			facts.Status = models.StatusUnreachable
			facts.Error = fmt.Sprintf("remote fact bundle timed out or canceled: %v", ctx.Err())
			return facts, nil
		}
		c.collectLegacy(ctx, facts)
		facts.PartialReasons = append(facts.PartialReasons, models.PartialReason{
			Probe:   "fact_bundle",
			Message: "remote fact bundle failed or returned unparseable output; fell back to legacy probes",
		})
	}

	if ctx.Err() == nil {
		c.discoverAppleFoundationModels(ctx, facts) // AI discovery, bash-forced. Apple (~1s) first: a slow disk scan once starved it.
		ollamaInfo, residentModels := c.discoverOllamaRobust(ctx)
		if ollamaInfo.Installed {
			facts.Ollama = &ollamaInfo
			facts.ResidentModels = append(facts.ResidentModels[:0], residentModels...)
			facts.Tools = appendToolUnique(facts.Tools, models.ToolInfo{
				Name:    "ollama",
				Path:    ollamaInfo.Path,
				Version: ollamaInfo.Version,
				Class:   models.ToolClassAICLI,
			})
		}
		if llamaResidents, err := c.discoverLlamaServerRobust(ctx); err != nil {
			facts.PartialReasons = append(facts.PartialReasons, models.PartialReason{
				Probe:   "llama_server",
				Message: err.Error(),
			})
		} else {
			facts.ResidentModels = append(facts.ResidentModels, llamaResidents...)
		}
		facts.ResidentModels = append(facts.ResidentModels, c.discoverMLXRobust(ctx)...)
		facts.LocalEndpoints = discoverLocalEndpoints(ctx, facts, c.Exec.Run) // after the engine probes: it skips their ports
		c.discoverDiskWeights(ctx, facts)
		facts.TurboQuant = detectTurboQuantSupport(ctx, facts.OS, facts.Arch, facts.Tools, facts.Resources, facts.Ollama, func(ctx context.Context, cmd string) (string, error) {
			return c.Exec.Run(ctx, cmd)
		})
	}

	if len(facts.PartialReasons) > 0 && facts.Status == models.StatusComplete {
		facts.Status = models.StatusPartial
	}
	if facts.Status == models.StatusPartial && facts.Error == "" && len(facts.PartialReasons) > 0 {
		facts.Error = models.FormatPartialReasons(facts.PartialReasons)
	}
	facts.PopulateMemoryMetrics()
	facts.RecordDirectRuntime(ctx.Err())
	return facts, nil
}

func appendToolUnique(tools []models.ToolInfo, add models.ToolInfo) []models.ToolInfo {
	for _, t := range tools {
		if t.Name == add.Name {
			return tools
		}
	}
	return append(tools, add)
}

// collectLegacy is the pre-bundle multi-Run fact path (full field coverage).
func (c *RemoteCollector) collectLegacy(ctx context.Context, facts *models.NodeFacts) {
	partial := false
	note := func(probe string, err error) {
		partial = true
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		facts.PartialReasons = append(facts.PartialReasons, models.PartialReason{Probe: probe, Message: msg})
	}

	osOut, err := c.Exec.Run(ctx, "uname -s")
	if err != nil {
		note("uname_s", err)
	}
	osName := strings.ToLower(strings.TrimSpace(osOut))
	facts.OS = osName
	if hostname, err := detectRemoteHostname(ctx, c.Exec); err != nil {
		note("hostname", err)
		facts.Hostname = c.Hostname
	} else {
		facts.Hostname = hostname
	}
	facts.Identity = detectRemoteNodeIdentity(ctx, c.Exec, osName)

	if archOut, err := c.Exec.Run(ctx, "uname -m"); err != nil {
		note("uname_m", err)
	} else {
		facts.Arch = strings.TrimSpace(archOut)
	}

	var verCmd string
	if osName == "darwin" {
		verCmd = "sw_vers -productVersion"
	} else {
		verCmd = "uname -r"
	}
	if verOut, err := c.Exec.Run(ctx, verCmd); err != nil {
		note("os_version", err)
	} else {
		facts.OSVersion = strings.TrimSpace(verOut)
	}

	res, resPartial := c.remoteResources(ctx, osName, facts.Arch, facts.Identity)
	facts.Resources = res
	if resPartial {
		note("resources", fmt.Errorf("one or more resource probes failed"))
	}

	facts.Addresses = c.remoteAddresses(ctx)
	facts.Tools = c.remoteTools(ctx)

	if partial {
		facts.Status = models.StatusPartial
	} else {
		facts.Status = models.StatusComplete
	}
}

func (c *RemoteCollector) remoteResources(ctx context.Context, osName, arch string, identity *models.NodeIdentity) (*models.Resources, bool) {
	r := &models.Resources{Pressure: "none"}
	partial := false

	// CPU cores
	var coresCmd, modelCmd string
	if osName == "darwin" {
		coresCmd = "sysctl -n hw.ncpu"
		modelCmd = "sysctl -n machdep.cpu.brand_string 2>/dev/null || sysctl -n hw.model"
	} else {
		coresCmd = "nproc"
		modelCmd = "grep -m1 'model name' /proc/cpuinfo 2>/dev/null | cut -d: -f2"
	}

	if out, err := c.Exec.Run(ctx, coresCmd); err != nil {
		partial = true
	} else {
		r.CPUCores, _ = strconv.Atoi(strings.TrimSpace(out))
	}

	if out, err := c.Exec.Run(ctx, modelCmd); err == nil {
		r.CPUModel = strings.TrimSpace(out)
	}
	r.MemoryTopology, r.MemoryClass = DetectMemoryTopology(osName, arch, r.CPUModel)

	// RAM
	if osName == "darwin" {
		if out, err := c.Exec.Run(ctx, "sysctl -n hw.memsize"); err != nil {
			partial = true
		} else {
			totalBytes, _ := strconv.ParseInt(strings.TrimSpace(out), 10, 64)
			r.RAMTotalMB = totalBytes / (1024 * 1024)
		}
		if out, err := c.Exec.Run(ctx, "vm_stat"); err != nil {
			partial = true
		} else {
			r.RAMFreeMB = parseDarwinFreeRAM(out)
		}
	} else {
		if out, err := c.Exec.Run(ctx, `grep -E 'MemTotal|MemAvailable|MemFree' /proc/meminfo`); err != nil {
			partial = true
		} else {
			total, avail, err := parseLinuxMeminfo(out)
			if err != nil {
				partial = true
			} else {
				r.RAMTotalMB = total
				r.RAMFreeMB = avail
			}
		}
	}

	if r.RAMTotalMB > 0 {
		r.Pressure = computePressure(r.RAMTotalMB, r.RAMFreeMB)
		r.PressureSource = "free-ram"
	}

	if source, level, stall10, someAvg10, fullAvg10, ok := c.remotePressureSignal(ctx, osName); ok {
		r.Pressure = mergePressureLevels(r.Pressure, level)
		r.PressureSource = source
		r.PressureStall10 = stall10
		r.MemoryPSISomeAvg10 = someAvg10
		r.MemoryPSIFullAvg10 = fullAvg10
	}

	var loadCmd string
	if osName == "darwin" {
		loadCmd = "sysctl -n vm.loadavg"
	} else {
		loadCmd = "cat /proc/loadavg"
	}
	if out, err := c.Exec.Run(ctx, loadCmd); err != nil {
		partial = true
	} else {
		var load1, load5, load15 float64
		var parseErr error
		if osName == "darwin" {
			load1, load5, load15, parseErr = parseDarwinLoadavg(out)
		} else {
			load1, load5, load15, parseErr = parseLoadavgFields(out)
		}
		if parseErr != nil {
			partial = true
		} else {
			r.Load1M = load1
			r.Load5M = load5
			r.Load15M = load15
		}
	}

	// Disk
	if out, err := c.Exec.Run(ctx, "df -kP /"); err != nil {
		partial = true
	} else {
		total, free, err := parseDFOutput(out)
		if err != nil {
			partial = true
		} else {
			r.DiskTotalGB = total
			r.DiskFreeGB = free
		}
	}

	if out, err := c.Exec.Run(ctx, "df -kPl"); err == nil {
		if vols, err := ParseDFVolumes(out); err == nil {
			r.Volumes = vols
		}
	}
	if out, err := c.Exec.Run(ctx, `if [ -r /proc/mounts ]; then cat /proc/mounts; else mount; fi`); err == nil {
		r.Volumes = mergeVolumes(r.Volumes, ParseMountNetworkVolumes(out))
	}
	if !strings.EqualFold(osName, "darwin") {
		if out, err := c.Exec.Run(ctx, sysfsBlockTableCmd); err == nil {
			ApplySysfsBlockTable(r.Volumes, out)
		}
	}

	if strings.EqualFold(osName, "darwin") {
		for i := range r.Volumes {
			v := &r.Volumes[i]
			if v.Kind == "network" || v.Device == "" {
				continue
			}
			out, err := c.Exec.Run(ctx, "diskutil info "+posixSingleQuote(v.Device))

			if err != nil {
				continue
			}
			applyDiskutilObservation(v, out)
		}
	}

	// GPU (best-effort)
	var gpuCmd string
	if osName == "darwin" {
		gpuCmd = darwinGPUCollectCommand()
	} else {
		// Try nvidia-smi first, fall back to lspci.
		gpuCmd = linuxGPUCollectCommand()
	}
	if out, err := c.Exec.Run(ctx, gpuCmd); err == nil {
		if gpus := parseGPUCollectOutput(identity, out); gpus != nil {
			r.GPUs = gpus
		}
	}

	// Storage class (best-effort)
	r.StorageClass = c.remoteStorageClass(ctx, osName)

	// Battery and thermal (best-effort)
	if pct, ok := c.remoteBatteryPercent(ctx, osName); ok {
		r.BatteryPercent = &pct
	}
	r.PowerSource = c.remotePowerSource(ctx, osName)
	r.ThermalState = c.remoteThermalState(ctx, osName)
	r.ThermalZones = c.remoteThermalZones(ctx, osName)

	return r, partial
}

func (c *RemoteCollector) remotePressureSignal(ctx context.Context, osName string) (source string, level string, stall10 float64, someAvg float64, fullAvg float64, ok bool) {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "linux":
		out, err := c.Exec.Run(ctx, "cat /proc/pressure/memory 2>/dev/null")
		if err != nil || strings.TrimSpace(out) == "" {
			return "", "", 0, 0, 0, false
		}
		stall10, ok := parseLinuxPressureStall10(out)
		if !ok {
			return "", "", 0, 0, 0, false
		}
		someAvg, fullAvg, _ := parseLinuxPSI(out)
		return "linux-psi", linuxPressureLevel(stall10), stall10, someAvg, fullAvg, true
	case "darwin":
		out, err := c.Exec.Run(ctx, "sysctl -n kern.memorystatus_vm_pressure_level 2>/dev/null")
		if err != nil || strings.TrimSpace(out) == "" {
			return "", "", 0, 0, 0, false
		}
		level, ok := parseDarwinMemoryPressureLevel(out)
		if !ok {
			return "", "", 0, 0, 0, false
		}
		someAvg, fullAvg := MapDarwinPressureToPSI(level)
		return "darwin-vm-pressure", darwinPressureLevel(level), 0, someAvg, fullAvg, true
	default:
		return "", "", 0, 0, 0, false
	}
}

// Prefix each BSD address row with its interface and preserve its netmask or
// prefixlen. Filter on the address itself so e.g. a global IPv6 address
// ending in ::1 is retained.
const ifconfigAddresses = `ifconfig 2>/dev/null | awk '
/^[^[:space:]]/ { iface=$1; sub(/:$/, "", iface) }
$1 == "inet" && $2 !~ /^127[.]/ { print iface, $0 }
$1 == "inet6" && $2 != "::1" && $2 !~ /^fe80:/ { print iface, $0 }
'`

const remoteAddressCommand = `if command -v ip >/dev/null 2>&1; then ip -o addr show scope global 2>/dev/null || ip addr show scope global | awk '/inet/ {print $2}'; else ` + ifconfigAddresses + `; fi`

func (c *RemoteCollector) remoteAddresses(ctx context.Context) []models.NetworkAddress {
	var addrs []models.NetworkAddress
	out, err := c.Exec.Run(ctx, remoteAddressCommand)
	if err != nil {
		return addrs
	}

	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		addr := parseRemoteAddrLine(line)
		if addr.Address != "" {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

func (c *RemoteCollector) remoteTools(ctx context.Context) []models.ToolInfo {
	toolDefs := defaultToolDefs()
	var tools []models.ToolInfo

	for _, td := range toolDefs {
		pathOut, err := c.Exec.Run(ctx, fmt.Sprintf("command -v %s 2>/dev/null", td.name))
		if err != nil {
			continue
		}
		path := strings.TrimSpace(pathOut)
		if path == "" {
			continue
		}

		ti := models.ToolInfo{
			Name:  td.name,
			Path:  path,
			Class: td.class,
		}

		if td.llama {
			if out, err := c.Exec.Run(ctx, observeRemoteLlamaTool+"axis_observe_llama_tool "+td.name+" "+shellescape.Quote(path)); err == nil {
				applyRemoteToolEvidence(&ti, parseRemoteBundleLines(out))
			}
		} else if td.versionCmd != "" {
			if vOut, err := c.Exec.Run(ctx, td.versionCmd+" 2>/dev/null"); err == nil {
				ti.Version = parseVersionString(vOut)
			}
		}
		tools = append(tools, ti)
	}
	return tools
}

func (c *RemoteCollector) remoteBatteryPercent(ctx context.Context, osName string) (int, bool) {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "darwin":
		out, err := c.Exec.Run(ctx, "pmset -g batt 2>/dev/null")
		if err != nil {
			return 0, false
		}
		return parsePmsetBattery(out)
	case "linux":
		out, err := c.Exec.Run(ctx, "cat /sys/class/power_supply/BAT0/capacity /sys/class/power_supply/BAT1/capacity /sys/class/power_supply/BATT/capacity 2>/dev/null | head -1")
		if err != nil {
			return 0, false
		}
		if pct, err := strconv.Atoi(strings.TrimSpace(out)); err == nil && pct >= 0 && pct <= 100 {
			return pct, true
		}
		return 0, false
	default:
		return 0, false
	}
}

func (c *RemoteCollector) remoteThermalState(ctx context.Context, osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "darwin":
		out, err := c.Exec.Run(ctx, "pmset -g therm 2>/dev/null")
		if err != nil {
			return ""
		}
		return parsePmsetThermal(out)
	case "linux":
		out, err := c.Exec.Run(ctx, "cat /sys/class/thermal/thermal_zone*/temp 2>/dev/null")
		if err != nil {
			return ""
		}
		var maxTemp int
		for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
			if temp, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && temp > maxTemp {
				maxTemp = temp
			}
		}
		if maxTemp == 0 {
			return ""
		}
		tempC := maxTemp / 1000
		switch {
		case tempC >= 95:
			return "critical"
		case tempC >= 85:
			return "serious"
		case tempC >= 75:
			return "fair"
		default:
			return "nominal"
		}
	default:
		return ""
	}
}

func (c *RemoteCollector) remotePowerSource(ctx context.Context, osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "darwin":
		out, err := c.Exec.Run(ctx, "pmset -g batt 2>/dev/null")
		if err != nil {
			return ""
		}
		return parsePmsetPowerSource(out)
	case "linux":
		for _, name := range []string{"BAT0", "BAT1", "BATT", "AC", "ACAD", "ADP1"} {
			out, err := c.Exec.Run(ctx, fmt.Sprintf("cat /sys/class/power_supply/%s/status 2>/dev/null", name))
			if err != nil {
				continue
			}
			status := strings.TrimSpace(out)
			switch strings.ToLower(status) {
			case "charging", "full", "not charging":
				return "ac"
			case "discharging":
				return "battery"
			}
		}
		return ""
	default:
		return ""
	}
}

func (c *RemoteCollector) remoteThermalZones(ctx context.Context, osName string) []models.ThermalZone {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "linux":
		out, err := c.Exec.Run(ctx, "for z in /sys/class/thermal/thermal_zone*; do cat \"$z/temp\" 2>/dev/null; echo; cat \"$z/type\" 2>/dev/null; echo; done")
		if err != nil || out == "" {
			return nil
		}
		var zones []models.ThermalZone
		lines := strings.Split(strings.TrimSpace(out), "\n")
		for i := 0; i+1 < len(lines); i += 2 {
			tempMilli, err := strconv.Atoi(strings.TrimSpace(lines[i]))
			if err != nil {
				continue
			}
			tempC := float64(tempMilli) / 1000.0
			zoneType := strings.TrimSpace(lines[i+1])
			if zoneType == "" {
				zoneType = fmt.Sprintf("zone_%d", len(zones))
			}
			zones = append(zones, models.ThermalZone{
				Type:  zoneType,
				TempC: tempC,
				State: thermalStateFromTempC(tempC),
			})
		}
		return zones
	case "darwin":
		out, err := c.Exec.Run(ctx, "pmset -g therm 2>/dev/null")
		if err != nil {
			return nil
		}
		limit := parseCPUThermalLimit(out)
		if limit == 0 {
			return nil
		}
		state := "nominal"
		switch {
		case limit < 50:
			state = "critical"
		case limit < 80:
			state = "serious"
		case limit < 100:
			state = "fair"
		}
		return []models.ThermalZone{{Type: "cpu", State: state}}
	default:
		return nil
	}
}

func (c *RemoteCollector) discoverDiskWeights(ctx context.Context, facts *models.NodeFacts) {
	if facts == nil || c.Exec == nil {
		return
	}
	key := strings.TrimSpace(c.Hostname)
	if key == "" {
		key = strings.TrimSpace(c.NodeName)
	}
	key = strings.ToLower(key)
	if _, busy := remoteDiskWeightInFlight.LoadOrStore(key, struct{}{}); busy {
		facts.DiskWeights = nil
		facts.DiskWeightsTruncated = true
		return
	}
	defer remoteDiskWeightInFlight.Delete(key)
	out, err := c.Exec.Run(ctx, DiskWeightsDiscoveryScript)
	if err != nil {
		return
	}
	res := parseDiskWeightsJSON(out)
	if facts.Resources != nil {
		for i := range res.Weights {
			res.Weights[i].Volume = volumeMountFor(res.Weights[i].Path, facts.Resources.Volumes)
		}
	}
	facts.DiskWeights = res.Weights
	facts.DiskWeightsTruncated = res.Truncated
}

func (c *RemoteCollector) discoverOllamaRobust(ctx context.Context) (models.OllamaInfo, []models.ResidentModel) {
	info := models.OllamaInfo{Installed: false}

	out, err := c.Exec.Run(ctx, OllamaDiscoveryScript)
	if err != nil {
		info.Error = err.Error()
		return info, nil
	}

	// parse the JSON blob
	var parsed ollamaDiscoveryPayload
	if json.Unmarshal([]byte(out), &parsed) == nil {
		return parsed.OllamaInfo, parsed.ResidentModels
	}
	return info, nil
}

// discoverLlamaServerRobust probes for a running llama-server process on the
// remote node via a single SSH command and returns its resident models.
func (c *RemoteCollector) discoverLlamaServerRobust(ctx context.Context) ([]models.ResidentModel, error) {
	// The remote login shell can reinterpret backslashes in a quoted script.
	// Keep the command short and send the script unchanged on stdin.
	out, err := c.Exec.RunWithStdin(ctx, "bash --noprofile --norc -s", []byte(LlamaServerDiscoveryScript))
	if err != nil {
		return nil, fmt.Errorf("execute probe: %w", err)
	}

	var parsed struct {
		Installed      *bool                  `json:"installed"`
		Port           int                    `json:"port"`
		ResidentModels []models.ResidentModel `json:"resident_models"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return nil, fmt.Errorf("decode probe response: %w", err)
	}
	if parsed.Installed == nil {
		return nil, fmt.Errorf("probe response missing installed field")
	}
	if !*parsed.Installed {
		return nil, nil
	}
	return withResidentPort(parsed.ResidentModels, parsed.Port), nil
}

// discoverMLXRobust probes for a running mlx_lm.server process on the remote
// node via a single SSH command and queries its /v1/models endpoint to
// enumerate resident models.
func (c *RemoteCollector) discoverMLXRobust(ctx context.Context) []models.ResidentModel {
	out, err := c.Exec.Run(ctx, MLXDiscoveryScript)
	if err != nil {
		return nil
	}
	var parsed mlxDiscoveryPayload
	if json.Unmarshal([]byte(out), &parsed) == nil && parsed.Installed {
		return withResidentPort(parsed.ResidentModels, parsed.Port)
	}
	return nil
}

func (c *RemoteCollector) discoverAppleFoundationModels(ctx context.Context, facts *models.NodeFacts) {
	if facts == nil || c.Exec == nil {
		return
	}
	if !strings.EqualFold(facts.OS, "darwin") || !strings.Contains(strings.ToLower(facts.Arch), "arm64") {
		return
	}
	if !supportsAppleFoundationModelsOS(facts.OSVersion) {
		facts.AppleFM = &models.AppleFoundationModelsInfo{
			Version: facts.OSVersion,
			Error:   "requires macOS 26 or later on Apple silicon (Apple platform versioning)",
		}
		return
	}
	if _, ok := findToolInfo(facts.Tools, "swift"); !ok {
		facts.AppleFM = &models.AppleFoundationModelsInfo{
			Version: facts.OSVersion,
			Error:   "swift toolchain not detected",
		}
		return
	}

	out, err := c.Exec.Run(ctx, AppleFoundationModelsDiscoveryScript)
	facts.AppleFM = appleFMFromProbe(facts.OSVersion, out, err)

	if facts.AppleFM != nil && facts.AppleFM.Available && facts.AppleFM.Verified {
		toolPath := "swift"
		if swiftTool, ok := findToolInfo(facts.Tools, "swift"); ok && swiftTool.Path != "" {
			toolPath = swiftTool.Path
		}
		facts.Tools = appendToolUnique(facts.Tools, models.ToolInfo{
			Name:    "apple-foundation-models",
			Path:    toolPath,
			Version: facts.AppleFM.Version,
			Class:   models.ToolClassRuntime,
		})
	}
}

func (c *RemoteCollector) remoteStorageClass(ctx context.Context, osName string) string {
	switch strings.ToLower(strings.TrimSpace(osName)) {
	case "darwin":
		out, err := c.Exec.Run(ctx, "diskutil info / 2>/dev/null")
		if err != nil {
			return "unknown"
		}
		return parseDiskutilStorageClass(out)
	case "linux":
		out, err := c.Exec.Run(ctx, `findmnt -n -o SOURCE / 2>/dev/null`)
		if err != nil {
			return "unknown"
		}
		return resolveLinuxStorageClass(
			strings.TrimSpace(out),
			func(device string) (linuxBlockDeviceInfo, error) {
				return c.remoteLinuxBlockDeviceInfo(ctx, device)
			},
			func(info linuxBlockDeviceInfo) ([]string, error) {
				return c.remoteLinuxBlockDeviceSlaves(ctx, info)
			},
			func(device string) (string, error) {
				return c.remoteLinuxRotational(ctx, device)
			},
		)
	default:
		return "unknown"
	}
}

func (c *RemoteCollector) remoteLinuxBlockDeviceInfo(ctx context.Context, device string) (linuxBlockDeviceInfo, error) {
	out, err := c.Exec.Run(ctx, fmt.Sprintf("lsblk -J -n -p -o NAME,KNAME,PKNAME,TYPE,ROTA %q 2>/dev/null", strings.TrimSpace(device)))
	if err != nil {
		return linuxBlockDeviceInfo{}, err
	}
	return parseLinuxBlockDeviceInfo(out)
}

func (c *RemoteCollector) remoteLinuxBlockDeviceSlaves(ctx context.Context, info linuxBlockDeviceInfo) ([]string, error) {
	sysfsName := linuxSysfsBlockName(info)
	if sysfsName == "" {
		return nil, fmt.Errorf("no sysfs block name for %+v", info)
	}
	out, err := c.Exec.Run(ctx, fmt.Sprintf("ls -1 /sys/class/block/%s/slaves 2>/dev/null", sysfsName))
	if err != nil {
		return nil, err
	}

	var parents []string
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		name := filepath.Base(strings.TrimSpace(line))
		if name == "" {
			continue
		}
		parents = append(parents, filepath.Join("/dev", name))
	}
	sort.Strings(parents)
	return parents, nil
}

func (c *RemoteCollector) remoteLinuxRotational(ctx context.Context, device string) (string, error) {
	base := fallbackLinuxBlockBase(device)
	if base == "" {
		return "", fmt.Errorf("no block device base for %q", device)
	}
	return c.Exec.Run(ctx, fmt.Sprintf("cat /sys/block/%s/queue/rotational 2>/dev/null", base))
}

// parseRemoteAddrLine parses an address line from `ip -o addr` or fallback output.
func parseRemoteAddrLine(line string) models.NetworkAddress {
	fields := strings.Fields(line)

	var addrField, ifName string
	for i, f := range fields {
		if f == "inet" || f == "inet6" {
			if i+1 < len(fields) {
				addrField = fields[i+1]
			}
			if i == 1 { // interface-prefixed ifconfig row
				ifName = fields[0]
			} else if i >= 2 {
				ifName = strings.TrimSuffix(fields[1], ":")
			}
			break
		}
	}

	if addrField == "" {
		switch len(fields) {
		case 1:
			addrField = fields[0]
		case 2:
			ifName = fields[0]
			addrField = fields[1]
		}
	}

	ip, subnet := parseAddressWithOptionalCIDR(addrField)
	if ip == nil {
		return models.NetworkAddress{}
	}

	if len(fields) >= 3 && (fields[1] == "inet" || fields[1] == "inet6") && subnet == "" {
		subnet = ifconfigSubnet(ip, fields[3:])
	}

	kind := "ipv4"
	if ip.To4() == nil {
		kind = "ipv6"
	}
	return models.NetworkAddress{
		Kind:       kind,
		Address:    ip.String(),
		Interface:  ifName,
		Subnet:     subnet,
		SpeedClass: classifyInterfaceSpeed(ifName, ip),
	}
}

// ifconfigSubnet returns a canonical network only when ifconfig reported
// a valid mask. A non-contiguous IPv4 mask cannot be represented by a CIDR.
func ifconfigSubnet(ip net.IP, attrs []string) string {
	key := "prefixlen"
	if ip.To4() != nil {
		key = "netmask"
	}
	i := slices.Index(attrs, key)
	if i < 0 || i+1 == len(attrs) {
		return ""
	}
	value := attrs[i+1]
	var mask net.IPMask
	if key == "netmask" {
		if raw, ok := strings.CutPrefix(strings.ToLower(value), "0x"); ok {
			n, err := strconv.ParseUint(raw, 16, 32)
			if err != nil {
				return ""
			}
			mask = binary.BigEndian.AppendUint32(nil, uint32(n))
		} else {
			addr, err := netip.ParseAddr(value)
			if err != nil || !addr.Is4() {
				return ""
			}
			mask = net.IPMask(addr.AsSlice())
		}
	} else {
		prefix, err := strconv.ParseUint(value, 10, 8)
		if err != nil {
			return ""
		}
		mask = net.CIDRMask(int(prefix), net.IPv6len*8)
	}
	if _, bits := mask.Size(); bits == 0 {
		return ""
	}
	return subnetFromIPNet(&net.IPNet{IP: ip, Mask: mask})
}
