// Package models is INTERNAL-ONLY — core shared types with no operator-facing contract.
// Pure infrastructure with no operator-facing contract.
package models

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// --- Enums ---

// NodeStatus classifies the result of fact collection for a node.
//   - complete:    all facts collected successfully
//   - partial:     node reachable but some facts failed to collect
//   - unreachable: SSH/connect failure — no facts collected
//   - error:       internal parsing or collector failure
type NodeStatus string

const (
	StatusComplete    NodeStatus = "complete"
	StatusPartial     NodeStatus = "partial"
	StatusUnreachable NodeStatus = "unreachable"
	StatusError       NodeStatus = "error"
)

// SnapshotStatus classifies overall cluster health.
// Any node with status != complete causes degraded.
type SnapshotStatus string

const (
	SnapshotHealthy  SnapshotStatus = "healthy"
	SnapshotDegraded SnapshotStatus = "degraded"
)

// ToolClass constrains tool classification to known categories.
type ToolClass string

const (
	ToolClassAICLI     ToolClass = "ai-cli"
	ToolClassBuild     ToolClass = "build"
	ToolClassVCS       ToolClass = "vcs"
	ToolClassContainer ToolClass = "container"
	ToolClassRuntime   ToolClass = "runtime"
)

// MemoryTopology classifies the relationship between CPU/GPU accessible memory.
type MemoryTopology string

const (
	MemoryTopologyStandard MemoryTopology = "standard"
	MemoryTopologyUnified  MemoryTopology = "unified"
)

// --- Observed State ---

// GPUInfo describes a single GPU with vendor, model, VRAM, and capabilities.
// Index is set only when a collector parsed an nvidia-smi index. Nil means
// the row had no index fact (legacy csv, Metal, or lspci).
type GPUInfo struct {
	Vendor            string   `json:"vendor" yaml:"vendor"`                                             // apple, nvidia, amd, intel, unknown
	Model             string   `json:"model" yaml:"model"`                                               // e.g. "Apple M3 Pro", "NVIDIA GeForce RTX 4090"
	Index             *int     `json:"index,omitempty" yaml:"index,omitempty"`                           // nvidia-smi index; nil when the collector did not record one
	DeviceFingerprint string   `json:"device_fingerprint,omitempty" yaml:"device_fingerprint,omitempty"` // scoped NVIDIA device identity
	IndexSource       string   `json:"index_source,omitempty" yaml:"index_source,omitempty"`             // "nvidia-smi" when Index was parsed from that query
	VRAMMB            int      `json:"vram_mb,omitempty" yaml:"vram_mb,omitempty"`                       // 0 means unknown or unified
	VRAMFreeMB        int      `json:"vram_free_mb,omitempty" yaml:"vram_free_mb,omitempty"`             // measured free VRAM; valid when VRAMFreeMeasured is true or VRAMFreeMB > 0
	VRAMFreeMeasured  bool     `json:"vram_free_measured,omitempty" yaml:"vram_free_measured,omitempty"` // true when VRAMFreeMB was explicitly measured (even if 0 MB free)
	Capabilities      []string `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`             // metal, cuda, rocm, vulkan
}

// GPUName returns the model string for display purposes.
func (g GPUInfo) GPUName() string { return g.Model }

// HasCapability reports whether the GPU supports the named capability.
func (g GPUInfo) HasCapability(cap string) bool {
	for _, c := range g.Capabilities {
		if strings.EqualFold(c, cap) {
			return true
		}
	}
	return false
}

// Volume is one mounted filesystem Axis can name. Sizes are observed from df.
// Bus/class start as device-path inferences and may be refined from sysfs.
// Kind is "local" or "network". Role is "root" or "other".
// Owner/OwnerMount join a network Device to a cluster node after collect.
type Volume struct {
	Device     string `json:"device" yaml:"device"`
	Mount      string `json:"mount" yaml:"mount"`
	TotalGB    int64  `json:"total_gb" yaml:"total_gb"`
	FreeGB     int64  `json:"free_gb" yaml:"free_gb"`
	Kind       string `json:"kind,omitempty" yaml:"kind,omitempty"`
	Bus        string `json:"bus,omitempty" yaml:"bus,omitempty"`     // nvme, usb, sata, mmc, cifs, nfs, unknown
	Class      string `json:"class,omitempty" yaml:"class,omitempty"` // nvme, ssd, hdd, network, unknown
	Role       string `json:"role,omitempty" yaml:"role,omitempty"`   // root, other
	Owner      string `json:"owner,omitempty" yaml:"owner,omitempty"`
	OwnerMount string `json:"owner_mount,omitempty" yaml:"owner_mount,omitempty"`
	Removable  bool   `json:"removable,omitempty" yaml:"removable,omitempty"`
	LinkMbit   int64  `json:"link_mbit,omitempty" yaml:"link_mbit,omitempty"`
}

