package facts

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"runtime"
	"strconv"
	"strings"

	"github.com/toasterbook88/axis/internal/models"
	"github.com/toasterbook88/axis/internal/procutil"
)

func localGPUs(ctx context.Context, identity *models.NodeIdentity) []models.GPUInfo {
	if runtime.GOOS == "darwin" {
		return localGPUsDarwin(ctx)
	}
	return localGPUsLinux(ctx, identity)
}

func localGPUsDarwin(ctx context.Context) []models.GPUInfo {
	out, err := procutil.CommandContext(ctx, "system_profiler", "SPDisplaysDataType").Output()
	if err != nil {
		return nil
	}
	return parseSystemProfilerGPUs(string(out))
}

func parseSystemProfilerGPUs(out string) []models.GPUInfo {
	var gpus []models.GPUInfo
	var current *models.GPUInfo

	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Chipset Model:") {
			if current != nil {
				gpus = append(gpus, *current)
			}
			model := strings.TrimSpace(strings.TrimPrefix(trimmed, "Chipset Model:"))
			current = &models.GPUInfo{
				Model:  model,
				Vendor: models.GPUFromString(model).Vendor,
			}
		}
		if current != nil {
			if strings.HasPrefix(trimmed, "VRAM") && strings.Contains(trimmed, ":") {
				vramStr := strings.TrimSpace(strings.SplitN(trimmed, ":", 2)[1])
				current.VRAMMB = parseVRAMMB(vramStr)
			}
			if strings.HasPrefix(trimmed, "Metal Family:") || strings.HasPrefix(trimmed, "Metal Support:") {
				if !current.HasCapability("metal") {
					current.Capabilities = append(current.Capabilities, "metal")
				}
			}
		}
	}
	if current != nil {
		// Apple Silicon always supports Metal even if not explicitly listed
		if current.Vendor == "apple" && !current.HasCapability("metal") {
			current.Capabilities = append(current.Capabilities, "metal")
		}
		gpus = append(gpus, *current)
	}
	return gpus
}

// parseVRAMMB extracts MB from strings like "16 GB", "4096 MB", "16384 MB".

func parseVRAMMB(s string) int {
	s = strings.TrimSpace(s)
	parts := strings.Fields(s)
	if len(parts) < 1 {
		return 0
	}
	val, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0
	}
	if len(parts) >= 2 {
		switch strings.ToLower(parts[1]) {
		case "gb":
			return val * 1024
		case "mb":
			return val
		}
	}
	// Assume MB if no unit
	return val
}

func localGPUsLinux(ctx context.Context, identity *models.NodeIdentity) []models.GPUInfo {
	// Try nvidia-smi first for NVIDIA GPUs
	gpus := localGPUsNvidiaSMI(ctx, identity)

	// Fallback: lspci for non-NVIDIA or if nvidia-smi unavailable
	lspciGPUs := localGPUsLspci(ctx)
	for _, g := range lspciGPUs {
		if g.Vendor == "nvidia" && len(gpus) > 0 {
			continue // nvidia-smi gave better data
		}
		gpus = append(gpus, g)
	}
	return gpus
}

// nvidiaSMIMemoryQuery is the memory probe used by the local collector, the
// remote gpu command, and the remote fact bundle. The utilization probe and
// the resident index,uuid probe do not use it.
const nvidiaSMIMemoryQuery = "--query-gpu=index,name,memory.total,memory.free,uuid"

func localNvidiaSMIMemoryArgs() []string {
	return []string{"nvidia-smi", nvidiaSMIMemoryQuery, "--format=csv,noheader,nounits"}
}

func linuxGPUCollectCommand() string {
	return "nvidia-smi " + nvidiaSMIMemoryQuery + " --format=csv,noheader,nounits 2>/dev/null | grep -E '^[0-9]+, ' || lspci 2>/dev/null | grep -iE 'vga|3d' | sed 's/.*: //'"
}

func darwinGPUCollectCommand() string {
	return `system_profiler SPDisplaysDataType 2>/dev/null | grep -E 'Chipset Model:|VRAM|Metal' | sed 's/^ *//'`
}

