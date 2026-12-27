package models

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/toasterbook88/axis/internal/persist"
)

const (
	// ModelRunSchema is the JSON schema of a launch profile.
	ModelRunSchema = "axis.model-run/v1"
	// PortSourceExplicit is an operator-chosen port.
	PortSourceExplicit = "explicit"
	// PortSourcePlanDefault is the plan command's default occupancy port.
	PortSourcePlanDefault = "plan-default"
	// DeviceKindDiscrete is a CUDA or ROCm device with its own VRAM.
	DeviceKindDiscrete = "discrete"
	// DeviceKindUnified is Apple unified memory, or a node marked unified.
	DeviceKindUnified = "unified"
	// DeviceKindCPU is a node with no discrete or unified accelerator.
	DeviceKindCPU = "cpu"
	// EngineLlamaCpp is the llama-server engine.
	EngineLlamaCpp = "llama.cpp"
	// EngineOllama places a model on an Ollama server that is already listening.
	EngineOllama = "ollama"
	// EngineMLX starts mlx_lm.server on unified memory.
	EngineMLX = "mlx"
	// ToolLlamaServer is the observed tool name for llama.cpp.
	ToolLlamaServer = "llama-server"
	// ToolMLXServer is the observed mlx_lm.server binary, not the mlx_lm console tool.
	ToolMLXServer = "mlx_lm.server"
	// ArtifactWeightsPath is a local weight file, not an Ollama model name.
	ArtifactWeightsPath = "weights-path"
	// ArtifactOllamaModelName is an Ollama model name, not a GGUF path.
	ArtifactOllamaModelName = "ollama-model-name"
	// ArtifactMLXModelDir is a local MLX weight directory, not a Hub repo id.
	ArtifactMLXModelDir = "mlx-model-dir"
	// IndexSourceNvidiaSMI is the only index source a llama-server pin may name.
	IndexSourceNvidiaSMI = "nvidia-smi"
)

// MainGPUPinNote quotes llama.cpp --main-gpu help when the operator pinned a
// device. An omitted pin returns empty so Axis does not imply a default of 0.
func MainGPUPinNote(index *int) string {
	if index == nil {
		return ""
	}
	return "main-gpu is the GPU to use for the model (with split-mode = none), or for intermediate results and KV (with split-mode = row). Axis does not emit --device; those names come from llama-server --list-devices, which Axis does not collect."
}