// Resources holds observed hardware resource metrics.
type Resources struct {
	CPUCores              int            `json:"cpu_cores" yaml:"cpu_cores"`
	CPUModel              string         `json:"cpu_model" yaml:"cpu_model"`
	RAMTotalMB            int64          `json:"ram_total_mb" yaml:"ram_total_mb"`
	RAMFreeMB             int64          `json:"ram_free_mb" yaml:"ram_free_mb"`
	RAMSystemReservedMB   int64          `json:"ram_system_reserved_mb" yaml:"ram_system_reserved_mb"`
	RAMEvictionReservedMB int64          `json:"ram_eviction_reserved_mb" yaml:"ram_eviction_reserved_mb"`
	RAMAllocatableMB      int64          `json:"ram_allocatable_mb" yaml:"ram_allocatable_mb"`
	MemoryPSISomeAvg10    float64        `json:"memory_psi_some_avg10,omitempty" yaml:"memory_psi_some_avg10,omitempty"`
	MemoryPSIFullAvg10    float64        `json:"memory_psi_full_avg10,omitempty" yaml:"memory_psi_full_avg10,omitempty"`
	MemoryTopology        MemoryTopology `json:"memory_topology,omitempty" yaml:"memory_topology,omitempty"`
	MemoryClass           int            `json:"memory_class,omitempty" yaml:"memory_class,omitempty"`
	Load1M                float64        `json:"load_1m" yaml:"load_1m"`
	Load5M                float64        `json:"load_5m" yaml:"load_5m"`
	Load15M               float64        `json:"load_15m" yaml:"load_15m"`
	DiskTotalGB           int64          `json:"disk_total_gb" yaml:"disk_total_gb"`
	DiskFreeGB            int64          `json:"disk_free_gb" yaml:"disk_free_gb"`
	DiskTotalGB_Ext       int64          `json:"disk_total_gb_ext,omitempty" yaml:"disk_total_gb_ext,omitempty"`
	DiskFreeGB_Ext        int64          `json:"disk_free_gb_ext,omitempty" yaml:"disk_free_gb_ext,omitempty"`
	GPUs                  []GPUInfo      `json:"gpus,omitempty" yaml:"gpus,omitempty"`
	GPUUtilPercent        *float64       `json:"gpu_util_percent,omitempty" yaml:"gpu_util_percent,omitempty"`
	StorageClass          string         `json:"storage_class,omitempty" yaml:"storage_class,omitempty"` // nvme, ssd, hdd, unknown — root only, retained
	Volumes               []Volume       `json:"volumes,omitempty" yaml:"volumes,omitempty"`
	BatteryPercent        *int           `json:"battery_percent,omitempty" yaml:"battery_percent,omitempty"`
	PowerSource           string         `json:"power_source,omitempty" yaml:"power_source,omitempty"`   // ac, battery, unknown
	ThermalState          string         `json:"thermal_state,omitempty" yaml:"thermal_state,omitempty"` // nominal, fair, serious, critical
	ThermalZones          []ThermalZone  `json:"thermal_zones,omitempty" yaml:"thermal_zones,omitempty"`
	Pressure              string         `json:"pressure" yaml:"pressure"` // none, low, medium, high
	PressureStall10       float64        `json:"pressure_stall_10,omitempty" yaml:"pressure_stall_10,omitempty"`
	PressureSource        string         `json:"pressure_source,omitempty" yaml:"pressure_source,omitempty"`
}

// ThermalZone holds a single thermal sensor reading.
type ThermalZone struct {
	Type  string  `json:"type" yaml:"type"`                       // e.g. "cpu_0", "gpu", "soc", "battery"
	TempC float64 `json:"temp_c" yaml:"temp_c"`                   // temperature in Celsius
	State string  `json:"state,omitempty" yaml:"state,omitempty"` // nominal, fair, serious, critical
}

// ThermalStateFromZones derives the worst-case ThermalState from ThermalZones.
// Returns "" if no zones have an explicit state.
func ThermalStateFromZones(zones []ThermalZone) string {
	worst := ""
	for _, z := range zones {
		if thermalWorse(z.State, worst) {
			worst = z.State
		}
	}
	return worst
}

func thermalWorse(candidate, current string) bool {
	order := map[string]int{"": 0, "nominal": 1, "fair": 2, "serious": 3, "critical": 4}
	return order[candidate] > order[current]
}

// ReservableRAM returns the amount of RAM available for tracking cluster reservations.
// It prioritizes RAMReservableMB if explicitly reported by the node probe,
// otherwise falls back to calculating the reservable budget via ReservableRAMMB.
func (r *Resources) ReservableRAM() int64 {
	if r == nil {
		return 0
	}
	return ReservableRAMMB(r.RAMTotalMB, r.RAMFreeMB)
}

func (n NodeFacts) ReservableRAM() int64 {
	if !n.CapacityEligible() {
		return 0
	}
	return ReservableRAMMBWithConfig(n.Resources.RAMTotalMB, n.Resources.RAMFreeMB, n.SystemReserveMB)
}

// PopulateMemoryMetrics calculates and fills SystemReserved, EvictionReserved, and Allocatable fields on Resources.
func (n *NodeFacts) PopulateMemoryMetrics() {
	if n.Resources == nil {
		return
	}
	sysReserve := n.SystemReserveMB
	if sysReserve <= 0 {
		sysReserve = 1024
	}
	n.Resources.RAMSystemReservedMB = sysReserve

	// Eviction reserves: default safety floor of 512MB (or 5% of total RAM)
	evictionFloor := int64(512)
	pctFloor := n.Resources.RAMTotalMB / 20 // 5%
	if pctFloor > evictionFloor {
		evictionFloor = pctFloor
	}
	n.Resources.RAMEvictionReservedMB = evictionFloor

	// Calculate Allocatable
	allocatable := max(n.Resources.RAMTotalMB-n.Resources.RAMSystemReservedMB-n.Resources.RAMEvictionReservedMB, 0)
	n.Resources.RAMAllocatableMB = allocatable
	n.RAMAllocatableMB = allocatable
}

// NetworkClass represents the performance and route class of a node connection.
type NetworkClass string

const (
	NetworkClassDirectLAN NetworkClass = "direct-lan"       // Local LAN or Thunderbolt
	NetworkClassVPN       NetworkClass = "vpn"              // WireGuard/OpenVPN
	NetworkClassTailscale NetworkClass = "tailscale-direct" // Tailscale direct UDP
	NetworkClassRelayed   NetworkClass = "relayed"          // High-latency or DERP-relayed path
	NetworkClassUnknown   NetworkClass = "unknown"
)