// nvidiaSMIFailureMarkers are phrases from nvidia-smi's own failure messages.
// nvidia-smi prints them on stdout and exits non-zero, and the collect command
// then runs the lspci fallback, so they arrive mixed in with GPU lines. No GPU
// model contains any of them.
var nvidiaSMIFailureMarkers = []string{
	"nvidia-smi has failed",
	"couldn't communicate with the nvidia driver",
	"nvidia-smi couldn't find",
	"failed to initialize nvml",
	"no devices were found",
	"driver/library version mismatch",
	"unable to determine the device handle",
}

// withoutNvidiaSMIFailures drops nvidia-smi's failure lines so they never
// become a GPU (one became a cuda-capable "GPU" named after the message).
func withoutNvidiaSMIFailures(out string) string {
	lines := strings.Split(out, "\n")
	kept := lines[:0]
	for _, line := range lines {
		l := strings.ToLower(line)
		failure := false
		for _, m := range nvidiaSMIFailureMarkers {
			if strings.Contains(l, m) {
				failure = true
				break
			}
		}
		if !failure {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// parseGPUCollectOutput reads the output of linuxGPUCollectCommand,
// darwinGPUCollectCommand or the fact bundle's gpu field. system_profiler
// output has "Chipset Model". Otherwise each line is classified on its own: a
// full nvidia-smi row (indexed memory with optional UUID) is an NVIDIA GPU, and any
// other line is an lspci model name classified by its text, since a name can
// hold ", " too ("Advanced Micro Devices, Inc."). nvidia-smi failure lines are
// dropped first. When nvidia-smi rows are present, lspci's NVIDIA lines are
// skipped as duplicates, as in localGPUsLinux. It returns nil when the output
// holds no GPU line.
func parseGPUCollectOutput(identity *models.NodeIdentity, out string) []models.GPUInfo {
	out = strings.TrimSpace(withoutNvidiaSMIFailures(out))
	if out == "" {
		return nil
	}
	if strings.Contains(out, "Chipset Model") {
		return parseSystemProfilerGPUs(out)
	}
	var rows, named []models.GPUInfo
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := readGPURow(line)
		if gpu, ok := nvidiaSMIIndexedGPU(identity, parts); ok {
			rows = append(rows, gpu)
			continue
		}
		if !strings.Contains(strings.ToLower(line), "gpu-") {
			named = append(named, models.GPUFromString(line))
		}
	}
	gpus := rows
	for _, g := range named {
		if g.Vendor == "nvidia" && len(rows) > 0 {
			continue
		}
		gpus = append(gpus, g)
	}
	return gpus
}

func localGPUsNvidiaSMI(ctx context.Context, identity *models.NodeIdentity) []models.GPUInfo {
	args := localNvidiaSMIMemoryArgs()
	out, err := procutil.CommandContext(ctx, args[0], args[1:]...).Output()
	if err != nil {
		return nil
	}
	return parseNvidiaSMIOutput(identity, string(out))
}

func parseNvidiaSMIOutput(identity *models.NodeIdentity, out string) []models.GPUInfo {
	var gpus []models.GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(withoutNvidiaSMIFailures(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := readGPURow(line)
		// The indexed query includes memory.total, memory.free and optional UUID. The index
		// must parse. Memory cells that are [N/A] or unparseable keep the
		// row instead of dropping the GPU: an unparseable memory.total leaves
		// VRAMMB=0, and VRAMFreeMeasured is true only when memory.free parses.
		if len(parts) >= 4 {
			if gpu, ok := nvidiaSMIIndexedGPU(identity, parts); ok {
				gpus = append(gpus, gpu)
			}
			continue
		}
		if len(parts) == 0 || strings.Contains(strings.ToLower(line), "gpu-") {
			continue
		}
		name := parts[0]
		gpu := models.GPUInfo{
			Model:        name,
			Vendor:       "nvidia",
			Capabilities: []string{"cuda"},
		}
		if len(parts) >= 2 {
			if vram, err := strconv.Atoi(parts[1]); err == nil {
				gpu.VRAMMB = vram
			}
		}
		// memory.free is present only when the query requests it; older callers
		// (and the two-column remote fallback) legitimately omit it.
		if len(parts) >= 3 {
			if free, err := strconv.Atoi(parts[2]); err == nil {
				gpu.VRAMFreeMB = free
				gpu.VRAMFreeMeasured = true
			}
		}
		gpus = append(gpus, gpu)
	}
	return gpus
}

func readGPURow(line string) []string {
	reader := csv.NewReader(strings.NewReader(line))
	reader.TrimLeadingSpace = true
	parts, err := reader.Read()
	if err != nil {
		return nil
	}
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func nvidiaSMIIndexedGPU(identity *models.NodeIdentity, parts []string) (models.GPUInfo, bool) {
	if len(parts) != 4 && len(parts) != 5 {
		return models.GPUInfo{}, false
	}
	index, err := strconv.Atoi(parts[0])
	if err != nil {
		return models.GPUInfo{}, false
	}
	idx := index
	gpu := models.GPUInfo{
		Model:        parts[1],
		Vendor:       "nvidia",
		Index:        &idx,
		IndexSource:  "nvidia-smi",
		Capabilities: []string{"cuda"},
	}
	// Memory cells may be [N/A] or unparseable; keep the row rather than
	// dropping the GPU. The two cells are independent: an unparseable
	// memory.total leaves VRAMMB=0, and VRAMFreeMeasured records only whether
	// memory.free parsed.
	if total, err := strconv.Atoi(parts[2]); err == nil {
		gpu.VRAMMB = total
	}
	if free, err := strconv.Atoi(parts[3]); err == nil {
		gpu.VRAMFreeMB = free
		gpu.VRAMFreeMeasured = true
	}
	if len(parts) == 5 && identity != nil {
		gpu.DeviceFingerprint = nvidiaFingerprint(identity.StableID, parts[4])
	}
	return gpu, true
}

// Hash the UUID with the node identity before retaining the observation.
func nvidiaFingerprint(nodeID, uuid string) string {
	nodeID = models.NormalizeStableID(nodeID)
	uuid = strings.ToLower(strings.TrimSpace(uuid))
	if nodeID == "" || !strings.HasPrefix(uuid, "gpu-") || len(uuid) != 40 ||
		uuid[12] != '-' || uuid[17] != '-' || uuid[22] != '-' || uuid[27] != '-' {
		return ""
	}
	if decoded, err := hex.DecodeString(strings.ReplaceAll(uuid[4:], "-", "")); err != nil || len(decoded) != 16 {
		return ""
	}
	sum := sha256.Sum256([]byte("axis.nvidia-gpu/v1\x00" + nodeID + "\x00" + uuid))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func localGPUsLspci(ctx context.Context) []models.GPUInfo {
	out, err := procutil.CommandContext(ctx, "bash", "-c", `lspci 2>/dev/null | grep -iE 'vga|3d' | sed 's/.*: //'`).Output()
	if err != nil || len(out) == 0 {
		return nil
	}
	var gpus []models.GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			gpus = append(gpus, models.GPUFromString(line))
		}
	}
	return gpus
}

func localGPUUtilPercent(ctx context.Context) (float64, bool) {
	switch runtime.GOOS {
	case "darwin":
		out, err := procutil.CommandContext(ctx, "ioreg", "-r", "-c", "AGXAccelerator").Output()
		if err != nil {
			return 0, false
		}
		const marker = "\"Device Utilization %\"="
		for _, line := range strings.Split(string(out), "\n") {
			if idx := strings.Index(line, marker); idx != -1 {
				rest := line[idx+len(marker):]
				end := strings.IndexAny(rest, ",}")
				if end == -1 {
					end = len(rest)
				}
				if v, err := strconv.ParseFloat(strings.TrimSpace(rest[:end]), 64); err == nil {
					return v, true
				}
			}
		}
		return 0, false
	case "linux":
		out, err := procutil.CommandContext(ctx, "nvidia-smi", "--query-gpu=utilization.gpu", "--format=csv,noheader,nounits").Output()
		if err != nil {
			return 0, false
		}
		return parseLinuxGPUUtilPercent(string(out))
	default:
		return 0, false
	}
}

func parseLinuxGPUUtilPercent(out string) (float64, bool) {
	var (
		maxUtil float64
		found   bool
	)

	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if v, err := strconv.ParseFloat(strings.TrimSpace(line), 64); err == nil {
			found = true
			if v > maxUtil {
				maxUtil = v
			}
		}
	}

	return maxUtil, found
}

// --- Storage Class Detection ---