// ModelRunProfile is the launch description shared by model plan and model start.
// It does not exec. Argv is derived from it.
type ModelRunProfile struct {
	Schema                string         `json:"schema" yaml:"schema"`
	Node                  string         `json:"node" yaml:"node"`
	Engine                string         `json:"engine" yaml:"engine"`
	EngineBinary          string         `json:"engine_binary,omitempty" yaml:"engine_binary,omitempty"`
	ToolName              string         `json:"tool_name,omitempty" yaml:"tool_name,omitempty"`
	SpecID                string         `json:"spec_id,omitempty" yaml:"spec_id,omitempty"`
	ArtifactKind          string         `json:"artifact_kind,omitempty" yaml:"artifact_kind,omitempty"`
	WeightsPath           string         `json:"weights_path,omitempty" yaml:"weights_path,omitempty"`
	OllamaModel           string         `json:"ollama_model,omitempty" yaml:"ollama_model,omitempty"`
	Format                ModelFormat    `json:"format,omitempty" yaml:"format,omitempty"`
	Quantization          string         `json:"quantization,omitempty" yaml:"quantization,omitempty"`
	Volume                string         `json:"volume,omitempty" yaml:"volume,omitempty"`
	SpecSource            string         `json:"spec_source,omitempty" yaml:"spec_source,omitempty"`
	DeviceKind            string         `json:"device_kind,omitempty" yaml:"device_kind,omitempty"`
	DeviceIndex           *int           `json:"device_index,omitempty" yaml:"device_index,omitempty"`
	IndexSource           string         `json:"index_source,omitempty" yaml:"index_source,omitempty"`
	DeviceModel           string         `json:"device_model,omitempty" yaml:"device_model,omitempty"`
	MemoryTopology        MemoryTopology `json:"memory_topology,omitempty" yaml:"memory_topology,omitempty"`
	VRAMFreeMB            int64          `json:"vram_free_mb,omitempty" yaml:"vram_free_mb,omitempty"`
	VRAMFreeMeasured      bool           `json:"vram_free_measured,omitempty" yaml:"vram_free_measured,omitempty"`
	Accelerator           string         `json:"accelerator,omitempty" yaml:"accelerator,omitempty"`
	BindHost              string         `json:"bind_host" yaml:"bind_host"`
	Port                  int            `json:"port" yaml:"port"`
	ContextTokens         *int           `json:"context_tokens,omitempty" yaml:"context_tokens,omitempty"`
	NGPULayers            *int           `json:"n_gpu_layers,omitempty" yaml:"n_gpu_layers,omitempty"`
	NGPULayersMode        string         `json:"n_gpu_layers_mode,omitempty" yaml:"n_gpu_layers_mode,omitempty"`
	BatchSize             *int           `json:"batch_size,omitempty" yaml:"batch_size,omitempty"`
	UBatchSize            *int           `json:"ubatch_size,omitempty" yaml:"ubatch_size,omitempty"`
	Threads               *int           `json:"threads,omitempty" yaml:"threads,omitempty"`
	OllamaNumCtx          *int           `json:"ollama_num_ctx,omitempty" yaml:"ollama_num_ctx,omitempty"`
	OllamaKeepAlive       string         `json:"ollama_keep_alive,omitempty" yaml:"ollama_keep_alive,omitempty"`
	OllamaNumGPU          *int           `json:"ollama_num_gpu,omitempty" yaml:"ollama_num_gpu,omitempty"`
	MLXModel              string         `json:"mlx_model,omitempty" yaml:"mlx_model,omitempty"`
	PrefillStepSize       *int           `json:"prefill_step_size,omitempty" yaml:"prefill_step_size,omitempty"`
	PromptCacheBytes      *int64         `json:"prompt_cache_bytes,omitempty" yaml:"prompt_cache_bytes,omitempty"`
	KVBits                *int           `json:"kv_bits,omitempty" yaml:"kv_bits,omitempty"`
	PortSource            string         `json:"port_source,omitempty" yaml:"port_source,omitempty"`
	SnapshotPublicationID string         `json:"snapshot_publication_id,omitempty" yaml:"snapshot_publication_id,omitempty"`
	Refusals              []string       `json:"refusals,omitempty" yaml:"refusals,omitempty"`
}

// LaunchDevice is the one device a llama-server launch is allowed to name.
type LaunchDevice struct {
	Kind             string
	Model            string
	Accelerator      string
	MemoryTopology   MemoryTopology
	VRAMFreeMB       int64
	VRAMFreeMeasured bool
}

// NamedLocalVolume returns the longest non-network mount that contains weights.
// The match is the historical namedLocalVolume rule: a mount of "/" does not
// prefix-match other absolute paths, because the prefix used is "//".
func NamedLocalVolume(node NodeFacts, weights string) (string, bool) {
	if node.Resources == nil {
		return "", false
	}
	weights = path.Clean(strings.TrimSpace(weights))
	best := ""
	for _, vol := range node.Resources.Volumes {
		if vol.Kind == "network" || vol.Mount == "" {
			continue
		}
		mount := path.Clean(vol.Mount)
		if weights == mount || strings.HasPrefix(weights, mount+"/") {
			if len(mount) > len(best) {
				best = mount
			}
		}
	}
	if best == "" {
		return "", false
	}
	return best, true
}