// NetworkAddress represents a single network address with interface metadata.
// Kind is one of: ipv4, ipv6, hostname.
// Scope is one of: global, link-local (empty means global for backward compat).
type NetworkAddress struct {
	Kind       string `json:"kind" yaml:"kind"`
	Address    string `json:"address" yaml:"address"`
	Interface  string `json:"interface,omitempty" yaml:"interface,omitempty"`     // e.g. en0, eth0, wg0
	Subnet     string `json:"subnet,omitempty" yaml:"subnet,omitempty"`           // CIDR e.g. 192.168.1.0/24
	SpeedClass string `json:"speed_class,omitempty" yaml:"speed_class,omitempty"` // thunderbolt, 10gbe, gigabit, wifi, tailscale, wireguard, unknown
	Scope      string `json:"scope,omitempty" yaml:"scope,omitempty"`             // global, link-local
}

// ToolInfo describes a discovered tool on a node.
type ToolInfo struct {
	Name    string    `json:"name" yaml:"name"`
	Path    string    `json:"path" yaml:"path"`
	Version string    `json:"version,omitempty" yaml:"version,omitempty"`
	Class   ToolClass `json:"class" yaml:"class"`
	// ResolvedPath and VersionLine preserve executable and build observations
	// without changing the path lookup result or the short display version.
	ResolvedPath string `json:"resolved_path,omitempty" yaml:"resolved_path,omitempty"`
	VersionLine  string `json:"version_line,omitempty" yaml:"version_line,omitempty"`
}

// DiskWeight is one on-disk weight artifact observed during fact collection.
// It is inventory, not occupancy: the file exists; it may not be loaded.
// Sharded safetensors collapse to one row (Path is the directory).
// Empty directories that look like model names are not weights.
type DiskWeight struct {
	Name   string `json:"name" yaml:"name"`
	Path   string `json:"path" yaml:"path"`
	Bytes  int64  `json:"bytes" yaml:"bytes"`
	Format string `json:"format,omitempty" yaml:"format,omitempty"` // gguf, safetensors, ollama, aimodel, coreml
	Volume string `json:"volume,omitempty" yaml:"volume,omitempty"` // Axis volume mount
	Source string `json:"source,omitempty" yaml:"source,omitempty"` // hf-hub, ollama-manifest, systemd, find
	Kind   string `json:"kind,omitempty" yaml:"kind,omitempty"`     // model (default), projector, or unknown
}

// TurboQuantInfo records whether a node appears able to run a TurboQuant-like
// long-context backend. This is additive advisory metadata only.
type TurboQuantInfo struct {
	Supported    bool     `json:"supported" yaml:"supported"`
	Verified     bool     `json:"verified,omitempty" yaml:"verified,omitempty"`
	Backends     []string `json:"backends,omitempty" yaml:"backends,omitempty"`
	Capabilities []string `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
}

// --- Node Result ---

// NodeFacts holds combined observed and assigned state for a node.
// Assigned: Name, Role (from config). Observed: everything else.
// Does NOT include ssh_user or any transport-specific fields.
type NodeFacts struct {
	// Assigned state (from config)
	Name string `json:"name" yaml:"name"`
	Role string `json:"role,omitempty" yaml:"role,omitempty"`
	// Labels are operator-declared capability tags propagated from
	// NodeConfig.Labels (assigned state, not observed). Placement filters
	// eligibility on them via TaskRequirements.RequiredLabels.
	Labels map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`

	// Observed state
	// Hostname is the machine's observed hostname (uname/os.Hostname), not the
	// dial target used to reach the node. Use SSHTarget for the route in use.
	Hostname string `json:"hostname,omitempty" yaml:"hostname,omitempty"`
	// SSHTarget is the configured dial address (IP or hostname) used to reach
	// this node over SSH. Placement network classification must prefer this over
	// Hostname and over the remote interface inventory: a node may advertise a
	SSHTarget string `json:"ssh_target,omitempty" yaml:"ssh_target,omitempty"`
	// ResolvedDialTarget is the dynamically discovered fastest IP address to
	// reach this node (e.g. via concurrent TCP pinging of its Addresses).
	// This allows "SDN-lite" routing over the fastest link (like a GbE switch)
	// while maintaining the logical SSHTarget for SSH identity/auth checks.
	ResolvedDialTarget    string            `json:"resolved_dial_target,omitempty" yaml:"resolved_dial_target,omitempty"`
	ReservationNameClaims map[string]string `json:"-" yaml:"-"`
	// CapacityConflict survives cache serialization and projection to one route.
	CapacityConflict string `json:"capacity_conflict,omitempty" yaml:"capacity_conflict,omitempty"`
	// ReservationTargetID binds a name to a physical identity before discovery deduplication.
	ReservationTargetID string           `json:"reservation_target_id,omitempty" yaml:"reservation_target_id,omitempty"`
	Identity            *NodeIdentity    `json:"identity,omitempty" yaml:"identity,omitempty"`
	OS                  string           `json:"os,omitempty" yaml:"os,omitempty"`                 // darwin, linux
	OSVersion           string           `json:"os_version,omitempty" yaml:"os_version,omitempty"` // e.g. 26.4, 6.1.0
	Arch                string           `json:"arch,omitempty" yaml:"arch,omitempty"`
	Resources           *Resources       `json:"resources,omitempty" yaml:"resources,omitempty"`
	Addresses           []NetworkAddress `json:"addresses,omitempty" yaml:"addresses,omitempty"`
	Tools               []ToolInfo       `json:"tools,omitempty" yaml:"tools,omitempty"`
	Ollama              *OllamaInfo      `json:"ollama,omitempty" yaml:"ollama,omitempty"`
	ResidentModels      []ResidentModel  `json:"resident_models,omitempty" yaml:"resident_models,omitempty"`
	LocalEndpoints      *LocalEndpoints  `json:"local_endpoints,omitempty" yaml:"local_endpoints,omitempty"`
	// DiskWeights: weight files/trees on local volumes, not loaded. Truncated = the scan hit its budget.
	DiskWeights          []DiskWeight               `json:"disk_weights,omitempty" yaml:"disk_weights,omitempty"`
	DiskWeightsTruncated bool                       `json:"disk_weights_truncated,omitempty" yaml:"disk_weights_truncated,omitempty"`
	TurboQuant           *TurboQuantInfo            `json:"turboquant,omitempty" yaml:"turboquant,omitempty"`
	AppleFM              *AppleFoundationModelsInfo `json:"apple_foundation_models,omitempty" yaml:"apple_foundation_models,omitempty"`
	RAMReservedMB        int64                      `json:"ram_reserved_mb,omitempty" yaml:"ram_reserved_mb,omitempty"`
	RAMAllocatableMB     int64                      `json:"ram_allocatable_mb,omitempty" yaml:"ram_allocatable_mb,omitempty"`
	SystemReserveMB      int64                      `json:"system_reserve_mb,omitempty" yaml:"system_reserve_mb,omitempty"`

	// Network telemetry (Phase D)
	SSHHandshakeLatencyMs int64        `json:"ssh_handshake_latency_ms,omitempty" yaml:"ssh_handshake_latency_ms,omitempty"`
	NetworkClass          NetworkClass `json:"network_class,omitempty" yaml:"network_class,omitempty"`

	// Epistemic state (Truth Classification)
	Epistemic *EpistemicState `json:"epistemic,omitempty" yaml:"epistemic,omitempty"`

	// Result metadata
	Status NodeStatus `json:"status" yaml:"status"`
	Error  string     `json:"error,omitempty" yaml:"error,omitempty"`
	// PartialReasons lists probe-level failures when Status is partial.
	// Additive: older consumers can ignore this field.
	PartialReasons      []PartialReason `json:"partial_reasons,omitempty" yaml:"partial_reasons,omitempty"`
	CollectedAt         time.Time       `json:"collected_at" yaml:"collected_at"`
	RuntimeEvidence     RuntimeEvidence `json:"runtime_evidence,omitzero" yaml:"runtime_evidence,omitempty"`
	CapacityUnavailable string          `json:"capacity_unavailable,omitempty" yaml:"capacity_unavailable,omitempty"`
}

// PartialReason records a single fact-probe failure for operator diagnostics.
type PartialReason struct {
	Probe   string `json:"probe" yaml:"probe"`
	Message string `json:"message,omitempty" yaml:"message,omitempty"`
}

// FormatPartialReasons returns a short human-readable summary of partial failures.
func FormatPartialReasons(reasons []PartialReason) string {
	if len(reasons) == 0 {
		return "some facts failed to collect"
	}
	parts := make([]string, 0, len(reasons))
	for i, r := range reasons {
		if i >= 4 {
			parts = append(parts, fmt.Sprintf("+%d more", len(reasons)-4))
			break
		}
		if r.Message == "" {
			parts = append(parts, r.Probe)
			continue
		}
		parts = append(parts, r.Probe+": "+r.Message)
	}
	return "some facts failed (" + strings.Join(parts, "; ") + ")"
}

// --- Epistemic State (Truth Classification) ---

type EpistemicSource string

const (
	SourceDaemonCache EpistemicSource = "daemon-cache"
	SourceLiveProbe   EpistemicSource = "live-probe"
)

type VerificationMethod string

const (
	VerifiedByMesh   VerificationMethod = "mesh-hmac"
	VerifiedByConfig VerificationMethod = "config-trust"
	VerifiedByLocal  VerificationMethod = "local-trust"
)

type EpistemicState struct {
	Source      EpistemicSource    `json:"source" yaml:"source"`
	VerifiedBy  VerificationMethod `json:"verified_by" yaml:"verified_by"`
	FreshnessMS int64              `json:"freshness_ms" yaml:"freshness_ms"`
	Degraded    bool               `json:"degraded" yaml:"degraded"`
	Warnings    []string           `json:"warnings,omitempty" yaml:"warnings,omitempty"`
}

// --- Derived State (Snapshot) ---

// ClusterSummary holds cluster-level aggregates derived from node facts.
type ClusterSummary struct {
	TotalNodes         int   `json:"total_nodes" yaml:"total_nodes"`
	ReachableNodes     int   `json:"reachable_nodes" yaml:"reachable_nodes"`
	TotalRAMMB         int64 `json:"total_ram_mb" yaml:"total_ram_mb"`
	TotalFreeRAMMB     int64 `json:"total_free_ram_mb" yaml:"total_free_ram_mb"`
	TotalReservableMB  int64 `json:"total_reservable_mb,omitempty" yaml:"total_reservable_mb,omitempty"`
	TotalAllocatableMB int64 `json:"total_allocatable_mb,omitempty" yaml:"total_allocatable_mb,omitempty"`
	TotalReservedMB    int64 `json:"total_reserved_mb,omitempty" yaml:"total_reserved_mb,omitempty"`
}

// Warning represents a specific issue detected during snapshot assembly.
type Warning struct {
	Node    string `json:"node" yaml:"node"`
	Kind    string `json:"kind" yaml:"kind"` // unreachable, partial, ram_pressure, error
	Message string `json:"message" yaml:"message"`
}

// DiscoveryFreshness describes how complete the current beacon-derived node
// picture is relative to the expected accumulation window.
type DiscoveryFreshness struct {
	Source           string `json:"source" yaml:"source"`
	ExpectedWindowMS int64  `json:"expected_window_ms,omitempty" yaml:"expected_window_ms,omitempty"`
	ObservedWindowMS int64  `json:"observed_window_ms,omitempty" yaml:"observed_window_ms,omitempty"`
	SeededNodeCount  int    `json:"seeded_node_count,omitempty" yaml:"seeded_node_count,omitempty"`
	BeaconNodeCount  int    `json:"beacon_node_count,omitempty" yaml:"beacon_node_count,omitempty"`
	CompletedWindow  bool   `json:"completed_window" yaml:"completed_window"`
	Warning          string `json:"warning,omitempty" yaml:"warning,omitempty"`
}