// MeasuredFreeVRAM is the free-VRAM reading shared with the placement planner.
// A negative free value is unmeasured and is not used. A positive free value is
// measured even when the collector omitted the flag. A flagged zero stays zero.
func MeasuredFreeVRAM(gpu GPUInfo) (freeMB int64, measured bool) {
	total := int64(gpu.VRAMMB)
	if gpu.VRAMFreeMB < 0 {
		return total, false
	}
	if gpu.VRAMFreeMeasured || gpu.VRAMFreeMB > 0 {
		return int64(gpu.VRAMFreeMB), true
	}
	return total, false
}

// ObserveLaunchDevice classifies the node for a llama-server launch.
// Unified topology wins even when a discrete GPU is also present, and that
// result does not report measured discrete VRAM. Otherwise the best discrete
// device wins by measured-or-total free VRAM, then by total VRAM.
func ObserveLaunchDevice(node NodeFacts) LaunchDevice {
	if node.Resources == nil {
		return LaunchDevice{Kind: DeviceKindCPU, Accelerator: "cpu"}
	}
	if node.Resources.MemoryTopology == MemoryTopologyUnified {
		return unifiedLaunchDevice(node.Resources)
	}
	if gpu, acc, ok := bestDiscreteGPU(node.Resources.GPUs); ok {
		free, measured := MeasuredFreeVRAM(gpu)
		return LaunchDevice{
			Kind:             DeviceKindDiscrete,
			Model:            gpu.Model,
			Accelerator:      acc,
			MemoryTopology:   node.Resources.MemoryTopology,
			VRAMFreeMB:       free,
			VRAMFreeMeasured: measured,
		}
	}
	if gpu, ok := firstMetalGPU(node.Resources.GPUs); ok {
		return LaunchDevice{
			Kind:           DeviceKindUnified,
			Model:          gpu.Model,
			Accelerator:    "metal",
			MemoryTopology: node.Resources.MemoryTopology,
		}
	}
	return LaunchDevice{
		Kind:           DeviceKindCPU,
		Accelerator:    "cpu",
		MemoryTopology: node.Resources.MemoryTopology,
	}
}

// LaunchDeviceForNvidiaIndex returns the discrete GPU with this nvidia-smi
// index. It does not fall back to a different GPU.
func LaunchDeviceForNvidiaIndex(node NodeFacts, index int) (LaunchDevice, bool) {
	if node.Resources == nil {
		return LaunchDevice{}, false
	}
	for _, gpu := range node.Resources.GPUs {
		if gpu.Index == nil || *gpu.Index != index || gpu.IndexSource != IndexSourceNvidiaSMI {
			continue
		}
		acc, ok := discreteAccelerator(gpu)
		if !ok {
			return LaunchDevice{}, false
		}
		free, measured := MeasuredFreeVRAM(gpu)
		return LaunchDevice{
			Kind:             DeviceKindDiscrete,
			Model:            gpu.Model,
			Accelerator:      acc,
			MemoryTopology:   node.Resources.MemoryTopology,
			VRAMFreeMB:       free,
			VRAMFreeMeasured: measured,
		}, true
	}
	return LaunchDevice{}, false
}

func unifiedLaunchDevice(res *Resources) LaunchDevice {
	dev := LaunchDevice{
		Kind:           DeviceKindUnified,
		Accelerator:    "cpu",
		MemoryTopology: MemoryTopologyUnified,
	}
	if gpu, ok := firstMetalGPU(res.GPUs); ok {
		dev.Model = gpu.Model
		dev.Accelerator = "metal"
		return dev
	}
	if len(res.GPUs) > 0 {
		dev.Model = res.GPUs[0].Model
	}
	return dev
}

func bestDiscreteGPU(gpus []GPUInfo) (GPUInfo, string, bool) {
	var best GPUInfo
	var bestAcc string
	var bestFree, bestTotal int64
	found := false
	for _, gpu := range gpus {
		acc, ok := discreteAccelerator(gpu)
		if !ok {
			continue
		}
		free, _ := MeasuredFreeVRAM(gpu)
		total := int64(gpu.VRAMMB)
		if !found || free > bestFree || (free == bestFree && total > bestTotal) {
			best = gpu
			bestAcc = acc
			bestFree = free
			bestTotal = total
			found = true
		}
	}
	return best, bestAcc, found
}