// PublicationEnvelope records the independently timed authorities used to
// assemble a snapshot. It makes mixed input epochs observable without claiming
// that the component reads were transactional.
type PublicationEnvelope struct {
	ID          string                    `json:"id" yaml:"id"`
	Source      string                    `json:"source" yaml:"source"`
	AssembledAt time.Time                 `json:"assembled_at" yaml:"assembled_at"`
	CacheAgeSec int64                     `json:"cache_age_sec" yaml:"cache_age_sec"`
	Facts       PublicationFactsEvidence  `json:"facts" yaml:"facts"`
	Ledger      PublicationLedgerEvidence `json:"ledger" yaml:"ledger"`
	State       PublicationStateEvidence  `json:"state" yaml:"state"`
}

// PublicationFactsEvidence identifies the observed fact set before overlays.
type PublicationFactsEvidence struct {
	Available       bool      `json:"available" yaml:"available"`
	ObservedAt      time.Time `json:"observed_at,omitempty" yaml:"observed_at,omitempty"`
	DiscoveryDigest string    `json:"discovery_digest,omitempty" yaml:"discovery_digest,omitempty"`
	Warning         string    `json:"warning,omitempty" yaml:"warning,omitempty"`
}

// PublicationLedgerEvidence identifies the reservation authority used by the
// publication. Digest is a SHA-256 hash of the canonical active-entry set.
type PublicationLedgerEvidence struct {
	Isolated   bool                  `json:"isolated,omitempty" yaml:"isolated,omitempty"`
	Available  bool                  `json:"available" yaml:"available"`
	Digest     string                `json:"digest,omitempty" yaml:"digest,omitempty"`
	EntryCount int                   `json:"entry_count" yaml:"entry_count"`
	Warning    string                `json:"warning,omitempty" yaml:"warning,omitempty"`
	Admission  *PublicationAdmission `json:"admission,omitempty" yaml:"admission,omitempty"`
}

// PublicationAdmission contains committed capacity by physical target, with
// no credit for a caller's parent reservation.
type PublicationAdmission struct {
	ReservationNames []string                           `json:"-" yaml:"-"`
	Digest           string                             `json:"digest" yaml:"digest"`
	Nodes            map[string]NodeAdmissionCommitment `json:"nodes" yaml:"nodes"`
}

type NodeAdmissionCommitment struct {
	RAMMB        int64            `json:"ram_mb" yaml:"ram_mb"`
	VRAMMB       int64            `json:"vram_mb" yaml:"vram_mb"`
	DeviceVRAMMB map[string]int64 `json:"device_vram_mb,omitempty" yaml:"device_vram_mb,omitempty"`
}

// PublicationStateEvidence identifies the legacy state input used for
// non-reservation overlays and warnings.
type PublicationStateEvidence struct {
	Available     bool      `json:"available" yaml:"available"`
	Digest        string    `json:"digest,omitempty" yaml:"digest,omitempty"`
	SchemaVersion int       `json:"schema_version,omitempty" yaml:"schema_version,omitempty"`
	UpdatedAt     time.Time `json:"updated_at,omitempty" yaml:"updated_at,omitempty"`
	Warning       string    `json:"warning,omitempty" yaml:"warning,omitempty"`
}

// ClusterSnapshot is the principal output of AXIS: a compact structured
// summary of cluster state for consumption by frontier models and operators.
type ClusterSnapshot struct {
	// ReservationTargets is the internal current name map from before deduplication.
	ReservationTargets map[string]string    `json:"-" yaml:"-"`
	Timestamp          time.Time            `json:"timestamp" yaml:"timestamp"`
	Status             SnapshotStatus       `json:"status" yaml:"status"`
	Nodes              []NodeFacts          `json:"nodes" yaml:"nodes"`
	Summary            ClusterSummary       `json:"summary" yaml:"summary"`
	Warnings           []Warning            `json:"warnings,omitempty" yaml:"warnings,omitempty"`
	Freshness          *DiscoveryFreshness  `json:"freshness,omitempty" yaml:"freshness,omitempty"`
	Publication        *PublicationEnvelope `json:"publication,omitempty" yaml:"publication,omitempty"`
	Vantage            *VantageInfo         `json:"vantage,omitempty" yaml:"vantage,omitempty"`
}

// VantageInfo identifies the node that performed discovery for a snapshot.
// Routes in the snapshot describe paths observed FROM this node.
type VantageInfo struct {
	NodeName   string    `json:"node_name" yaml:"node_name"`
	StableID   string    `json:"stable_id,omitempty" yaml:"stable_id,omitempty"`
	ObservedAt time.Time `json:"observed_at" yaml:"observed_at"`
}

// --- Phase 2: Task Placement ---

// WorkloadClass categorizes a task based on its resource and behavioral needs.
type WorkloadClass string

const (
	ClassRepoAnalysis         WorkloadClass = "repo-analysis"
	ClassGoBuild              WorkloadClass = "go-build"
	ClassDockerBuild          WorkloadClass = "docker-build"
	ClassLocalLLMInference    WorkloadClass = "local-llm-inference"
	ClassLongContextInference WorkloadClass = "long-context-inference"
	ClassAppleIntelligence    WorkloadClass = "apple-intelligence"
	ClassLlamaServer          WorkloadClass = "llama-server"
	ClassIndexingIO           WorkloadClass = "indexing-io"
	ClassBatchScript          WorkloadClass = "batch-script"
	ClassUnknown              WorkloadClass = "unknown"
)

// WorkloadProfileMatch contains the result of matching a task to a profile.
type WorkloadProfileMatch struct {
	Class WorkloadClass `json:"class" yaml:"class"`
	Notes []string      `json:"notes,omitempty" yaml:"notes,omitempty"`
}

// TaskRequirements describes what a task needs to run.
// Inferred from task description by workload profile matching.
type TaskRequirements struct {
	Description         string               `json:"description" yaml:"description"`
	Workload            WorkloadProfileMatch `json:"workload,omitempty" yaml:"workload,omitempty"`
	RequiredTools       []string             `json:"required_tools,omitempty" yaml:"required_tools,omitempty"`
	MinFreeRAMMB        int64                `json:"min_free_ram_mb,omitempty" yaml:"min_free_ram_mb,omitempty"`
	MemoryRequestMB     int64                `json:"memory_request_mb,omitempty" yaml:"memory_request_mb,omitempty"`
	MemoryMaxMB         int64                `json:"memory_max_mb,omitempty" yaml:"memory_max_mb,omitempty"`
	ContextWindowTokens int                  `json:"context_window_tokens,omitempty" yaml:"context_window_tokens,omitempty"`
	PrefersTurboQuant   bool                 `json:"prefers_turboquant,omitempty" yaml:"prefers_turboquant,omitempty"`
	PreferredBackends   []string             `json:"preferred_backends,omitempty" yaml:"preferred_backends,omitempty"`

	// RequiredLabels is a conjunction of label pairs a node must attest
	// (ALL pairs must match exactly) to be placement-eligible. Semantics
	// follow SAM's X-Sam-Required-Labels: one check, all predicates ANDed.
	RequiredLabels map[string]string `json:"required_labels,omitempty" yaml:"required_labels,omitempty"`

	// OS and Arch are explicit feasibility constraints. Empty means the
	// filter does not apply. Arch treats amd64/x86_64 and arm64/aarch64
	// as the same machine; every other spelling must match exactly.
	OS   string `json:"os,omitempty" yaml:"os,omitempty"`
	Arch string `json:"arch,omitempty" yaml:"arch,omitempty"`

	// RequireGPU excludes nodes without an observed cuda, metal or rocm GPU.
	// Only the agent's axis_place tool sets it, in process; it is not part of
	// any output or request schema.
	RequireGPU bool `json:"-" yaml:"-"`

	// Objective is the operator-selected ranking policy for feasible nodes.
	// Empty means the default capacity objective (placement-selection-contract).
	// This is a placement-request preference carried with requirements through
	// the existing pipeline; it is not a property of the task workload itself.
	Objective PlacementObjective `json:"objective,omitempty" yaml:"objective,omitempty"`

	// ObservationScope is the execution-history scope inferred from
	// Description, without a node. Placement inference sets it once, so tools
	// or backends a caller adds later, or a script's own tool list, constrain
	// the node without changing which history belongs to the task. Nil derives
	// the scope from the fields above. Shared by copies; do not modify.
	ObservationScope *ObservationScope `json:"-" yaml:"-"`
}