func discreteAccelerator(gpu GPUInfo) (string, bool) {
	if gpu.HasCapability("cuda") || strings.EqualFold(gpu.Vendor, "nvidia") {
		return "cuda", true
	}
	if gpu.HasCapability("rocm") || strings.EqualFold(gpu.Vendor, "amd") {
		return "rocm", true
	}
	return "", false
}

func firstMetalGPU(gpus []GPUInfo) (GPUInfo, bool) {
	for _, gpu := range gpus {
		if gpu.HasCapability("metal") || strings.EqualFold(gpu.Vendor, "apple") {
			return gpu, true
		}
	}
	return GPUInfo{}, false
}

// ParseNGPULayers parses the start flag. An integer of at least 1 and the
// tokens auto and all are the only accepted values.
func ParseNGPULayers(raw string) (*int, string, error) {
	raw = strings.TrimSpace(raw)
	switch raw {
	case "auto", "all":
		return nil, raw, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return nil, "", fmt.Errorf("n-gpu-layers must be an integer >= 1, auto, or all")
	}
	return &n, "", nil
}

// MarshalJSON refuses filenames that encoding/json would silently change.
func (p ModelRunProfile) MarshalJSON() ([]byte, error) {
	if !utf8.ValidString(p.WeightsPath) {
		return nil, fmt.Errorf("weights path must be valid UTF-8")
	}
	type wire ModelRunProfile
	return json.Marshal(wire(p))
}

func (p *ModelRunProfile) UnmarshalJSON(data []byte) error {
	if !persist.ValidJSONUnicode(data) {
		return fmt.Errorf("invalid Unicode in model profile")
	}
	type wire ModelRunProfile
	return persist.DecodeStrictJSON(data, (*wire)(p))
}

// LoadModelRunProfile decodes one axis.model-run/v1 object.
// A placement plan, or a document that wraps the profile, is rejected.
func LoadModelRunProfile(data []byte) (ModelRunProfile, error) {
	var header struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return ModelRunProfile{}, err
	}
	if header.Schema != ModelRunSchema {
		return ModelRunProfile{}, fmt.Errorf("expected axis.model-run/v1")
	}
	var profile ModelRunProfile
	if err := json.Unmarshal(data, &profile); err != nil {
		return ModelRunProfile{}, err
	}
	return profile, nil
}

// CheckModelInputPath rejects a known manifest before opening the input
// as a local spec. Weights path restrictions apply after spec resolution.
func CheckModelInputPath(input string) error {
	if isOllamaArtifact("", "", input) {
		return fmt.Errorf("archived Ollama manifests cannot be used by llama-server")
	}
	return nil
}

// CheckNativeWeights checks the original spelling before a planner can
// normalize a path. A parent after a symlink may select another file.
func CheckNativeWeights(format ModelFormat, source, weights string) error {
	if !utf8.ValidString(weights) || strings.IndexByte(weights, 0) >= 0 {
		return fmt.Errorf("weights path must be valid UTF-8 without NUL bytes")
	}
	if strings.HasSuffix(weights, "/") || strings.HasSuffix(weights, "/.") {
		return fmt.Errorf("weights path must name a file, not a directory")
	}
	if strings.TrimSpace(weights) != weights || strings.Contains("/"+weights+"/", "/../") {
		return fmt.Errorf("weights path must not contain parent components or boundary whitespace")
	}
	if isOllamaArtifact(format, source, weights) {
		return fmt.Errorf("archived Ollama manifests cannot be used by llama-server")
	}
	return nil
}

func isOllamaArtifact(format ModelFormat, source, weights string) bool {
	return strings.EqualFold(strings.TrimSpace(string(format)), EngineOllama) ||
		strings.EqualFold(strings.TrimSpace(source), "ollama-manifest") ||
		hasManifestPrefix(weights)
}

// Check each prefix before a later parent can remove it. A symlink
// underneath the manifest store can change how many levels ".." climbs.
func hasManifestPrefix(weights string) bool {
	if !strings.Contains(weights, ".ollama") {
		return false
	}
	var parts []string
	for part := range strings.SplitSeq(weights, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		default:
			parts = append(parts, part)
			if n := len(parts); n >= 3 && parts[n-3] == ".ollama" && parts[n-2] == "models" && part == "manifests" {
				return true
			}
		}
	}
	return false
}

// NativeFileSize returns the observed bytes at the requested path, if
// present. A contradictory row on a target precludes using that target.
// Memory requirements are not a measure of the artifact's file size.
func (node NodeFacts) NativeFileSize(weights string, format ModelFormat) (size int64, observed bool, err error) {
	clean := path.Clean(weights)
	if clean == "." {
		return 0, false, nil
	}
	for _, w := range node.DiskWeights {
		if path.Clean(w.Path) != clean {
			continue
		}
		if isOllamaArtifact(w.ModelFormat(), w.Source, w.Path) {
			return 0, false, fmt.Errorf("target reports Ollama inventory at the requested weights path")
		}
		if !w.Runnable() || CheckNativeWeights(w.ModelFormat(), w.Source, w.Path) != nil {
			continue
		}
		if format != "" && !strings.EqualFold(string(w.ModelFormat()), string(format)) {
			return 0, false, fmt.Errorf("target reports a different format at the requested weights path")
		}
		if observed && w.Bytes != size {
			return 0, false, fmt.Errorf("target reports conflicting file sizes at the requested weights path")
		}
		size, observed = w.Bytes, true
	}
	return size, observed, nil
}

// CheckNativeWeights enforces the spec's engine restriction before
// projecting it into a single-engine profile. Older specs omit the list.
func (s ModelSpec) CheckNativeWeights() error {
	if err := CheckNativeWeights(s.Format, s.Source, s.WeightsPath); err != nil {
		return err
	}
	if s.SupportedEngines != nil && !slices.Contains(s.SupportedEngines, EngineLlamaCpp) {
		return fmt.Errorf("model spec does not support %s", EngineLlamaCpp)
	}
	return nil
}

// CheckNativeWeights also validates the artifact kind when the profile
// declares one. Older native profiles can omit it.
func (p ModelRunProfile) CheckNativeWeights() error {
	if p.ArtifactKind != "" && p.ArtifactKind != ArtifactWeightsPath {
		return fmt.Errorf("llama-server artifact must be %s", ArtifactWeightsPath)
	}
	return CheckNativeWeights(p.Format, p.SpecSource, p.WeightsPath)
}

// NewPlanProfile builds the advisory profile for one node. Refusals are
// recorded on the profile. The caller does not exec it.
func NewPlanProfile(node NodeFacts, spec ModelSpec, port int, publicationID string) ModelRunProfile {
	weights := spec.WeightsPath
	profile := ModelRunProfile{
		Schema:                ModelRunSchema,
		Node:                  node.Name,
		Engine:                EngineLlamaCpp,
		ToolName:              ToolLlamaServer,
		SpecID:                spec.ID,
		ArtifactKind:          ArtifactWeightsPath,
		WeightsPath:           weights,
		Format:                spec.Format,
		Quantization:          spec.Quantization,
		SpecSource:            spec.Source,
		BindHost:              "127.0.0.1",
		Port:                  port,
		PortSource:            PortSourcePlanDefault,
		SnapshotPublicationID: publicationID,
	}
	if err := spec.CheckNativeWeights(); err != nil {
		profile.Refusals = append(profile.Refusals, err.Error())
	} else {
		weights = path.Clean(weights)
		profile.WeightsPath = weights
		if _, _, err := node.NativeFileSize(weights, spec.Format); err != nil {
			profile.Refusals = append(profile.Refusals, err.Error())
		}
	}
	if tool, ok := toolByName(node, ToolLlamaServer); ok {
		profile.EngineBinary = tool.Path
	} else {
		profile.Refusals = append(profile.Refusals, fmt.Sprintf("node %s has no observed llama-server tool", node.Name))
	}
	if weights == "" || weights == "." {
		profile.Refusals = append(profile.Refusals, "weights path is required")
	} else if mount, ok := NamedLocalVolume(node, weights); ok {
		profile.Volume = mount
	} else {
		profile.Refusals = append(profile.Refusals, fmt.Sprintf("weights %s are not on a named local volume", weights))
	}
	applyLaunchDevice(&profile, ObserveLaunchDevice(node))
	return profile
}