// SatisfiesRequiredLabels reports whether node labels satisfy the
// requirement conjunction: every required pair must be present with an
// exactly equal (case-sensitive) value. Empty requirement is satisfied by
// any node. Reasons are sorted by required key so output order is
// deterministic (Go map range order is not). Used by placement eligibility
// only — never by ranking.
func (n NodeFacts) SatisfiesRequiredLabels(required map[string]string) (bool, []string) {
	keys := make([]string, 0, len(required))
	for k := range required {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var missing []string
	for _, k := range keys {
		v := required[k]
		have, ok := n.Labels[k]
		if !ok {
			missing = append(missing, fmt.Sprintf("missing required label: %s=%s", k, v))
		} else if have != v {
			missing = append(missing, fmt.Sprintf("required label mismatch: %s=%s (node has %s=%s)", k, v, k, have))
		}
	}
	return len(missing) == 0, missing
}

// GetMemoryRequestMB returns MemoryRequestMB if > 0.
func (r TaskRequirements) GetMemoryRequestMB() int64 {
	return r.MemoryRequestMB
}

type PlacementObjective string

const (
	PlacementObjectiveCapacity PlacementObjective = "capacity"
	PlacementObjectiveSpread   PlacementObjective = "spread"
	PlacementObjectiveHeadroom PlacementObjective = "headroom"
	PlacementObjectiveFastest  PlacementObjective = "fastest"
)

type ObjectiveSource string

const (
	ObjectiveSourceDefault  ObjectiveSource = "default"
	ObjectiveSourceExplicit ObjectiveSource = "explicit"
)

type MetricProvenance string

const (
	MetricProvenanceEmpirical MetricProvenance = "empirical"
	MetricProvenanceProbed    MetricProvenance = "probed"
	MetricProvenanceDerived   MetricProvenance = "derived"
	MetricProvenanceEstimated MetricProvenance = "estimated"
)

type RankingCriterion string

const (
	RankingCriterionOnlyCandidate           RankingCriterion = "only_candidate"
	RankingCriterionAllocatableCapacity     RankingCriterion = "allocatable_capacity"
	RankingCriterionEmpiricalHistory        RankingCriterion = "empirical_history"
	RankingCriterionResidentModel           RankingCriterion = "resident_model"
	RankingCriterionPreferredBackend        RankingCriterion = "preferred_backend"
	RankingCriterionGPU                     RankingCriterion = "gpu"
	RankingCriterionResidualHeadroom        RankingCriterion = "residual_headroom"
	RankingCriterionPostPlacementRAM        RankingCriterion = "post_placement_ram"
	RankingCriterionPredictedCompletionTime RankingCriterion = "predicted_completion_time"
	RankingCriterionTurboQuant              RankingCriterion = "turboquant"
	RankingCriterionUnifiedMemory           RankingCriterion = "unified_memory"
	RankingCriterionPressure                RankingCriterion = "pressure"
	RankingCriterionModelWarmth             RankingCriterion = "model_warmth"
	RankingCriterionReservationRatio        RankingCriterion = "reservation_ratio"
	RankingCriterionClusterReservationShare RankingCriterion = "cluster_reservation_share"
	RankingCriterionReservationSkew         RankingCriterion = "reservation_skew"
	RankingCriterionNodeName                RankingCriterion = "node_name"
)

type RankingMetric struct {
	Name       string           `json:"name" yaml:"name"`
	Value      float64          `json:"value" yaml:"value"`
	Unit       string           `json:"unit" yaml:"unit"`
	Provenance MetricProvenance `json:"provenance" yaml:"provenance"`
}

// RankingTieBreak records the first comparator after the headline metric that
// distinguished the winner from the runner-up. Values are rendered from the
// exact comparator keys so heterogeneous criteria remain unambiguous.
type RankingTieBreak struct {
	Criterion   RankingCriterion `json:"criterion" yaml:"criterion"`
	WinnerValue string           `json:"winner_value" yaml:"winner_value"`
	RunnerValue string           `json:"runner_value" yaml:"runner_value"`
}

type PlacementRanking struct {
	Objective  PlacementObjective `json:"objective" yaml:"objective"`
	Source     ObjectiveSource    `json:"source" yaml:"source"`
	Metric     RankingMetric      `json:"metric" yaml:"metric"`
	DecisiveBy RankingCriterion   `json:"decisive_by" yaml:"decisive_by"`
	TieBreak   *RankingTieBreak   `json:"tie_break,omitempty" yaml:"tie_break,omitempty"`

	// DegradedTo and Degradation are set only when Objective could not be
	// ranked: DegradedTo names the objective that ordered the candidates
	// instead, and Degradation says why.
	DegradedTo  PlacementObjective `json:"degraded_to,omitempty" yaml:"degraded_to,omitempty"`
	Degradation string             `json:"degradation,omitempty" yaml:"degradation,omitempty"`
}

// PlacementDecision is the output of the placement engine.
// OK is false when no node qualifies. Ranking is present for every successful
// decision; FitScore remains diagnostic and never orders candidates.
type PlacementDecision struct {
	Node      string               `json:"node" yaml:"node"`
	Tool      string               `json:"tool,omitempty" yaml:"tool,omitempty"`
	FitScore  int                  `json:"fit_score" yaml:"fit_score"` // diagnostic only; not the ranking key
	IsLocal   bool                 `json:"is_local" yaml:"is_local"`
	Workload  WorkloadProfileMatch `json:"workload,omitempty" yaml:"workload,omitempty"`
	Ranking   *PlacementRanking    `json:"ranking,omitempty" yaml:"ranking,omitempty"`
	Reasoning []string             `json:"reasoning" yaml:"reasoning"`
	OK        bool                 `json:"ok" yaml:"ok"`
}

type PlacementCandidateExplanation struct {
	Node       string        `json:"node" yaml:"node"`
	FitScore   int           `json:"fit_score" yaml:"fit_score"` // diagnostic only
	IsLocal    bool          `json:"is_local" yaml:"is_local"`
	HeadroomMB int64         `json:"headroom_mb,omitempty" yaml:"headroom_mb,omitempty"`
	Metric     RankingMetric `json:"ranking_metric" yaml:"ranking_metric"`
	Reasoning  []string      `json:"reasoning,omitempty" yaml:"reasoning,omitempty"`
}

type PlacementExclusion struct {
	Node    string   `json:"node" yaml:"node"`
	Reasons []string `json:"reasons,omitempty" yaml:"reasons,omitempty"`
}

type PlacementExplanation struct {
	Decision PlacementDecision               `json:"decision" yaml:"decision"`
	Eligible []PlacementCandidateExplanation `json:"eligible,omitempty" yaml:"eligible,omitempty"`
	Excluded []PlacementExclusion            `json:"excluded,omitempty" yaml:"excluded,omitempty"`
}

// --- Phase 3: Failure Memory ---

// FailureClass categorizes an operational failure.
type FailureClass string

const (
	FailureExecCrash          FailureClass = "exec-crash"
	FailureToolMissing        FailureClass = "tool-missing"
	FailureResourceExhaustion FailureClass = "resource-exhaustion"
	FailureThermal            FailureClass = "thermal-failure"
	FailureBattery            FailureClass = "battery-failure"
	FailureNetwork            FailureClass = "network-failure"
	FailureTimeout            FailureClass = "timeout"
	FailureBackendMisfit      FailureClass = "backend-misfit"
	FailureOperatorAbort      FailureClass = "operator-abort"
	FailureUnknown            FailureClass = "unknown"
)

// FailureScope defines what a failure applies to.
type FailureScope struct {
	Node     string        `json:"node,omitempty" yaml:"node,omitempty"`
	Workload WorkloadClass `json:"workload,omitempty" yaml:"workload,omitempty"`
	Tool     string        `json:"tool,omitempty" yaml:"tool,omitempty"`
	Backend  string        `json:"backend,omitempty" yaml:"backend,omitempty"`
	Surface  string        `json:"surface,omitempty" yaml:"surface,omitempty"`
}

// ObservationScope identifies the exact execution shape tracked by empirical
// runtime observations.
//
// ModelName is optional: when set, the observation is scoped to a specific
// inference model (e.g. "llama3.2:latest"). When empty, the observation
// covers the workload class without model specificity, preserving backward
// compatibility with existing observation entries.
type ObservationScope struct {
	Node      string        `json:"node,omitempty" yaml:"node,omitempty"`
	Workload  WorkloadClass `json:"workload,omitempty" yaml:"workload,omitempty"`
	Backend   string        `json:"backend,omitempty" yaml:"backend,omitempty"`
	Tool      string        `json:"tool,omitempty" yaml:"tool,omitempty"`
	ModelName string        `json:"model_name,omitempty" yaml:"model_name,omitempty"`
}

// ExecutionObservation records the latest empirical execution profile for an
// exact scope. Unknown resource measurements remain unset.
type ExecutionObservation struct {
	Scope       ObservationScope `json:"scope" yaml:"scope"`
	ObservedAt  time.Time        `json:"observed_at" yaml:"observed_at"`
	SampleCount int              `json:"sample_count" yaml:"sample_count"`
	LastSuccess bool             `json:"last_success" yaml:"last_success"`
	WallTimeMS  int64            `json:"wall_time_ms" yaml:"wall_time_ms"`
	// LastWallTimeMS is the wall time of the latest guarded run, successful or
	// not. WallTimeMS averages every run, failures included, so it is not a
	// completion time. Zero means the latest sample was not a guarded run
	// (axis model start) or predates this field.
	LastWallTimeMS int64 `json:"last_wall_time_ms,omitempty" yaml:"last_wall_time_ms,omitempty"`
	// ObservedRSSMB and ObservedVRAMMB are what the producer measured, in MB.
	// A guarded task run records the process max RSS (rusage) and the highest
	// VRAM attributed to its process tree by nvidia-smi per-process accounting;
	// an unrelated GPU process is not task VRAM. A llama-server start records
	// one RSS sample and device-wide VRAM, which is not per-model attribution.
	// The ledger aggregate keeps the largest value across recorded runs, so
	// ObservedAt (the latest run) need not be when that value was measured.
	// Older state files spell these peak_ram_mb / peak_vram_mb; decoding
	// accepts both and encoding writes the observed_* keys.
	ObservedRSSMB  int64 `json:"observed_rss_mb,omitempty" yaml:"observed_rss_mb,omitempty"`
	ObservedVRAMMB int64 `json:"observed_vram_mb,omitempty" yaml:"observed_vram_mb,omitempty"`
	// ContextTokens and DeviceIndex are optional facts from a llama-server
	// start. They are not part of ObservationKey. A nil pointer on a later
	// sample keeps the previous value; a non-nil pointer, including zero,
	// replaces it.
	ContextTokens *int `json:"context_tokens,omitempty" yaml:"context_tokens,omitempty"`
	DeviceIndex   *int `json:"device_index,omitempty" yaml:"device_index,omitempty"`
	// ModelName is the inference model name observed during execution
	// (e.g. "llama3.2:latest", "qwen2.5-coder:7b"). Populated when a model
	// name is extractable from the task command or description. Used by
	// empirical placement to prefer nodes that already have the named model
	// loaded in the target runtime.
	ModelName string `json:"model_name,omitempty" yaml:"model_name,omitempty"`
}

// FailureRecord represents a tracked failure pattern for the immune system.
type FailureRecord struct {
	ID               string       `json:"id" yaml:"id"`
	Class            FailureClass `json:"class" yaml:"class"`
	Scope            FailureScope `json:"scope" yaml:"scope"`
	OccurredAt       time.Time    `json:"occurred_at" yaml:"occurred_at"`
	ExpiresAt        time.Time    `json:"expires_at" yaml:"expires_at"`
	Count            int          `json:"count" yaml:"count"`
	Confidence       float64      `json:"confidence" yaml:"confidence"`
	Reason           string       `json:"reason" yaml:"reason"`
	Evidence         []string     `json:"evidence,omitempty" yaml:"evidence,omitempty"`
	OperatorOverride bool         `json:"operator_override" yaml:"operator_override"`
	OperatorNote     string       `json:"operator_note,omitempty" yaml:"operator_note,omitempty"`
}

// PlacementError describes why placement failed.
type PlacementError struct {
	Message string `json:"message" yaml:"message"`
}

func (e *PlacementError) Error() string {
	return e.Message
}

// GPUNames returns model strings for all GPUs (display helper).
func GPUNames(gpus []GPUInfo) []string {
	names := make([]string, len(gpus))
	for i, g := range gpus {
		names[i] = g.Model
	}
	return names
}

// GPUFromString creates a GPUInfo from a plain model string (backward compat).
func GPUFromString(model string) GPUInfo {
	g := GPUInfo{Model: model, Vendor: classifyGPUVendor(model)}
	g.Capabilities = inferGPUCapabilities(g.Vendor)
	return g
}

func classifyGPUVendor(model string) string {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "apple") || strings.HasPrefix(m, "m1") || strings.HasPrefix(m, "m2") || strings.HasPrefix(m, "m3") || strings.HasPrefix(m, "m4"):
		return "apple"
	case strings.Contains(m, "nvidia") || strings.Contains(m, "geforce") || strings.Contains(m, "quadro") || strings.Contains(m, "tesla") || strings.Contains(m, "rtx") || strings.Contains(m, "gtx"):
		return "nvidia"
	case strings.Contains(m, "amd") || strings.Contains(m, "radeon"):
		return "amd"
	case strings.Contains(m, "intel"):
		return "intel"
	default:
		return "unknown"
	}
}