func toolByName(node NodeFacts, name string) (ToolInfo, bool) {
	for _, tool := range node.Tools {
		if strings.EqualFold(tool.Name, name) {
			return tool, true
		}
	}
	return ToolInfo{}, false
}

func applyLaunchDevice(profile *ModelRunProfile, dev LaunchDevice) {
	profile.DeviceKind = dev.Kind
	profile.DeviceModel = dev.Model
	profile.Accelerator = dev.Accelerator
	profile.MemoryTopology = dev.MemoryTopology
	profile.VRAMFreeMB = dev.VRAMFreeMB
	profile.VRAMFreeMeasured = dev.VRAMFreeMeasured
}

// Validate checks the closed llama-server field set. Fact-plane refusals
// (tool, volume, measured VRAM, CPU count) are not decided here.
func (p ModelRunProfile) Validate() error {
	if p.Schema != ModelRunSchema {
		return fmt.Errorf("expected axis.model-run/v1")
	}
	switch p.Engine {
	case EngineOllama:
		return p.validateOllama()
	case EngineMLX:
		return p.validateMLX()
	case EngineLlamaCpp:
	default:
		return fmt.Errorf("engine %q is not supported", p.Engine)
	}
	if p.BindHost != "127.0.0.1" {
		return fmt.Errorf("bind host must be 127.0.0.1")
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if err := p.CheckNativeWeights(); err != nil {
		return err
	}
	if path.Clean(p.WeightsPath) == "." {
		return fmt.Errorf("weights path is required")
	}
	if err := p.validateDevicePin(); err != nil {
		return err
	}
	if err := p.validateLaunchFields(); err != nil {
		return err
	}
	if p.hasForeignEngineFields() {
		return fmt.Errorf("only llama-server launch fields are supported")
	}
	return nil
}

func (p ModelRunProfile) validateOllama() error {
	if strings.TrimSpace(p.OllamaModel) == "" {
		return fmt.Errorf("ollama model is required")
	}
	if p.ArtifactKind != "" && p.ArtifactKind != ArtifactOllamaModelName {
		return fmt.Errorf("ollama artifact must be %s", ArtifactOllamaModelName)
	}
	if strings.TrimSpace(p.WeightsPath) != "" && path.Clean(strings.TrimSpace(p.WeightsPath)) != "." {
		return fmt.Errorf("--ollama-model and --weights are mutually exclusive")
	}
	if p.BindHost != "" && p.BindHost != "127.0.0.1" {
		return fmt.Errorf("bind host must be 127.0.0.1")
	}
	if p.OllamaNumGPU != nil {
		return fmt.Errorf("ollama num_gpu is not sent")
	}
	if p.DeviceIndex != nil || p.IndexSource != "" {
		return fmt.Errorf("ollama main_gpu is not sent")
	}
	if p.MLXModel != "" || p.PrefillStepSize != nil || p.PromptCacheBytes != nil || p.KVBits != nil {
		return fmt.Errorf("mlx fields are not supported")
	}
	if p.NGPULayers != nil || p.NGPULayersMode != "" || p.ContextTokens != nil || p.BatchSize != nil || p.UBatchSize != nil || p.Threads != nil {
		return fmt.Errorf("only ollama launch fields are supported")
	}
	if p.OllamaNumCtx != nil && *p.OllamaNumCtx < 1 {
		return fmt.Errorf("ollama num_ctx must be >= 1")
	}
	return nil
}

func (p ModelRunProfile) validateMLX() error {
	if strings.TrimSpace(p.MLXModel) == "" {
		return fmt.Errorf("mlx model is required")
	}
	if p.ArtifactKind != "" && p.ArtifactKind != ArtifactMLXModelDir {
		return fmt.Errorf("mlx artifact must be %s", ArtifactMLXModelDir)
	}
	if strings.TrimSpace(p.WeightsPath) != "" && path.Clean(strings.TrimSpace(p.WeightsPath)) != "." {
		return fmt.Errorf("--mlx-model and --weights are mutually exclusive")
	}
	if p.BindHost != "" && p.BindHost != "127.0.0.1" {
		return fmt.Errorf("bind host must be 127.0.0.1")
	}
	if p.Port < 1 || p.Port > 65535 {
		return fmt.Errorf("port must be between 1 and 65535")
	}
	if p.OllamaModel != "" || p.OllamaNumCtx != nil || p.OllamaKeepAlive != "" || p.OllamaNumGPU != nil {
		return fmt.Errorf("only mlx launch fields are supported")
	}
	if p.NGPULayers != nil || p.NGPULayersMode != "" || p.ContextTokens != nil || p.BatchSize != nil || p.UBatchSize != nil || p.Threads != nil || p.DeviceIndex != nil || p.IndexSource != "" {
		return fmt.Errorf("only mlx launch fields are supported")
	}
	if p.PrefillStepSize != nil && *p.PrefillStepSize < 1 {
		return fmt.Errorf("prefill-step-size must be >= 1")
	}
	if p.PromptCacheBytes != nil && *p.PromptCacheBytes < 1 {
		return fmt.Errorf("prompt-cache-bytes must be >= 1")
	}
	if p.KVBits != nil && *p.KVBits < 1 {
		return fmt.Errorf("kv-bits must be >= 1")
	}
	return nil
}

func (p ModelRunProfile) validateDevicePin() error {
	if p.DeviceIndex == nil && p.IndexSource == "" {
		return nil
	}
	if p.DeviceIndex == nil || p.IndexSource == "" {
		return fmt.Errorf("device index requires index source nvidia-smi")
	}
	if p.IndexSource != IndexSourceNvidiaSMI {
		return fmt.Errorf("index source %q is not nvidia-smi", p.IndexSource)
	}
	if *p.DeviceIndex < 0 {
		return fmt.Errorf("main-gpu must be >= 0")
	}
	return nil
}

func (p ModelRunProfile) validateLaunchFields() error {
	if p.NGPULayers != nil && p.NGPULayersMode != "" {
		return fmt.Errorf("n-gpu-layers accepts an integer or a mode, not both")
	}
	if p.NGPULayers != nil && *p.NGPULayers < 1 {
		return fmt.Errorf("n-gpu-layers must be an integer >= 1, auto, or all")
	}
	if p.NGPULayersMode != "" && p.NGPULayersMode != "auto" && p.NGPULayersMode != "all" {
		return fmt.Errorf("n-gpu-layers must be an integer >= 1, auto, or all")
	}
	if p.ContextTokens != nil && *p.ContextTokens < 1 {
		return fmt.Errorf("ctx-size must be >= 1")
	}
	if p.BatchSize != nil && *p.BatchSize < 1 {
		return fmt.Errorf("batch-size must be >= 1")
	}
	if p.UBatchSize != nil && *p.UBatchSize < 1 {
		return fmt.Errorf("ubatch-size must be >= 1")
	}
	if p.Threads != nil && *p.Threads < 1 {
		return fmt.Errorf("threads must be >= 1")
	}
	return nil
}

func (p ModelRunProfile) hasForeignEngineFields() bool {
	return p.OllamaModel != "" || p.OllamaNumCtx != nil || p.OllamaKeepAlive != "" || p.OllamaNumGPU != nil ||
		p.MLXModel != "" || p.PrefillStepSize != nil || p.PromptCacheBytes != nil || p.KVBits != nil
}