func inferGPUCapabilities(vendor string) []string {
	switch vendor {
	case "apple":
		return []string{"metal"}
	case "nvidia":
		return []string{"cuda"}
	case "amd":
		return []string{"rocm"}
	default:
		return nil
	}
}

// UnmarshalJSON reads observed_rss_mb / observed_vram_mb and falls back to
// the legacy peak_ram_mb / peak_vram_mb keys written before the rename, so
// an existing state file keeps its measurements. Encoding writes observed_*.
func (o *ExecutionObservation) UnmarshalJSON(data []byte) error {
	type plain ExecutionObservation
	aux := struct {
		*plain
		ObservedRSSMB  *int64 `json:"observed_rss_mb"`
		ObservedVRAMMB *int64 `json:"observed_vram_mb"`
		LegacyRSSMB    *int64 `json:"peak_ram_mb"`
		LegacyVRAMMB   *int64 `json:"peak_vram_mb"`
	}{plain: (*plain)(o)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.ObservedRSSMB != nil {
		o.ObservedRSSMB = *aux.ObservedRSSMB
	} else if aux.LegacyRSSMB != nil {
		o.ObservedRSSMB = *aux.LegacyRSSMB
	}
	if aux.ObservedVRAMMB != nil {
		o.ObservedVRAMMB = *aux.ObservedVRAMMB
	} else if aux.LegacyVRAMMB != nil {
		o.ObservedVRAMMB = *aux.LegacyVRAMMB
	}
	return nil
}
